// Package pgbouncer holds what the operator, the database pods and the pooler pods have to agree on.
package pgbouncer

import (
	"fmt"
	"strings"

	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
	"bestgres/sso"
)

const (
	// User is the role that PgBouncer looks up password hashes with, and the schema of the function for it
	User = "bestgres_pooler"
	// SecondUser takes turns with User, so that a new password does not lock out the poolers with the old one
	SecondUser = User + "_2"
	// AuthDatabase holds that function
	AuthDatabase = "postgres"

	// ClusterVariable tells a pooler pod the name of its BGCluster
	ClusterVariable = "BGCLUSTER"

	// Port is where clients connect, the same as for the database
	Port = 5432

	// ConfigDir is where the Secret with the configuration is mounted
	ConfigDir = "/etc/pgbouncer"
	// ConfigKey and UsersKey are the files in it
	ConfigKey = "pgbouncer.ini"
	UsersKey  = "userlist.txt"
	// These are only there with single sign-on. The pooler reads them again when they change.
	RulesKey             = "hba.conf"
	IdentitiesKey        = "ident.conf"
	UserCAKey            = "user-ca.crt"
	ClientCertificateKey = "client.crt" // for logging in to the database
	ClientKeyKey         = "client.key"

	// RunDir holds the socket of the admin console
	RunDir = "/run/pgbouncer"
)

// Name returns the name of everything that belongs to the pooler of a BGCluster
func Name(cluster string) string { return cluster + "-pooler" }

// OtherUser returns the one of the two users that is not in use
func OtherUser(user string) string {
	if user == User {
		return SecondUser
	}
	return User
}

// Options are settings that do not come from the PoolerSpec
type Options struct {
	// User is User or SecondUser
	User string
	// SingleSignOn lets users log in with client certificates
	SingleSignOn bool
	// PlaintextAllowed lets clients connect without TLS
	PlaintextAllowed bool
	// VerifyServer is false as long as not all instances have a certificate that can be verified
	VerifyServer bool
	// Audited shows the addresses of the clients to the database, in application_name
	Audited bool
}

// Config returns pgbouncer.ini. host is the Service of the primary.
func Config(pooler *bestgresv1.PoolerSpec, host string, options Options) string {
	clientMode, serverMode, addHost := "require", "require", 0
	if options.PlaintextAllowed {
		clientMode = "prefer"
	}
	if options.VerifyServer {
		serverMode = "verify-full\nserver_tls_ca_file = " + certs.TrustFile
	}
	if options.Audited {
		addHost = 1
	}
	authentication := "auth_type = scram-sha-256"
	if options.SingleSignOn {
		// Without verify-full, PgBouncer does not ask for a certificate, but it checks the ones it gets.
		// The rules then refuse users that need one.
		authentication = fmt.Sprintf(`auth_type = hba
auth_hba_file = %[1]s/%[2]s
auth_ident_file = %[1]s/%[3]s
client_tls_ca_file = %[1]s/%[4]s
server_tls_cert_file = %[1]s/%[5]s
server_tls_key_file = %[1]s/%[6]s`, ConfigDir, RulesKey, IdentitiesKey, UserCAKey, ClientCertificateKey, ClientKeyKey)
	}
	return fmt.Sprintf(`; Written by the Bestgres operator
[databases]
; auth_user is here and not below, because PgBouncer keeps the one below for a database it already knows
* = host=%s port=%d auth_user=%s

[pgbouncer]
listen_addr = *
listen_port = %d
unix_socket_dir = %s

pool_mode = %s
default_pool_size = %d
max_client_conn = %d
max_prepared_statements = 200
; JDBC drivers send it, and it makes no difference
ignore_startup_parameters = extra_float_digits

%s
auth_file = %s/%s
auth_dbname = %s
auth_query = SELECT username, password FROM %s.user_lookup($1)

client_tls_sslmode = %s
client_tls_cert_file = %s
client_tls_key_file = %s
server_tls_sslmode = %s

; Find the new primary soon after a failover. Clients wait in the meantime.
server_login_retry = 2
server_connect_timeout = 5
tcp_keepalive = 1
tcp_keepidle = 10
tcp_keepintvl = 5
tcp_keepcnt = 3
tcp_user_timeout = 25000

application_name_add_host = %d

log_connections = 0
log_disconnections = 0
`, host, Port, options.User, Port, RunDir, pooler.Mode, pooler.PoolSize, pooler.MaxClientConnections, authentication,
		ConfigDir, UsersKey, AuthDatabase, User, clientMode, certs.CertificateFile, certs.PrivateKeyFile, serverMode, addHost)
}

// Rules returns the rules and the identities for users without a password. PgBouncer has no OAuth, so
// it refuses those users.
func Rules(users []sso.User, certificates bool) (rules, identities string) {
	const mapName = "bestgres"
	out, maps := &strings.Builder{}, &strings.Builder{}
	for _, user := range users {
		if user.Login == sso.Certificate && certificates {
			fmt.Fprintf(out, "hostssl all %s all cert map=%s\n", sso.Quote(user.Name), mapName)
			for _, identity := range user.Identities {
				fmt.Fprintf(maps, "%s %s %s\n", mapName, sso.Quote(identity), sso.Quote(user.Name))
			}
		}
		fmt.Fprintf(out, "host all %s all reject\n", sso.Quote(user.Name))
	}
	out.WriteString("host all all all scram-sha-256\n")
	return out.String(), maps.String()
}

// Users returns userlist.txt
func Users(user, password string) string {
	return fmt.Sprintf("\"%s\" \"%s\"\n", user, strings.ReplaceAll(password, `"`, `""`))
}

// UserIn returns the user in a userlist.txt
func UserIn(users string) string {
	name, _, _ := strings.Cut(strings.TrimPrefix(users, "\""), "\"")
	return name
}
