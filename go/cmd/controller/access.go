package controller

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"
	"bestgres/topology"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const accessInterval = 10 * time.Second

// accessManager keeps logins working that depend on passwords the operator generated. It runs again
// after every promotion, because a restored database has the passwords of its source.
type accessManager struct {
	client    client.Client
	bgCluster *bestgresv1.BGCluster
	// What is done since this pod became the primary
	pooler, nodes bool
}

func (a *accessManager) run() {
	for {
		time.Sleep(accessInterval)
		a.update(context.Background())
	}
}

func (a *accessManager) update(ctx context.Context) {
	if !patroniAnswersOK("/primary") {
		a.pooler, a.nodes = false, false
		return
	}

	if database := a.bgCluster.Annotations[topology.DatabaseAnnotation]; database != "" && !a.nodes {
		user, password := os.Getenv("PGUSER_ADMIN"), os.Getenv("PGPASSWORD_ADMIN")
		if _, err := queryPsql(ctx, database, nodeAccessSQL(user, password)); err != nil {
			log.Printf("Access: failed to let %s use the other nodes: %v", user, err)
		} else {
			a.nodes = true
		}
	}

	if a.pooler {
		return
	}
	bgCluster := &bestgresv1.BGCluster{}
	if err := a.client.Get(ctx, client.ObjectKeyFromObject(a.bgCluster), bgCluster); err != nil {
		log.Printf("Access: failed to get BGCluster: %v", err)
		return
	}
	if bgCluster.Spec.Pooler == nil {
		return
	}
	if _, err := queryPsql(ctx, pgbouncer.AuthDatabase, poolerAccessSQL(os.Getenv("PGPASSWORD_POOLER"))); err != nil {
		log.Printf("Access: failed to set up the pooler: %v", err)
		return
	}
	log.Println("Access: the pooler is set up")
	a.pooler = true
}

// secretStatements keeps passwords in the statements after it out of the server log. The audit log still
// has entries for them, but without the text.
const secretStatements = `
SET log_statement = 'none';
SET pgaudit.log_statement = off;
SET log_min_duration_statement = -1;
SET log_min_error_statement = 'panic';`

// nodeAccessSQL lets a user query distributed tables. Citus logs in to the other nodes as the same
// user, and needs the password for that. Patroni only stores the one of the superuser.
func nodeAccessSQL(user, password string) string {
	return fmt.Sprintf(`%s
INSERT INTO pg_dist_authinfo (nodeid, rolename, authinfo) VALUES (0, %s, %s)
ON CONFLICT (nodeid, rolename) DO UPDATE SET authinfo = excluded.authinfo;`,
		secretStatements, quoteLiteral(user), quoteLiteral("password="+password))
}

// poolerAccessSQL creates the role that PgBouncer logs in with. It has no rights except for calling
// a function that returns the password hash of one user. Superusers and replication users are left
// out, so they cannot log in through the pooler, and a pooler that is taken over cannot get them.
func poolerAccessSQL(password string) string {
	return secretStatements + fmt.Sprintf(`
-- Every member of a sharded cluster has its own poolers, if any
SET citus.enable_ddl_propagation = off;
BEGIN;
DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE %[1]s; END IF;
END $$;
ALTER ROLE %[1]s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %[2]s;
CREATE SCHEMA IF NOT EXISTS %[1]s;
CREATE OR REPLACE FUNCTION %[1]s.user_lookup(name) RETURNS TABLE (username name, password text)
  LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $$
    SELECT rolname, rolpassword FROM pg_authid
     WHERE rolname = $1 AND rolcanlogin AND NOT rolsuper AND NOT rolreplication AND rolname <> '%[1]s'
       AND (rolvaliduntil IS NULL OR rolvaliduntil > now())
  $$;
REVOKE ALL ON SCHEMA %[1]s FROM PUBLIC;
REVOKE ALL ON FUNCTION %[1]s.user_lookup(name) FROM PUBLIC;
GRANT USAGE ON SCHEMA %[1]s TO %[1]s;
GRANT EXECUTE ON FUNCTION %[1]s.user_lookup(name) TO %[1]s;
COMMIT;`, pgbouncer.User, quoteLiteral(password))
}
