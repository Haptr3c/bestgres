package v1

// TLSSpec sets up encrypted connections. By default, every cluster has a CA of its own that the
// operator creates. Clients find its certificate in the ConfigMap <name>-ca.
// +kubebuilder:object:generate=true
// +kubebuilder:validation:XValidation:rule="[has(self.secretName), has(self.issuerRef), has(self.vault)].filter(source, source).size() <= 1",message="set only one of secretName, issuerRef and vault"
// +kubebuilder:validation:XValidation:rule="!has(self.secretName) || !has(self.dnsNames)",message="dnsNames has no effect with secretName, because that certificate already has its names"
type TLSSpec struct {
	// required refuses clients that do not encrypt their connection. optional also accepts those, and
	// they then send queries and data in plain text. The members of a cluster and the pooler always
	// encrypt their own connections. Changing this restarts the instances one after the other.
	// +kubebuilder:validation:Enum=required;optional
	// +kubebuilder:default=required
	Mode string `json:"mode,omitempty"`
	// Get the certificates from this cert-manager issuer. It has to add the certificate of its CA to
	// the Secrets as ca.crt, which public issuers such as Let's Encrypt do not. Use a CA that is only
	// for databases, because the members of a cluster trust each server with a certificate from it.
	// +kubebuilder:validation:Optional
	IssuerRef *IssuerReference `json:"issuerRef,omitempty"`
	// Get the certificates from a PKI engine of HashiCorp Vault. Use one that is only for databases, because
	// the members of a cluster trust each server with a certificate from it. Needs spec.vault.
	// +kubebuilder:validation:Optional
	Vault *VaultIssuer `json:"vault,omitempty"`
	// Use the certificate in this Secret, with the keys tls.crt, tls.key and ca.crt. It has to be valid
	// for <name>.<namespace>.svc and <name>-repl.<namespace>.svc, and with a pooler also for
	// <name>-pooler.<namespace>.svc. The operator notices when it changes.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	SecretName string `json:"secretName,omitempty"`
	// More names for the certificates, for example those of a load balancer
	// +kubebuilder:validation:MaxItems=50
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^(\*\.)?[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:Optional
	DNSNames []string `json:"dnsNames,omitempty"`
}

// IssuerReference names a cert-manager issuer
type IssuerReference struct {
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// +kubebuilder:default=Issuer
	Kind string `json:"kind,omitempty"`
	// +kubebuilder:default="cert-manager.io"
	Group string `json:"group,omitempty"`
}

// PlaintextAllowed tells whether clients may connect without encryption
func (in *TLSSpec) PlaintextAllowed() bool { return in != nil && in.Mode == "optional" }
