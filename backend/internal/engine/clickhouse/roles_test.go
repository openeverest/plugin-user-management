package clickhouse

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openeverest/plugin-user-management/backend/internal/engine"
)

func TestNormalizeRoles(t *testing.T) {
	roles, err := normalizeRoles([]engine.RoleGrant{
		{Role: roleRead, Database: "orders"},
		{Role: roleReadWrite, Database: "orders"},
		{Role: roleRead, Database: "archive"},
		{Role: roleRead, Database: "archive"},
		{Role: roleMonitor, Database: "ignored"},
		{Role: roleMonitor},
	})
	require.NoError(t, err)
	assert.Equal(t, []engine.RoleGrant{
		{Role: roleReadWrite, Database: "orders"},
		{Role: roleRead, Database: "archive"},
		{Role: roleMonitor},
	}, roles)
}

func TestNormalizeRolesRejectsInvalidGrant(t *testing.T) {
	_, err := normalizeRoles([]engine.RoleGrant{{Role: "superuser", Database: "orders"}})
	assert.ErrorIs(t, err, engine.ErrInvalid)

	_, err = normalizeRoles([]engine.RoleGrant{{Role: roleRead}})
	assert.ErrorIs(t, err, engine.ErrInvalid)

	_, err = normalizeRoles([]engine.RoleGrant{{Role: roleRead, Database: "system"}})
	assert.ErrorIs(t, err, engine.ErrInvalid)
}

func TestValidateUserRejectsReservedNames(t *testing.T) {
	for _, name := range reservedUsernames {
		assert.ErrorIs(t, validateUser(engine.DesiredUser{Username: name}), engine.ErrInvalid)
	}
	assert.NoError(t, validateUser(engine.DesiredUser{Username: "orders-app"}))
}

func TestGrantsForUsers(t *testing.T) {
	grants := []databaseGrant{
		{username: "app", accessType: "SELECT", database: "orders"},
		{username: "app", accessType: "INSERT", database: "orders"},
		{username: "app", accessType: "ALTER UPDATE", database: "orders"},
		{username: "app", accessType: "ALTER DELETE", database: "orders"},
		{username: "owner", accessType: "SELECT", database: "orders", grantOption: true},
		{username: "dba", accessType: "SELECT", database: "audit", grantOption: true},
		{username: "dba", accessType: "INSERT", database: "audit", grantOption: true},
		{username: "dba", accessType: "ALTER TABLE", database: "audit", grantOption: true},
		{username: "dba", accessType: "DROP TABLE", database: "audit", grantOption: true},
		{username: "writer", accessType: "SELECT", database: "audit"},
		{username: "writer", accessType: "INSERT", database: "audit"},
		{username: "writer", accessType: "ALTER TABLE", database: "audit"},
		{username: "writer", accessType: "DROP TABLE", database: "audit"},
		{username: "metrics", accessType: "SELECT", database: "system", table: "*"},
	}
	got := grantsForUsers(grants, map[string]string{"orders": "owner"}, testPrivileges)
	assert.ElementsMatch(t, []engine.RoleGrant{{Role: roleReadWrite, Database: "orders"}}, got["app"])
	assert.Empty(t, got["owner"], "database ownership is implicit, not an InstanceUser role")
	assert.ElementsMatch(t, []engine.RoleGrant{{Role: roleDBOwner, Database: "audit"}}, got["dba"])
	assert.ElementsMatch(t, []engine.RoleGrant{{Role: roleReadWrite, Database: "audit"}}, got["writer"], "dbOwner can also grant")
	assert.ElementsMatch(t, []engine.RoleGrant{{Role: roleMonitor}}, got["metrics"])
}

func TestUserStatementsUseHashAndScopedPrivileges(t *testing.T) {
	queries := userStatements(
		cluster{distributed: true},
		"orders-app",
		"0123456789abcdef",
		[]engine.RoleGrant{{Role: roleReadWrite, Database: "orders"}, {Role: roleMonitor}},
		map[string]string{"owned": "orders-app"},
		[]string{"orders", "owned"},
		testPrivileges.database,
	)

	joined := stringsJoin(queries)
	assert.Contains(t, joined, "ON CLUSTER `clickhouse`")
	assert.Contains(t, joined, "IDENTIFIED WITH sha256_hash BY '0123456789abcdef'")
	assert.Contains(t, joined, "GRANT ON CLUSTER `clickhouse` `openeverest_managed` TO `orders-app`")
	assert.Contains(t, joined, "SELECT, INSERT, ALTER UPDATE, ALTER DELETE ON `orders`.*")
	assert.Contains(t, joined, "SELECT ON `system`.*")
	assert.Contains(t, joined, "ALL ON `owned`.* TO `orders-app` WITH GRANT OPTION")
	assert.Contains(t, joined, "GRANT ON CLUSTER `clickhouse` CLUSTER ON *.* TO `orders-app`")
	assert.NotContains(t, joined, "password")
}

// Revoking what a user should have, even for a moment, fails its queries.
func TestUserStatementsNeverRevokeWantedAccess(t *testing.T) {
	statements := userStatements(cluster{}, "app", "hash",
		[]engine.RoleGrant{{Role: roleReadWrite, Database: "orders"}, {Role: roleDBOwner, Database: "audit"}, {Role: roleMonitor}},
		nil, []string{"audit", "orders", "other"}, testPrivileges.database)
	var revokes []string
	for _, s := range statements {
		if strings.HasPrefix(s, "REVOKE") {
			revokes = append(revokes, s)
		}
	}
	assert.Equal(t, []string{
		"REVOKE GRANT OPTION FOR SELECT, INSERT, ALTER UPDATE, ALTER DELETE ON `orders`.* FROM `app`",
		"REVOKE DROP TABLE ON `orders`.* FROM `app`",
		"REVOKE ALL PRIVILEGES ON `other`.* FROM `app`",
	}, revokes)

	joined := stringsJoin(userStatements(cluster{}, "app", "hash",
		[]engine.RoleGrant{{Role: roleRead, Database: "orders"}}, nil, []string{"orders"}, testPrivileges.database))
	assert.Contains(t, joined, "REVOKE CLUSTER ON *.* FROM `app`")
	assert.Contains(t, joined, "REVOKE SELECT ON `system`.* FROM `app`")
}

func stringsJoin(values []string) string {
	joined := ""
	for _, value := range values {
		joined += value + "\n"
	}
	return joined
}
