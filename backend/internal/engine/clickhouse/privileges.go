package clickhouse

import "slices"

// privilege is a row of system.privileges.
type privilege struct {
	name  string
	level string
	group string
}

// privilegeTree knows which privileges exist, as they differ between versions.
// ClickHouse stores ALL on a database as the privileges and groups it stands
// for, so what a user holds is compared by the privileges without members.
type privilegeTree struct {
	groups map[string]string
	// database are the privileges that ALL grants on a database.
	database []string
}

func newPrivilegeTree(list []privilege) privilegeTree {
	tree := privilegeTree{groups: map[string]string{}}
	hasMembers := map[string]bool{}
	for _, p := range list {
		tree.groups[p.name] = p.group
		hasMembers[p.group] = true
	}
	for _, p := range list {
		if !hasMembers[p.name] && slices.Contains([]string{"DATABASE", "TABLE", "VIEW", "COLUMN", "DICTIONARY"}, p.level) {
			tree.database = append(tree.database, p.name)
		}
	}
	return tree
}

// holds reports whether the granted privileges include all wanted ones, on
// their own or through a group. The values of granted are the grant option.
func (t privilegeTree) holds(granted map[string]bool, wanted []string, grantOption bool) bool {
	for _, name := range wanted {
		found := false
		for ; name != "" && !found; name = t.groups[name] {
			option, held := granted[name]
			found = held && (option || !grantOption)
		}
		if !found {
			return false
		}
	}
	return true
}
