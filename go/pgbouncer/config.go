// Package pgbouncer holds what the operator, the database pods and the pooler pods have to agree on.
package pgbouncer

import (
	"fmt"
	"strings"

	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
)

const (
	// User is the role that PgBouncer looks up password hashes with, and the schema of the function for it
	User = "bestgres_pooler"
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

	// RunDir holds the socket of the admin console
	RunDir = "/run/pgbouncer"
)

// Name returns the name of everything that belongs to the pooler of a BGCluster
func Name(cluster string) string { return cluster + "-pooler" }

// Config returns pgbouncer.ini. host is the Service of the primary. verify is false as long as not all
// instances have a certificate that can be verified.
func Config(pooler *bestgresv1.PoolerSpec, host string, plaintextAllowed, verify bool) string {
	clientMode, serverMode := "require", "require"
	if plaintextAllowed {
		clientMode = "prefer"
	}
	if verify {
		serverMode = "verify-full\nserver_tls_ca_file = " + certs.TrustFile
	}
	return fmt.Sprintf(`; Written by the Bestgres operator
[databases]
* = host=%s port=%d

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

auth_type = scram-sha-256
auth_file = %s/%s
auth_user = %s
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

log_connections = 0
log_disconnections = 0
`, host, Port, Port, RunDir, pooler.Mode, pooler.PoolSize, pooler.MaxClientConnections,
		ConfigDir, UsersKey, User, AuthDatabase, User, clientMode, certs.CertificateFile, certs.PrivateKeyFile, serverMode)
}

// Users returns userlist.txt
func Users(password string) string {
	return fmt.Sprintf("\"%s\" \"%s\"\n", User, strings.ReplaceAll(password, `"`, `""`))
}
