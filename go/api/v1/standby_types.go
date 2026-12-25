package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StandbySpec makes a cluster follow another one through that cluster's backup repository. The two
// clusters never connect to each other, so they can be in different networks and regions.
// +kubebuilder:validation:XValidation:rule="has(self.repository.path)",message="repository.path is required, and is the path of the source cluster's backups"
// +kubebuilder:validation:XValidation:rule="!oldSelf.promote || self.promote",message="a promoted cluster cannot become a standby again. Create a new standby instead"
// +kubebuilder:validation:XValidation:rule="!has(self.force) || !self.force || self.promote",message="force only works together with promote"
// +kubebuilder:object:generate=true
type StandbySpec struct {
	// The source cluster's backups
	// +kubebuilder:validation:Required
	Repository BackupRepository `json:"repository"`
	// Secret with the source cluster's passwords, under the keys "superuser-password",
	// "replication-password" and "admin-password". It is a copy of the Secret that has the name of
	// the source cluster. The standby has the same database roles, so it needs the same passwords.
	// +kubebuilder:validation:MinLength=1
	CredentialsSecret string `json:"credentialsSecret"`
	// Stop following the source and accept writes. This cannot be undone. It does not stop the
	// source, so make sure that nothing writes to it any more. The promotion waits until all changes
	// in the repository are applied.
	// +kubebuilder:default=false
	Promote bool `json:"promote"`
	// Promote even if the repository cannot be read or its changes cannot be applied. Changes that
	// were not applied yet are lost.
	// +kubebuilder:validation:Optional
	Force bool `json:"force,omitempty"`
	// Number of processes used to fetch files
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=999
	// +kubebuilder:default=4
	ProcessMax int32 `json:"processMax,omitempty"`
}

// StandbyPhase is the state of a standby cluster
type StandbyPhase string

const (
	// StandbyCreating means the newest backup of the source is being restored
	StandbyCreating StandbyPhase = "Creating"
	// StandbyFollowing means it replays the source's changes as they reach the repository
	StandbyFollowing StandbyPhase = "Following"
	// StandbyPromoting means it replays what is left in the repository and then accepts writes
	StandbyPromoting StandbyPhase = "Promoting"
	// StandbyPromoted means it is independent of the source
	StandbyPromoted StandbyPhase = "Promoted"
)

// StandbyStatus reports how far a standby cluster has followed its source
// +kubebuilder:object:generate=true
type StandbyStatus struct {
	Phase StandbyPhase `json:"phase,omitempty"`
	// When the newest transaction in the standby was committed on the source. Transactions after
	// it are lost if the source is lost now. It stays the same while nothing is written to the source.
	LastTransactionTime *metav1.Time `json:"lastTransactionTime,omitempty"`
	// WAL position up to which changes were applied
	ReplayedLSN string `json:"replayedLSN,omitempty"`
	// Restore point that a member of a sharded cluster waits at
	RestorePoint string `json:"restorePoint,omitempty"`
	// WAL segments that are in the repository and still have to be applied. Not used for members of
	// a sharded cluster.
	PendingSegments int64 `json:"pendingSegments"`
	// Why the standby cannot follow its source, or what a promotion waits for
	Message string `json:"message,omitempty"`
	// When it was promoted
	PromotionTime *metav1.Time `json:"promotionTime,omitempty"`
}

// ShardedStandbySpec makes a sharded cluster follow another one through the backup repositories of
// its members. The source needs restore points, because the standby moves from one to the next.
// +kubebuilder:validation:XValidation:rule="has(self.coordinator.path) && self.workers.all(w, has(w.path))",message="every repository needs a path, which is the path of that member's backups"
// +kubebuilder:validation:XValidation:rule="!oldSelf.promote || self.promote",message="a promoted cluster cannot become a standby again. Create a new standby instead"
// +kubebuilder:object:generate=true
type ShardedStandbySpec struct {
	// Backups of the source's coordinator
	// +kubebuilder:validation:Required
	Coordinator BackupRepository `json:"coordinator"`
	// Backups of the source's workers, in order. Add an entry, and raise shards, when the source
	// gets another worker.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	Workers []BackupRepository `json:"workers"`
	// Secret with the source cluster's passwords. It is a copy of the Secret <source>-credentials.
	// +kubebuilder:validation:MinLength=1
	CredentialsSecret string `json:"credentialsSecret"`
	// Stop following the source and accept writes. This cannot be undone. It does not stop the
	// source, so make sure that nothing writes to it any more.
	// +kubebuilder:default=false
	Promote bool `json:"promote"`
	// Number of processes that every member uses to fetch files
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=999
	// +kubebuilder:default=4
	ProcessMax int32 `json:"processMax,omitempty"`
}

// ShardedStandbyStatus reports how far a sharded standby has followed its source
// +kubebuilder:object:generate=true
type ShardedStandbyStatus struct {
	Phase StandbyPhase `json:"phase,omitempty"`
	// Latest restore point that all members have reached
	RestorePoint string `json:"restorePoint,omitempty"`
	// Everything the source committed before this moment is in the standby. Later changes are lost
	// if the source is lost now.
	RestorePointTime *metav1.Time `json:"restorePointTime,omitempty"`
	// Why the standby cannot follow its source, or what a promotion waits for
	Message string `json:"message,omitempty"`
	// When all members were promoted
	PromotionTime *metav1.Time `json:"promotionTime,omitempty"`
}
