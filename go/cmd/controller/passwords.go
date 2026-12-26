package controller

import (
	"context"
	"crypto/fips140"
	"crypto/hmac"
	"crypto/md5"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

type roleCredentials struct{ name, password string }

// quietSession keeps passwords out of the log and the audit log, and the statements on this instance. Replicas cannot
// connect before their password is right, so waiting for one to confirm would never end.
const quietSession = `SET log_statement = 'none';
SET log_min_error_statement = 'panic';
SET log_min_duration_statement = -1;
SET pgaudit.log_statement = off;
SET synchronous_commit = 'local';
SET citus.enable_ddl_propagation = off;
SET citus.enable_alter_role_propagation = off;
`

// passwordInterval is how soon an instance that becomes the primary checks the passwords
const passwordInterval = 2 * time.Second

// keepPasswords checks the passwords each time this instance becomes the primary. After a start, all
// instances are replicas until one of them gets the leader lock, which can take a while. done tells
// whether the passwords were already checked.
func keepPasswords(sharded, done bool) {
	for {
		done = checkPasswords(patroniAnswersOK("/primary"), done, func() bool { return ensurePasswords(sharded) })
		time.Sleep(passwordInterval)
	}
}

func checkPasswords(primary, done bool, ensure func() bool) bool {
	return primary && (done || ensure())
}

// ensurePasswords gives the roles of the primary the passwords of the Secret. They differ when a
// BGCluster was deleted and created again while its volumes remained. The Secret is new then, and
// neither clients nor replicas could log in. It returns true when that is done, or false when this
// instance is not the primary any more.
func ensurePasswords(sharded bool) bool {
	for {
		err := setPasswords(rolesFromEnvironment(), sharded)
		if err == nil {
			return true
		}
		log.Printf("Failed to check the passwords, trying again: %v", err)
		time.Sleep(5 * time.Second)
		if !patroniAnswersOK("/primary") {
			return false
		}
	}
}

// rolesFromEnvironment returns the superuser last. Its password tells whether everything was done.
func rolesFromEnvironment() []roleCredentials {
	roles := []roleCredentials{}
	for _, role := range []struct{ user, defaultName, password string }{
		{"PGUSER_ADMIN", "admin", "PGPASSWORD_ADMIN"},
		{"PGUSER_STANDBY", "standby", "PGPASSWORD_STANDBY"},
		{"PGUSER_SUPERUSER", "postgres", "PGPASSWORD_SUPERUSER"},
	} {
		name, password := os.Getenv(role.user), os.Getenv(role.password)
		if name == "" {
			name = role.defaultName
		}
		if password != "" {
			roles = append(roles, roleCredentials{name, password})
		}
	}
	return roles
}

func setPasswords(roles []roleCredentials, sharded bool) error {
	ctx := context.Background()
	names := []string{}
	for _, role := range roles {
		names = append(names, quoteLiteral(role.name))
	}
	if len(names) == 0 {
		return nil
	}
	output, err := queryPsql(ctx, "postgres",
		"SELECT encode(convert_to(rolname, 'UTF8'), 'hex'), rolpassword FROM pg_authid WHERE rolname IN ("+strings.Join(names, ", ")+")")
	if err != nil {
		return err
	}
	stored := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		encoded, password, _ := strings.Cut(line, "|")
		name, err := hex.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("unexpected output of psql: %w", err)
		}
		stored[string(name)] = password
	}

	for i, role := range roles {
		current, exists := stored[role.name]
		if !exists || passwordMatches(current, role) {
			continue
		}
		log.Printf("The password of %s is not the one in the Secret, changing it", role.name)
		if sharded && i == len(roles)-1 {
			if err := setCitusPassword(ctx, role.password); err != nil {
				return err
			}
		}
		if _, err := queryPsql(ctx, "postgres", quietSession+
			fmt.Sprintf("ALTER ROLE %s PASSWORD %s", quoteIdentifier(role.name), quotePassword(role.password))); err != nil {
			return err
		}
	}
	return nil
}

// setCitusPassword changes the password that Citus uses to connect to the other members. All of them
// share one Secret. Patroni only stores it in new databases.
func setCitusPassword(ctx context.Context, password string) error {
	output, err := queryPsql(ctx, "postgres", "SELECT encode(convert_to(datname, 'UTF8'), 'hex') FROM pg_database WHERE datallowconn AND datname <> 'template1'")
	if err != nil {
		return err
	}
	for _, encoded := range strings.Fields(output) {
		database, err := hex.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("unexpected output of psql: %w", err)
		}
		citus, err := queryPsql(ctx, string(database), "SELECT count(*) FROM pg_extension WHERE extname = 'citus'")
		if err != nil {
			return err
		}
		if strings.TrimSpace(citus) != "1" {
			continue
		}
		if _, err := queryPsql(ctx, string(database), quietSession+fmt.Sprintf(
			"UPDATE pg_dist_authinfo SET authinfo = %s WHERE nodeid = 0 AND rolename = current_user",
			quotePassword("password="+quoteConnectionValue(password)))); err != nil {
			return err
		}
	}
	return nil
}

// passwordMatches compares a password with what Postgres stores for the role
func passwordMatches(stored string, role roleCredentials) bool {
	if hash, found := strings.CutPrefix(stored, "md5"); found {
		// Postgres cannot check these in FIPS mode, so replace them
		if fips140.Enabled() {
			return false
		}
		sum := md5.Sum([]byte(role.password + role.name))
		return hash == hex.EncodeToString(sum[:])
	}
	// SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>
	parts := strings.Split(stored, "$")
	if len(parts) != 3 || parts[0] != "SCRAM-SHA-256" {
		return false
	}
	iterations, salt, _ := strings.Cut(parts[1], ":")
	_, serverKey, _ := strings.Cut(parts[2], ":")
	count, err := strconv.Atoi(iterations)
	if err != nil || count < 1 {
		return false
	}
	decodedSalt, err := base64.StdEncoding.DecodeString(salt)
	if err != nil {
		return false
	}
	expected, err := base64.StdEncoding.DecodeString(serverKey)
	if err != nil {
		return false
	}
	salted, err := pbkdf2.Key(sha256.New, role.password, decodedSalt, count, sha256.Size)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, salted)
	mac.Write([]byte("Server Key"))
	return hmac.Equal(mac.Sum(nil), expected)
}

// quotePassword returns a literal in which a backslash has the same meaning with every setting
func quotePassword(value string) string {
	return " E'" + strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(value) + "'"
}

// quoteConnectionValue quotes a value of a libpq connection string
func quoteConnectionValue(value string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
}
