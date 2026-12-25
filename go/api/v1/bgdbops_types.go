//go:generate controller-gen object paths="."

package v1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Values of the op field of BGDbOps and BGShardedDbOps
const (
	OpBenchmark = "benchmark"
	OpRebalance = "rebalance"
	OpRepack    = "repack"
	OpRestart   = "restart"
	OpVacuum    = "vacuum"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgdbops,scope=Namespaced
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.bgCluster`
// +kubebuilder:printcolumn:name="Op",type=string,JSONPath=`.spec.op`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.status`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +groupName=bestgres.io

// BGDbOps is one operation on a BGCluster. Operations on the same cluster run one after the other.
// Deleting it cancels the operation.
type BGDbOps struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="an operation cannot be changed, create a new one"
	Spec   BGDbOpsSpec   `json:"spec,omitempty"`
	Status BGDbOpsStatus `json:"status,omitempty"`
}

// BGDbOpsSpec defines the desired state of BGDbOps
//
// +kubebuilder:object:generate=true
type BGDbOpsSpec struct {
	// Name of the BGCluster
	// +kubebuilder:validation:Required
	BGCluster string `json:"bgCluster"`
	// Operation to perform
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=benchmark;repack;restart;vacuum
	Op string `json:"op"`

	OperationOptions `json:",inline"`
}

// OperationOptions holds the settings of the operations. Only the section named like the operation
// is used.
//
// +kubebuilder:object:generate=true
type OperationOptions struct {
	// How often a failed benchmark, repack or vacuum is tried again
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=3
	MaxRetries int32 `json:"maxRetries"`
	// +kubebuilder:validation:Optional
	Benchmark *BenchmarkSpec `json:"benchmark,omitempty"`
	// +kubebuilder:validation:Optional
	Repack *RepackSpec `json:"repack,omitempty"`
	// +kubebuilder:validation:Optional
	Vacuum *VacuumSpec `json:"vacuum,omitempty"`
}

// BenchmarkSpec configures pgbench. It runs in its own pod and connects like an application would. Its
// tables are in the schema bestgres_benchmark, which is dropped afterwards.
//
// +kubebuilder:object:generate=true
type BenchmarkSpec struct {
	// Approximate size of the test data. At most half the size of the volume.
	// +kubebuilder:default="100Mi"
	DatabaseSize resource.Quantity `json:"databaseSize,omitempty"`
	// How long to measure, such as 60s or 10m
	// +kubebuilder:default="60s"
	Duration metav1.Duration `json:"duration,omitempty"`
	// Number of connections
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=10
	Clients int32 `json:"clients,omitempty"`
	// Number of pgbench threads
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=2
	Threads int32 `json:"threads,omitempty"`
	// Built-in pgbench script. In a sharded cluster, every transaction of simple-update and
	// select-only uses one shard, while tpcb-like spans several workers.
	// +kubebuilder:validation:Enum=tpcb-like;simple-update;select-only
	// +kubebuilder:default=tpcb-like
	Workload string `json:"workload,omitempty"`
	// Which instances to measure. replicas needs the select-only workload.
	// +kubebuilder:validation:Enum=primary;replicas
	// +kubebuilder:default=primary
	Target string `json:"target,omitempty"`
}

// RepackSpec configures the rewrite of tables that removes bloat while tables stay readable and writable
//
// +kubebuilder:object:generate=true
type RepackSpec struct {
	// Database to work on. Without it, all databases are repacked, or if tables are given, postgres
	// or the Citus database of a sharded cluster is used.
	// +kubebuilder:validation:Optional
	Database string `json:"database,omitempty"`
	// Tables to repack, as schema.table. The default is every table that has a primary key or a
	// unique index on columns that cannot be null.
	// +kubebuilder:validation:Optional
	Tables []string `json:"tables,omitempty"`
}

// VacuumSpec configures VACUUM
//
// +kubebuilder:object:generate=true
type VacuumSpec struct {
	// Database to work on. Without it, all databases are vacuumed, or if tables are given, postgres
	// or the Citus database of a sharded cluster is used.
	// +kubebuilder:validation:Optional
	Database string `json:"database,omitempty"`
	// Tables to vacuum, as schema.table. The default is every table.
	// +kubebuilder:validation:Optional
	Tables []string `json:"tables,omitempty"`
	// Update the statistics of the query planner too
	// +kubebuilder:default=true
	Analyze *bool `json:"analyze,omitempty"`
	// Freeze all rows, which protects against transaction ID wraparound
	Freeze bool `json:"freeze,omitempty"`
	// Rewrite tables to return space to the volume. This blocks all access to a table while it is
	// rewritten. Use repack to avoid that.
	Full bool `json:"full,omitempty"`
}

// BGDbOpsStatus defines the observed state of BGDbOps
//
// +kubebuilder:object:generate=true
type BGDbOpsStatus struct {
	// Pending, In Progress, Completed or Failed
	Status string `json:"status"`
	// Number of retries performed
	// +kubebuilder:validation:Minimum=0
	Retries int32 `json:"retries"`
	// Explanation of the current status
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
	// When the operation started. Pods created after this have been restarted
	// +kubebuilder:validation:Optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +kubebuilder:validation:Optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
	// Job that runs the operation. Its pods have the full output.
	// +kubebuilder:validation:Optional
	Job string `json:"job,omitempty"`
	// Result of a benchmark
	// +kubebuilder:validation:Optional
	Benchmark *BenchmarkResult `json:"benchmark,omitempty"`
}

// BenchmarkResult is what pgbench measured. Numbers are strings, because the Kubernetes API advises
// against floating point numbers.
//
// +kubebuilder:object:generate=true
type BenchmarkResult struct {
	TransactionsPerSecond string `json:"transactionsPerSecond"`
	LatencyAverageMs      string `json:"latencyAverageMs"`
	Transactions          int64  `json:"transactions"`
	FailedTransactions    int64  `json:"failedTransactions"`
	ScaleFactor           int64  `json:"scaleFactor"`
}

// +kubebuilder:object:root=true

// BGDbOpsList contains a list of BGDbOps
type BGDbOpsList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGDbOps `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGDbOps{}, &BGDbOpsList{})
}
