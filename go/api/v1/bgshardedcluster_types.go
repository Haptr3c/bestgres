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
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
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
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.restore) && !has(self.workers.restore)",message="use spec.restore, which restores all members to the same point"
// +kubebuilder:validation:XValidation:rule="!has(self.workers.backup) || !has(self.workers.backup.repository.path)",message="workers.backup.repository.path cannot be set, because every worker needs its own path"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || has(oldSelf.restore)",message="restore can only be set when the cluster is created"
// +kubebuilder:validation:XValidation:rule="!has(self.restorePointSchedule) || (has(self.coordinator.backup) && has(self.workers.backup))",message="restorePointSchedule needs coordinator.backup and workers.backup"
// +kubebuilder:validation:XValidation:rule="!has(self.workers.pooler)",message="use coordinator.pooler, because clients connect to the coordinator"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.standby) && !has(self.workers.standby)",message="use spec.standby, which keeps all members at the same point"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || !has(self.standby)",message="set restore or standby, not both"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.standby) || !has(self.standby)",message="standby can only be set when the cluster is created"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.standby) || has(self.standby) || oldSelf.standby.promote",message="standby can only be removed after the cluster was promoted. Set standby.promote to promote it"
// +kubebuilder:validation:XValidation:rule="!has(self.standby) || self.standby.promote || size(self.standby.workers) == self.shards",message="a standby needs as many shards as standby.workers has entries"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.extensions) && !has(self.workers.extensions)",message="use spec.extensions, because all members need the same extensions"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.authentication) && !has(self.workers.authentication)",message="use spec.authentication, because all members need the same logins"
// +kubebuilder:validation:XValidation:rule="!has(self.users) || !self.users.exists(u, has(u.login) && u.login == 'oauth') || (has(self.authentication) && has(self.authentication.oauth))",message="users with the login oauth need authentication.oauth"
// +kubebuilder:validation:XValidation:rule="!has(self.users) || !self.users.exists(u, has(u.login) && u.login == 'certificate') || (has(self.authentication) && has(self.authentication.clientCertificates))",message="users with the login certificate need authentication.clientCertificates"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.users) && !has(self.workers.users)",message="use spec.users, because all members need the same users"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.credentials) && !has(self.workers.credentials)",message="use spec.credentials, because all members share their passwords"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.vault) && !has(self.workers.vault)",message="use spec.vault, because all members share their passwords"
// +kubebuilder:validation:XValidation:rule="has(self.vault) || ((!has(self.credentials) || !has(self.credentials.vault)) && (!has(self.tls) || !has(self.tls.vault)))",message="credentials.vault and tls.vault need spec.vault"
// +kubebuilder:validation:XValidation:rule="has(self.vault) || !has(self.users) || self.users.all(user, !has(user.vault) && !has(user.vaultConnection))",message="users with vault or vaultConnection need spec.vault"
// +kubebuilder:validation:XValidation:rule="!has(self.users) || self.users.all(user, !has(user.vaultConnection) && !has(user.adminOf))",message="vaultConnection and adminOf do not work in a sharded cluster"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.tls) && !has(self.workers.tls)",message="use spec.tls, because all members have to trust each other"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.restoreDrill) && !has(self.workers.restoreDrill)",message="use spec.restoreDrill, which restores all members to the same point"
// +kubebuilder:validation:XValidation:rule="!has(self.restoreDrill) || (has(self.coordinator.backup) && has(self.workers.backup))",message="restoreDrill needs coordinator.backup and workers.backup"
// +kubebuilder:validation:XValidation:rule="!has(self.coordinator.audit) && !has(self.workers.audit)",message="use spec.audit, because clients can connect to every member"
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
	// How shards are spread over the workers
	// +kubebuilder:validation:Optional
	Rebalance *ShardRebalanceSpec `json:"rebalance,omitempty"`
	// +kubebuilder:validation:Required
	// Coordinator node configuration
	Coordinator BGClusterSpec `json:"coordinator"`
	// +kubebuilder:validation:Required
	// Worker nodes configuration
	Workers BGClusterSpec `json:"workers"`
	// When to create a BGRestorePoint, as a five-field cron expression in UTC. The members can only
	// be restored together to a restore point, so this is how much can be lost. Needs backups on the
	// coordinator and the workers.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Optional
	RestorePointSchedule string `json:"restorePointSchedule,omitempty"`
	// Restore the backups of all members into a temporary cluster on a schedule, to prove that they work.
	// Needs backups on the coordinator and the workers
	// +kubebuilder:validation:Optional
	RestoreDrill *RestoreDrillSchedule `json:"restoreDrill,omitempty"`
	// Create the cluster from a BGRestorePoint of another one
	// +kubebuilder:validation:Optional
	Restore *ShardedRestoreSpec `json:"restore,omitempty"`
	// Create the cluster as a copy that follows another one, usually in another region
	// +kubebuilder:validation:Optional
	Standby *ShardedStandbySpec `json:"standby,omitempty"`
	// Extensions that are not in the database image, for the coordinator and all workers. They are
	// created on the coordinator, and Citus creates them on the workers.
	// Changing this restarts the instances of every member one after the other.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:Optional
	Extensions []ExtensionSpec `json:"extensions,omitempty"`
	// Single sign-on. Setting this up restarts the instances of every member one after the other.
	// Users with OAuth can log in to the coordinator only.
	// +kubebuilder:validation:Optional
	Authentication *AuthenticationSpec `json:"authentication,omitempty"`
	// HashiCorp Vault, for the passwords and certificates that come from there
	// +kubebuilder:validation:Optional
	Vault *VaultSpec `json:"vault,omitempty"`
	// Passwords of the built-in users
	// +kubebuilder:validation:Optional
	Credentials *CredentialsSpec `json:"credentials,omitempty"`
	// Database users, on the coordinator and all workers. A user that is removed here can no longer log
	// in, but keeps its tables and rights.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=200
	// +kubebuilder:validation:Optional
	Users []UserSpec `json:"users,omitempty"`
	// Encryption and certificates of the coordinator and all workers. A certificate from secretName has
	// to be valid for the names of every member, for example with *.<namespace>.svc.
	// +kubebuilder:validation:Optional
	TLS *TLSSpec `json:"tls,omitempty"`
	// Record who read or changed what, on the coordinator and all workers. The workers also record what
	// the coordinator asks them to do. Changing this restarts the instances of every member one after
	// the other.
	// +kubebuilder:validation:Optional
	Audit *AuditSpec `json:"audit,omitempty"`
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
// +kubebuilder:object:generate=true
type BGShardedClusterStatus struct {
	// Ready, Progressing, Error or Unsupported
	Status string `json:"status"`
	// Names of the coordinator and worker BGClusters
	CoordinatorCluster string   `json:"coordinatorCluster"`
	WorkerClusters     []string `json:"workerClusters"`
	// Explanation of the status
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
	// Generation of the specification that this status describes
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// State of every worker, including workers that are being removed
	// +kubebuilder:validation:Optional
	Shards []ShardStatus `json:"shards,omitempty"`
	// Latest movement of shards between workers
	// +kubebuilder:validation:Optional
	Rebalance *RebalanceStatus `json:"rebalance,omitempty"`
	// Whether the cluster has been ready before. From then on spec.restore is ignored, so that a
	// worker that is removed and added again starts empty.
	// +kubebuilder:validation:Optional
	Initialized bool `json:"initialized,omitempty"`
	// +kubebuilder:validation:Optional
	Standby *ShardedStandbyStatus `json:"standby,omitempty"`
	// State of each entry of spec.users
	// +kubebuilder:validation:Optional
	Users []UserStatus `json:"users,omitempty"`
	// Results of the restore drills
	// +kubebuilder:validation:Optional
	RestoreDrill *RestoreDrillSummary `json:"restoreDrill,omitempty"`
}

// DeepCopyInto is an autogenerated deepcopy function, copying the receiver, writing into out. in must be non-nil.
func (in *BGShardedClusterSpec) DeepCopyInto(out *BGShardedClusterSpec) {
	*out = *in
	in.Coordinator.DeepCopyInto(&out.Coordinator)
	in.Workers.DeepCopyInto(&out.Workers)
	if in.Rebalance != nil {
		rebalance := *in.Rebalance
		if rebalance.Auto != nil {
			auto := *rebalance.Auto
			rebalance.Auto = &auto
		}
		out.Rebalance = &rebalance
	}
	if in.Restore != nil {
		out.Restore = in.Restore.DeepCopy()
	}
	out.Standby = in.Standby.DeepCopy()
	out.RestoreDrill = in.RestoreDrill.DeepCopy()
	out.Extensions = copyExtensions(in.Extensions)
	out.Authentication = in.Authentication.DeepCopy()
	out.Credentials = in.Credentials.DeepCopy()
	out.Users = copyUsers(in.Users)
	out.TLS = in.TLS.DeepCopy()
	out.Vault = in.Vault.DeepCopy()
	out.Audit = in.Audit.DeepCopy()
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