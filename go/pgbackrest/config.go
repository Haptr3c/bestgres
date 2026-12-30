// Package pgbackrest builds pgBackRest configuration and command lines. The operator and
// the in-pod controller share it so that both agree on paths and names.
package pgbackrest

import (
	"fmt"
	"net"
	"strings"

	bestgresv1 "bestgres/api/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Stanza is the same for every cluster, because each cluster has its own repository path.
	Stanza = "db"

	ConfigDir         = "/etc/pgbackrest"
	ConfigKey         = "pgbackrest.conf"
	CAKey             = "ca.crt"
	RestoreConfigKey  = "restore.conf"
	RestoreCAKey      = "restore-ca.crt"
	RestoreConfigPath = ConfigDir + "/" + RestoreConfigKey

	dataPath  = "/home/postgres/pgdata/pgroot/data"
	statePath = "/home/postgres/pgdata/pgbackrest"
	// standbyStatePath keeps WAL fetched from the source apart from the cluster's own archive. After
	// a promotion, both can have different segments with the same name.
	standbyStatePath = statePath + "/standby"
	// StandbyGateDir is where members of a sharded standby keep how far they may replay
	StandbyGateDir = standbyStatePath + "/gate"

	defaultFullBackups = 2
)

// Credentials holds the secret values a repository refers to.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	Passphrase      string
	CA              string
}

// SecretName is the generated Secret holding a cluster's pgBackRest configuration.
func SecretName(cluster string) string {
	return cluster + "-pgbackrest"
}

// RepositoryPath returns where a cluster's own backups are stored. The default includes the
// UID, because a cluster or shard that is deleted and created again under the same name is a
// different database, which cannot archive to the old one's path.
func RepositoryPath(bgCluster *bestgresv1.BGCluster) string {
	if path := bgCluster.Spec.Backup.Repository.Path; path != "" {
		return path
	}
	return "/" + bgCluster.Namespace + "/" + bgCluster.Name + "/" + string(bgCluster.UID)
}

// BackupConfig renders the configuration for archiving and backing up a cluster.
func BackupConfig(bgCluster *bestgresv1.BGCluster, creds Credentials) (string, error) {
	c := &config{}
	spec := bgCluster.Spec.Backup
	c.repository(spec.Repository, RepositoryPath(bgCluster), creds, CAKey)
	c.set("repo1-bundle", "y")
	c.set("repo1-block", "y")

	switch {
	case spec.Retention.Days != nil:
		c.set("repo1-retention-full-type", "time")
		c.set("repo1-retention-full", fmt.Sprint(*spec.Retention.Days))
	case spec.Retention.FullBackups != nil:
		c.set("repo1-retention-full", fmt.Sprint(*spec.Retention.FullBackups))
	default:
		c.set("repo1-retention-full", fmt.Sprint(defaultFullBackups))
	}

	c.set("process-max", fmt.Sprint(max(spec.ProcessMax, 1)))
	c.set("compress-type", "zst")
	c.set("start-fast", "y")
	c.set("archive-async", "y")
	c.common(statePath)
	return c.render()
}

// RestoreConfig renders the configuration for reading the source cluster's backups.
func RestoreConfig(spec *bestgresv1.RestoreSpec, creds Credentials) (string, error) {
	c := &config{}
	c.repository(spec.Repository, spec.Repository.Path, creds, RestoreCAKey)
	c.set("process-max", fmt.Sprint(max(spec.ProcessMax, 1)))
	c.common(statePath)
	return c.render()
}

// StandbyConfig renders the configuration with which a standby cluster reads its source's backups
// and WAL. It takes the place of the restore configuration, because a cluster has at most one of them.
func StandbyConfig(spec *bestgresv1.StandbySpec, creds Credentials) (string, error) {
	c := &config{}
	c.repository(spec.Repository, spec.Repository.Path, creds, RestoreCAKey)
	c.set("process-max", fmt.Sprint(max(spec.ProcessMax, 1)))
	// Fetches WAL ahead of time, so that a slow connection does not hold up replay
	c.set("archive-async", "y")
	c.common(standbyStatePath)
	conf, err := c.render()
	// Postgres asks for the next WAL segment every few seconds, and a missing one is normal
	return conf + "\n[global:archive-get]\nlog-level-console=warn\n", err
}

// StandbyCreateCommand restores the source's newest backup. Patroni runs it for every member of a
// standby cluster, and sets up recovery itself.
//
// Members of a sharded cluster start with connections between members blocked, as in RestoreCommand,
// and stay like that until they are promoted.
func StandbyCreateCommand(sharded bool) string {
	if sharded {
		return sourceCommand("--type=standby " + quoteArguments(citusFence) + " restore")
	}
	return sourceCommand("--type=none restore")
}

// StandbyArchiveGetCommand is the restore_command of a standby cluster. Members of a sharded cluster
// have to stop at restore points, see StandbyWALGet in the pod's controller.
func StandbyArchiveGetCommand(sharded bool) string {
	if sharded {
		return `/app/controller ` + StandbyWALGetArgument + ` %f "%p"`
	}
	return sourceCommand(`archive-get %f "%p"`)
}

// StandbyWALGetArgument makes the controller binary act as the restore_command of a sharded standby.
const StandbyWALGetArgument = "standby-wal-get"

func sourceCommand(command string) string {
	return "pgbackrest --config=" + RestoreConfigPath + " --stanza=" + Stanza + " " + command
}

// CitusFenceMarker is part of the connection settings of a member that is being restored
const CitusFenceMarker = "sslrootcert=/bestgres-restoring"

// citusFence blocks connections between members, by asking for a certificate that does not exist.
// It also stops them from passing on DDL, because setting passwords would fail on that block.
// Addresses that do not answer would take 30 seconds each, and Citus can hold locks meanwhile that
// removing them needs.
var citusFence = []string{
	"--recovery-option=citus.node_conninfo=sslmode=verify-ca " + CitusFenceMarker,
	"--recovery-option=citus.enable_ddl_propagation=off",
	"--recovery-option=citus.node_connection_timeout=1000",
}

// drillFence keeps a temporary copy of a database from doing the work of its source. These settings win
// over those that ALTER SYSTEM made in the source. A subscription that is active in the copy would take
// changes from the publisher that the source then never gets.
var drillFence = []string{
	"--archive-mode=off",
	"--recovery-option=max_logical_replication_workers=0",
	"--recovery-option=cron.launch_active_jobs=off",
}

// RestoreCommand is the command Patroni runs in place of initdb.
//
// A member of a sharded cluster comes back with the addresses and password of the source's
// members, which may still be running. Citus would connect to them in the background, for example
// to roll back transactions it does not know. So it starts with connections between members
// blocked. post_init.py in the database image removes the old addresses, and the controller in the
// pod lifts the block when Patroni is done.
func RestoreCommand(spec *bestgresv1.RestoreSpec, sharded, drill bool) string {
	if spec.Snapshot != nil {
		return "/app/controller " + SnapshotRestoreArgument
	}
	args := []string{"pgbackrest", "--config=" + RestoreConfigPath, "--stanza=" + Stanza}
	if sharded {
		args = append(args, citusFence...)
	}
	if drill {
		args = append(args, drillFence...)
	}
	if spec.BackupLabel != "" {
		args = append(args, "--set="+spec.BackupLabel)
	}
	args = append(args, repositoryTime(spec)...)
	switch {
	case spec.TargetTime != nil:
		args = append(args, "--type=time", "--target="+formatTime(spec.TargetTime))
	case spec.TargetName != "":
		args = append(args, "--type=name", "--target="+spec.TargetName)
	case spec.TargetLSN != "":
		args = append(args, "--type=lsn", "--target="+spec.TargetLSN)
	}
	if spec.TargetTime != nil || spec.TargetName != "" || spec.TargetLSN != "" {
		args = append(args, "--target-action=promote")
	}
	if spec.TargetTimeline != 0 {
		args = append(args, fmt.Sprintf("--target-timeline=%d", spec.TargetTimeline))
	}
	return quoteArguments(append(args, "restore"))
}

// SnapshotRestoreArgument makes the controller binary put the data of a volume snapshot in place, where
// pgBackRest would otherwise copy a backup to.
const SnapshotRestoreArgument = "restore-snapshot"

// RecoverySettings are the PostgreSQL settings with which a volume snapshot recovers. pgBackRest writes the
// same ones itself when it restores a backup.
func RecoverySettings(spec *bestgresv1.RestoreSpec, sharded bool) [][2]string {
	get := append([]string{"pgbackrest", "--config=" + RestoreConfigPath}, repositoryTime(spec)...)
	settings := [][2]string{
		{"restore_command", quoteArguments(append(get, "--stanza="+Stanza)) + ` archive-get %f "%p"`},
	}
	if sharded {
		for _, option := range citusFence {
			name, value, _ := strings.Cut(strings.TrimPrefix(option, "--recovery-option="), "=")
			settings = append(settings, [2]string{name, value})
		}
	}
	switch {
	case spec.TargetTime != nil:
		settings = append(settings, [2]string{"recovery_target_time", formatTime(spec.TargetTime)})
	case spec.TargetName != "":
		settings = append(settings, [2]string{"recovery_target_name", spec.TargetName})
	case spec.TargetLSN != "":
		settings = append(settings, [2]string{"recovery_target_lsn", spec.TargetLSN})
	}
	if spec.TargetTime != nil || spec.TargetName != "" || spec.TargetLSN != "" {
		settings = append(settings, [2]string{"recovery_target_action", "promote"})
	}
	timeline := "latest"
	if spec.TargetTimeline != 0 {
		timeline = fmt.Sprint(spec.TargetTimeline)
	}
	return append(settings, [2]string{"recovery_target_timeline", timeline})
}

// repositoryTime are the options to read the repository as it was before. pgBackRest wants the repository
// to be named with it, and passes both on to restore_command.
func repositoryTime(spec *bestgresv1.RestoreSpec) []string {
	if spec.RepositoryTime == nil {
		return nil
	}
	return []string{"--repo=1", "--repo-target-time=" + formatTime(spec.RepositoryTime)}
}

// quoteArguments joins arguments to a command. None of them has quotes itself.
func quoteArguments(args []string) string {
	quoted := []string{}
	for _, arg := range args {
		if strings.Contains(arg, " ") {
			arg = `"` + arg + `"`
		}
		quoted = append(quoted, arg)
	}
	return strings.Join(quoted, " ")
}

func formatTime(t *metav1.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05") + "+00"
}

// ArchivePushCommand is PostgreSQL's archive_command.
func ArchivePushCommand() string {
	return "pgbackrest --stanza=" + Stanza + ` archive-push "%p"`
}

// ArchiveGetCommand is the restore_command that lets a lagging replica catch up.
func ArchiveGetCommand() string {
	return "pgbackrest --stanza=" + Stanza + ` archive-get %f "%p"`
}

// S3Keys reads the credentials back from a rendered configuration. Both are empty when the instance
// role is used.
func S3Keys(conf string) (id, secret string) {
	for _, line := range strings.Split(conf, "\n") {
		if value, ok := strings.CutPrefix(line, "repo1-s3-key="); ok {
			id = value
		} else if value, ok := strings.CutPrefix(line, "repo1-s3-key-secret="); ok {
			secret = value
		}
	}
	return id, secret
}

// ManifestKey is the object that holds the manifest of a backup. It is written once.
func ManifestKey(repositoryPath, label string) string {
	return repositoryPath + "/backup/" + Stanza + "/" + label + "/backup.manifest"
}

type config struct {
	lines []string
	err   error
}

func (c *config) set(key, value string) {
	// A line break in a secret would otherwise add options of its own.
	if value == "" || strings.ContainsAny(value, "\r\n") || strings.TrimSpace(value) != value {
		if c.err == nil {
			c.err = fmt.Errorf("the value for %s is empty, or contains a line break or surrounding spaces", key)
		}
		return
	}
	c.lines = append(c.lines, key+"="+value)
}

func (c *config) repository(repo bestgresv1.BackupRepository, path string, creds Credentials, caKey string) {
	c.set("repo1-type", "s3")
	c.set("repo1-path", path)
	c.set("repo1-s3-bucket", repo.S3.Bucket)
	c.set("repo1-s3-region", repo.S3.Region)
	host, port, err := net.SplitHostPort(repo.S3.Endpoint)
	if err != nil {
		host, port = repo.S3.Endpoint, ""
	}
	c.set("repo1-s3-endpoint", host)
	if port != "" {
		c.set("repo1-storage-port", port)
	}
	if repo.S3.PathStyle {
		c.set("repo1-s3-uri-style", "path")
	}
	if repo.S3.CredentialsSecret != "" {
		c.set("repo1-s3-key", creds.AccessKeyID)
		c.set("repo1-s3-key-secret", creds.SecretAccessKey)
	} else {
		c.set("repo1-s3-key-type", "auto")
	}
	if repo.S3.KMSKeyID != "" {
		c.set("repo1-s3-kms-key-id", repo.S3.KMSKeyID)
	}
	if repo.S3.CASecret != "" {
		c.set("repo1-storage-ca-file", ConfigDir+"/"+caKey)
	}
	if repo.EncryptionSecret != "" {
		c.set("repo1-cipher-type", "aes-256-cbc")
		c.set("repo1-cipher-pass", creds.Passphrase)
	}
}

func (c *config) common(statePath string) {
	c.set("spool-path", statePath+"/spool")
	c.set("lock-path", statePath+"/lock")
	c.set("log-level-console", "info")
	c.set("log-level-file", "off")
}

func (c *config) render() (string, error) {
	if c.err != nil {
		return "", c.err
	}
	return "[global]\n" + strings.Join(c.lines, "\n") +
		"\n\n[" + Stanza + "]\npg1-path=" + dataPath + "\npg1-user=postgres\n", nil
}

const (
	// A WAL file name starts with the timeline, in hexadecimal
	WALTimelineLength = 8
	walNameLength     = 24
)

// WALArchived tells whether a WAL file is archived, given the name of the last file that was. WAL is
// archived in order, but the last file can also be a timeline history or a backup label.
func WALArchived(file, last string) (bool, error) {
	if len(last) < walNameLength {
		return false, nil
	}
	if last[:WALTimelineLength] < file[:WALTimelineLength] {
		// The file is from right after a failover, and the last one still from before it
		return false, nil
	}
	if last[:WALTimelineLength] > file[:WALTimelineLength] || strings.HasSuffix(last, ".partial") {
		// The old primary may have been lost before it archived the file
		return false, fmt.Errorf("there was a failover")
	}
	return last[:walNameLength] >= file[:walNameLength], nil
}
