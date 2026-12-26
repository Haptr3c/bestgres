package v1

import (
	"slices"
	"time"
)

const (
	// LoginPassword is the default way to log in
	LoginPassword = "password"
	// LoginNone makes a role that only holds rights
	LoginNone = "none"
	// LoginCertificate and LoginOAuth need spec.authentication
	LoginCertificate = "certificate"
	LoginOAuth       = "oauth"
)

// CredentialsSpec says where the passwords of the built-in users come from: postgres, standby and admin
// +kubebuilder:validation:XValidation:rule="!has(self.secret) || !has(self.vault)",message="set secret or vault, not both"
// +kubebuilder:object:generate=true
type CredentialsSpec struct {
	// Secret that you manage, with any of the keys "superuser-password", "replication-password" and
	// "admin-password". Bestgres copies the passwords from it, also when they change. Use this to take them from
	// a secret store, with the External Secrets Operator. Without it, Bestgres generates them.
	// +kubebuilder:validation:Optional
	Secret string `json:"secret,omitempty"`
	// Take the passwords from this secret in HashiCorp Vault, with the same keys. Needs spec.vault.
	// +kubebuilder:validation:Optional
	Vault *VaultSecret `json:"vault,omitempty"`
	// How often Bestgres replaces the passwords that it generated, such as 2160h for 90 days.
	// Without it, only when you ask for it.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h')",message="must be a duration of at least 1h, such as 2160h"
	RotateEvery string `json:"rotateEvery,omitempty"`
}

// UserSpec is a database user, or a role that users can be a member of
// +kubebuilder:validation:XValidation:rule="!(self.name in ['postgres', 'standby', 'admin']) && !self.name.startsWith('pg_') && !self.name.startsWith('bestgres')",message="this name is reserved"
// +kubebuilder:validation:XValidation:rule="!has(self.passwordSecret) || !has(self.rotateEvery)",message="Bestgres cannot rotate a password from passwordSecret. Change it in that Secret"
// +kubebuilder:validation:XValidation:rule="!has(self.vault) || !(has(self.passwordSecret) || has(self.rotateEvery) || has(self.gracePeriod))",message="Bestgres cannot rotate a password from vault. Change it in Vault, and do not set passwordSecret, rotateEvery or gracePeriod"
// +kubebuilder:validation:XValidation:rule="!has(self.vaultConnection) || !(has(self.passwordSecret) || has(self.vault))",message="vaultConnection needs a password that Bestgres generates, without passwordSecret or vault"
// +kubebuilder:validation:XValidation:rule="!has(self.memberOf) || !has(self.adminOf) || !self.memberOf.exists(role, role in self.adminOf)",message="a role can be in memberOf or adminOf, not both"
// +kubebuilder:validation:XValidation:rule="!has(self.login) || self.login == 'password' || (!has(self.passwordSecret) && !has(self.vault) && !has(self.vaultConnection) && !has(self.rotateEvery) && !has(self.gracePeriod))",message="passwordSecret, vault, vaultConnection, rotateEvery and gracePeriod need login: password"
// +kubebuilder:validation:XValidation:rule="!has(self.identities) || (has(self.login) && self.login in ['certificate', 'oauth'])",message="identities need login: certificate or oauth"
// +kubebuilder:validation:XValidation:rule="!has(self.replication) || !self.replication || !has(self.login) || !(self.login in ['certificate', 'oauth'])",message="replication needs login: password"
// +kubebuilder:object:generate=true
type UserSpec struct {
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=61
	Name string `json:"name"`
	// How the user logs in. none makes a role that only holds rights, for other users to be a member of.
	// certificate and oauth need the same entry in authentication, and users with them have no password.
	// +kubebuilder:validation:Enum=password;none;certificate;oauth
	// +kubebuilder:default=password
	Login string `json:"login,omitempty"`
	// Who may log in as this user, for the logins certificate and oauth: the common name of the
	// certificate, or the value of the token's claim. The default is the name of the user.
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[^/\x00-\x1f\x7f][^\x00-\x1f\x7f]*$`
	// +kubebuilder:validation:Optional
	Identities []string `json:"identities,omitempty"`
	// Secret with the password, that you manage. Without it, Bestgres generates a password and writes
	// it to the Secret <cluster>-user-<name>, together with the user name to log in with.
	// +kubebuilder:validation:Optional
	PasswordSecret *PasswordSecret `json:"passwordSecret,omitempty"`
	// Password in HashiCorp Vault, that you manage. Bestgres notices within about a minute when it changes.
	// Needs spec.vault.
	// +kubebuilder:validation:Optional
	Vault *VaultPassword `json:"vault,omitempty"`
	// Have Vault's database engine log in as this user, to create short-lived users. Bestgres writes the
	// connection to Vault, also when the password changes. The user needs createRole, and adminOf for the roles
	// that the short-lived users get. Needs spec.vault.
	// +kubebuilder:validation:Optional
	VaultConnection *VaultConnection `json:"vaultConnection,omitempty"`
	// How often Bestgres replaces the password that it generated, such as 720h for 30 days
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h')",message="must be a duration of at least 1h, such as 720h"
	RotateEvery string `json:"rotateEvery,omitempty"`
	// How long the previous password still works after a rotation. The default is 24h.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('0s')",message="must be a duration, such as 24h"
	GracePeriod string `json:"gracePeriod,omitempty"`
	// Roles whose rights the user has. This is the full list: roles that postgres granted to the user in
	// another way are taken away. pg_read_all_data and pg_write_all_data allow to read and to change all tables.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.all(role, role != 'postgres' && role != 'standby' && !role.startsWith('bestgres'))",message="users cannot be a member of postgres, standby or a role of Bestgres"
	// +listType=set
	MemberOf []string `json:"memberOf,omitempty"`
	// Other entries of spec.users that this user can make its own users a member of. It does not get the rights
	// of these roles itself.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +listType=set
	AdminOf []string `json:"adminOf,omitempty"`
	// Allow to create databases
	// +kubebuilder:validation:Optional
	CreateDatabase bool `json:"createDatabase,omitempty"`
	// Allow to create other roles
	// +kubebuilder:validation:Optional
	CreateRole bool `json:"createRole,omitempty"`
	// Allow replication connections, for tools that capture changes. Such a user cannot use the pooler.
	// +kubebuilder:validation:Optional
	Replication bool `json:"replication,omitempty"`
	// Number of connections at the same time. During a rotation, the previous and the new password have this
	// number each. The default is no limit.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Optional
	ConnectionLimit *int32 `json:"connectionLimit,omitempty"`
}

// PasswordSecret is a password in a Secret
type PasswordSecret struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:default=password
	Key string `json:"key,omitempty"`
}

// UserStatus is the state of an entry of spec.users
// +kubebuilder:object:generate=true
type UserStatus struct {
	Name string `json:"name"`
	// The user exists as specified, and its password works
	Ready bool `json:"ready"`
	// Secret with the user name and the password to log in with
	// +kubebuilder:validation:Optional
	Secret string `json:"secret,omitempty"`
	// Why it is not ready, or what is happening
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
}

// HasPassword tells whether the user logs in with a password
func (u *UserSpec) HasPassword() bool { return u.Login == "" || u.Login == LoginPassword }

// GetGracePeriod returns how long the previous password still works
func (u *UserSpec) GetGracePeriod() time.Duration { return parseDuration(u.GracePeriod, 24*time.Hour) }

// GetRotateEvery returns how often the password changes, or 0 for never
func (u *UserSpec) GetRotateEvery() time.Duration { return parseDuration(u.RotateEvery, 0) }

// GetRotateEvery returns how often the passwords change, or 0 for never
func (c *CredentialsSpec) GetRotateEvery() time.Duration {
	if c == nil {
		return 0
	}
	return parseDuration(c.RotateEvery, 0)
}

// parseDuration ignores mistakes, because the API server refuses them
func parseDuration(value string, otherwise time.Duration) time.Duration {
	if duration, err := time.ParseDuration(value); err == nil {
		return duration
	}
	return otherwise
}

func copyUsers(in []UserSpec) []UserSpec {
	out := slices.Clone(in)
	for i := range out {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}
