# ADR 0001: KServe consumer grants

- **Status:** Accepted for M4.2
- **Decision owner:** plugin-user-management
- **Date:** 2026-12-21
- **Applies to:** provider-kserve Instances exposed through the Envoy AI Gateway

## Context

provider-kserve owns whether a model is served and renders the effective
Gateway authorization policy. `plugin-user-management` owns the optional
consumer lifecycle for model API keys and is not on the request path.

The plugin already models consumers as `InstanceUser` resources. Adding a
second consumer/grant CRD would duplicate the same ownership, credential,
permission, UI, and lifecycle machinery. It would also make a model's Access
tab depend on two APIs for the same operation.

## Decision

One `InstanceUser` is one logical consumer grant and owns one active
provider-compatible key Secret.

```mermaid
flowchart LR
  U[InstanceUser] --> C[plugin credentials Secret]
  C -->|current api_key| K[key Secret]
  K --> R[provider-kserve gateway renderer]
  U -->|owner reference| K
```

### Resource mapping

| Plugin resource | KServe meaning |
|---|---|
| `InstanceUser.spec.instanceRef` | Model `Instance` receiving the grant |
| `InstanceUser.spec.username` | Consumer name and key owner name |
| `InstanceUser.spec.roles` | One `invoke` grant |
| `InstanceUser.spec.passwordSecretRef` | Optional bring-your-own API key |
| Generated credentials Secret | Current consumer API key plus model connection details |
| Gateway key Secret | Provider-compatible Secret rendered by provider-kserve |
| `InstanceUser.status` | Reconciliation state only; it never contains key material |

The plugin does not add a KServe-specific CRD.

### Key Secret contract

The plugin writes one active key Secret per `InstanceUser` in the model's
namespace:

```yaml
apiVersion: v1
kind: Secret
type: Opaque
metadata:
  name: <instance>-api-key-<username-hash>
  namespace: <instance-namespace>
  labels:
    openeverest.io/ai-gateway-key: "true"
    openeverest.io/ai-gateway-key-owner-kind: user
    openeverest.io/ai-gateway-key-owner-name: <username>
    plugin-user-management.plugins.openeverest.io/instance: <instance>
    app.kubernetes.io/managed-by: plugin-user-management
  annotations:
    openeverest.io/ai-gateway-key-id: k_<stable-random-id>
    openeverest.io/ai-gateway-key-state: active
    openeverest.io/ai-gateway-models: <namespace>/<instance>
  ownerReferences:
    - <model Instance>
data:
  api_key: <current key>
```

The key ID is stable while that `InstanceUser` exists. The key value may
change during rotation. The provider uses the key ID for authorization,
quotas, and metrics; neither API responses nor status expose the key value.

The plugin's generated credentials Secret and the Gateway key Secret both
contain the current key. Both are namespace-local and protected by the same
Secret RBAC boundary.

### Creation and reconciliation

1. Confirm that the Instance is exposed through the Envoy AI Gateway with API
   key authentication enabled.
2. Generate a key, or read the explicit `passwordSecretRef`.
3. Create the canonical Gateway key Secret if it is absent.
4. Restore plugin-owned metadata and the current key value on later
   reconciles.
5. Refuse to adopt a Secret with the expected name if it is not managed by
   `plugin-user-management`.
6. Report the consumer `Ready` only after the key Secret is visible through
   the engine's complete user view.

Reconciliation is idempotent and changes only the one Secret owned by that
consumer.

### Rotation

Reset is immediate and in place:

1. Generate or accept the replacement key in the consumer's credentials
   Secret.
2. Copy it into the existing Gateway key Secret.
3. Keep the key ID stable.
4. The old key stops authenticating on the provider's next Gateway reconcile.

The plugin does not create multiple physical key Secrets for one consumer and
does not expose expiry, old/new generations, or a rotation state machine.

When a deployment needs overlap, create a second `InstanceUser` with a
different consumer name, migrate clients to its key, and delete the original
`InstanceUser`. This keeps overlap explicit in the Access UI and uses the
existing primitive rather than adding hidden key generations.

### Revocation and deletion

Deleting an `InstanceUser` deletes only its plugin-managed Gateway key Secret.
It does not alter:

- the model or its route;
- the provider's legacy `<instance>-ai-gateway-key` Secret;
- another consumer's key;
- a key Secret managed by another writer.

The existing `InstanceUser` finalizer keeps deletion pending until the KServe
engine confirms that its key Secret is removed.

If a plugin-owned key Secret is deleted outside the plugin while its
`InstanceUser` still exists, the plugin recreates it from the credentials
Secret.

### Ownership and uninstall

Plugin key Secrets are classified by
`app.kubernetes.io/managed-by=plugin-user-management`. Foreign Secrets are
listed for visibility but are never adopted, updated, or deleted.

Chart uninstall does not mutate any key Secret or consumer record. Provider
legacy keys, plugin-created keys, third-party keys, `InstanceUser` records,
credentials Secrets, routes, and Instances remain unchanged. Existing clients
keep their authorization, and a later reinstall resumes the same reconciliation
from those records.

Revocation is explicit: delete the `InstanceUser` through the plugin API or
Kubernetes. Uninstalling the controller is not a revoke operation.

### Permissions and UI

Managing KServe consumers uses the same OpenEverest `read-connection`
authorization as other Instance users. The plugin service account may read and
write key Secrets in model namespaces, but user requests remain authorized
against the target Instance.

The Access UI shows consumers, roles, readiness, credentials, and simple
rotation actions. A key ID is non-secret and may be shown for support and
audit. Per-key quota fields are out of scope until M4.3 defines their provider
contract.

## Consequences

- Existing plugin KServe behavior remains the compatibility baseline.
- A provider-compatible Secret created outside the plugin remains usable and
  visible but unmanaged.
- Users can choose between immediate rotation and explicit overlap without a
  plugin-specific lifecycle API.
- No raw key value is written to status, logs, or Kubernetes Events.
- The plugin remains optional and never enters the model request path.
- Uninstall changes the management plane only and preserves data-plane access.

## Rejected alternatives

- **A separate AI grant CRD:** duplicates `InstanceUser` authorization,
  credentials, status, UI, and finalizer behavior.
- **One `InstanceUser` owning several key generations:** adds hidden state,
  naming rules, cleanup, status, and partial-failure cases for a rare need.
- **Provider-owned migration of plugin records:** would blur which component
  owns consumer deletion.
- **Revoking plugin keys during uninstall:** silently changes access for
  working consumers and conflates controller removal with an authorization
  decision.
