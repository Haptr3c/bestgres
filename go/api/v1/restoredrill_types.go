package v1

import (
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RestoreDrillSettings says how a drill restores and what it checks.
// +kubebuilder:object:generate=true
type RestoreDrillSettings struct {
	// Storage class of the temporary volumes, which are as large as those of the source. Defaults to
	// the class of the source
	// +kubebuilder:validation:Optional
	StorageClass string `json:"storageClass,omitempty"`
	// CPU and memory of the temporary database pods. Defaults to those of the source
	// +kubebuilder:validation:Optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// Which nodes the temporary database pods run on. Defaults to those of the source
	// +kubebuilder:validation:Optional
	Scheduling *SchedulingSpec `json:"scheduling,omitempty"`
	// The drill fails if it takes longer than this, such as 90m or 24h
	// +kubebuilder:default="24h"
	// +kubebuilder:validation:Pattern=`^([1-9][0-9]*h)?([1-9][0-9]*m)?([1-9][0-9]*s)?$`
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=20
	Timeout string `json:"timeout,omitempty"`
	// Read all tables and B-tree indexes of the restored database and look for damage, with pg_amcheck
	// +kubebuilder:default=true
	CheckData *bool `json:"checkData,omitempty"`
	// Your own checks of the restored data
	// +kubebuilder:validation:MaxItems=20
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:Optional
	Checks []RestoreDrillCheck `json:"checks,omitempty"`
}

// ChecksData tells whether to look for damage. It is the default.
func (in *RestoreDrillSettings) ChecksData() bool {
	return in.CheckData == nil || *in.CheckData
}

// GetTimeout returns how long the drill may take
func (in *RestoreDrillSettings) GetTimeout() time.Duration {
	timeout, err := time.ParseDuration(in.Timeout)
	if err != nil || timeout <= 0 {
		return 24 * time.Hour
	}
	return timeout
}

// RestoreDrillCheck is a query that shows whether the restored data is right.
// +kubebuilder:object:generate=true
type RestoreDrillCheck struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([A-Za-z0-9 ._-]*[A-Za-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// Database to run it in. Defaults to postgres, or to the one that Citus runs in
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Optional
	Database string `json:"database,omitempty"`
	// A query that returns one value, which must be true. It runs in the restored database as the
	// superuser. In a sharded cluster it runs on the coordinator
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	SQL string `json:"sql"`
}

// RestoreDrillSchedule restores the latest backup on a schedule, to prove that it works.
// +kubebuilder:object:generate=true
type RestoreDrillSchedule struct {
	// When to start a drill, as a five-field cron expression in UTC. It is skipped while an earlier one
	// still runs
	// +kubebuilder:validation:MinLength=1
	Schedule string `json:"schedule"`

	RestoreDrillSettings `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgrestoredrills,scope=Namespaced,shortName=bgrd
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.bgCluster`
// +kubebuilder:printcolumn:name="Sharded",type=string,JSONPath=`.spec.bgShardedCluster`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Restored to",type=string,JSONPath=`.status.restoredTo`
// +kubebuilder:printcolumn:name="Completed",type=date,JSONPath=`.status.completionTime`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +groupName=bestgres.io

// BGRestoreDrill proves that the backups of a cluster can be restored. It marks a moment in the
// source, restores that into a temporary cluster, checks the data there and deletes the temporary
// cluster with its volumes. Deleting the BGRestoreDrill cancels it.
type BGRestoreDrill struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BGRestoreDrillSpec   `json:"spec,omitempty"`
	Status BGRestoreDrillStatus `json:"status,omitempty"`
}

// BGRestoreDrillSpec defines the drill
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a drill cannot be changed after it is created"
// +kubebuilder:validation:XValidation:rule="has(self.bgCluster) != has(self.bgShardedCluster)",message="set either bgCluster or bgShardedCluster"
// +kubebuilder:object:generate=true
type BGRestoreDrillSpec struct {
	// Name of the BGCluster whose backups are restored
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	BGCluster string `json:"bgCluster,omitempty"`
	// Name of the BGShardedCluster whose backups are restored
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	BGShardedCluster string `json:"bgShardedCluster,omitempty"`

	RestoreDrillSettings `json:",inline"`
}

// RestoreDrillPhase is the state of a BGRestoreDrill
type RestoreDrillPhase string

const (
	// RestoreDrillPending means that the source is still to mark and archive the moment to restore to
	RestoreDrillPending   RestoreDrillPhase = "Pending"
	RestoreDrillRestoring RestoreDrillPhase = "Restoring"
	RestoreDrillVerifying RestoreDrillPhase = "Verifying"
	RestoreDrillSucceeded RestoreDrillPhase = "Succeeded"
	RestoreDrillFailed    RestoreDrillPhase = "Failed"
)

// BGRestoreDrillStatus defines the observed state of BGRestoreDrill
// +kubebuilder:object:generate=true
type BGRestoreDrillStatus struct {
	// Pending, Restoring, Verifying, Succeeded or Failed
	Phase RestoreDrillPhase `json:"phase,omitempty"`
	// What the drill waits for, what it checked or why it failed
	Message string `json:"message,omitempty"`
	// Name of the temporary cluster. It is gone when the drill is over
	Cluster string `json:"cluster,omitempty"`
	// Everything the source committed before this moment was restored
	RestoredTo *metav1.Time `json:"restoredTo,omitempty"`
	// What was restored. Use it as spec.restore of a new BGCluster to look at the data yourself
	Restore *RestoreSpec `json:"restore,omitempty"`
	// Name of the BGRestorePoint that was restored, for a sharded cluster
	RestorePoint string `json:"restorePoint,omitempty"`
	// How long it took from creating the temporary cluster until it accepted writes
	RestoreSeconds int64 `json:"restoreSeconds,omitempty"`
	// Size of the restored databases
	DatabaseBytes    int64        `json:"databaseBytes,omitempty"`
	StartTime        *metav1.Time `json:"startTime,omitempty"`
	RestoreStartTime *metav1.Time `json:"restoreStartTime,omitempty"`
	CompletionTime   *metav1.Time `json:"completionTime,omitempty"`
}

// IsOver tells whether the result is known. The temporary cluster can still be there.
func (in *BGRestoreDrill) IsOver() bool {
	return in.Status.Phase == RestoreDrillSucceeded || in.Status.Phase == RestoreDrillFailed
}

// RestoreDrillSummary reports the drills of a cluster in its status.
// +kubebuilder:object:generate=true
type RestoreDrillSummary struct {
	// Name and result of the latest drill that is over
	Last string `json:"last,omitempty"`
	// Succeeded or Failed
	Result RestoreDrillPhase `json:"result,omitempty"`
	// What the latest drill checked or why it failed, or what is wrong with the schedule
	Message string `json:"message,omitempty"`
	// When the latest drill was over
	LastTime *metav1.Time `json:"lastTime,omitempty"`
	// When a drill last succeeded
	LastSuccessTime *metav1.Time `json:"lastSuccessTime,omitempty"`
	// How long the latest successful drill took to restore
	RestoreSeconds int64 `json:"restoreSeconds,omitempty"`
	// Since when drills are scheduled
	ScheduledSince *metav1.Time `json:"scheduledSince,omitempty"`
}

// +kubebuilder:object:root=true

// BGRestoreDrillList contains a list of BGRestoreDrill
type BGRestoreDrillList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGRestoreDrill `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGRestoreDrill{}, &BGRestoreDrillList{})
}

const (
	// ScheduledRestoreDrillLabel marks BGRestoreDrills the operator created. It removes old ones.
	ScheduledRestoreDrillLabel = "bgrestoredrill.bestgres.io/scheduled"
	// RestoreDrillLabel marks the temporary cluster of a drill, its members, pods and volumes. The
	// value is the name of the temporary cluster.
	RestoreDrillLabel = "bgrestoredrill.bestgres.io/name"
)
