//go:generate controller-gen object paths="."

package v1

import (

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgclusters,scope=Namespaced,shortName=bgclu
// +kubebuilder:printcolumn:name="Instances",type=integer,JSONPath=`.spec.instances`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyInstances`
// +kubebuilder:printcolumn:name="Primary",type=string,JSONPath=`.status.primary`
// +kubebuilder:printcolumn:name="Status",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.message`
// +groupName=bestgres.io

// BGCluster is the Schema for the bgclusters API
type BGCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BGClusterSpec   `json:"spec,omitempty"`
	Status BGClusterStatus `json:"status,omitempty"`
}

// BGClusterSpec defines the desired state of BGCluster
// +kubebuilder:validation:XValidation:rule="!has(self.replicationMode) || self.replicationMode != 'strict' || self.instances != 1",message="the strict replication mode needs at least 2 instances"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || !has(self.standby)",message="set restore or standby, not both"
// +kubebuilder:validation:XValidation:rule="has(oldSelf.standby) || !has(self.standby)",message="standby can only be set when the cluster is created"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.standby) || has(self.standby) || oldSelf.standby.promote",message="standby can only be removed after the cluster was promoted. Set standby.promote to promote it"
// +kubebuilder:validation:XValidation:rule="!has(self.users) || !self.users.exists(u, has(u.login) && u.login == 'oauth') || (has(self.authentication) && has(self.authentication.oauth))",message="users with the login oauth need authentication.oauth"
// +kubebuilder:validation:XValidation:rule="!has(self.users) || !self.users.exists(u, has(u.login) && u.login == 'certificate') || (has(self.authentication) && has(self.authentication.clientCertificates))",message="users with the login certificate need authentication.clientCertificates"
// +kubebuilder:validation:XValidation:rule="!has(self.authentication) || !has(self.image.runAsRoot) || !self.image.runAsRoot",message="authentication needs the Bestgres database image"
// +kubebuilder:validation:XValidation:rule="!has(self.restoreDrill) || has(self.backup)",message="restoreDrill needs backup"
// +kubebuilder:validation:XValidation:rule="has(self.vault) || ((!has(self.credentials) || !has(self.credentials.vault)) && (!has(self.tls) || !has(self.tls.vault)))",message="credentials.vault and tls.vault need spec.vault"
// +kubebuilder:validation:XValidation:rule="has(self.vault) || !has(self.users) || self.users.all(user, !has(user.vault) && !has(user.vaultConnection))",message="users with vault or vaultConnection need spec.vault"
// +kubebuilder:validation:XValidation:rule="!has(self.audit) || !has(self.image) || !has(self.image.runAsRoot) || !self.image.runAsRoot",message="audit logging needs the Bestgres database image, not one that runs as root"
// +kubebuilder:validation:XValidation:rule="!has(self.restore) || !has(self.restore.snapshot) || !has(self.image) || !has(self.image.runAsRoot) || !self.image.runAsRoot",message="restoring a snapshot needs the Bestgres database image, not one that runs as root"
type BGClusterSpec struct {
	// The number of instances in the cluster
	// Multiple instances will configure themselves as a Patroni HA cluster
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=1
	Instances int32 `json:"instances"`
	// When a commit is confirmed to the client. synchronous waits until a replica has it too, so a
	// failover loses nothing. While there is no replica, it confirms without one. strict refuses to do
	// that and blocks writes instead, so confirmed writes also survive the loss of the primary's volume.
	// asynchronous never waits, and a failover can lose the latest confirmed writes.
	// +kubebuilder:validation:Enum=asynchronous;synchronous;strict
	// +kubebuilder:default=synchronous
	ReplicationMode string `json:"replicationMode,omitempty"`
	// +kubebuilder:validation:Required
	VolumeSpec VolumeSpec `json:"volumeSpec"`
	// The database image. Defaults to the one that this version of the operator was released with.
	// +kubebuilder:default={}
	Image ImageSpec `json:"image,omitempty"`
	// +kubebuilder:default="INFO"
	PatroniLogLevel string `json:"patroniLogLevel,omitempty"`
	// +kubebuilder:default={}
	BootstrapSQL []string `json:"bootstrapSQL,omitempty"`
	// CPU and memory of every database pod. Without memory settings here, PostgreSQL keeps its
	// small defaults. With them, shared_buffers defaults to a quarter and effective_cache_size to
	// three quarters of the memory request, or of the limit if there is no request.
	// +kubebuilder:validation:Optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
	// PostgreSQL settings
	// +kubebuilder:validation:Optional
	Postgresql *PostgresqlSpec `json:"postgresql,omitempty"`
	// Which nodes the pods run on
	// +kubebuilder:validation:Optional
	Scheduling *SchedulingSpec `json:"scheduling,omitempty"`
	// Continuous backup to object storage
	// +kubebuilder:validation:Optional
	Backup *BackupSpec `json:"backup,omitempty"`
	// Restore the backups into a temporary cluster on a schedule, to prove that they work. Needs backup
	// +kubebuilder:validation:Optional
	RestoreDrill *RestoreDrillSchedule `json:"restoreDrill,omitempty"`
	// Create the cluster from existing backups instead of an empty database
	// +kubebuilder:validation:Optional
	Restore *RestoreSpec `json:"restore,omitempty"`
	// Create the cluster as a read-only copy that follows another cluster, usually in another region
	// +kubebuilder:validation:Optional
	Standby *StandbySpec `json:"standby,omitempty"`
	// Extensions that are not in the database image. Each one is an image that is mounted next to it.
	// Changing this restarts the instances one after the other.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:Optional
	Extensions []ExtensionSpec `json:"extensions,omitempty"`
	// Record who read or changed what, with pgAudit, in the log of the database pods. The log is then in
	// JSON. Changing this restarts the instances one after the other.
	// +kubebuilder:validation:Optional
	Audit *AuditSpec `json:"audit,omitempty"`
	// Connection pooling with PgBouncer, at the Service <name>-pooler. Removing this removes the pooler.
	// +kubebuilder:validation:Optional
	Pooler *PoolerSpec `json:"pooler,omitempty"`
	// Single sign-on. Setting this up restarts the instances one after the other.
	// +kubebuilder:validation:Optional
	Authentication *AuthenticationSpec `json:"authentication,omitempty"`
	// HashiCorp Vault, for the passwords and certificates that come from there
	// +kubebuilder:validation:Optional
	Vault *VaultSpec `json:"vault,omitempty"`
	// Passwords of the built-in users
	// +kubebuilder:validation:Optional
	Credentials *CredentialsSpec `json:"credentials,omitempty"`
	// Database users. A user that is removed here can no longer log in, but keeps its tables and rights.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=200
	// +kubebuilder:validation:Optional
	Users []UserSpec `json:"users,omitempty"`
	// Encryption and certificates. Without this, the operator creates the certificates, and clients
	// have to encrypt their connections.
	// +kubebuilder:validation:Optional
	TLS *TLSSpec `json:"tls,omitempty"`
	// Who can reach the pods over the network
	// +kubebuilder:validation:Optional
	NetworkPolicy *NetworkPolicySpec `json:"networkPolicy,omitempty"`
}

// PoolerSpec sets up connection pooling. All fields have defaults, so {} is enough.
// +kubebuilder:object:generate=true
type PoolerSpec struct {
	// Number of PgBouncer pods
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=2
	Instances int32 `json:"instances,omitempty"`
	// When a client gives its server connection back. In transaction mode, session state such as SET,
	// LISTEN, temporary tables and advisory locks does not work across transactions.
	// +kubebuilder:validation:Enum=transaction;session
	// +kubebuilder:default=transaction
	Mode string `json:"mode,omitempty"`
	// Server connections that one pod opens at most for each pair of user and database
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=20
	PoolSize int32 `json:"poolSize,omitempty"`
	// Client connections that one pod accepts at most
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=50000
	// +kubebuilder:default=1000
	MaxClientConnections int32 `json:"maxClientConnections,omitempty"`
	// Image with pgbouncer and psql. The default is the database image.
	// +kubebuilder:validation:Optional
	Image string `json:"image,omitempty"`
}

// ImageSpec defines the Image-specific configuration
type ImageSpec struct {
	// Full image reference, including the registry. Without it the cluster follows the default image
	// of the operator, so an operator upgrade can also update the database image. An image with a newer major version of PostgreSQL
	// upgrades the database, but only if it is set here.
	// +kubebuilder:validation:Optional
	Tag string `json:"tag,omitempty"`
	// +kubebuilder:default="/home/postgres"
	WorkingDir string `json:"workingDir,omitempty"`
	// The command to run when the container starts
	// Make sure to set this if the image does not start with the default command
	// +kubebuilder:default={"/bin/sh", "/launch.sh", "init"}
	Command []string `json:"command,omitempty"`
	// Start the image as root. Only for images that need it, such as Spilo.
	// The Bestgres image runs as an unprivileged user with a read-only root filesystem.
	RunAsRoot bool `json:"runAsRoot,omitempty"`
}

// VolumeSpec defines the volume configuration
type VolumeSpec struct {
	// The size of the persistent volume. It can be raised if the storage class allows volume expansion.
	// +kubebuilder:validation:Required
	PersistentVolumeSize string `json:"persistentVolumeSize"`
	// The storage class to use for the persistent volume. Defaults to the default class of the Kubernetes cluster.
	// +kubebuilder:validation:Optional
	StorageClass string `json:"storageClass,omitempty"`
}

// ClusterPhase sums up the state of a BGCluster in one word
type ClusterPhase string

const (
	// ClusterCreating means that not all instances have been ready yet
	ClusterCreating ClusterPhase = "Creating"
	// ClusterReady means that all instances are ready
	ClusterReady ClusterPhase = "Ready"
	// ClusterUpdating means that the database works, and that pods are being replaced after a change
	ClusterUpdating ClusterPhase = "Updating"
	// ClusterUpgrading means that the database is converted to a new major version of PostgreSQL. It is
	// not available for a part of that time.
	ClusterUpgrading ClusterPhase = "Upgrading"
	// ClusterDegraded means that the database works, but instances or poolers are missing
	ClusterDegraded ClusterPhase = "Degraded"
	// ClusterUnavailable means that there is no primary, so nothing can be written
	ClusterUnavailable ClusterPhase = "Unavailable"
	// ClusterStopped means that no instances are wanted
	ClusterStopped ClusterPhase = "Stopped"
	// ClusterError means that the operator cannot apply the specification
	ClusterError ClusterPhase = "Error"
)

// ClusterPhases are all phases. The metrics report each of them, so new ones belong here too.
var ClusterPhases = []ClusterPhase{
	ClusterCreating, ClusterReady, ClusterUpdating, ClusterUpgrading, ClusterDegraded, ClusterUnavailable, ClusterStopped, ClusterError,
}

// Condition types of BGCluster and BGShardedCluster
const (
	// ConditionReady is true when everything in the specification is up and running
	ConditionReady = "Ready"
	// ConditionAvailable is true while the database accepts writes
	ConditionAvailable = "Available"
	// ConditionBootstrapped tells whether spec.bootstrapSQL succeeded. It runs only once, so this
	// stays false after a failure. Only set for clusters that have bootstrap SQL.
	ConditionBootstrapped = "Bootstrapped"
	// ConditionAudited is true while all instances record what spec.audit asks for. Only set for
	// clusters with audit logging.
	ConditionAudited = "Audited"
)

// BGClusterStatus defines the observed state of BGCluster
// +kubebuilder:object:generate=true
type BGClusterStatus struct {
	// Creating, Ready, Updating, Upgrading, Degraded, Unavailable, Stopped or Error
	// +kubebuilder:validation:Optional
	Phase ClusterPhase `json:"phase,omitempty"`
	// What is wrong or what the cluster is waiting for
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
	// Pod that accepts writes
	// +kubebuilder:validation:Optional
	Primary string `json:"primary,omitempty"`
	// Generation of the specification that this status describes
	// +kubebuilder:validation:Optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// +kubebuilder:validation:Optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +kubebuilder:validation:Optional
	Nodes []string `json:"nodes,omitempty"`
	// Number of instances that are ready to serve connections
	// +kubebuilder:validation:Optional
	ReadyInstances int32 `json:"readyInstances"`
	// Number of PgBouncer pods that are ready
	// +kubebuilder:validation:Optional
	ReadyPoolers int32 `json:"readyPoolers,omitempty"`
	// +kubebuilder:validation:Optional
	Backup *ClusterBackupStatus `json:"backup,omitempty"`
	// Results of the restore drills
	// +kubebuilder:validation:Optional
	RestoreDrill *RestoreDrillSummary `json:"restoreDrill,omitempty"`
	// +kubebuilder:validation:Optional
	Standby *StandbyStatus `json:"standby,omitempty"`
	// State of each entry of spec.extensions. In a sharded cluster, the coordinator has it.
	// +kubebuilder:validation:Optional
	Extensions []ExtensionStatus `json:"extensions,omitempty"`
	// State of each entry of spec.users. For a sharded cluster, see the BGShardedCluster.
	// +kubebuilder:validation:Optional
	Users []UserStatus `json:"users,omitempty"`
	// The database image in use. It follows spec.image when that was checked and the database upgraded.
	// +kubebuilder:validation:Optional
	Image string `json:"image,omitempty"`
	// The latest change of the image
	// +kubebuilder:validation:Optional
	Upgrade *UpgradeStatus `json:"upgrade,omitempty"`
}

// UpgradePhase is a step of an upgrade
type UpgradePhase string

const (
	UpgradeChecking    UpgradePhase = "Checking"
	UpgradeChecked     UpgradePhase = "Checked" // only in sharded clusters, like Prepared, Quiescing, Converted and Started
	UpgradePreparing   UpgradePhase = "Preparing"
	UpgradePrepared    UpgradePhase = "Prepared"
	UpgradeQuiescing   UpgradePhase = "Quiescing"
	UpgradeStopping    UpgradePhase = "Stopping"
	UpgradeConverting  UpgradePhase = "Converting"
	UpgradeConverted   UpgradePhase = "Converted"
	UpgradeRollingBack UpgradePhase = "RollingBack"
	UpgradeSwitching   UpgradePhase = "Switching"
	UpgradeStarting    UpgradePhase = "Starting"
	UpgradeStarted     UpgradePhase = "Started"
	UpgradeFinishing   UpgradePhase = "Finishing"
	UpgradeCompleted   UpgradePhase = "Completed"
	UpgradeFailed      UpgradePhase = "Failed"
)

// IsStopping tells whether a major version upgrade makes the cluster unavailable now or soon. The other
// members of a sharded cluster must not depend on it then.
func (u *UpgradeStatus) IsStopping() bool {
	if u == nil || u.MajorVersion == 0 {
		return false
	}
	switch u.Phase {
	case UpgradeChecking, UpgradeChecked, UpgradeCompleted, UpgradeFailed:
		return false
	}
	return true
}

// UpgradeStatus is the progress of a change to another image
// +kubebuilder:object:generate=true
type UpgradeStatus struct {
	// Checking, Preparing, Stopping, Converting, RollingBack, Switching, Starting, Finishing, Completed or
	// Failed. The members of a sharded cluster also wait for each other in Checked, Prepared, Quiescing,
	// Converted and Started.
	Phase UpgradePhase `json:"phase"`
	// The image to change to
	Image string `json:"image"`
	// PostgreSQL versions of the images
	FromVersion string `json:"fromVersion,omitempty"`
	ToVersion   string `json:"toVersion,omitempty"`
	// The major version to upgrade to. Not set if it stays the same
	MajorVersion int32 `json:"majorVersion,omitempty"`
	// The extension images to change to, and the ones that the instances have
	// +kubebuilder:validation:Optional
	Extensions []ExtensionSpec `json:"extensions,omitempty"`
	// +kubebuilder:validation:Optional
	RunningExtensions []ExtensionSpec `json:"runningExtensions,omitempty"`
	// What is happening, or why it failed
	Message string `json:"message,omitempty"`
	// Why the upgrade is rolled back
	Failure string `json:"failure,omitempty"`
	// Identifies the time in which the first instance has been the primary. If another instance becomes the
	// primary before all have stopped, the upgrade ends, because only the first volume is converted.
	LeaderTerm string `json:"leaderTerm,omitempty"`
	// Position in the write-ahead log that the primary last recorded, in bytes. The volume has to reach it.
	LastPosition string `json:"lastPosition,omitempty"`
	// System identifiers of the database before and after an upgrade to another major version
	FromSystemID string `json:"fromSystemID,omitempty"`
	SystemID     string `json:"systemID,omitempty"`
	// +kubebuilder:validation:Optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// +kubebuilder:validation:Optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`
}

// DeepCopyInto is an autogenerated deepcopy function, copying the receiver, writing into out. in must be non-nil.
func (in *BGClusterSpec) DeepCopyInto(out *BGClusterSpec) {
	*out = *in
	out.Image = in.Image.DeepCopy()
	out.Resources = in.Resources.DeepCopy()
	out.Postgresql = in.Postgresql.DeepCopy()
	out.Scheduling = in.Scheduling.DeepCopy()
	out.Backup = in.Backup.DeepCopy()
	out.RestoreDrill = in.RestoreDrill.DeepCopy()
	out.Restore = in.Restore.DeepCopy()
	out.Standby = in.Standby.DeepCopy()
	out.Extensions = copyExtensions(in.Extensions)
	out.Audit = in.Audit.DeepCopy()
	out.Pooler = in.Pooler.DeepCopy()
	out.Authentication = in.Authentication.DeepCopy()
	out.Credentials = in.Credentials.DeepCopy()
	out.Users = copyUsers(in.Users)
	out.TLS = in.TLS.DeepCopy()
	out.Vault = in.Vault.DeepCopy()
	out.NetworkPolicy = in.NetworkPolicy.DeepCopy()
}

// DeepCopy is an autogenerated deepcopy function, copying the receiver, creating a new BGClusterSpec.
func (in *BGClusterSpec) DeepCopy() *BGClusterSpec {
	if in == nil {
		return nil
	}
	out := new(BGClusterSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopy is a deepcopy function for ImageSpec
func (in *ImageSpec) DeepCopy() ImageSpec {
	out := *in
	if in.Command != nil {
		out.Command = make([]string, len(in.Command))
		copy(out.Command, in.Command)
	}
	return out
}

// +kubebuilder:object:root=true

// BGClusterList contains a list of BGCluster
type BGClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGCluster{}, &BGClusterList{})
}
