package v1

// AuthenticationSpec sets up single sign-on: logins with client certificates and OAuth, without
// passwords. spec.users says which users log in with what.
// +kubebuilder:object:generate=true
type AuthenticationSpec struct {
	// Logins with TLS client certificates
	// +kubebuilder:validation:Optional
	ClientCertificates *ClientCertificatesSpec `json:"clientCertificates,omitempty"`
	// Logins with access tokens of an identity provider. Needs PostgreSQL 18 or newer.
	// +kubebuilder:validation:Optional
	OAuth *OAuthSpec `json:"oauth,omitempty"`
}

// ClientCertificatesSpec says which client certificates to accept
// +kubebuilder:object:generate=true
type ClientCertificatesSpec struct {
	// The CA that issues the certificates of the users. The common name of a certificate is the
	// identity of the user, so use a CA that checks it, and not one that also signs for others.
	CASecret CASecretRef `json:"caSecret"`
}

// CASecretRef names a CA certificate in a Secret in the same namespace
// +kubebuilder:object:generate=true
type CASecretRef struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Key of the certificates in PEM format
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default="ca.crt"
	Key string `json:"key,omitempty"`
}

// OAuthSpec says which access tokens to accept. They must be JWTs, signed with RSA or ECDSA.
// +kubebuilder:object:generate=true
type OAuthSpec struct {
	// URL of the identity provider, exactly as it is in its tokens. The database pods fetch
	// <issuer>/.well-known/openid-configuration and the keys that are named there.
	// +kubebuilder:validation:Pattern=`^https://[^\s"?#,]+$`
	// +kubebuilder:validation:MaxLength=512
	Issuer string `json:"issuer"`
	// Tokens must be made for this audience. Use one of its own for the database, so that nobody can
	// log in with a token that was made for another application.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Audience string `json:"audience"`
	// Scopes that clients such as psql ask the identity provider for
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[!#-\[\]-~]+$`
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:default={"openid"}
	Scopes []string `json:"scopes,omitempty"`
	// Scopes that must be in the token, in the claim scope or scp. They are not always spelled like
	// the ones that clients ask for.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:Optional
	RequiredScopes []string `json:"requiredScopes,omitempty"`
	// Claim that holds the identity of the user. Choose one that users cannot change themselves and
	// that is never given to somebody else.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:default="sub"
	UsernameClaim string `json:"usernameClaim,omitempty"`
	// CA of the identity provider's server. The default are the public CAs in the database image.
	// +kubebuilder:validation:Optional
	CASecret *CASecretRef `json:"caSecret,omitempty"`
}
