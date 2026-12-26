// Package sso holds what the operator, the database pods and the pooler pods have to agree on about
// logins with client certificates and OAuth.
package sso

import (
	"fmt"
	"strings"

	bestgresv1 "bestgres/api/v1"
)

const (
	// Dir is where the Secret with the files below is mounted in database pods
	Dir = "/etc/bestgres/client-tls"
	// CAKey is the bundle that client certificates are checked with. CertificateKey and KeyKey are the
	// certificate that this pod logs in to other members with.
	CAKey          = "client-ca.crt"
	CertificateKey = "tls.crt"
	KeyKey         = "tls.key"
	// IssuerCAKey is the CA of the OAuth issuer, if it is not a public one
	IssuerCAKey = "issuer-ca.crt"
	// NamesKey has the common names of the certificates of pods, see ReadPodNames
	NamesKey = "pod-names"

	// RulesFile and IdentitiesFile are included by pg_hba.conf and pg_ident.conf of the database image
	RulesFile      = "/run/postgresql/sso_hba.conf"
	IdentitiesFile = "/run/postgresql/sso_ident.conf"

	// Names of the maps in IdentitiesFile
	certificateMap = "bestgres_certificate"
	nodeMap        = "bestgres_node"
	localMap       = "bestgres_local"

	validatorLibrary = "bestgres_oauth"
)

// Login is how a user proves who they are
type Login string

const (
	Certificate Login = "certificate"
	OAuth       Login = "oauth"
)

// User is a database user with single sign-on
type User struct {
	Name  string
	Login Login
	// Identities are the names in the certificate or token that may log in as this user
	Identities []string
}

// Instance describes the database instance that rules are written for
type Instance struct {
	// Issuer and Scope of the tokens. Without an issuer, OAuth users cannot log in.
	Issuer, Scope string
	// HasCA tells whether PostgreSQL has a CA for client certificates. It refuses all rules of a file
	// if it has a rule for certificates without that.
	HasCA bool
	// Citus tells whether this is a member of a sharded cluster, and Worker whether it is a worker
	Citus, Worker bool
	// NodeNames and PoolerNames are the common names of the certificates of other members and of the
	// pooler. They may log in as the users for whom they run queries.
	NodeNames, PoolerNames []string
}

// Rules returns the content of RulesFile. Users that cannot log in as they should are refused, because
// the rules after these ones accept passwords.
func Rules(users []User, instance Instance) string {
	out := &strings.Builder{}
	out.WriteString("# Written by the Bestgres controller from the users of the BGCluster\n")
	for _, user := range users {
		name := Quote(user.Name)
		if instance.Citus {
			// Citus connects to its own node through the socket, as the user who runs the query
			fmt.Fprintf(out, "local all %s peer map=%s\n", name, localMap)
		}
		switch {
		case user.Login == Certificate && instance.HasCA:
			fmt.Fprintf(out, "hostssl all %s all cert map=%s\n", name, certificateMap)
		case user.Login == OAuth && instance.Worker && instance.HasCA:
			// PostgreSQL knows only one method for each user and address. On workers, that has to be the
			// one that the coordinator uses.
			fmt.Fprintf(out, "hostssl all %s all cert map=%s\n", name, nodeMap)
		case user.Login == OAuth && instance.Issuer != "":
			fmt.Fprintf(out, "hostssl all %s all oauth issuer=%s scope=%s validator=%s delegate_ident_mapping=1\n",
				name, Quote(instance.Issuer), Quote(instance.Scope), validatorLibrary)
		}
		fmt.Fprintf(out, "host all,replication %s all reject\n", name)
		fmt.Fprintf(out, "local all,replication %s reject\n", name)
	}
	return out.String()
}

// Identities returns the content of IdentitiesFile
func Identities(users []User, instance Instance) string {
	out := &strings.Builder{}
	out.WriteString("# Written by the Bestgres controller from the users of the BGCluster\n")
	add := func(mapName, user string, identities ...string) {
		for _, identity := range identities {
			fmt.Fprintf(out, "%s %s %s\n", mapName, Quote(identity), Quote(user))
		}
	}
	for _, user := range users {
		nodes := nodeMap
		if user.Login == Certificate {
			nodes = certificateMap
			add(certificateMap, user.Name, user.Identities...)
			add(certificateMap, user.Name, instance.PoolerNames...)
		}
		if instance.Citus {
			add(nodes, user.Name, instance.NodeNames...)
			add(localMap, user.Name, "postgres")
		}
	}
	return out.String()
}

// Users returns the users of a cluster that log in without a password
func Users(spec *bestgresv1.BGClusterSpec) []User {
	users := []User{}
	for _, user := range spec.Users {
		login := Login(user.Login)
		if login != Certificate && login != OAuth {
			continue
		}
		identities := user.Identities
		if len(identities) == 0 {
			identities = []string{user.Name}
		}
		users = append(users, User{Name: user.Name, Login: login, Identities: identities})
	}
	return users
}

// Allows tells whether an identity in a token may use a role
func Allows(users []User, role, identity string) bool {
	for _, user := range users {
		if user.Name != role || user.Login != OAuth {
			continue
		}
		for _, allowed := range user.Identities {
			if allowed == identity {
				return true
			}
		}
	}
	return false
}

// Quote keeps words such as all from having a special meaning. The CRD refuses names and identities
// with characters that this does not cover: control characters, and a slash at the start, which makes
// a regular expression.
func Quote(value string) string { return `"` + strings.ReplaceAll(value, `"`, `""`) + `"` }
