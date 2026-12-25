//go:generate controller-gen object paths="."

package v1

import (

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
	// Continuous backup to object storage
	// +kubebuilder:validation:Optional
	Backup *BackupSpec `json:"backup,omitempty"`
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
	// Connection pooling with PgBouncer, at the Service <name>-pooler. Removing this removes the pooler.
	// +kubebuilder:validation:Optional
	Pooler *PoolerSpec `json:"pooler,omitempty"`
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
	// of the operator, so an operator upgrade can also update the database image.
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
	// ClusterDegraded means that the database works, but instances or poolers are missing
	ClusterDegraded ClusterPhase = "Degraded"
	// ClusterUnavailable means that there is no primary, so nothing can be written
	ClusterUnavailable ClusterPhase = "Unavailable"
	// ClusterStopped means that no instances are wanted
	ClusterStopped ClusterPhase = "Stopped"
	// ClusterError means that the operator cannot apply the specification
	ClusterError ClusterPhase = "Error"
)

// Condition types of BGCluster and BGShardedCluster
const (
	// ConditionReady is true when everything in the specification is up and running
	ConditionReady = "Ready"
	// ConditionAvailable is true while the database accepts writes
	ConditionAvailable = "Available"
	// ConditionBootstrapped tells whether spec.bootstrapSQL succeeded. It runs only once, so this
	// stays false after a failure. Only set for clusters that have bootstrap SQL.
	ConditionBootstrapped = "Bootstrapped"
)

// BGClusterStatus defines the observed state of BGCluster
// +kubebuilder:object:generate=true
type BGClusterStatus struct {
	// Creating, Ready, Updating, Degraded, Unavailable, Stopped or Error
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

	Nodes []string `json:"nodes"`
	// Number of instances that are ready to serve connections
	// +kubebuilder:validation:Optional
	ReadyInstances int32 `json:"readyInstances"`
	// Number of PgBouncer pods that are ready
	// +kubebuilder:validation:Optional
	ReadyPoolers int32 `json:"readyPoolers,omitempty"`
	// +kubebuilder:validation:Optional
	Backup *ClusterBackupStatus `json:"backup,omitempty"`
	// +kubebuilder:validation:Optional
	Standby *StandbyStatus `json:"standby,omitempty"`
	// State of each entry of spec.extensions. In a sharded cluster, the coordinator has it.
	// +kubebuilder:validation:Optional
	Extensions []ExtensionStatus `json:"extensions,omitempty"`
}

// DeepCopyInto is an autogenerated deepcopy function, copying the receiver, writing into out. in must be non-nil.
func (in *BGClusterSpec) DeepCopyInto(out *BGClusterSpec) {
	*out = *in
	out.Image = in.Image.DeepCopy()
	out.Backup = in.Backup.DeepCopy()
	out.Restore = in.Restore.DeepCopy()
	out.Standby = in.Standby.DeepCopy()
	out.Extensions = copyExtensions(in.Extensions)
	out.Pooler = in.Pooler.DeepCopy()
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