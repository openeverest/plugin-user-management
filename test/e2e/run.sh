#!/usr/bin/env bash
# Manages users and databases on real MongoDB and PostgreSQL instances through
# OpenEverest's proxy and RBAC, and logs in as them.
# Uses the current kubectl context and needs helm, curl and jq.
#
#   IMAGE_TAG           plugin image tag to install (default: the chart's)
#   OPENEVEREST_VERSION OpenEverest version to install
#   SKIP_INSTALL=1      test the OpenEverest, providers and plugin that are already there
set -euo pipefail
cd "$(dirname "$0")/../.."

OPENEVEREST_VERSION=${OPENEVEREST_VERSION:-2.0.0-rc.1}
# Provider releases built on OpenEverest 2.0.0-rc.1: it installs no provider
# built on another core. PostgreSQL runs on provider-percona-postgresql, as
# provider-cloudnative-pg has none yet.
MONGODB_PROVIDER_VERSION=${MONGODB_PROVIDER_VERSION:-0.8.0}
POSTGRESQL_PROVIDER_VERSION=${POSTGRESQL_PROVIDER_VERSION:-0.10.0}
SYSTEM=openeverest-system
NS=users-e2e
PORT=${PORT:-18082}
URL=http://localhost:$PORT/v1
# Only ever used on the test cluster.
PASSWORD=users-e2e
# Both may use the plugin and see the instances, only one may manage their users.
POLICY="g, admin, role:admin
p, users-manager, plugins, use, main/plugin-user-management
p, users-viewer, plugins, use, main/plugin-user-management
p, users-manager, instances, read, main/$NS/*
p, users-viewer, instances, read, main/$NS/*
p, users-manager, instances, read-connection, main/$NS/*"

if [ -z "${SKIP_INSTALL:-}" ]; then
  helm upgrade --install openeverest oci://ghcr.io/openeverest/charts/openeverest \
    --version "$OPENEVEREST_VERSION" -n $SYSTEM --create-namespace --wait --timeout 10m \
    --set telemetry=false --set plugins.hub.enabled=false
  helm upgrade --install provider-percona-server-mongodb \
    oci://ghcr.io/openeverest/charts/provider-percona-server-mongodb \
    --version $MONGODB_PROVIDER_VERSION -n $SYSTEM --wait --timeout 5m
  helm upgrade --install provider-percona-postgresql \
    oci://ghcr.io/openeverest/charts/provider-percona-postgresql \
    --version $POSTGRESQL_PROVIDER_VERSION -n $SYSTEM --wait --timeout 5m
  helm upgrade --install plugin-user-management charts/plugin-user-management -n $SYSTEM --wait --timeout 5m \
    --set image.tag="${IMAGE_TAG:-}"
fi

users=$(kubectl -n $SYSTEM get secret openeverest-accounts -o jsonpath='{.data.users\.yaml}' | base64 -d)
for user in users-manager users-viewer; do
  if ! grep -q "^$user:" <<<"$users"; then
    users+=$'\n'"$user: {passwordHash: $PASSWORD, enabled: true, capabilities: [login]}"
  fi
done
jq -n --arg users "$users" '{
    stringData: {"users.yaml": $users},
    metadata: {annotations: {"insecure-password/users-manager": "true", "insecure-password/users-viewer": "true"}}
  }' |
  kubectl -n $SYSTEM patch secret openeverest-accounts --patch-file /dev/stdin
jq -n --arg policy "$POLICY" '{data: {enabled: "true", "policy.csv": $policy}}' |
  kubectl -n $SYSTEM patch configmap openeverest-rbac --patch-file /dev/stdin

kubectl create namespace $NS --dry-run=client -o yaml | kubectl apply -f -
kubectl -n $NS apply -f test/e2e/instances.yaml
kubectl -n $NS wait instance/mongo instance/pg --for=condition=Available --timeout=12m

kubectl -n $SYSTEM port-forward svc/openeverest-server "$PORT:8080" >/dev/null &
trap 'kill $!' EXIT

token() {
  curl -sf "$URL/auth/token" -H 'Content-Type: application/json' \
    -d "{\"grant_type\": \"password\", \"username\": \"$1\", \"password\": \"$PASSWORD\"}" | jq -r .access_token
}

# api <token> <method> <instance> <path> [curl options]
api() {
  curl -s -X "$2" -H "Authorization: Bearer $1" -H 'Content-Type: application/json' \
    "$URL/clusters/main/plugins/plugin-user-management/api/$4?k8sCluster=main&namespace=$NS&instance=$3" "${@:5}"
}
status() {
  api "$@" -o /dev/null -w '%{http_code}'
}

# check <description> <expected> <command...>: changes take a while to apply, so it retries.
failed=0
check() {
  local actual
  for _ in $(seq 40); do
    actual=$("${@:3}" 2>&1) || true
    if [ "$actual" = "$2" ]; then
      echo "ok    $1"
      return
    fi
    sleep 3
  done
  printf 'FAIL  %s\n  expected: %s\n  actual:   %s\n' "$1" "$2" "$actual"
  failed=1
}

# user <instance> <username> <jq filter>: the user as the plugin lists it.
user() {
  api "$MANAGER" GET "$1" users | jq -c ".users[] | select(.username == \"$2\") | $3"
}
database() {
  api "$MANAGER" GET "$1" databases | jq -c ".databases[] | select(.name == \"$2\") | $3"
}
# create <instance> <username> <roles>: prints the generated password.
create() {
  api "$MANAGER" POST "$1" users -d "{\"username\": \"$2\", \"roles\": $3}" | jq -r .password
}
reset_password() {
  api "$MANAGER" POST "$1" "users/$(user "$1" "$2" .id | tr -d '"')/password" -d '{}' | jq -r .password
}

# mongo <username> <password> <javascript>
mongo() {
  kubectl -n $NS exec mongo-rs0-0 -c mongod -- mongosh --quiet \
    "mongodb://mongo-rs0.$NS:27017/shop?authSource=admin&tls=true&tlsAllowInvalidCertificates=true" \
    -u "$1" -p "$2" --eval "try { $3 } catch (e) { print(e.codeName) }" 2>&1 |
    grep -o 'AuthenticationFailed\|Authentication failed\|Unauthorized\|^true$' | head -1
}
# postgres <username> <password> <sql>
postgres() {
  local pod
  pod=$(kubectl -n $NS get pod -o name \
    -l postgres-operator.crunchydata.com/cluster=pg,postgres-operator.crunchydata.com/data=postgres)
  kubectl -n $NS exec "$pod" -c database -- env PGPASSWORD="$2" PGSSLMODE=require \
    psql -h pg-primary -U "$1" -d shop -qtAc "$3" 2>&1 |
    grep -o 'authentication failed\|permission denied\|^[a-z0-9_]*$' | head -1
}

check "OpenEverest answers" 200 curl -s -o /dev/null -w '%{http_code}' "http://localhost:$PORT/"
MANAGER='' VIEWER=''
for _ in $(seq 30); do
  MANAGER=$(token users-manager) && VIEWER=$(token users-viewer) && break
  sleep 2
done
if [ -z "$MANAGER" ] || [ -z "$VIEWER" ]; then
  echo "FAIL  the test users can't log in"
  exit 1
fi

# contract <resource>: the OpenEverest release it is stamped with.
contract() {
  kubectl get "$1" -o jsonpath='{.metadata.annotations.openeverest\.io/contract-version}'
}
core=$(contract crd/plugins.extensions.openeverest.io)
check "the plugin is stamped with this OpenEverest release" "${core:-no stamp on the Plugin CRD}" \
  contract plugins.extensions.openeverest.io/plugin-user-management

echo "# Access"
check "someone who may manage users can" true \
  bash -c "$(declare -f api); URL=$URL NS=$NS; api '$MANAGER' GET pg users | jq .canManage"
check "someone who may only see the instance can't" 403 \
  status "$VIEWER" POST pg users -d '{"username": "nope", "roles": []}'
check "no token, no access" 401 status "" GET pg users

echo "# MongoDB"
password=$(create mongo app '[{"role": "readWrite", "database": "shop"}]')
check "a new user becomes ready" '"Ready"' user mongo app .phase
check "it can write to its database" true mongo app "$password" 'print(db.t.insertOne({a: 1}).acknowledged)'
check "it can't write to another one" Unauthorized \
  mongo app "$password" 'print(db.getSiblingDB("other").t.insertOne({a: 1}).acknowledged)'
old=$password password=$(reset_password mongo app)
check "the new password works" true mongo app "$password" 'print(db.t.insertOne({a: 1}).acknowledged)'
check "the old one doesn't" "Authentication failed" mongo app "$old" 'print(true)'
id=$(user mongo app .id | tr -d '"')
check "roles can be changed" 204 status "$MANAGER" PUT mongo "users/$id/roles" \
  -d '{"roles": [{"role": "read", "database": "shop"}]}'
check "it can only read now" Unauthorized mongo app "$password" 'print(db.t.insertOne({a: 1}).acknowledged)'
check "the user can be deleted" 204 status "$MANAGER" DELETE mongo "users/$id"
check "it's gone from the list" "" user mongo app .
check "it can't log in" "Authentication failed" mongo app "$password" 'print(true)'

echo "# PostgreSQL"
password=$(create pg writer '[]')
check "a new user becomes ready" '"Ready"' user pg writer .phase
id=$(user pg writer .id | tr -d '"')
check "a database for it can be created" 201 status "$MANAGER" POST pg databases \
  -d "{\"name\": \"shop\", \"ownerId\": \"$id\"}"
check "the database becomes ready" '"Ready"' database pg shop .phase
check "the owner can use it" 1 postgres writer "$password" \
  'create table if not exists t (a int); truncate t; insert into t values (1); select count(*) from t'
reader=$(create pg reader '[{"role": "read", "database": "shop"}]')
check "a second user can read it" 1 postgres reader "$reader" 'select count(*) from t'
check "but not write to it" "permission denied" postgres reader "$reader" 'insert into t values (2)'
old=$password password=$(reset_password pg writer)
check "the new password works" writer postgres writer "$password" 'select current_user'
check "the old one doesn't" "authentication failed" postgres writer "$old" 'select current_user'
check "the reader can be deleted" 204 status "$MANAGER" DELETE pg "users/$(user pg reader .id | tr -d '"')"
check "it's gone from the list" "" user pg reader .
check "it can't log in" "authentication failed" postgres reader "$reader" 'select 1'

exit $failed
