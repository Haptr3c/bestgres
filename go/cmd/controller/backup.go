package controller

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	backupPollInterval   = 10 * time.Second
	backupStatusInterval = time.Minute
	backupRetryDelay     = time.Minute
	backupMaxAttempts    = 3
	// Failed scheduled backups to keep for diagnosis
	backupFailedHistory = 3
	// pgBackRest annotation that ties a backup to its BGBackup
	backupUIDAnnotation = "bgbackup-uid"
)

// backupRunner takes backups while this pod is the primary.
type backupRunner struct {
	client.Client
	cluster     types.NamespacedName
	pod         string
	current     *bestgresv1.BGCluster // as read by the latest step
	stanzaReady bool
	// pgBackRest's configuration when the stanza was prepared. Another path or bucket needs a new one.
	stanzaConfig string
	retryAfter  time.Time
	nextStatus  time.Time

	// Replaced in tests
	pgbackrest func(args ...string) (string, error)
	archiver   func() (archiverStats, error)
	readLock   func(ctx context.Context, bgCluster *bestgresv1.BGCluster, key string) (*objectLock, error)
	readConfig func() string
	isPrimary  func() bool
}

func runBackupLoop(c client.Client, clusterName string) {
	r := &backupRunner{
		Client:     c,
		cluster:    types.NamespacedName{Name: clusterName, Namespace: namespace},
		pod:        podName,
		pgbackrest: runPgbackrest,
		archiver:   readArchiverStats,
		readLock:   readObjectLock,
		readConfig: readBackupConfig,
		isPrimary:  isPatroniPrimary,
	}
	for {
		if err := r.step(context.Background()); err != nil {
			log.Printf("Backup: %v", err)
		}
		time.Sleep(backupPollInterval)
	}
}

func (r *backupRunner) step(ctx context.Context) error {
	if !r.isPrimary() {
		// Another primary may change the repository before this pod is promoted again.
		r.stanzaReady = false
		return nil
	}
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, r.cluster, bgCluster); err != nil {
		return fmt.Errorf("reading the cluster: %w", err)
	}
	r.current = bgCluster
	if bgCluster.Spec.Backup == nil {
		r.stanzaReady = false
		return nil
	}

	config := r.readConfig()
	if !r.stanzaReady || config != r.stanzaConfig {
		r.stanzaReady = false
		// Does nothing if the stanza exists, and fails if it belongs to a different database.
		if err := r.prepareStanza(); err != nil {
			return r.updateStatus(ctx, bgCluster, fmt.Sprintf("cannot prepare the backup repository: %v", err))
		}
		r.stanzaReady, r.stanzaConfig = true, config
		r.nextStatus = time.Time{}
	}

	ran, err := r.runNextBackup(ctx)
	if err != nil {
		return err
	}
	if ran || !time.Now().Before(r.nextStatus) {
		r.nextStatus = time.Now().Add(backupStatusInterval)
		return r.updateStatus(ctx, bgCluster, "")
	}
	return nil
}

// readBackupConfig returns the mounted configuration, which Kubernetes updates a while after the
// operator does. pgBackRest itself reports it if it cannot be read.
func readBackupConfig() string {
	conf, _ := os.ReadFile(filepath.Join(pgbackrest.ConfigDir, pgbackrest.ConfigKey))
	return string(conf)
}

// prepareStanza prepares the repository for this database. After an upgrade to a new major version it
// continues the repository of the old one, but never that of any other database.
func (r *backupRunner) prepareStanza() error {
	_, createErr := r.pgbackrest("stanza-create")
	upgrade := r.current.Status.Upgrade
	if createErr == nil || upgrade == nil || upgrade.FromSystemID == "" {
		return createErr
	}
	info, err := r.info()
	if err != nil || len(info.Databases) == 0 || info.Databases[len(info.Databases)-1].SystemID.String() != upgrade.FromSystemID {
		return createErr
	}
	log.Printf("Preparing the backup repository for PostgreSQL %s", upgrade.ToVersion)
	_, err = r.pgbackrest("stanza-upgrade")
	return err
}

// runNextBackup runs the oldest unfinished backup, if there is one.
func (r *backupRunner) runNextBackup(ctx context.Context) (bool, error) {
	backups, err := r.listBackups(ctx)
	if err != nil {
		return false, err
	}
	for i := range backups {
		b := &backups[i]
		switch b.Status.Phase {
		case bestgresv1.BackupCompleted, bestgresv1.BackupFailed:
			continue
		case bestgresv1.BackupRunning:
			// This loop runs one backup at a time, so a backup still marked as running was
			// cut off by a restart or failover, unless only its last status update was lost.
			found, err := r.finishIfStored(ctx, b)
			if err != nil || found {
				return found, err
			}
			return false, r.finishFailed(ctx, b, "interrupted by a restart or failover")
		}
		if time.Now().Before(r.retryAfter) {
			return false, nil
		}
		return true, r.runBackup(ctx, b)
	}
	return false, nil
}

func (r *backupRunner) runBackup(ctx context.Context, b *bestgresv1.BGBackup) error {
	now := metav1.Now()
	err := r.patchBackup(ctx, b, func(s *bestgresv1.BGBackupStatus) {
		s.Phase = bestgresv1.BackupRunning
		s.Pod = r.pod
		s.Attempts++
		s.StartTime = &now
		s.Error = ""
	})
	if err != nil {
		return err
	}

	log.Printf("Starting %s backup %s", b.Spec.Type, b.Name)
	if err := r.backupAndReport(ctx, b); err != nil {
		return r.finishFailed(ctx, b, err.Error())
	}
	found, err := r.finishIfStored(ctx, b)
	if err == nil && !found {
		return r.finishFailed(ctx, b, "backup finished but is not in the repository")
	}
	return err
}

// backupAndReport takes the backup, and keeps the cluster status current while it runs,
// because a large backup takes hours.
func (r *backupRunner) backupAndReport(ctx context.Context, b *bestgresv1.BGBackup) error {
	done := make(chan error, 1)
	go func() {
		_, err := r.pgbackrest("--type="+pgbackrestType(b.Spec.Type),
			"--annotation="+backupUIDAnnotation+"="+string(b.UID), "backup")
		done <- err
	}()

	ticker := time.NewTicker(backupStatusInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ticker.C:
			bgCluster := &bestgresv1.BGCluster{}
			err := r.Get(ctx, r.cluster, bgCluster)
			if err == nil {
				err = r.updateStatus(ctx, bgCluster, "")
			}
			if err != nil {
				log.Printf("Backup: %v", err)
			}
		}
	}
}

// finishIfStored marks a backup as completed if the repository holds it.
func (r *backupRunner) finishIfStored(ctx context.Context, b *bestgresv1.BGBackup) (bool, error) {
	info, err := r.info()
	if err != nil {
		return false, err
	}
	for _, stored := range info.Backup {
		if stored.Annotation[backupUIDAnnotation] != string(b.UID) {
			continue
		}
		log.Printf("Backup %s completed as %s", b.Name, stored.Label)
		return true, r.patchBackup(ctx, b, func(s *bestgresv1.BGBackupStatus) {
			s.Phase = bestgresv1.BackupCompleted
			s.Label = stored.Label
			s.DatabaseBytes = stored.Info.Size
			s.RepositoryBytes = stored.Info.Repository.Delta
			s.CompletionTime = unixTime(stored.Timestamp.Stop)
		})
	}
	return false, nil
}

// finishFailed returns a backup to the queue, or gives up after backupMaxAttempts.
func (r *backupRunner) finishFailed(ctx context.Context, b *bestgresv1.BGBackup, reason string) error {
	log.Printf("Backup %s failed: %s", b.Name, reason)
	r.retryAfter = time.Now().Add(backupRetryDelay)
	now := metav1.Now()
	return r.patchBackup(ctx, b, func(s *bestgresv1.BGBackupStatus) {
		s.Error = reason
		s.Phase = bestgresv1.BackupPending
		if s.Attempts >= backupMaxAttempts {
			s.Phase = bestgresv1.BackupFailed
			s.CompletionTime = &now
		}
	})
}

func (r *backupRunner) patchBackup(ctx context.Context, b *bestgresv1.BGBackup, change func(*bestgresv1.BGBackupStatus)) error {
	before := b.DeepCopy()
	change(&b.Status)
	if err := r.Status().Patch(ctx, b, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("updating the status of backup %s: %w", b.Name, err)
	}
	return nil
}

// listBackups returns this cluster's backups in the repository, oldest first. The snapshotRunner takes
// care of snapshots.
func (r *backupRunner) listBackups(ctx context.Context) ([]bestgresv1.BGBackup, error) {
	return listBackups(ctx, r, r.current, false)
}

func listBackups(ctx context.Context, c client.Client, bgCluster *bestgresv1.BGCluster, snapshots bool) ([]bestgresv1.BGBackup, error) {
	list := &bestgresv1.BGBackupList{}
	if err := c.List(ctx, list, client.InNamespace(bgCluster.Namespace)); err != nil {
		return nil, fmt.Errorf("listing backups: %w", err)
	}
	var backups []bestgresv1.BGBackup
	for _, b := range list.Items {
		if (b.Spec.Type == bestgresv1.BackupSnapshot) == snapshots && b.BelongsTo(bgCluster) && b.DeletionTimestamp.IsZero() {
			backups = append(backups, b)
		}
	}
	sort.SliceStable(backups, func(i, j int) bool {
		return backups[i].CreationTimestamp.Before(&backups[j].CreationTimestamp)
	})
	return backups, nil
}

// updateStatus reports what the cluster can be restored to. A problem passed in takes the
// place of checking the repository.
func (r *backupRunner) updateStatus(ctx context.Context, bgCluster *bestgresv1.BGCluster, problem string) error {
	status := &bestgresv1.ClusterBackupStatus{Message: problem, Path: pgbackrest.RepositoryPath(bgCluster)}
	if old := bgCluster.Status.Backup; old != nil && problem != "" {
		status.EarliestRestoreTime = old.EarliestRestoreTime
		status.LastArchivedTime = old.LastArchivedTime
		status.LastBackup = old.LastBackup
		status.ObjectLock = old.ObjectLock
	}

	if problem == "" {
		stats, err := r.archiver()
		if err != nil {
			return fmt.Errorf("reading archiver statistics: %w", err)
		}
		status.Archiving = !stats.failing()
		status.LastArchivedTime = unixTime(stats.LastArchived)
		if stats.failing() {
			status.Message = "WAL is not reaching the repository, and will fill the data volume if this continues; the database log has the cause"
		}

		info, err := r.info()
		if err != nil {
			status.Message = fmt.Sprintf("cannot read the backup repository: %v", err)
		} else if n := len(info.Backup); n > 0 {
			status.EarliestRestoreTime = unixTime(info.Backup[0].Timestamp.Stop)
			status.LastBackup = info.Backup[n-1].Label
			status.ObjectLock = r.checkObjectLock(ctx, bgCluster, info.Backup[0].Label, status.LastBackup)
			if err := r.pruneScheduled(ctx, info); err != nil {
				log.Printf("Backup: %v", err)
			}
			if err := r.expireSnapshots(ctx, info); err != nil {
				log.Printf("Backup: %v", err)
			}
		} else {
			// pgBackRest does not call this an error, and archiving only fails at the next WAL
			// segment, which an idle database may not write for hours.
			lost, err := r.completedBefore(ctx)
			if err != nil {
				return err
			}
			if lost {
				status.Message = "there is no backup in the repository any more, so this cluster cannot be restored to any moment. " +
					"Someone may have deleted the backups, or the repository was changed and needs a new full backup"
			}
		}
	}

	if equality.Semantic.DeepEqual(status, bgCluster.Status.Backup) {
		return nil
	}
	before := bgCluster.DeepCopy()
	bgCluster.Status.Backup = status
	if bgCluster.Status.Nodes == nil {
		bgCluster.Status.Nodes = []string{}
	}
	if err := r.Status().Patch(ctx, bgCluster, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("updating the backup status: %w", err)
	}
	if problem != "" {
		return fmt.Errorf("%s", problem)
	}
	return nil
}

// completedBefore tells whether a backup of this cluster was ever completed.
func (r *backupRunner) completedBefore(ctx context.Context) (bool, error) {
	backups, err := r.listBackups(ctx)
	if err != nil {
		return false, err
	}
	for i := range backups {
		if backups[i].Status.Phase == bestgresv1.BackupCompleted {
			return true, nil
		}
	}
	return false, nil
}

// pruneScheduled deletes scheduled BGBackups whose backup has expired from the repository.
func (r *backupRunner) pruneScheduled(ctx context.Context, info *stanzaInfo) error {
	backups, err := r.listBackups(ctx)
	if err != nil {
		return err
	}
	stored := map[string]bool{}
	for _, b := range info.Backup {
		stored[b.Label] = true
	}
	failed := 0
	for i := len(backups) - 1; i >= 0; i-- {
		b := &backups[i]
		if b.Labels[bestgresv1.ScheduledBackupLabel] != "true" {
			continue
		}
		expired := false
		switch b.Status.Phase {
		case bestgresv1.BackupCompleted:
			expired = !stored[b.Status.Label]
		case bestgresv1.BackupFailed:
			failed++
			expired = failed > backupFailedHistory
		}
		// The operator creates a backup again if its schedule is recent and it is missing.
		if expired && time.Since(b.CreationTimestamp.Time) > 2*time.Hour {
			if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("removing expired backup %s: %w", b.Name, err)
			}
		}
	}
	return nil
}

func pgbackrestType(t bestgresv1.BackupType) string {
	switch t {
	case bestgresv1.BackupDifferential:
		return "diff"
	case bestgresv1.BackupIncremental:
		return "incr"
	default:
		return "full"
	}
}

func unixTime(seconds int64) *metav1.Time {
	if seconds == 0 {
		return nil
	}
	t := metav1.Unix(seconds, 0)
	return &t
}

// stanzaInfo is the part of "pgbackrest info --output=json" used here.
type stanzaInfo struct {
	Name    string        `json:"name"`
	Backup  []backupInfo  `json:"backup"`
	Archive []archiveInfo `json:"archive"`
	// One for each major version, the newest last
	Databases []struct {
		SystemID json.Number `json:"system-id"`
	} `json:"db"`
}

// archiveInfo has the first and last WAL segment in the repository. A new entry is added when the
// database is upgraded.
type archiveInfo struct {
	ID  string `json:"id"`
	Min string `json:"min"`
	Max string `json:"max"`
}

type backupInfo struct {
	Label      string            `json:"label"`
	Annotation map[string]string `json:"annotation"`
	Timestamp  struct {
		Stop int64 `json:"stop"`
	} `json:"timestamp"`
	Info struct {
		Size       int64 `json:"size"`
		Repository struct {
			Delta int64 `json:"delta"`
		} `json:"repository"`
	} `json:"info"`
}

func (r *backupRunner) info() (*stanzaInfo, error) {
	out, err := r.pgbackrest("--output=json", "--log-level-console=warn", "info")
	if err != nil {
		return nil, err
	}
	return parseInfo(out)
}

func parseInfo(out string) (*stanzaInfo, error) {
	var stanzas []stanzaInfo
	if err := json.Unmarshal([]byte(out), &stanzas); err != nil {
		return nil, fmt.Errorf("reading pgbackrest info: %w", err)
	}
	for i := range stanzas {
		if stanzas[i].Name == pgbackrest.Stanza {
			return &stanzas[i], nil
		}
	}
	return nil, fmt.Errorf("the repository is not set up for this cluster")
}

// runPgbackrest runs pgBackRest as the database user, logs what it prints, and returns its
// standard output.
func runPgbackrest(args ...string) (string, error) {
	return execPgbackrest(args[len(args)-1] != "info", args...)
}

// querySourceRepository reads the backup repository of the cluster that this one follows.
func querySourceRepository(args ...string) (string, error) {
	return execPgbackrest(false, append([]string{"--config=" + pgbackrest.RestoreConfigPath, "--log-level-console=warn"}, args...)...)
}

func execPgbackrest(verbose bool, args ...string) (string, error) {
	cmd := exec.Command("pgbackrest", append([]string{"--stanza=" + pgbackrest.Stanza}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if os.Geteuid() == 0 {
		credential, err := databaseUser()
		if err != nil {
			return "", err
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: credential}
	}
	command := args[len(args)-1]
	err := cmd.Run()
	if verbose || err != nil {
		log.Printf("pgbackrest %s:\n%s%s", command, stdout.String(), stderr.String())
	}
	if err != nil {
		return "", fmt.Errorf("pgbackrest %s: %w%s", command, err, errorLines(stdout.String()+stderr.String()))
	}
	return stdout.String(), nil
}

func databaseUser() (*syscall.Credential, error) {
	u, err := user.Lookup("postgres")
	if err != nil {
		return nil, fmt.Errorf("finding the database user: %w", err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, err
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, err
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

// errorLines picks the error out of pgBackRest's output, for use in a status message.
func errorLines(output string) string {
	const limit = 500
	if i := strings.Index(output, "ERROR: "); i >= 0 {
		output = output[i:]
	}
	output = strings.TrimSpace(output)
	if len(output) > limit {
		output = strings.ToValidUTF8(output[:limit], "") + "..."
	}
	if output == "" {
		return ""
	}
	return ": " + output
}

// archiverStats holds pg_stat_archiver's times in Unix seconds, or zero if there are none.
type archiverStats struct {
	LastArchived int64
	LastFailed   int64
}

func (s archiverStats) failing() bool {
	return s.LastFailed > s.LastArchived
}

func readArchiverStats() (archiverStats, error) {
	out, err := exec.Command("psql", "-U", "postgres", "-d", "postgres", "-AtXc",
		"SELECT coalesce(extract(epoch FROM last_archived_time), 0)::bigint, coalesce(extract(epoch FROM last_failed_time), 0)::bigint FROM pg_stat_archiver").Output()
	if err != nil {
		return archiverStats{}, err
	}
	stats := archiverStats{}
	_, err = fmt.Sscanf(strings.TrimSpace(string(out)), "%d|%d", &stats.LastArchived, &stats.LastFailed)
	return stats, err
}

// isPatroniPrimary asks Patroni whether this pod holds the leader lock.
func isPatroniPrimary() bool {
	return patroniAnswersOK("/primary")
}
