package v1

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BackupSpec turns on continuous WAL archiving and base backups for a cluster.
// +kubebuilder:validation:XValidation:rule="!has(self.objectLock) || !has(self.retention) || !has(self.retention.days) || self.objectLock.days > self.retention.days",message="objectLock.days must be more than retention.days, or backups are unlocked while they are still needed"
// +kubebuilder:object:generate=true
type BackupSpec struct {
	// Where backups and archived WAL are stored
	// +kubebuilder:validation:Required
	Repository BackupRepository `json:"repository"`
	// When to take backups. A first full backup is always taken as soon as the
	// cluster is up, because archived WAL cannot be restored without one.
	// +kubebuilder:validation:Optional
	Schedules []BackupSchedule `json:"schedules,omitempty"`
	// Also allow backups of the type snapshot, which are snapshots of the data volume. They take seconds
	// for a database of any size, and so does making a volume from one. They need the archived WAL in the
	// repository, and a storage driver that supports VolumeSnapshots.
	// +kubebuilder:validation:Optional
	Snapshots *SnapshotSettings `json:"snapshots,omitempty"`
	// How long to keep backups, and the WAL needed to restore them
	// +kubebuilder:default={}
	Retention BackupRetention `json:"retention,omitempty"`
	// Check that the bucket protects backups with S3 Object Lock, and report it in
	// status.backup.objectLock. This does not change the bucket, whose default retention does the locking.
	// +kubebuilder:validation:Optional
	ObjectLock *BackupObjectLock `json:"objectLock,omitempty"`
	// Number of processes used to compress and transfer files
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=999
	// +kubebuilder:default=2
	ProcessMax int32 `json:"processMax,omitempty"`
}

// SnapshotSettings are for backups of the type snapshot. All fields have defaults, so {} is enough.
// +kubebuilder:object:generate=true
type SnapshotSettings struct {
	// The VolumeSnapshotClass. Defaults to the default class of the storage driver. With the deletion
	// policy Retain, snapshots stay in the storage when their namespace is deleted.
	// +kubebuilder:validation:Optional
	ClassName string `json:"className,omitempty"`
	// Number of completed snapshots to keep. Older ones are deleted, including those that you asked for
	// with a BGBackup.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=3
	Keep int32 `json:"keep,omitempty"`
}

// ObjectLockMode is who can remove a lock. In governance mode, users with a special permission can.
// In compliance mode, nobody can.
// +kubebuilder:validation:Enum=compliance;governance
type ObjectLockMode string

const (
	ObjectLockCompliance ObjectLockMode = "compliance"
	ObjectLockGovernance ObjectLockMode = "governance"
)

// BackupObjectLock is the protection that backups are expected to have.
// +kubebuilder:object:generate=true
type BackupObjectLock struct {
	// How many days new files must be locked for. A backup is needed for longer than
	// retention.days, so add the days between two full backups and a few more.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=36500
	Days int32 `json:"days"`
	// The weakest mode to accept
	// +kubebuilder:default=compliance
	Mode ObjectLockMode `json:"mode,omitempty"`
}

// BackupRepository locates one cluster's backups in object storage.
// +kubebuilder:object:generate=true
type BackupRepository struct {
	// +kubebuilder:validation:Required
	S3 S3Repository `json:"s3"`
	// Path of this cluster's backups inside the bucket. Every cluster needs its own.
	// Defaults to /<namespace>/<cluster name>/<cluster UID>, which status.backup.path shows.
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._-]+)+$`
	// +kubebuilder:validation:Optional
	Path string `json:"path,omitempty"`
	// Secret whose "passphrase" key encrypts the repository (AES-256). It cannot be
	// changed later, and backups cannot be read if it is lost.
	// +kubebuilder:validation:Optional
	EncryptionSecret string `json:"encryptionSecret,omitempty"`
}

// S3Repository describes a bucket on S3 or a compatible service.
// +kubebuilder:object:generate=true
type S3Repository struct {
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9.-]+$`
	Bucket string `json:"bucket"`
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9-]+$`
	Region string `json:"region"`
	// Host name, with an optional port. The service must use TLS.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9.-]+(:[0-9]+)?$`
	Endpoint string `json:"endpoint"`
	// Put the bucket in the path instead of the host name, as most self-hosted services need
	// +kubebuilder:validation:Optional
	PathStyle bool `json:"pathStyle,omitempty"`
	// Secret with the keys "access-key-id" and "secret-access-key".
	// Leave out to use the credentials of the node's instance role.
	// +kubebuilder:validation:Optional
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
	// Secret whose "ca.crt" key is trusted for the endpoint's certificate
	// +kubebuilder:validation:Optional
	CASecret string `json:"caSecret,omitempty"`
	// ID, ARN or alias of the KMS key that the service encrypts new files with. Reading needs
	// permission to use the key, but not this setting.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9:/_-]+$`
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Optional
	KMSKeyID string `json:"kmsKeyId,omitempty"`
}

// BackupType is how much of the database a backup copies to the repository. A snapshot copies nothing
// there, and stays with the storage provider of the volume.
// +kubebuilder:validation:Enum=full;differential;incremental;snapshot
type BackupType string

const (
	BackupFull         BackupType = "full"
	BackupDifferential BackupType = "differential"
	BackupIncremental  BackupType = "incremental"
	BackupSnapshot     BackupType = "snapshot"
)

// BackupSchedule takes one type of backup on a cron schedule.
// +kubebuilder:object:generate=true
type BackupSchedule struct {
	// Five-field cron expression, in UTC
	// +kubebuilder:validation:MinLength=1
	Cron string `json:"cron"`
	// +kubebuilder:default=full
	Type BackupType `json:"type,omitempty"`
}

// BackupRetention sets how long full backups are kept. Differential and incremental
// backups go when the full backup they depend on does.
// +kubebuilder:validation:XValidation:rule="!(has(self.fullBackups) && has(self.days))",message="set fullBackups or days, not both"
// +kubebuilder:object:generate=true
type BackupRetention struct {
	// Number of full backups to keep. Defaults to 2 when days is not set.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Optional
	FullBackups *int32 `json:"fullBackups,omitempty"`
	// Keep enough backups to restore to any moment in this many days
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Optional
	Days *int32 `json:"days,omitempty"`
}

// RestoreSpec creates a cluster from another cluster's backups. It is only read when the
// cluster is first created, and never changes the source backups.
// +kubebuilder:validation:XValidation:rule="has(self.repository.path)",message="repository.path is required, and is the path of the source cluster's backups"
// +kubebuilder:validation:XValidation:rule="[has(self.targetTime), has(self.targetName), has(self.targetLSN)].filter(x, x).size() <= 1",message="set at most one of targetTime, targetName and targetLSN"
// +kubebuilder:validation:XValidation:rule="!has(self.snapshot) || !has(self.backupLabel)",message="set snapshot or backupLabel, not both"
// +kubebuilder:object:generate=true
type RestoreSpec struct {
	// The source cluster's backups
	// +kubebuilder:validation:Required
	Repository BackupRepository `json:"repository"`
	// Restore to this moment
	// +kubebuilder:validation:Optional
	TargetTime *metav1.Time `json:"targetTime,omitempty"`
	// Restore to a named restore point. Set backupLabel too if a backup was taken after it.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._:-]+$`
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Optional
	TargetName string `json:"targetName,omitempty"`
	// Restore to a WAL position
	// +kubebuilder:validation:Pattern=`^[0-9A-Fa-f]+/[0-9A-Fa-f]+$`
	// +kubebuilder:validation:Optional
	TargetLSN string `json:"targetLSN,omitempty"`
	// Read the repository as it was at this moment, to restore after stored backups were deleted or
	// overwritten. Needs a bucket with versioning, and permission to list and read old versions.
	// +kubebuilder:validation:Optional
	RepositoryTime *metav1.Time `json:"repositoryTime,omitempty"`
	// Follow this timeline instead of the newest one. Every failover starts a new timeline.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Optional
	TargetTimeline int64 `json:"targetTimeline,omitempty"`
	// Start from this backup instead of letting pgBackRest choose
	// +kubebuilder:validation:Pattern=`^[0-9]{8}-[0-9]{6}F(_[0-9]{8}-[0-9]{6}[DI])?$`
	// +kubebuilder:validation:Optional
	BackupLabel string `json:"backupLabel,omitempty"`
	// Start from this snapshot of the source's volume instead of a backup in the repository, which then
	// only provides the WAL. Copy it from status.restore of a BGBackup of the type snapshot.
	// +kubebuilder:validation:Optional
	Snapshot *SnapshotSource `json:"snapshot,omitempty"`
	// Number of processes used to fetch files
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=999
	// +kubebuilder:default=4
	ProcessMax int32 `json:"processMax,omitempty"`
}

// SnapshotSource is a snapshot of a data volume, with what PostgreSQL needs to start from it.
// +kubebuilder:object:generate=true
type SnapshotSource struct {
	// Name of the VolumeSnapshot, in the namespace of the new cluster
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// Identifies the snapshot. The volume has it too, so that no other data is taken for it
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	ID string `json:"id"`
	// Content of the file backup_label, which tells PostgreSQL where to start with the WAL
	// +kubebuilder:validation:Pattern=`^START WAL LOCATION: `
	// +kubebuilder:validation:MaxLength=2000
	LabelFile string `json:"labelFile"`
}

// ClusterBackupStatus reports whether a cluster can be restored, and to when.
// +kubebuilder:object:generate=true
type ClusterBackupStatus struct {
	// Whether WAL is reaching the repository
	Archiving bool `json:"archiving"`
	// Path of the backups in the bucket, for use in restore.repository.path
	Path string `json:"path,omitempty"`
	// Why archiving or backups are not working
	Message string `json:"message,omitempty"`
	// Earliest moment the cluster can be restored to
	EarliestRestoreTime *metav1.Time `json:"earliestRestoreTime,omitempty"`
	// When WAL last reached the repository
	LastArchivedTime *metav1.Time `json:"lastArchivedTime,omitempty"`
	// Label of the newest backup
	LastBackup string `json:"lastBackup,omitempty"`
	// How the bucket protects the backups. Only with spec.backup.objectLock, once there is a backup.
	ObjectLock *ObjectLockStatus `json:"objectLock,omitempty"`
}

// ObjectLockStatus is what the storage service says about the locks on stored backups.
// +kubebuilder:object:generate=true
type ObjectLockStatus struct {
	// Whether the newest backup is locked as spec.backup.objectLock asks, and the oldest one is still locked
	Locked bool `json:"locked"`
	// Lock mode of the newest backup
	Mode ObjectLockMode `json:"mode,omitempty"`
	// Until when the newest backup is locked
	LockedUntil *metav1.Time `json:"lockedUntil,omitempty"`
	// Why the backups do not count as locked
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:path=bgbackups,scope=Namespaced,shortName=bgbak
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=`.spec.bgCluster`
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Label",type=string,JSONPath=`.status.label`
// +kubebuilder:printcolumn:name="Completed",type=date,JSONPath=`.status.completionTime`
// +groupName=bestgres.io

// BGBackup is one backup of a BGCluster. Creating it takes the backup. Deleting it does not
// delete the backup from the repository, which only the retention settings do.
type BGBackup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BGBackupSpec   `json:"spec,omitempty"`
	Status BGBackupStatus `json:"status,omitempty"`
}

// BelongsTo tells whether this is a backup of the given cluster, and not of a deleted one that
// had the same name.
func (in *BGBackup) BelongsTo(bgCluster *BGCluster) bool {
	return in.Namespace == bgCluster.Namespace && in.Spec.BGCluster == bgCluster.Name &&
		(in.Status.StartTime == nil || !in.Status.StartTime.Before(&bgCluster.CreationTimestamp))
}

// SnapshotID identifies the snapshot that the latest attempt takes.
func (in *BGBackup) SnapshotID() string {
	return fmt.Sprintf("%s-%d", in.UID, in.Status.Attempts)
}

// BGBackupSpec defines the backup to take
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a backup cannot be changed after it is created"
// +kubebuilder:object:generate=true
type BGBackupSpec struct {
	// Name of the BGCluster to back up
	// +kubebuilder:validation:MinLength=1
	BGCluster string `json:"bgCluster"`
	// +kubebuilder:default=full
	Type BackupType `json:"type,omitempty"`
}

// BackupPhase is the state of a BGBackup. An empty phase means it is waiting to start.
type BackupPhase string

const (
	BackupPending   BackupPhase = "Pending"
	BackupRunning   BackupPhase = "Running"
	BackupCompleted BackupPhase = "Completed"
	BackupFailed    BackupPhase = "Failed"
	// BackupExpired means that a snapshot was deleted, or that the repository no longer has the WAL that
	// it needs. Other backups that expire stay Completed.
	BackupExpired BackupPhase = "Expired"
)

// BGBackupStatus defines the observed state of BGBackup
// +kubebuilder:object:generate=true
type BGBackupStatus struct {
	Phase BackupPhase `json:"phase,omitempty"`
	// Pod that ran the latest attempt
	Pod string `json:"pod,omitempty"`
	// Number of attempts started
	Attempts int32 `json:"attempts,omitempty"`
	// pgBackRest's name for the backup, for use in restore.backupLabel
	Label string `json:"label,omitempty"`
	// Size of the database
	DatabaseBytes int64 `json:"databaseBytes,omitempty"`
	// Bytes this backup added to the repository
	RepositoryBytes int64        `json:"repositoryBytes,omitempty"`
	StartTime       *metav1.Time `json:"startTime,omitempty"`
	CompletionTime  *metav1.Time `json:"completionTime,omitempty"`
	// Why the latest attempt failed
	Error string `json:"error,omitempty"`
	// Progress of a backup of the type snapshot
	Snapshot *SnapshotStatus `json:"snapshot,omitempty"`
	// Use this as spec.restore of a new BGCluster, with a target if you want one. Only for snapshots.
	Restore *RestoreSpec `json:"restore,omitempty"`
}

// SnapshotStep is how far a snapshot is. The pod of the primary and the operator take turns.
type SnapshotStep string

const (
	// SnapshotRequested means that Postgres is in backup mode, so the operator can take the snapshot
	SnapshotRequested SnapshotStep = "Requested"
	// SnapshotTaken means that later writes are not in the snapshot, so Postgres can leave backup mode
	SnapshotTaken SnapshotStep = "Taken"
	// SnapshotArchived means that the WAL it needs is in the repository. The storage may still copy data.
	SnapshotArchived SnapshotStep = "Archived"
	// SnapshotRefused means that the operator cannot take it
	SnapshotRefused SnapshotStep = "Refused"
)

// SnapshotStatus defines the observed state of a snapshot
// +kubebuilder:object:generate=true
type SnapshotStatus struct {
	Step SnapshotStep `json:"step"`
	// Name of the VolumeSnapshot
	Name string `json:"name,omitempty"`
	// What it is waiting for, or why it was refused
	Message string `json:"message,omitempty"`
	// When it was taken
	Time *metav1.Time `json:"time,omitempty"`
	// Content of the file backup_label
	LabelFile string `json:"labelFile,omitempty"`
	// First WAL file that a restore needs
	StartWAL string `json:"startWAL,omitempty"`
}

// +kubebuilder:object:root=true

// BGBackupList contains a list of BGBackup
type BGBackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGBackup `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BGBackup{}, &BGBackupList{})
}

// ScheduledBackupLabel marks BGBackups the operator created. They are removed once the
// repository no longer holds the backup.
const ScheduledBackupLabel = "bgbackup.bestgres.io/scheduled"

