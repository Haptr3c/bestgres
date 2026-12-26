package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// promotionInterval is how soon an instance that becomes the primary checks the passwords
	promotionInterval = 2 * time.Second
	// accessInterval is how often every instance looks for new passwords and users
	accessInterval = 10 * time.Second
	// maxApplyDelay limits how long a wrong clock can hold back new passwords
	maxApplyDelay = time.Minute
)

// accessManager keeps logins working: with the passwords in the Secret of the built-in users, and for the
// users in the specification. The primary changes the database, and every instance tells its Patroni. It
// starts over after every promotion, because a restored database has the passwords of its source.
type accessManager struct {
	client    client.Client
	bgCluster *bestgresv1.BGCluster
	sharded   bool

	// What is done since this pod became the primary
	passwords, nodes, pooler, roles bool
	nextCheck                       time.Time
	// The versions of the Secrets that were last read. Without the first one, the passwords are those that
	// the container started with.
	credentials, rolesVersion string
	oldPoolerLogin            time.Time // when to close it
	reloadPatroni             bool
	wantedRoles               []access.Role
	problems                  map[string]string
	reported                  access.Applied
}

func newAccessManager(c client.Client, bgCluster *bestgresv1.BGCluster) *accessManager {
	return &accessManager{client: c, bgCluster: bgCluster, sharded: isPartOfShardedCluster(bgCluster)}
}

// start sets the passwords of a primary before anything else needs them, and then goes on in the background
func (a *accessManager) start(primary bool) {
	for primary && !a.passwords {
		a.update(context.Background(), true)
		if !a.passwords {
			time.Sleep(5 * time.Second)
			primary = patroniAnswersOK("/primary")
		}
	}
	go func() {
		for {
			a.update(context.Background(), patroniAnswersOK("/primary"))
			time.Sleep(promotionInterval)
		}
	}()
}

func (a *accessManager) update(ctx context.Context, primary bool) {
	promoted := primary && !a.passwords
	if !primary {
		a.passwords, a.nodes, a.pooler, a.roles = false, false, false, false
	}
	if !promoted && time.Now().Before(a.nextCheck) {
		return
	}
	a.nextCheck = time.Now().Add(accessInterval)

	a.readCredentials(ctx)
	a.readRoles(ctx)
	if primary {
		a.apply(ctx)
	}
	// After the database, so that the primary never has a Patroni that is ahead of it for long
	if a.reloadPatroni && (!primary || a.passwords) {
		if err := reloadPatroniConfig(ctx); err != nil {
			log.Printf("Access: failed to tell Patroni the new passwords: %v", err)
		} else {
			a.reloadPatroni = false
		}
	}
	// On every instance, because only it can end its own sessions
	if _, err := queryPsql(ctx, "postgres", endClosedSessions); err != nil {
		log.Printf("Access: failed to end the sessions of users that may not log in: %v", err)
	}
}

// apply changes the database where it differs, and reports that to the operator
func (a *accessManager) apply(ctx context.Context) {
	if !a.passwords {
		if err := setPasswords(rolesFromEnvironment(), a.sharded); err != nil {
			log.Printf("Failed to check the passwords, trying again: %v", err)
			return
		}
		a.passwords = true
	}
	if database := a.bgCluster.Annotations[topology.DatabaseAnnotation]; database != "" && !a.nodes {
		user, password := os.Getenv("PGUSER_ADMIN"), os.Getenv("PGPASSWORD_ADMIN")
		if _, err := queryPsql(ctx, database, nodeAccessSQL(user, password)); err != nil {
			log.Printf("Access: failed to let %s use the other nodes: %v", user, err)
		} else {
			a.nodes = true
		}
	}
	if !a.pooler {
		a.pooler = a.setUpPooler(ctx)
	}
	if !a.oldPoolerLogin.IsZero() && time.Now().After(a.oldPoolerLogin) {
		other := pgbouncer.OtherUser(poolerUser())
		if _, err := queryPsql(ctx, pgbouncer.AuthDatabase, closeLoginSQL(other)); err != nil {
			log.Printf("Access: failed to close the previous login of the pooler: %v", err)
		} else {
			a.oldPoolerLogin = time.Time{}
		}
	}
	if !a.roles && a.rolesVersion != "" {
		a.problems = applyRoles(ctx, mainDatabase(a.bgCluster), a.sharded, a.wantedRoles)
		a.roles = len(a.problems) == 0
	}
	a.report()
}

// setUpPooler returns whether the pooler can log in, or is not wanted
func (a *accessManager) setUpPooler(ctx context.Context) bool {
	bgCluster := &bestgresv1.BGCluster{}
	if err := a.client.Get(ctx, client.ObjectKeyFromObject(a.bgCluster), bgCluster); err != nil {
		log.Printf("Access: failed to get BGCluster: %v", err)
		return false
	}
	if bgCluster.Spec.Pooler == nil {
		return false // It can be added later
	}
	if _, err := queryPsql(ctx, pgbouncer.AuthDatabase, poolerAccessSQL(poolerUser(), os.Getenv("PGPASSWORD_POOLER"))); err != nil {
		log.Printf("Access: failed to set up the pooler: %v", err)
		return false
	}
	log.Println("Access: the pooler is set up")
	return true
}

// report tells the operator which versions of the Secrets are in the database
func (a *accessManager) report() {
	report := access.Applied{Credentials: a.reported.Credentials, Roles: a.rolesVersion, Problems: a.problems}
	if a.pooler {
		report.Credentials = a.credentials
	}
	if reflect.DeepEqual(report, a.reported) {
		return
	}
	encoded, err := json.Marshal(report)
	if err == nil {
		err = updateAnnotations(a.client, podName, namespace, map[string]string{access.AppliedAnnotation: string(encoded)})
	}
	if err != nil {
		log.Printf("Access: failed to report what was done: %v", err)
		return
	}
	a.reported = report
}

// readCredentials takes over changed passwords of the built-in users
func (a *accessManager) readCredentials(ctx context.Context) {
	secret := a.readSecret(ctx, access.CredentialsVariable)
	if secret == nil || secret.ResourceVersion == a.credentials {
		return
	}
	if a.credentials != "" {
		// Everything is as it was, unless a password differs
		a.waitUntilApply(secret)
	}
	changed, patroni := useCredentials(func(key string) string { return string(secret.Data[key]) })
	a.credentials = secret.ResourceVersion
	if rotatedAt := access.RotatedAt(secret.Annotations); !rotatedAt.IsZero() {
		a.oldPoolerLogin = rotatedAt.Add(access.PoolerGracePeriod)
	}
	if changed {
		log.Println("Access: the passwords of the built-in users changed")
		a.passwords, a.nodes, a.pooler = false, false, false
	}
	if patroni {
		a.reloadPatroni = true
	}
}

// useCredentials puts passwords into the environment, where the programs that this one starts find them. It
// returns whether any password changed, and whether one did that Patroni uses.
func useCredentials(value func(key string) string) (changed, patroni bool) {
	for _, credential := range []struct {
		key, variable string
		patroni       bool
	}{
		{access.SuperuserKey, "PGPASSWORD_SUPERUSER", true},
		{access.ReplicationKey, "PGPASSWORD_STANDBY", true},
		{access.AdminKey, "PGPASSWORD_ADMIN", false},
		{access.PoolerKey, "PGPASSWORD_POOLER", false},
		{access.PoolerUsernameKey, poolerUserVariable, false},
	} {
		data := value(credential.key)
		if data == "" || data == os.Getenv(credential.variable) {
			continue
		}
		if err := os.Setenv(credential.variable, data); err != nil {
			log.Printf("Access: cannot use %s of the Secret: %v", credential.key, err)
			continue
		}
		changed, patroni = true, patroni || credential.patroni
	}
	return changed, patroni
}

// useMountedCredentials takes the passwords from the files of the pod. Later changes come from the Secret
// itself, because Kubernetes updates the files on each node at another time.
func useMountedCredentials() {
	useCredentials(func(key string) string {
		data, err := os.ReadFile(filepath.Join(access.CredentialsDir, key))
		if err != nil && !os.IsNotExist(err) {
			log.Printf("Access: failed to read a password: %v", err)
		}
		return string(data)
	})
}

// readRoles takes over changed users
func (a *accessManager) readRoles(ctx context.Context) {
	secret := a.readSecret(ctx, access.RolesVariable)
	if secret == nil || secret.ResourceVersion == a.rolesVersion {
		return
	}
	roles := []access.Role{}
	if err := json.Unmarshal(secret.Data[access.RolesKey], &roles); err != nil {
		log.Printf("Access: failed to read the users: %v", err)
		return
	}
	if a.rolesVersion != "" {
		a.waitUntilApply(secret)
	}
	a.wantedRoles, a.rolesVersion, a.roles = roles, secret.ResourceVersion, false
}

// readSecret returns nil if it cannot be read or does not exist
func (a *accessManager) readSecret(ctx context.Context, variable string) *corev1.Secret {
	name := os.Getenv(variable)
	if name == "" {
		return nil
	}
	secret := &corev1.Secret{}
	if err := a.client.Get(ctx, types.NamespacedName{Name: name, Namespace: a.bgCluster.Namespace}, secret); err != nil {
		if !errors.IsNotFound(err) {
			log.Printf("Access: failed to read a Secret: %v", err)
		}
		return nil
	}
	return secret
}

// waitUntilApply makes all members of a sharded cluster change their passwords at the same moment. They
// cannot log in to each other while they differ.
func (a *accessManager) waitUntilApply(secret *corev1.Secret) {
	if wait := time.Until(access.ApplyAt(secret.Annotations)); wait > 0 {
		time.Sleep(min(wait, maxApplyDelay))
	}
}

// nodeAccessSQL lets a user query distributed tables. Citus logs in to the other nodes as the same
// user, and needs the password for that. Patroni only stores the one of the superuser.
func nodeAccessSQL(user, password string) string {
	return fmt.Sprintf(`%s
INSERT INTO pg_dist_authinfo (nodeid, rolename, authinfo) VALUES (0, %s, %s)
ON CONFLICT (nodeid, rolename) DO UPDATE SET authinfo = excluded.authinfo;`,
		quietSession, quoteLiteral(user), quotePassword("password="+quoteConnectionValue(password)))
}

// poolerAccessSQL creates the role that PgBouncer logs in with. It has no rights except for calling
// a function that returns the password hash of one user. Superusers and replication users are left
// out, so they cannot log in through the pooler, and a pooler that is taken over cannot get them.
func poolerAccessSQL(user, password string) string {
	// Every member of a sharded cluster has its own poolers, if any
	return quietSession + fmt.Sprintf(`
BEGIN;
DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%[3]s') THEN CREATE ROLE %[3]s; END IF;
END $$;
ALTER ROLE %[3]s WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %[2]s;
CREATE SCHEMA IF NOT EXISTS %[1]s;
CREATE OR REPLACE FUNCTION %[1]s.user_lookup(name) RETURNS TABLE (username name, password text)
  LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $$
    SELECT rolname, rolpassword FROM pg_authid
     WHERE rolname = $1 AND rolcanlogin AND NOT rolsuper AND NOT rolreplication AND rolname NOT IN ('%[1]s', '%[4]s')
       AND (rolvaliduntil IS NULL OR rolvaliduntil > now())
  $$;
REVOKE ALL ON SCHEMA %[1]s FROM PUBLIC;
REVOKE ALL ON FUNCTION %[1]s.user_lookup(name) FROM PUBLIC;
GRANT USAGE ON SCHEMA %[1]s TO %[3]s;
GRANT EXECUTE ON FUNCTION %[1]s.user_lookup(name) TO %[3]s;
COMMIT;`, pgbouncer.User, quotePassword(password), user, pgbouncer.SecondUser)
}

// poolerUserVariable is not set until the first rotation
const poolerUserVariable = "PGUSER_POOLER"

func poolerUser() string {
	if os.Getenv(poolerUserVariable) == pgbouncer.SecondUser {
		return pgbouncer.SecondUser
	}
	return pgbouncer.User
}

// closeLoginSQL keeps a role from logging in, if it exists
func closeLoginSQL(role string) string {
	return quietSession + fmt.Sprintf(`DO $$ BEGIN
  IF EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = %s AND rolcanlogin) THEN ALTER ROLE %s NOLOGIN PASSWORD NULL; END IF;
END $$;`, quoteLiteral(role), quoteIdentifier(role))
}

// mainProcess is set when the main process runs
var mainProcess *os.Process

// writePatroniConfig lets the entrypoint of our image write its configuration again. Images without it,
// like Spilo, get the new passwords when the operator replaces their pods.
const writePatroniConfig = `
import os, sys
sys.path.insert(0, "/usr/local/lib/bestgres")
import entrypoint
os.umask(0o077)
path = entrypoint.RUN_DIR + "/patroni.yaml"
entrypoint.write_config(entrypoint.build_config(os.environ), path + ".new")
os.replace(path + ".new", path)
`

// reloadPatroniConfig tells Patroni the passwords in the environment. It uses them for replication, and to
// rewind a former primary.
func reloadPatroniConfig(ctx context.Context) error {
	if os.Getenv("PATRONICTL_CONFIG_FILE") == "" || mainProcess == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	patroniConfigLock.Lock()
	defer patroniConfigLock.Unlock()
	if output, err := exec.CommandContext(ctx, "/opt/patroni/bin/python", "-c", writePatroniConfig).CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, firstLine(string(output)))
	}
	if apiCanEncrypt() {
		// The entrypoint knows nothing about that
		if err := encryptPatroniAPI(os.Getenv("PATRONICTL_CONFIG_FILE")); err != nil {
			return err
		}
	}
	return mainProcess.Signal(syscall.SIGHUP)
}
