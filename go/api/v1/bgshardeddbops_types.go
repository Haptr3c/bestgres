//go:generate controller-gen object paths="."

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BGShardedDbOps is one operation on a BGShardedCluster. It creates a BGDbOps for every member that
// has something to do. Deleting it cancels the operation.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgshardeddbops,scope=Namespaced
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.bgShardedCluster`
// +kubebuilder:printcolumn:name="Op",type=string,JSONPath=`.spec.bgDbOpsSpec.op`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.status`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +groupName=bestgres.io
type BGShardedDbOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="an operation cannot be changed, create a new one"
	Spec BGShardedDbOpsSpec `json:"spec,omitempty"`
	// Status defines the observed state of BGShardedDbOps
	Status BGShardedDbOpsStatus `json:"status,omitempty"`
}

// BGShardedDbOpsSpec defines the desired state of BGShardedDbOps
//
// +kubebuilder:object:generate=true
type BGShardedDbOpsSpec struct {
	// Name of the BGShardedCluster
	// +kubebuilder:validation:Required
	BGShardedCluster string `json:"bgShardedCluster"`

	// The operation
	// +kubebuilder:validation:Required
	BGDbOpsClusterSpec BGDbOpsClusterSpec `json:"bgDbOpsSpec"`
}

// BGDbOpsClusterSpec defines an operation on a sharded cluster
//
// +kubebuilder:object:generate=true
type BGDbOpsClusterSpec struct {
	// Operation to perform. rebalance spreads the shards evenly over the workers, benchmark uses
	// distributed tables, and the others run on every member
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=benchmark;rebalance;repack;restart;vacuum
	Op string `json:"op"`

	OperationOptions `json:",inline"`
}

// BGShardedDbOpsStatus defines the observed state of BGShardedDbOps
//
// +kubebuilder:object:generate=true
type BGShardedDbOpsStatus struct {
	// Pending, In Progress, Completed or Failed
	Status string `json:"status"`
	// Message explains the current status
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
	// Result of a benchmark
	// +kubebuilder:validation:Optional
	Benchmark *BenchmarkResult `json:"benchmark,omitempty"`
}

// BGShardedDbOpsList contains a list of BGShardedDbOps
// +kubebuilder:object:root=true
type BGShardedDbOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGShardedDbOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGShardedDbOps{}, &BGShardedDbOpsList{})
}
