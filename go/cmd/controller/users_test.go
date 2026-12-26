package controller

import (
	"strings"
	"testing"

	"bestgres/access"
)

func TestRoleStatements(t *testing.T) {
	limit := int32(5)
	role := access.Role{Name: "app", MemberOf: []string{"readers"}, CreateDatabase: true, ConnectionLimit: &limit,
		Logins: []access.Login{{Name: "app_1", Password: "se'cret"}}}
	existing := map[string]*existingRole{"app": {Name: "app", ConnectionLimit: -1, Login: true, Password: "md5x", MemberOf: []string{"writers"}}}
	statements, err := roleStatements(role, existing, false)
	if err != nil {
		t.Fatal(err)
	}
	want := `ALTER ROLE "app" WITH NOLOGIN CREATEDB CONNECTION LIMIT 5 PASSWORD NULL
GRANT bestgres_managed TO "app"
GRANT "readers" TO "app"
REVOKE "writers" FROM "app"
CREATE ROLE "app_1" NOLOGIN
GRANT bestgres_managed TO "app_1"
ALTER ROLE "app_1" WITH LOGIN CONNECTION LIMIT 5 PASSWORD  E'se''cret'
GRANT "app" TO "app_1"
ALTER ROLE "app_1" SET role = 'app'`
	if got := strings.Join(statements, "\n"); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	// Nothing to do
	done := map[string]*existingRole{
		"app": {Name: "app", ConnectionLimit: 5, CreateDatabase: true, MemberOf: []string{"readers", access.ManagedRole}},
		"app_1": {Name: "app_1", ConnectionLimit: 5, Login: true, Settings: []string{"role=app"}, MemberOf: []string{"app", access.ManagedRole},
			Password: "SCRAM-SHA-256$4096:MDEyMzQ1Njc4OWFiY2RlZg==$Dbxo3y8SYudHomkC2ndY+SwppzuCWbjjHdm9jbEB8pw=:l4TGE38BRKOnCncotvbRLfWMXelbvJP3FWfyTAaSLls="},
	}
	role.Logins[0].Password = `pencil's\`
	if statements, err := roleStatements(role, done, false); err != nil || len(statements) != 0 {
		t.Errorf("%v, %q", err, statements)
	}

	for name, existing := range map[string]map[string]*existingRole{
		"superuser":       {"app": {Name: "app", Superuser: true}},
		"unmanaged login": {"app": {Name: "app"}, "app_1": {Name: "app_1"}},
	} {
		if _, err := roleStatements(role, existing, false); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	nodes := access.Role{Name: "app", Login: true, Nodes: true, Password: "x"}
	statements, _ = roleStatements(nodes, map[string]*existingRole{"app": {Name: "app"}}, true)
	if !strings.Contains(strings.Join(statements, "\n"), `VALUES (0, 'app',  E'password=''x''')`) {
		t.Errorf("no login between nodes: %q", statements)
	}
	if closed := closeStatements(existingRole{Name: "app", Login: true, Node: "x"}, true); len(closed) != 2 {
		t.Errorf("closing takes %q", closed)
	}
}

func TestNodesUseCertificatesForUsersWithoutPassword(t *testing.T) {
	role := access.Role{Name: "alice", Login: true, NodeCertificate: true}
	existing := existingRole{Name: "alice", Login: true, ConnectionLimit: -1, MemberOf: []string{access.ManagedRole}, Node: "password=old"}
	statements := func(sharded bool) string {
		t.Helper()
		current := existing
		result, err := roleStatements(role, map[string]*existingRole{"alice": &current}, sharded)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(result, "\n")
	}
	if got := statements(true); !strings.Contains(got, "sslcert=/etc/bestgres/client-tls/tls.crt sslkey=/etc/bestgres/client-tls/tls.key") {
		t.Errorf("got %q", got)
	}
	if got := statements(false); got != "" {
		t.Errorf("without Citus: %q", got)
	}
	existing.Node = nodeCertificate
	if got := statements(true); got != "" {
		t.Errorf("again: %q", got)
	}
	// The user became a role that only holds rights
	role.NodeCertificate = false
	if got := statements(true); got != "DELETE FROM pg_dist_authinfo WHERE nodeid = 0 AND rolename = 'alice'" {
		t.Errorf("got %q", got)
	}
}
