package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ShardedRestoreSpec creates a sharded cluster from the backups of another one. Copy it from
// status.restore of a BGRestorePoint. It is only read when the cluster is first created.
// +kubebuilder:validation:XValidation:rule="has(self.coordinator.targetName) && self.workers.all(w, has(w.targetName) && w.targetName == self.coordinator.targetName)",message="every member needs the same targetName, because only a restore point is consistent across members"
// +kubebuilder:object:generate=true
type ShardedRestoreSpec struct {
	// +kubebuilder:validation:Required
	Coordinator RestoreSpec `json:"coordinator"`
	// One entry for every worker, in order
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	Workers []RestoreSpec `json:"workers"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgrestorepoints,scope=Namespaced,shortName=bgrp
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.bgShardedCluster`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Time",type=string,JSONPath=`.status.time`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +groupName=bestgres.io

// BGRestorePoint is a moment that all members of a BGShardedCluster can be restored to together.
// Creating it marks the moment. It has to be kept, or its status saved elsewhere, to restore.
type BGRestorePoint struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BGRestorePointSpec   `json:"spec,omitempty"`
	Status BGRestorePointStatus `json:"status,omitempty"`
}

// BGRestorePointSpec defines the restore point
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a restore point cannot be changed after it is created"
// +kubebuilder:object:generate=true
type BGRestorePointSpec struct {
	// Name of the BGShardedCluster
	// +kubebuilder:validation:MinLength=1
	BGShardedCluster string `json:"bgShardedCluster"`
}

// RestorePointPhase is the state of a BGRestorePoint. An empty phase means it is waiting to start.
type RestorePointPhase string

const (
	// RestorePointPending means it cannot be made yet. The message has the reason.
	RestorePointPending RestorePointPhase = "Pending"
	// RestorePointArchiving means it was made, but is not in the backup repository of every member yet
	RestorePointArchiving RestorePointPhase = "Archiving"
	RestorePointCompleted RestorePointPhase = "Completed"
)

// BGRestorePointStatus defines the observed state of BGRestorePoint
// +kubebuilder:object:generate=true
type BGRestorePointStatus struct {
	Phase RestorePointPhase `json:"phase,omitempty"`
	// The moment. Everything committed before it is restored.
	Time *metav1.Time `json:"time,omitempty"`
	// Why it is not completed yet
	Message string `json:"message,omitempty"`
	// Use this as spec.restore of a new BGShardedCluster
	Restore *ShardedRestoreSpec `json:"restore,omitempty"`
	// The same, but from volume snapshots, which is faster. Only while every member has one from before
	// the restore point.
	RestoreFromSnapshots *ShardedRestoreSpec `json:"restoreFromSnapshots,omitempty"`
}

// +kubebuilder:object:root=true

// BGRestorePointList contains a list of BGRestorePoint
type BGRestorePointList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGRestorePoint `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGRestorePoint{}, &BGRestorePointList{})
}

// ScheduledRestorePointLabel marks BGRestorePoints the operator created. They are removed once
// the backups they need have expired.
const ScheduledRestorePointLabel = "bgrestorepoint.bestgres.io/scheduled"
