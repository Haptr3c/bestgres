//go:generate controller-gen object paths="."

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgshardedclusters,scope=Namespaced,shortName=bgsclu
// +kubebuilder:printcolumn:name="Shards",type=integer,JSONPath=`.spec.shards`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.status`
// +kubebuilder:printcolumn:name="Rebalance",type=string,JSONPath=`.status.rebalance.state`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +groupName=bestgres.io

// BGShardedCluster is the Schema for the bgshardedclusters API
type BGShardedCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BGShardedClusterSpec   `json:"spec,omitempty"`
	Status BGShardedClusterStatus `json:"status,omitempty"`
}

// BGShardedClusterSpec defines the desired state of BGShardedCluster
type BGShardedClusterSpec struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Minimum=1
	// Number of shards (worker clusters). New workers join Citus on their own. When this is lowered,
	// the workers with the highest numbers hand their shards to the others and are then deleted
	// together with their volumes.
	Shards int32 `json:"shards"`
	// Database that Citus runs in. It is created if needed and cannot be changed later.
	// +kubebuilder:default=postgres
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the database cannot be changed"
	Database string `json:"database,omitempty"`
	// Commit only when a replica of the same member has the write too, and let only such a replica
	// take over. Without this, a failover can lose recent writes, and a whole shard if it was moved
	// shortly before. Members with one instance never wait. Cannot be changed later.
	// +kubebuilder:default=true
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="synchronousReplication cannot be changed"
	SynchronousReplication *bool `json:"synchronousReplication,omitempty"`
	// How shards are spread over the workers
	// +kubebuilder:validation:Optional
	Rebalance *ShardRebalanceSpec `json:"rebalance,omitempty"`
	// +kubebuilder:validation:Required
	// Coordinator node configuration
	Coordinator BGClusterSpec `json:"coordinator"`
	// +kubebuilder:validation:Required
	// Worker nodes configuration
	Workers BGClusterSpec `json:"workers"`
}

// IsSynchronous tells whether commits wait for a replica
func (in *BGShardedClusterSpec) IsSynchronous() bool {
	return in.SynchronousReplication == nil || *in.SynchronousReplication
}

// ShardRebalanceSpec defines when and how shards move between workers
type ShardRebalanceSpec struct {
	// Move shards onto new workers as soon as they have joined. When disabled, use a
	// BGShardedDbOps with the rebalance operation instead.
	// +kubebuilder:default=true
	Auto *bool `json:"auto,omitempty"`
	// How Citus copies shards. auto and force_logical keep tables writable, but auto refuses tables
	// without a primary key or replica identity. block_writes works for every table.
	// +kubebuilder:validation:Enum=auto;force_logical;block_writes
	// +kubebuilder:default=auto
	TransferMode string `json:"transferMode,omitempty"`
}

// IsAuto returns whether new workers get shards without asking. It is the default.
func (in *ShardRebalanceSpec) IsAuto() bool {
	return in == nil || in.Auto == nil || *in.Auto
}

// GetTransferMode returns the Citus shard transfer mode
func (in *ShardRebalanceSpec) GetTransferMode() string {
	if in == nil || in.TransferMode == "" {
		return "auto"
	}
	return in.TransferMode
}

// GetDatabase returns the database Citus runs in
func (in *BGShardedClusterSpec) GetDatabase() string {
	if in.Database == "" {
		return "postgres"
	}
	return in.Database
}

// ShardStatus describes one worker
type ShardStatus struct {
	// Name of the worker BGCluster
	Name string `json:"name"`
	// Citus group of the worker
	Group int32 `json:"group"`
	// Joining, Active, Draining, Removing
	State string `json:"state"`
	// Number of table shards on the worker
	Placements int32 `json:"placements"`
}

// RebalanceStatus describes the latest movement of shards between workers
type RebalanceStatus struct {
	// State of the Citus background job, such as running, finished or failed
	State string `json:"state"`
	// Number of completed shard moves
	Done int32 `json:"done"`
	// Number of planned shard moves
	Total int32 `json:"total"`
	// Error of a shard move that failed or is being retried
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
}

// BGShardedClusterStatus defines the observed state of BGShardedCluster
type BGShardedClusterStatus struct {
	// Status of the sharded cluster
	Status string `json:"status"`
	// Names of the coordinator and worker BGClusters
	CoordinatorCluster string   `json:"coordinatorCluster"`
	WorkerClusters     []string `json:"workerClusters"`
	// Explanation of the status
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
	// State of every worker, including workers that are being removed
	// +kubebuilder:validation:Optional
	Shards []ShardStatus `json:"shards,omitempty"`
	// Latest movement of shards between workers
	// +kubebuilder:validation:Optional
	Rebalance *RebalanceStatus `json:"rebalance,omitempty"`
}

// DeepCopyInto is an autogenerated deepcopy function, copying the receiver, writing into out. in must be non-nil.
func (in *BGShardedClusterSpec) DeepCopyInto(out *BGShardedClusterSpec) {
	*out = *in
	in.Coordinator.DeepCopyInto(&out.Coordinator)
	in.Workers.DeepCopyInto(&out.Workers)
	if in.SynchronousReplication != nil {
		synchronous := *in.SynchronousReplication
		out.SynchronousReplication = &synchronous
	}
	if in.Rebalance != nil {
		rebalance := *in.Rebalance
		if rebalance.Auto != nil {
			auto := *rebalance.Auto
			rebalance.Auto = &auto
		}
		out.Rebalance = &rebalance
	}
}

// DeepCopy is an autogenerated deepcopy function, copying the receiver, creating a new BGShardedClusterSpec.
func (in *BGShardedClusterSpec) DeepCopy() *BGShardedClusterSpec {
	if in == nil {
		return nil
	}
	out := new(BGShardedClusterSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto is an autogenerated deepcopy function, copying the receiver, writing into out. in must be non-nil.
func (in *BGShardedClusterStatus) DeepCopyInto(out *BGShardedClusterStatus) {
	*out = *in
	if in.WorkerClusters != nil {
		in, out := &in.WorkerClusters, &out.WorkerClusters
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
	if in.Shards != nil {
		out.Shards = append([]ShardStatus{}, in.Shards...)
	}
	if in.Rebalance != nil {
		rebalance := *in.Rebalance
		out.Rebalance = &rebalance
	}
}

// DeepCopy is an autogenerated deepcopy function, copying the receiver, creating a new BGShardedClusterStatus.
func (in *BGShardedClusterStatus) DeepCopy() *BGShardedClusterStatus {
	if in == nil {
		return nil
	}
	out := new(BGShardedClusterStatus)
	in.DeepCopyInto(out)
	return out
}

// +kubebuilder:object:root=true

// BGShardedClusterList contains a list of BGShardedCluster
type BGShardedClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGShardedCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGShardedCluster{}, &BGShardedClusterList{})
}