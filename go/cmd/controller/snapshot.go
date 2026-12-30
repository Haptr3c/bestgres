package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	snapshotPollInterval = 2 * time.Second
	// snapshotTakeTimeout is how long the storage may take until later writes are not in the snapshot any
	// more. Postgres stays in backup mode until then, which makes it write more WAL.
	snapshotTakeTimeout = 30 * time.Minute
	// snapshotArchiveTimeout is how long the WAL may take to reach the repository
	snapshotArchiveTimeout = time.Hour
	// snapshotFile is on the volume while a snapshot is taken, and has its ID. So a volume made from the
	// snapshot has it too, and no other volume.
	snapshotFile = ".bestgres-snapshot"
)

// snapshotRunner puts Postgres in backup mode while the operator takes a VolumeSnapshot of the data, as
// long as this pod is the primary. It runs next to the backupRunner, because a full backup of a large
// database can take days.
type snapshotRunner struct {
	client.Client
	cluster    types.NamespacedName
	pod        string
	file       string
	retryAfter time.Time

	// Replaced in tests
	isPrimary    func() bool
	begin        func(ctx context.Context, name string) (backupSession, error)
	lastArchived func(ctx context.Context, wanted string) (string, error)
	sleep        func(time.Duration)
	now          func() time.Time
}

func runSnapshotLoop(c client.Client, clusterName string) {
	r := &snapshotRunner{
		Client:       c,
		cluster:      types.NamespacedName{Name: clusterName, Namespace: namespace},
		pod:          podName,
		file:         filepath.Join(volumePath, snapshotFile),
		isPrimary:    isPatroniPrimary,
		begin:        beginBackup,
		lastArchived: lastArchivedWAL,
		sleep:        time.Sleep,
		now:          time.Now,
	}
	for {
		if err := r.step(context.Background()); err != nil {
			log.Printf("Snapshot: %v", err)
		}
		time.Sleep(backupPollInterval)
	}
}

func (r *snapshotRunner) step(ctx context.Context) error {
	if !r.isPrimary() {
		return nil
	}
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, r.cluster, bgCluster); err != nil {
		return fmt.Errorf("reading the cluster: %w", err)
	}
	if bgCluster.Spec.Backup == nil {
		return nil
	}
	backups, err := listBackups(ctx, r, bgCluster, true)
	if err != nil {
		return err
	}
	for i := range backups {
		b := &backups[i]
		switch b.Status.Phase {
		case bestgresv1.BackupCompleted, bestgresv1.BackupFailed, bestgresv1.BackupExpired:
			continue
		case bestgresv1.BackupRunning:
			if b.Status.Snapshot != nil && b.Status.Snapshot.Step == bestgresv1.SnapshotArchived {
				continue // The operator waits for the storage
			}
			// This loop does one at a time, so it was cut off
			return r.fail(ctx, b, errors.New("interrupted by a restart or failover"))
		}
		if r.now().Before(r.retryAfter) {
			return nil
		}
		if bgCluster.Spec.Backup.Snapshots == nil {
			return r.patch(ctx, b, func(s *bestgresv1.BGBackupStatus) {
				now := metav1.Now()
				s.Phase, s.Error = bestgresv1.BackupFailed, "snapshots need spec.backup.snapshots in the BGCluster"
				s.StartTime, s.CompletionTime = &now, &now
			})
		}
		if status := bgCluster.Status.Backup; status == nil || !status.Archiving {
			const waiting = "waiting until WAL reaches the repository, because a snapshot cannot be restored without it"
			if b.Status.Error == waiting {
				return nil
			}
			return r.patch(ctx, b, func(s *bestgresv1.BGBackupStatus) { s.Phase, s.Error = bestgresv1.BackupPending, waiting })
		}
		return r.run(ctx, b)
	}
	return nil
}

func (r *snapshotRunner) run(ctx context.Context, b *bestgresv1.BGBackup) error {
	if err := r.patch(ctx, b, func(s *bestgresv1.BGBackupStatus) {
		now := metav1.Now()
		s.Phase, s.Pod, s.StartTime, s.Error, s.Snapshot = bestgresv1.BackupRunning, r.pod, &now, "", nil
		s.Attempts++
	}); err != nil {
		return err
	}
	log.Printf("Starting snapshot %s", b.Name)
	if err := r.take(ctx, b); err != nil {
		return r.fail(ctx, b, err)
	}
	log.Printf("Snapshot %s was taken, and its WAL is in the repository", b.Name)
	return nil
}

// take has the snapshot taken. The order matters: the file and the start of the backup mode come before
// the request, and the backup mode ends after the snapshot was taken.
func (r *snapshotRunner) take(ctx context.Context, b *bestgresv1.BGBackup) error {
	attempt := b.Status.Attempts
	if err := writeDurably(r.file, b.SnapshotID()); err != nil {
		return err
	}
	defer func() {
		if err := removeDurably(r.file); err != nil {
			log.Printf("Snapshot: %v", err)
		}
	}()
	session, err := r.begin(ctx, b.Name)
	if err != nil {
		return fmt.Errorf("starting the backup mode: %w", err)
	}
	defer session.Close()

	if err := r.patch(ctx, b, func(s *bestgresv1.BGBackupStatus) {
		s.Snapshot = &bestgresv1.SnapshotStatus{Step: bestgresv1.SnapshotRequested}
	}); err != nil {
		return err
	}
	for start := r.now(); ; r.sleep(snapshotPollInterval) {
		current := &bestgresv1.BGBackup{}
		err := r.Get(ctx, client.ObjectKeyFromObject(b), current)
		switch {
		case client.IgnoreNotFound(err) == nil && err != nil:
			return errors.New("the BGBackup was deleted")
		case err != nil:
			log.Printf("Snapshot: %v", err) // The API server may be back in time
		case current.UID != b.UID || current.Status.Attempts != attempt || current.Status.Pod != r.pod ||
			current.Status.Phase != bestgresv1.BackupRunning || current.Status.Snapshot == nil:
			return errors.New("another pod took over")
		default:
			*b = *current
		}
		if b.Status.Snapshot.Step == bestgresv1.SnapshotTaken {
			break
		}
		if b.Status.Snapshot.Step == bestgresv1.SnapshotRefused {
			return errors.New(b.Status.Snapshot.Message)
		}
		if r.now().Sub(start) > snapshotTakeTimeout {
			return fmt.Errorf("the storage did not take the snapshot in time: %s", b.Status.Snapshot.Message)
		}
	}

	end, err := session.End(ctx)
	if err != nil {
		return fmt.Errorf("ending the backup mode: %w", err)
	}
	match := startWALPattern.FindStringSubmatch(end.LabelFile)
	if match == nil {
		return fmt.Errorf("unexpected backup label %q", end.LabelFile)
	}
	if err := r.waitForArchive(ctx, end.WAL); err != nil {
		return err
	}
	return r.patch(ctx, b, func(s *bestgresv1.BGBackupStatus) {
		s.Snapshot.Step, s.Snapshot.Message = bestgresv1.SnapshotArchived, ""
		s.Snapshot.LabelFile, s.Snapshot.StartWAL = end.LabelFile, match[1]
	})
}

var startWALPattern = regexp.MustCompile(`^START WAL LOCATION: [0-9A-F]+/[0-9A-F]+ \(file ([0-9A-F]{24})\)\n`)

// lastArchivedWAL returns the wanted file if it is archived, and otherwise the last one that was. The end of
// a backup also archives a small file named after its first WAL file, so on an idle database the last one
// can stay behind the wanted one. Postgres removes its note about the wanted one after a while.
func lastArchivedWAL(ctx context.Context, wanted string) (string, error) {
	return queryPsql(ctx, "postgres", "SELECT CASE WHEN EXISTS (SELECT FROM pg_ls_archive_statusdir() WHERE name = "+quoteLiteral(wanted+".done")+
		") THEN "+quoteLiteral(wanted)+" ELSE (SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver) END")
}

// waitForArchive waits for the last WAL file that Postgres needs to make the snapshot consistent
func (r *snapshotRunner) waitForArchive(ctx context.Context, file string) error {
	for start := r.now(); ; r.sleep(snapshotPollInterval) {
		last, err := r.lastArchived(ctx, file)
		if err != nil {
			return fmt.Errorf("reading the archiving status: %w", err)
		}
		if done, err := pgbackrest.WALArchived(file, strings.TrimSpace(last)); err != nil || done {
			return err
		}
		if r.now().Sub(start) > snapshotArchiveTimeout {
			return errors.New("the WAL did not reach the repository in time")
		}
	}
}

// fail returns a snapshot to the queue, or gives up after backupMaxAttempts. The operator deletes the
// VolumeSnapshot.
func (r *snapshotRunner) fail(ctx context.Context, b *bestgresv1.BGBackup, reason error) error {
	log.Printf("Snapshot %s failed: %v", b.Name, reason)
	r.retryAfter = r.now().Add(backupRetryDelay)
	return client.IgnoreNotFound(r.patch(ctx, b, func(s *bestgresv1.BGBackupStatus) {
		s.Phase, s.Error, s.Snapshot = bestgresv1.BackupPending, reason.Error(), nil
		if s.Attempts >= backupMaxAttempts {
			now := metav1.Now()
			s.Phase, s.CompletionTime = bestgresv1.BackupFailed, &now
		}
	}))
}

// patch changes the status, but not if somebody else did meanwhile. The operator and a new primary
// change it too.
func (r *snapshotRunner) patch(ctx context.Context, b *bestgresv1.BGBackup, change func(*bestgresv1.BGBackupStatus)) error {
	before := b.DeepCopy()
	change(&b.Status)
	if err := r.Status().Patch(ctx, b, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("updating the status of backup %s: %w", b.Name, err)
	}
	return nil
}

// backupSession is a connection that keeps Postgres in backup mode. The mode ends without a result when
// the connection does.
type backupSession interface {
	End(ctx context.Context) (backupEnd, error)
	Close()
}

type backupEnd struct {
	// Content of the file backup_label for the restore
	LabelFile string `json:"label"`
	// The last WAL file that the restore needs at least
	WAL string `json:"wal"`
}

type psqlSession struct {
	cancel context.CancelFunc
	stdin  io.WriteCloser
	lines  chan string
	errors *strings.Builder
	ended  chan struct{}
}

func beginBackup(ctx context.Context, name string) (backupSession, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "psql", "-U", "postgres", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-XAtqf", "-")
	s := &psqlSession{cancel: cancel, lines: make(chan string), errors: &strings.Builder{}, ended: make(chan struct{})}
	cmd.Stderr = s.errors
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	s.stdin = stdin
	go func() {
		defer close(s.ended)
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			select {
			case s.lines <- scanner.Text():
			case <-ctx.Done():
			}
		}
		_ = cmd.Wait()
	}()
	answer, err := s.query(ctx, "SET idle_session_timeout = 0; SET statement_timeout = 0;\n"+
		// A replica that was the primary a moment ago would give a snapshot that depends on its new primary
		"SELECT CASE WHEN pg_is_in_recovery() THEN 'replica' ELSE pg_backup_start("+quoteLiteral(name)+", fast => true)::text END;\n")
	if err == nil && answer == "replica" {
		err = errors.New("this instance is not the primary any more")
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// query sends SQL that returns one line
func (s *psqlSession) query(ctx context.Context, sql string) (string, error) {
	if _, err := io.WriteString(s.stdin, sql); err != nil {
		return "", s.lost()
	}
	select {
	case line := <-s.lines:
		return line, nil
	case <-s.ended:
		return "", s.lost()
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (s *psqlSession) lost() error {
	<-s.ended
	if message := errorLine(s.errors.String()); message != "" {
		return errors.New(message)
	}
	return errors.New("the connection was lost")
}

func (s *psqlSession) End(ctx context.Context) (backupEnd, error) {
	end := backupEnd{}
	// Does not wait for the archive, because that would block without an end
	answer, err := s.query(ctx, "SELECT json_build_object('label', labelfile, 'wal', pg_walfile_name(lsn)) FROM pg_backup_stop(wait_for_archive => false);\n")
	if err != nil {
		return end, err
	}
	if err := json.Unmarshal([]byte(answer), &end); err != nil {
		return end, fmt.Errorf("unexpected answer %q: %w", answer, err)
	}
	return end, nil
}

func (s *psqlSession) Close() {
	s.cancel()
	<-s.ended
}

// expireSnapshots marks snapshots whose WAL is gone from the repository, and deletes the BGBackups of
// scheduled ones that are of no use any more. The operator deletes the VolumeSnapshots, and only for one
// reason: that there are enough newer ones. So someone who destroys the repository does not destroy them too.
func (r *backupRunner) expireSnapshots(ctx context.Context, info *stanzaInfo) error {
	backups, err := listBackups(ctx, r, r.current, true)
	if err != nil {
		return err
	}
	failed := 0
	for i := len(backups) - 1; i >= 0; i-- {
		b := &backups[i]
		if b.Status.Phase == bestgresv1.BackupCompleted && b.Status.Snapshot != nil && !info.hasWAL(b.Status.Snapshot.StartWAL) {
			if err := r.patchBackup(ctx, b, func(s *bestgresv1.BGBackupStatus) {
				s.Phase, s.Restore = bestgresv1.BackupExpired, nil
				s.Snapshot.Message = "the repository no longer has the WAL that it needs. spec.backup.retention sets how long it stays"
			}); err != nil {
				return err
			}
			continue
		}
		useless := b.Status.Phase == bestgresv1.BackupExpired
		if b.Status.Phase == bestgresv1.BackupFailed {
			failed++
			useless = failed > backupFailedHistory
		}
		if useless && b.Labels[bestgresv1.ScheduledBackupLabel] == "true" && time.Since(b.CreationTimestamp.Time) > 2*time.Hour {
			if err := r.Delete(ctx, b); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("removing expired backup %s: %w", b.Name, err)
			}
		}
	}
	return nil
}

// hasWAL tells whether the repository can still have a WAL file. Without any WAL there is another problem,
// which the status of the cluster shows.
func (s *stanzaInfo) hasWAL(file string) bool {
	some := false
	for _, archive := range s.Archive {
		if archive.Min == "" {
			continue
		}
		some = true
		if archive.Min <= file && file <= archive.Max {
			return true
		}
	}
	return !some
}
