package v1

// VaultSpec connects a cluster to HashiCorp Vault. The operator logs in with Vault's Kubernetes
// authentication, as the ServiceAccount <name>.vault in the namespace of the cluster. No pod uses it.
// +kubebuilder:object:generate=true
type VaultSpec struct {
	// Address of the Vault server, such as https://vault.vault.svc:8200
	// +kubebuilder:validation:Pattern=`^https://[A-Za-z0-9.\-\[\]:]+/?$`
	// +kubebuilder:validation:MaxLength=300
	Address string `json:"address"`
	// ConfigMap with the certificate of the CA that Vault's own certificate comes from
	CAConfigMap VaultCA `json:"caConfigMap"`
	// Role of the Kubernetes authentication method to log in with
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.\-]*$`
	// +kubebuilder:validation:MaxLength=200
	Role string `json:"role"`
	// Where the Kubernetes authentication method is enabled
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*(/[A-Za-z0-9_\-][A-Za-z0-9_.\-]*)*$`
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:default=kubernetes
	AuthMount string `json:"authMount,omitempty"`
	// Audience of the token that the operator logs in with. Set the same one in the role in Vault, so that
	// it accepts no other tokens.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:default=vault
	Audience string `json:"audience,omitempty"`
	// Namespace in Vault Enterprise
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*(/[A-Za-z0-9_\-][A-Za-z0-9_.\-]*)*/?$`
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Optional
	Namespace string `json:"namespace,omitempty"`
}

// VaultCA is a certificate in a ConfigMap
type VaultCA struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:default="ca.crt"
	Key string `json:"key,omitempty"`
}

// VaultSecret is a secret in a key-value engine of Vault
type VaultSecret struct {
	// Where the key-value engine is enabled
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*(/[A-Za-z0-9_\-][A-Za-z0-9_.\-]*)*$`
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:default=secret
	Mount string `json:"mount,omitempty"`
	// Path of the secret in the engine, without the "data/" that version 2 adds in requests
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*(/[A-Za-z0-9_\-][A-Za-z0-9_.\-]*)*$`
	// +kubebuilder:validation:MaxLength=500
	Path string `json:"path"`
	// Version of the key-value engine
	// +kubebuilder:validation:Enum=1;2
	// +kubebuilder:default=2
	Version int32 `json:"version,omitempty"`
}

// VaultPassword is a password in a key-value engine of Vault
type VaultPassword struct {
	VaultSecret `json:",inline"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:default=password
	Key string `json:"key,omitempty"`
}

// VaultConnection is a connection of Vault's database engine to this cluster
// +kubebuilder:object:generate=true
type VaultConnection struct {
	// Where the database engine is enabled
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*(/[A-Za-z0-9_\-][A-Za-z0-9_.\-]*)*$`
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:default=database
	Mount string `json:"mount,omitempty"`
	// Name of the connection. Bestgres creates it, or replaces the one that is there.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.\-]*$`
	// +kubebuilder:validation:MaxLength=200
	Name string `json:"name"`
	// Roles of the database engine that may use the connection
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	AllowedRoles []string `json:"allowedRoles"`
	// Host and port at which Vault reaches the primary. The default is its Service, which only works if Vault
	// runs in the same Kubernetes cluster. The certificate has to be valid for this name, see tls.dnsNames.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9.\-]+:[0-9]+$`
	// +kubebuilder:validation:MaxLength=300
	// +kubebuilder:validation:Optional
	Address string `json:"address,omitempty"`
}

// VaultIssuer is a role of a PKI engine of Vault that signs certificates
type VaultIssuer struct {
	// Where the PKI engine is enabled
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_\-][A-Za-z0-9_.\-]*(/[A-Za-z0-9_\-][A-Za-z0-9_.\-]*)*$`
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:default=pki
	Mount string `json:"mount,omitempty"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_.\-]*$`
	// +kubebuilder:validation:MaxLength=200
	Role string `json:"role"`
}
