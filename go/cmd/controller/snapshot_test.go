package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testLabelFile = "START WAL LOCATION: 0/6000028 (file 000000010000000000000006)\nCHECKPOINT LOCATION: 0/6000080\n"

// snapshotTest plays Postgres, the operator and the storage, and writes down the order of events
type snapshotTest struct {
	*snapshotRunner
	t      *testing.T
	events []string
	clock  time.Time
	// answer is what the operator does when it is asked for a snapshot
	answer   func(status *bestgresv1.BGBackupStatus)
	beginErr error
	endErr   error
}

func (s *snapshotTest) End(context.Context) (backupEnd, error) {
	s.events = append(s.events, "end")
	return backupEnd{LabelFile: testLabelFile, WAL: testWAL}, s.endErr
}

func (s *snapshotTest) Close() {}

func newSnapshotTest(t *testing.T, change func(*bestgresv1.BGCluster), backups ...client.Object) *snapshotTest {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "ns"},
		Spec:       bestgresv1.BGClusterSpec{Backup: &bestgresv1.BackupSpec{Snapshots: &bestgresv1.SnapshotSettings{Keep: 3}}},
		Status:     bestgresv1.BGClusterStatus{Backup: &bestgresv1.ClusterBackupStatus{Archiving: true}},
	}
	if change != nil {
		change(cluster)
	}
	s := &snapshotTest{t: t, clock: time.Now(), answer: func(status *bestgresv1.BGBackupStatus) {
		status.Snapshot.Step = bestgresv1.SnapshotTaken
	}}
	s.snapshotRunner = &snapshotRunner{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(backups, cluster)...).
			WithStatusSubresource(&bestgresv1.BGBackup{}).Build(),
		cluster: types.NamespacedName{Name: "main", Namespace: "ns"}, pod: "main-0",
		file:      filepath.Join(t.TempDir(), snapshotFile),
		isPrimary: func() bool { return true },
		begin: func(context.Context, string) (backupSession, error) {
			if id, _ := os.ReadFile(s.file); len(id) == 0 {
				t.Error("the volume is not marked before the backup starts")
			}
			s.events = append(s.events, "begin")
			return s, s.beginErr
		},
		lastArchived: func(context.Context, string) (string, error) {
			s.events = append(s.events, "archive")
			return testWAL, nil
		},
		now: func() time.Time { return s.clock },
	}
	s.sleep = func(d time.Duration) {
		s.clock = s.clock.Add(d)
		b := s.backup("b")
		if b.Status.Snapshot != nil && b.Status.Snapshot.Step == bestgresv1.SnapshotRequested {
			before := b.Status.DeepCopy()
			if s.answer(&b.Status); b.Status.Snapshot == nil || *before.Snapshot != *b.Status.Snapshot || before.Attempts != b.Status.Attempts {
				s.events = append(s.events, "answer")
				if err := s.Status().Update(context.Background(), b); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return s
}

func (s *snapshotTest) backup(name string) *bestgresv1.BGBackup {
	s.t.Helper()
	b := &bestgresv1.BGBackup{}
	if err := s.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "ns"}, b); err != nil {
		s.t.Fatal(err)
	}
	return b
}

func newSnapshotBackup(name string, age time.Duration, status bestgresv1.BGBackupStatus) *bestgresv1.BGBackup {
	b := newBackup(name, age, status)
	b.Spec.Type = bestgresv1.BackupSnapshot
	return b
}

func TestSnapshotIsTakenInBackupMode(t *testing.T) {
	s := newSnapshotTest(t, nil, newSnapshotBackup("b", 0, bestgresv1.BGBackupStatus{}))
	if err := s.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(s.events, " "); got != "begin answer end archive" {
		t.Errorf("order: %s", got)
	}
	status := s.backup("b").Status
	if status.Phase != bestgresv1.BackupRunning || status.Pod != "main-0" || status.Snapshot.Step != bestgresv1.SnapshotArchived ||
		status.Snapshot.LabelFile != testLabelFile || status.Snapshot.StartWAL != "000000010000000000000006" {
		t.Errorf("status: %+v %+v", status, status.Snapshot)
	}
	if left, _ := exists(s.file); left {
		t.Error("the mark is still on the volume")
	}
	// From here on, only the operator has something to do
	if err := s.step(context.Background()); err != nil || s.backup("b").Status.Phase != bestgresv1.BackupRunning {
		t.Errorf("the finished part was not left alone: %v", err)
	}
}

func TestSnapshotFailures(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*snapshotTest)
		want    string
	}{
		"refused": {func(s *snapshotTest) {
			s.answer = func(status *bestgresv1.BGBackupStatus) {
				status.Snapshot.Step, status.Snapshot.Message = bestgresv1.SnapshotRefused, "no driver"
			}
		}, "no driver"},
		"timeout": {func(s *snapshotTest) {
			s.answer = func(status *bestgresv1.BGBackupStatus) { status.Snapshot.Message = "no class" }
		}, "did not take the snapshot in time: no class"},
		"connection lost": {func(s *snapshotTest) { s.endErr = errors.New("lost") }, "lost"},
		"not started":     {func(s *snapshotTest) { s.beginErr = errors.New("replica") }, "replica"},
		"failover while it is archived": {func(s *snapshotTest) {
			s.lastArchived = func(context.Context, string) (string, error) { return "000000020000000000000008", nil }
		}, "failover"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSnapshotTest(t, nil, newSnapshotBackup("b", 0, bestgresv1.BGBackupStatus{}))
			test.prepare(s)
			for attempt := 1; attempt <= backupMaxAttempts; attempt++ {
				if err := s.step(context.Background()); err != nil {
					t.Fatal(err)
				}
				status, want := s.backup("b").Status, bestgresv1.BackupPending
				if attempt == backupMaxAttempts {
					want = bestgresv1.BackupFailed
				}
				if status.Phase != want || !strings.Contains(status.Error, test.want) || status.Snapshot != nil || int(status.Attempts) != attempt {
					t.Fatalf("attempt %d: %+v", attempt, status)
				}
				if left, _ := exists(s.file); left {
					t.Error("the mark is still on the volume")
				}
				s.clock = s.clock.Add(backupRetryDelay)
			}
		})
	}
}

// Another primary can start a new attempt while this pod still waits
func TestSnapshotOfAnotherPodIsLeftAlone(t *testing.T) {
	s := newSnapshotTest(t, nil, newSnapshotBackup("b", 0, bestgresv1.BGBackupStatus{}))
	s.answer = func(status *bestgresv1.BGBackupStatus) {
		status.Attempts, status.Pod, status.Snapshot.Step = 2, "main-1", bestgresv1.SnapshotTaken
	}
	if err := s.step(context.Background()); err == nil {
		t.Error("the conflict was not noticed")
	}
	if status := s.backup("b").Status; status.Pod != "main-1" || status.Phase != bestgresv1.BackupRunning || status.Snapshot.Step != bestgresv1.SnapshotTaken {
		t.Errorf("the attempt of the other pod was changed: %+v", status)
	}
}

func TestInterruptedSnapshotIsRepeated(t *testing.T) {
	s := newSnapshotTest(t, nil, newSnapshotBackup("b", 0, bestgresv1.BGBackupStatus{
		Phase: bestgresv1.BackupRunning, Attempts: 1, Snapshot: &bestgresv1.SnapshotStatus{Step: bestgresv1.SnapshotTaken}}))
	if err := s.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := s.backup("b").Status; status.Phase != bestgresv1.BackupPending || status.Snapshot != nil {
		t.Errorf("status: %+v", status)
	}
}

func TestSnapshotNeedsArchivingAndSettings(t *testing.T) {
	for want, change := range map[string]func(*bestgresv1.BGCluster){
		"waiting until WAL reaches":  func(c *bestgresv1.BGCluster) { c.Status.Backup.Archiving = false },
		"need spec.backup.snapshots": func(c *bestgresv1.BGCluster) { c.Spec.Backup.Snapshots = nil },
	} {
		s := newSnapshotTest(t, change, newSnapshotBackup("b", 0, bestgresv1.BGBackupStatus{}))
		if err := s.step(context.Background()); err != nil {
			t.Fatal(err)
		}
		if status := s.backup("b").Status; !strings.Contains(status.Error, want) || len(s.events) > 0 {
			t.Errorf("want %q, got %+v", want, status)
		}
	}
}

func TestRepositoryBackupsIgnoreSnapshots(t *testing.T) {
	repo := &fakeRepository{}
	r := newRunner(t, repo, newSnapshotBackup("s", time.Hour, bestgresv1.BGBackupStatus{}), newBackup("b", 0, bestgresv1.BGBackupStatus{}))
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if getBackup(t, r, "b").Status.Phase != bestgresv1.BackupCompleted || getBackup(t, r, "s").Status.Phase != "" {
		t.Error("the snapshot was treated like a backup in the repository")
	}
}

func TestSnapshotsExpireWithTheirWAL(t *testing.T) {
	completed := func(start string) bestgresv1.BGBackupStatus {
		return bestgresv1.BGBackupStatus{Phase: bestgresv1.BackupCompleted, Restore: &bestgresv1.RestoreSpec{},
			Snapshot: &bestgresv1.SnapshotStatus{Step: bestgresv1.SnapshotArchived, StartWAL: start}}
	}
	r := newRunner(t, &fakeRepository{},
		newSnapshotBackup("old", 9*time.Hour, completed("000000010000000000000004")),
		newSnapshotBackup("new", 3*time.Hour, completed("000000010000000000000006")),
		newSnapshotBackup("gone", 9*time.Hour, bestgresv1.BGBackupStatus{Phase: bestgresv1.BackupExpired}))
	r.current = &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "ns"}}
	phase := func(name string) bestgresv1.BackupPhase { return getBackup(t, r, name).Status.Phase }

	// An empty repository must not make snapshots look useless
	if err := r.expireSnapshots(context.Background(), &stanzaInfo{Archive: []archiveInfo{{ID: "18-1"}}}); err != nil {
		t.Fatal(err)
	}
	if phase("old") != bestgresv1.BackupCompleted {
		t.Error("a snapshot expired because the repository is empty")
	}
	if err := r.expireSnapshots(context.Background(), &stanzaInfo{Archive: []archiveInfo{
		{ID: "18-1", Min: "000000010000000000000005", Max: "000000020000000000000009"}}}); err != nil {
		t.Fatal(err)
	}
	if phase("old") != bestgresv1.BackupExpired || phase("new") != bestgresv1.BackupCompleted {
		t.Errorf("old: %s, new: %s", phase("old"), phase("new"))
	}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "gone", Namespace: "ns"}, &bestgresv1.BGBackup{}); client.IgnoreNotFound(err) != nil || err == nil {
		t.Errorf("the expired BGBackup is still there: %v", err)
	}
}

// snapshotVolume is a volume as the storage makes it from a snapshot
type snapshotVolume struct {
	*dataDirectory
	t    *testing.T
	root string
}

func newSnapshotVolume(t *testing.T, id string) *snapshotVolume {
	t.Helper()
	v := &snapshotVolume{t: t, root: t.TempDir()}
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: "ns"}}
	v.dataDirectory = &dataDirectory{
		Client: fake.NewClientBuilder().WithObjects(config).Build(),
		marker: filepath.Join(v.root, startMarker), data: filepath.Join(v.root, "pgroot", "data"),
		config: types.NamespacedName{Name: "db-config", Namespace: "ns"}, creator: true,
		snapshot: &snapshotRestore{
			source:   &bestgresv1.SnapshotSource{Name: "snap", ID: "id-1", LabelFile: testLabelFile},
			settings: [][2]string{{"restore_command", `get %f "%p"`}, {"recovery_target_name", "it's"}},
		},
	}
	v.write(snapshotFile, id)
	for _, name := range []string{"global/pg_control", "base/1/1259", "postmaster.pid", "standby.signal", "pg_wal/000000010000000000000006",
		"pg_wal/archive_status/000000010000000000000005.done", "pg_replslot/slot/state"} {
		v.write("pgroot/data/"+name, "source")
	}
	v.write("pgroot/data/postgresql.auto.conf", "work_mem = '8MB'\nrecovery_target_time = 'old'\nrestore_command = 'old'\n")
	v.write("pgroot/data.old/base/1", "source")
	v.write("pgbackrest/spool/archive/db/out/000000010000000000000007.ok", "")
	return v
}

func (v *snapshotVolume) write(name, content string) {
	v.t.Helper()
	path := filepath.Join(v.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		v.t.Fatal(err)
	}
}

func (v *snapshotVolume) read(name string) string {
	content, err := os.ReadFile(filepath.Join(v.root, name))
	if err != nil {
		return absentFile
	}
	return string(content)
}

const absentFile = "(absent)"

func (v *snapshotVolume) initialize() {
	v.t.Helper()
	config := &corev1.ConfigMap{}
	if err := v.Get(context.Background(), v.config, config); err != nil {
		v.t.Fatal(err)
	}
	config.Annotations = map[string]string{initializeAnnotation: "123"}
	if err := v.Update(context.Background(), config); err != nil {
		v.t.Fatal(err)
	}
}

func (v *snapshotVolume) checkPrepared() {
	v.t.Helper()
	for name, want := range map[string]string{
		snapshotFile: absentFile, "pgroot/data/global/pg_control": absentFile, "pgbackrest/spool/archive/db/out/000000010000000000000007.ok": absentFile,
		"pgroot/data.old/base/1":                                absentFile,
		"pgroot/data.restoring/base/1/1259":                     "source",
		"pgroot/data.restoring/postmaster.pid":                  absentFile,
		"pgroot/data.restoring/standby.signal":                  absentFile,
		"pgroot/data.restoring/pg_replslot/slot/state":          absentFile,
		"pgroot/data.restoring/pg_wal/000000010000000000000006": absentFile,
		"pgroot/data.restoring/recovery.signal":                 "",
		"pgroot/data.restoring/backup_label":                    testLabelFile,
		"pgroot/data.restoring/postgresql.auto.conf":            "work_mem = '8MB'\nrestore_command = 'get %f \"%p\"'\nrecovery_target_name = 'it''s'\n",
	} {
		if got := v.read(name); got != want {
			v.t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
	if there, _ := exists(v.data + preparedSuffix + "/pg_wal/archive_status"); !there {
		v.t.Error("there is no directory for the archive status")
	}
	if marked, _ := exists(v.marker); !marked {
		v.t.Error("the first start is not marked")
	}
}

func TestSnapshotIsPreparedForRecovery(t *testing.T) {
	v := newSnapshotVolume(t, "id-1")
	if err := v.prepare(context.Background()); err != nil {
		t.Fatal(err)
	}
	v.checkPrepared()

	// Patroni makes an empty directory, runs the command and starts Postgres. Then the node fails.
	t.Setenv("PGROOT", filepath.Join(v.root, "pgroot"))
	if err := os.Mkdir(v.data, 0o700); err != nil {
		t.Fatal(err)
	}
	if code := RunSnapshotRestore(); code != 0 || v.read("pgroot/data/base/1/1259") != "source" {
		t.Fatalf("exit code %d", code)
	}
	for _, failed := range []string{"", failedSuffix} {
		v.write("pgroot/data/postmaster.pid", "1")
		v.write("pgroot/data/base/1/1259", "replayed")
		if failed != "" {
			if err := os.Rename(v.data, v.data+failed); err != nil {
				t.Fatal(err)
			}
		}
		if err := v.prepare(context.Background()); err != nil {
			t.Fatal(err)
		}
		if v.read("pgroot/data.restoring/base/1/1259") != "replayed" || v.read("pgroot/data.restoring/postmaster.pid") != absentFile {
			t.Error("the interrupted restore does not go on where it stopped")
		}
		if code := RunSnapshotRestore(); code != 0 {
			t.Fatal("cannot continue")
		}
	}

	// Once it is complete, the volume is like any other
	v.initialize()
	if err := v.complete(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := v.prepare(context.Background()); err != nil || v.read("pgroot/data/base/1/1259") != "replayed" {
		t.Errorf("a restart changes the data: %v", err)
	}
}

// The preparation can stop after each of its steps
func TestPreparationOfSnapshotCanBeInterrupted(t *testing.T) {
	for name, interrupt := range map[string]func(v *snapshotVolume) error{
		"after the mark": func(v *snapshotVolume) error { return v.mark() },
		"after the rename": func(v *snapshotVolume) error {
			return errors.Join(v.mark(), os.Rename(v.data, v.data+unpreparedSuffix))
		},
		"half cleaned": func(v *snapshotVolume) error {
			return errors.Join(v.mark(), os.Rename(v.data, v.data+unpreparedSuffix), v.removeSourceState(v.root), v.writeRecoveryFiles(v.data+unpreparedSuffix))
		},
		"before the ID is removed": func(v *snapshotVolume) error {
			return errors.Join(v.mark(), os.Rename(v.data, v.data+unpreparedSuffix), v.removeSourceState(v.root),
				v.writeRecoveryFiles(v.data+unpreparedSuffix), os.Rename(v.data+unpreparedSuffix, v.data+preparedSuffix))
		},
	} {
		t.Run(name, func(t *testing.T) {
			v := newSnapshotVolume(t, "id-1")
			if err := interrupt(v); err != nil {
				t.Fatal(err)
			}
			if err := v.prepare(context.Background()); err != nil {
				t.Fatal(err)
			}
			v.checkPrepared()
		})
	}
}

func TestDataThatIsNotFromTheSnapshot(t *testing.T) {
	ctx := context.Background()
	for _, id := range []string{"id-2", ""} {
		v := newSnapshotVolume(t, id)
		if err := v.prepare(ctx); err == nil || v.read("pgroot/data/base/1/1259") != "source" {
			t.Errorf("ID %q: other data was used or changed: %v", id, err)
		}
		// A database that was restored before, for example of a cluster that was deleted and created again
		v.initialize()
		if err := v.prepare(ctx); err != nil || v.read("pgroot/data/base/1/1259") != "source" {
			t.Errorf("ID %q: the database was not kept: %v", id, err)
		}
	}

	// The snapshot is outdated when the database exists elsewhere
	v := newSnapshotVolume(t, "id-1")
	v.initialize()
	if err := v.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if v.read("pgroot/data/base/1/1259") != absentFile || v.read(snapshotFile) != absentFile {
		t.Error("the outdated data is still there")
	}
}
