package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"

	"bestgres/access"
	"bestgres/sso"
)

// nodeCertificate is how Citus logs in to other nodes for users without a password. Every pod has its certificate
// at the same path, so this also works after a failover.
const nodeCertificate = "sslcert=" + sso.Dir + "/" + sso.CertificateKey + " sslkey=" + sso.Dir + "/" + sso.KeyKey

// existingRole is what the database knows about a role
type existingRole struct {
	Name            string   `json:"name"`
	Superuser       bool     `json:"superuser"`
	Login           bool     `json:"login"`
	CreateDatabase  bool     `json:"createdb"`
	CreateRole      bool     `json:"createrole"`
	Replication     bool     `json:"replication"`
	ConnectionLimit int32    `json:"connlimit"`
	Password        string   `json:"password"`
	Settings        []string `json:"settings"`
	// MemberOf are the roles that postgres granted to it, without the right to pass them on. A role that a
	// user with createRole made is granted to that user with this right, and is not our business.
	MemberOf []string `json:"memberof"`
	// AdminOf are the managed roles that postgres lets it give to others
	AdminOf []string `json:"adminof"`
	// Node is what Citus nodes log in to each other with
	Node string `json:"node"`
}

// existingRolesSQL lists all roles, except for superusers that nobody asks for
func existingRolesSQL(names []string, sharded bool) string {
	node := "''"
	if sharded {
		node = "coalesce((SELECT authinfo FROM pg_dist_authinfo a WHERE a.nodeid = 0 AND a.rolename = r.rolname), '')"
	}
	literals := []string{"''"}
	for _, name := range names {
		literals = append(literals, quoteLiteral(name))
	}
	return quietSession + fmt.Sprintf(`
SELECT coalesce(json_agg(json_build_object(
  'name', r.rolname, 'superuser', r.rolsuper, 'login', r.rolcanlogin, 'createdb', r.rolcreatedb, 'createrole', r.rolcreaterole,
  'replication', r.rolreplication, 'connlimit', r.rolconnlimit, 'password', coalesce(r.rolpassword, ''),
  'settings', (SELECT s.setconfig FROM pg_db_role_setting s WHERE s.setrole = r.oid AND s.setdatabase = 0),
  'memberof', (SELECT json_agg(g.rolname) FROM pg_auth_members m JOIN pg_authid g ON g.oid = m.roleid
                WHERE m.member = r.oid AND m.grantor = 10 AND NOT m.admin_option),
  'adminof', (SELECT json_agg(g.rolname) FROM pg_auth_members m JOIN pg_authid g ON g.oid = m.roleid
               WHERE m.member = r.oid AND m.grantor = 10 AND m.admin_option AND EXISTS (
                 SELECT FROM pg_auth_members n JOIN pg_authid h ON h.oid = n.roleid WHERE n.member = g.oid AND h.rolname = '%s')),
  'node', %s)), '[]')
  FROM pg_authid r
 WHERE r.rolname IN (%s) OR EXISTS (SELECT FROM pg_auth_members m JOIN pg_authid g ON g.oid = m.roleid
                                     WHERE m.member = r.oid AND g.rolname = '%s')`, access.ManagedRole, node, strings.Join(literals, ", "), access.ManagedRole)
}

// endClosedSessions ends the sessions of managed users that may not log in any more
const endClosedSessions = `
SELECT pg_terminate_backend(a.pid)
  FROM pg_stat_activity a JOIN pg_roles r ON r.oid = a.usesysid
  JOIN pg_auth_members m ON m.member = r.oid JOIN pg_roles g ON g.oid = m.roleid
 WHERE g.rolname = '` + access.ManagedRole + `' AND NOT r.rolcanlogin AND NOT r.rolsuper`

// applyRoles creates and changes the users of the specification, and closes the ones that are not in it any
// more. It returns what went wrong for each user. Every member of a sharded cluster does this on its
// own, so it does not depend on the others.
func applyRoles(ctx context.Context, database string, sharded bool, roles []access.Role) map[string]string {
	problems := map[string]string{}
	failAll := func(err error) map[string]string {
		log.Printf("Access: failed to set up the users: %v", err)
		for _, role := range roles {
			problems[role.Name] = err.Error()
		}
		if len(roles) == 0 {
			problems[""] = err.Error()
		}
		return problems
	}
	names := []string{access.ManagedRole}
	for _, role := range roles {
		names = append(names, role.Name)
		for _, login := range role.Logins {
			names = append(names, login.Name)
		}
	}
	output, err := queryPsql(ctx, database, existingRolesSQL(names, sharded))
	if err != nil {
		return failAll(err)
	}
	list := []existingRole{}
	if err := json.Unmarshal([]byte(output), &list); err != nil {
		return failAll(fmt.Errorf("unexpected output of psql: %w", err))
	}
	existing := map[string]*existingRole{}
	for i := range list {
		existing[list[i].Name] = &list[i]
	}

	if existing[access.ManagedRole] == nil {
		if _, err := queryPsql(ctx, database, quietSession+"CREATE ROLE "+access.ManagedRole+" NOLOGIN"); err != nil {
			return failAll(err)
		}
	}
	run := func(name string, statements []string, err error) {
		if err == nil && len(statements) > 0 {
			log.Printf("Access: changing user %s", name)
			_, err = queryPsql(ctx, database, quietSession+"BEGIN;\n"+strings.Join(statements, ";\n")+";\nCOMMIT;")
		}
		if err != nil {
			log.Printf("Access: failed to change user %s: %v", name, err)
			problems[name] = err.Error()
		}
	}
	// Roles that others are a member of can come later in the list
	for _, role := range roles {
		if existing[role.Name] == nil {
			run(role.Name, []string{"CREATE ROLE " + quoteIdentifier(role.Name) + " NOLOGIN"}, nil)
			existing[role.Name] = &existingRole{Name: role.Name, ConnectionLimit: -1}
		}
	}
	wanted := map[string]bool{}
	for _, role := range roles {
		wanted[role.Name] = true
		for _, login := range role.Logins {
			wanted[login.Name] = true
		}
		if problems[role.Name] == "" {
			statements, err := roleStatements(role, existing, sharded)
			run(role.Name, statements, err)
		}
	}
	for _, role := range list {
		if !wanted[role.Name] && slices.Contains(role.MemberOf, access.ManagedRole) && !role.Superuser {
			run(role.Name, closeStatements(role, sharded), nil)
		}
	}
	return problems
}

// closeStatements keep a role from logging in. It stays, because tables can belong to it.
func closeStatements(role existingRole, sharded bool) []string {
	statements := []string{}
	if role.Login || role.Password != "" {
		statements = append(statements, "ALTER ROLE "+quoteIdentifier(role.Name)+" NOLOGIN PASSWORD NULL")
	}
	if sharded && role.Node != "" {
		statements = append(statements, "DELETE FROM pg_dist_authinfo WHERE nodeid = 0 AND rolename = "+quoteLiteral(role.Name))
	}
	return statements
}

// roleStatements returns what is needed to make a role, and the logins that act as it, as specified
func roleStatements(role access.Role, existing map[string]*existingRole, sharded bool) ([]string, error) {
	base := existing[role.Name]
	statements, err := attributeStatements(base, role, role.Login, role.Password)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(base.MemberOf, access.ManagedRole) {
		statements = append(statements, "GRANT "+access.ManagedRole+" TO "+quoteIdentifier(role.Name))
	}
	for _, group := range base.AdminOf {
		if !slices.Contains(role.AdminOf, group) {
			// This also takes the role away from the users that it was given to
			statements = append(statements, "REVOKE "+quoteIdentifier(group)+" FROM "+quoteIdentifier(role.Name)+" CASCADE")
		}
	}
	for _, group := range role.MemberOf {
		if !slices.Contains(base.MemberOf, group) {
			statements = append(statements, "GRANT "+quoteIdentifier(group)+" TO "+quoteIdentifier(role.Name))
		}
	}
	for _, group := range base.MemberOf {
		if group != access.ManagedRole && !slices.Contains(role.MemberOf, group) {
			statements = append(statements, "REVOKE "+quoteIdentifier(group)+" FROM "+quoteIdentifier(role.Name))
		}
	}
	for _, group := range role.AdminOf {
		if !slices.Contains(base.AdminOf, group) {
			// Before PostgreSQL 16, a role that can be given to others also counts for the user itself
			statements = append(statements, fmt.Sprintf(`DO $do$ BEGIN
  IF current_setting('server_version_num')::int >= 160000 THEN
    EXECUTE %s;
  ELSE
    EXECUTE %s;
  END IF;
END $do$`, quoteLiteral("GRANT "+quoteIdentifier(group)+" TO "+quoteIdentifier(role.Name)+" WITH ADMIN TRUE, INHERIT FALSE, SET FALSE"),
				quoteLiteral("GRANT "+quoteIdentifier(group)+" TO "+quoteIdentifier(role.Name)+" WITH ADMIN OPTION")))
		}
	}

	node := ""
	switch {
	case role.NodeCertificate:
		node = nodeCertificate
	case role.Nodes:
		node = "password=" + quoteConnectionValue(role.Password)
	}
	if sharded && node != "" && base.Node != node {
		statements = append(statements, fmt.Sprintf(`INSERT INTO pg_dist_authinfo (nodeid, rolename, authinfo) VALUES (0, %s, %s)
ON CONFLICT (nodeid, rolename) DO UPDATE SET authinfo = excluded.authinfo`, quoteLiteral(role.Name), quotePassword(node)))
	} else if sharded && node == "" && base.Node == nodeCertificate {
		statements = append(statements, "DELETE FROM pg_dist_authinfo WHERE nodeid = 0 AND rolename = "+quoteLiteral(role.Name))
	}

	for _, login := range role.Logins {
		name := quoteIdentifier(login.Name)
		current := existing[login.Name]
		if current == nil {
			current = &existingRole{Name: login.Name, ConnectionLimit: -1}
			statements = append(statements, "CREATE ROLE "+name+" NOLOGIN", "GRANT "+access.ManagedRole+" TO "+name)
		} else if !slices.Contains(current.MemberOf, access.ManagedRole) {
			return nil, fmt.Errorf("the role %s already exists, and is needed as a login of %s", login.Name, role.Name)
		}
		// The rights of the role apply because the login acts as it. Replication is checked before that.
		changes, err := attributeStatements(current, access.Role{
			Name: login.Name, Replication: role.Replication, ConnectionLimit: role.ConnectionLimit,
		}, true, login.Password)
		if err != nil {
			return nil, err
		}
		statements = append(statements, changes...)
		if !slices.Contains(current.MemberOf, role.Name) {
			statements = append(statements, "GRANT "+quoteIdentifier(role.Name)+" TO "+name)
		}
		if !slices.Contains(current.Settings, "role="+role.Name) {
			statements = append(statements, "ALTER ROLE "+name+" SET role = "+quoteLiteral(role.Name))
		}
	}
	return statements, nil
}

func attributeStatements(current *existingRole, role access.Role, login bool, password string) ([]string, error) {
	if current.Superuser {
		return nil, fmt.Errorf("the role %s already exists and is a superuser", role.Name)
	}
	limit := int32(-1)
	if role.ConnectionLimit != nil {
		limit = *role.ConnectionLimit
	}
	options := []string{}
	for _, option := range []struct {
		name            string
		current, wanted bool
	}{
		{"LOGIN", current.Login, login},
		{"CREATEDB", current.CreateDatabase, role.CreateDatabase},
		{"CREATEROLE", current.CreateRole, role.CreateRole},
		{"REPLICATION", current.Replication, role.Replication},
	} {
		if option.current == option.wanted {
			continue
		}
		if !option.wanted {
			option.name = "NO" + option.name
		}
		options = append(options, option.name)
	}
	if current.ConnectionLimit != limit {
		options = append(options, fmt.Sprintf("CONNECTION LIMIT %d", limit))
	}
	if password == "" && current.Password != "" {
		options = append(options, "PASSWORD NULL")
	} else if password != "" && !passwordMatches(current.Password, roleCredentials{role.Name, password}) {
		options = append(options, "PASSWORD "+quotePassword(password))
	}
	if len(options) == 0 {
		return nil, nil
	}
	return []string{"ALTER ROLE " + quoteIdentifier(role.Name) + " WITH " + strings.Join(options, " ")}, nil
}
