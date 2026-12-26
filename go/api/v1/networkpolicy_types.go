package v1

import (
	networkingv1 "k8s.io/api/networking/v1"
)

// NetworkPolicySpec decides who can reach the pods of a cluster over the network. The instances, poolers and
// jobs of the cluster can always reach what they need from each other. A field that is not set has the
// value that the operator was installed with.
// +kubebuilder:object:generate=true
type NetworkPolicySpec struct {
	// Whether the operator creates NetworkPolicies for the cluster. Without them, every pod can connect,
	// unless you create your own.
	// +kubebuilder:validation:Optional
	Enabled *bool `json:"enabled,omitempty"`
	// Who can connect to PostgreSQL and the pooler. The default is every pod in the namespace of the cluster.
	// This replaces the default, so add {podSelector: {}} to keep it.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Optional
	Clients []networkingv1.NetworkPolicyPeer `json:"clients,omitempty"`
	// Who can read the metrics, which includes the rest of Patroni's API that needs no password. The default is nobody.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Optional
	Monitoring []networkingv1.NetworkPolicyPeer `json:"monitoring,omitempty"`
	// What the instances can connect to, apart from each other and DNS. Poolers and jobs can then only
	// connect to the instances and DNS. The default is no limit. This has to include the Kubernetes API, or the cluster stops
	// working, and the object storage if the cluster uses backups.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:Optional
	Egress []networkingv1.NetworkPolicyEgressRule `json:"egress,omitempty"`
}
