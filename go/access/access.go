// Package access holds what the operator and the database pods have to agree on about passwords and
// database users. The operator has no database access. It writes Secrets, and the pods apply them.
package access

import (
	"encoding/json"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// CredentialsVariable and RolesVariable tell the pods the names of the two Secrets
	CredentialsVariable = "CREDENTIALS_SECRET"
	RolesVariable       = "ROLES_SECRET"

	// Keys of the Secret with the passwords of the built-in users
	SuperuserKey      = "superuser-password"
	ReplicationKey    = "replication-password"
	AdminKey          = "admin-password"
	PoolerKey         = "pooler-password"
	PoolerUsernameKey = "pooler-username"

	// CredentialsDir is where pods find the Secret with the passwords of the built-in users
	CredentialsDir = "/etc/bestgres/credentials"

	// RolesKey of the other Secret holds a JSON encoded list of Role
	RolesKey = "roles.json"

	// ApplyAtAnnotation on both Secrets is when the pods change passwords. The members of a sharded cluster
	// log in to each other, so they have to change them at the same moment.
	ApplyAtAnnotation = "bestgres.io/apply-at"
	// RotatedAtAnnotation on a Secret is when its passwords last changed
	RotatedAtAnnotation = "bestgres.io/rotated-at"

	// AppliedAnnotation on a pod holds the JSON encoded Applied
	AppliedAnnotation = "bestgres.io/applied-access"

	// ManagedRole has all users of spec.users, and the roles they log in with, as members. It has no
	// rights. It tells them apart from other roles, also after a restore.
	ManagedRole = "bestgres_managed"

	// PoolerGracePeriod is how long the previous user of PgBouncer can still log in. Its pods get the new one
	// when Kubernetes updates their Secret, which takes a minute or two.
	PoolerGracePeriod = time.Hour
)

// Role is a database user as the pods should create it
type Role struct {
	Name string `json:"name"`
	// Login is false for roles that only hold rights, and for users that log in with one of Logins
	Login bool `json:"login,omitempty"`
	// Password of the role itself. Citus nodes also use it to log in to each other as this role.
	Password string `json:"password,omitempty"`
	// Nodes tells that the members of a sharded cluster log in to each other with the password
	Nodes bool `json:"nodes,omitempty"`
	// NodeCertificate tells that they do that with the certificate of the pod, because the role has no password
	NodeCertificate bool `json:"nodeCertificate,omitempty"`
	// Logins act as this role, and exist so that two passwords can work at the same time
	Logins   []Login  `json:"logins,omitempty"`
	MemberOf []string `json:"memberOf,omitempty"`
	// AdminOf are the roles that it can give to others, but does not have itself
	AdminOf         []string `json:"adminOf,omitempty"`
	CreateDatabase  bool     `json:"createDatabase,omitempty"`
	CreateRole      bool     `json:"createRole,omitempty"`
	Replication     bool     `json:"replication,omitempty"`
	ConnectionLimit *int32   `json:"connectionLimit,omitempty"`

	// The rest is only for the operator

	// Published is the login in the user's Secret
	Published string `json:"published,omitempty"`
	// PublishedAt is when that login got there
	PublishedAt *metav1.Time `json:"publishedAt,omitempty"`
	// Revoke ends the previous login as soon as the new one is published
	Revoke bool `json:"revoke,omitempty"`
}

// Login is a user that acts as another role
type Login struct {
	Name     string `json:"name"`
	Password string `json:"password"`
}

// Newest returns the login that was added last, or nil
func (r *Role) Newest() *Login {
	if len(r.Logins) == 0 {
		return nil
	}
	return &r.Logins[len(r.Logins)-1]
}

// Applied is what the primary did with the two Secrets. A Secret is identified by its resource version.
type Applied struct {
	Credentials string `json:"credentials,omitempty"`
	Roles       string `json:"roles,omitempty"`
	// Problems says for users why they could not be set up
	Problems map[string]string `json:"problems,omitempty"`
}

// ReadApplied returns what a pod reported, or nothing if it did not yet
func ReadApplied(annotations map[string]string) Applied {
	applied := Applied{}
	_ = json.Unmarshal([]byte(annotations[AppliedAnnotation]), &applied)
	return applied
}

// ApplyAt returns the time in the annotation, or the zero time
func ApplyAt(annotations map[string]string) time.Time {
	return readTime(annotations[ApplyAtAnnotation])
}

// RotatedAt returns the time in the annotation, or the zero time
func RotatedAt(annotations map[string]string) time.Time {
	return readTime(annotations[RotatedAtAnnotation])
}

func readTime(value string) time.Time {
	parsed, _ := time.Parse(time.RFC3339, value)
	return parsed
}
