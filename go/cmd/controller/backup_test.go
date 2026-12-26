package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeRepository answers like pgBackRest, and remembers the backups it was asked to take.
type fakeRepository struct {
	calls   []string
	backups []string
	fail    map[string]error
}

func (f *fakeRepository) run(args ...string) (string, error) {
	command := args[len(args)-1]
	f.calls = append(f.calls, command)
	if err := f.fail[command]; err != nil {
		return "", err
	}
	if command == "backup" {
		uid := strings.TrimPrefix(args[1], "--annotation="+backupUIDAnnotation+"=")
		f.backups = append(f.backups, fmt.Sprintf(
			`{"label":"label-%s","annotation":{%q:%q},"timestamp":{"start":100,"stop":200},"info":{"size":10,"repository":{"delta":5}}}`,
			uid, backupUIDAnnotation, uid))
	}
	return `[{"name":"db","backup":[` + strings.Join(f.backups, ",") + `]}]`, nil
}

func newBackup(name string, age time.Duration, status bestgresv1.BGBackupStatus) *bestgresv1.BGBackup {
	return &bestgresv1.BGBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns", UID: types.UID(name),
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age).Truncate(time.Second)),
			Labels:            map[string]string{bestgresv1.ScheduledBackupLabel: "true"},
		},
		Spec:   bestgresv1.BGBackupSpec{BGCluster: "main", Type: bestgresv1.BackupFull},
		Status: status,
	}
}

func newRunner(t *testing.T, repo *fakeRepository, objects ...client.Object) *backupRunner {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "ns"},
		Spec:       bestgresv1.BGClusterSpec{Backup: &bestgresv1.BackupSpec{}},
	}
	return &backupRunner{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, cluster)...).
			WithStatusSubresource(&bestgresv1.BGCluster{}, &bestgresv1.BGBackup{}).Build(),
		cluster:    types.NamespacedName{Name: "main", Namespace: "ns"},
		pod:        "main-0",
		pgbackrest: repo.run,
		archiver:   func() (archiverStats, error) { return archiverStats{LastArchived: 300, LastFailed: 50}, nil },
		readConfig: func() string { return "" },
		isPrimary:  func() bool { return true },
	}
}

func getBackup(t *testing.T, r *backupRunner, name string) *bestgresv1.BGBackup {
	t.Helper()
	b := &bestgresv1.BGBackup{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "ns"}, b); err != nil {
		t.Fatal(err)
	}
	return b
}

func getStatus(t *testing.T, r *backupRunner) *bestgresv1.ClusterBackupStatus {
	t.Helper()
	c := &bestgresv1.BGCluster{}
	if err := r.Get(context.Background(), r.cluster, c); err != nil {
		t.Fatal(err)
	}
	if c.Status.Backup == nil {
		t.Fatal("no backup status")
	}
	return c.Status.Backup
}

func TestOldestBackupRunsFirst(t *testing.T) {
	r := newRunner(t, &fakeRepository{},
		newBackup("a-newer", time.Minute, bestgresv1.BGBackupStatus{}),
		newBackup("b-older", time.Hour, bestgresv1.BGBackupStatus{}))
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := getBackup(t, r, "b-older").Status
	if done.Phase != bestgresv1.BackupCompleted || done.Label != "label-b-older" || done.Pod != "main-0" || done.RepositoryBytes != 5 {
		t.Errorf("unexpected status %+v", done)
	}
	if phase := getBackup(t, r, "a-newer").Status.Phase; phase != "" {
		t.Errorf("the newer backup is %s", phase)
	}
	status := getStatus(t, r)
	if !status.Archiving || status.LastBackup != "label-b-older" || status.EarliestRestoreTime.Unix() != 200 {
		t.Errorf("unexpected cluster status %+v", status)
	}
}

func TestReplicaLeavesBackupsAlone(t *testing.T) {
	repo := &fakeRepository{}
	r := newRunner(t, repo, newBackup("b", 0, bestgresv1.BGBackupStatus{}))
	r.isPrimary = func() bool { return false }
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(repo.calls) != 0 {
		t.Errorf("a replica ran %v", repo.calls)
	}
}

func TestFailedBackupIsRetriedThenGivenUp(t *testing.T) {
	repo := &fakeRepository{fail: map[string]error{"backup": errors.New("no space")}}
	r := newRunner(t, repo, newBackup("b", 0, bestgresv1.BGBackupStatus{}))
	for attempt := int32(1); attempt <= backupMaxAttempts; attempt++ {
		for range 2 { // the second step must wait for the retry delay
			if err := r.step(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		status := getBackup(t, r, "b").Status
		want := bestgresv1.BackupPending
		if attempt == backupMaxAttempts {
			want = bestgresv1.BackupFailed
		}
		if status.Phase != want || status.Attempts != attempt || status.Error != "no space" {
			t.Fatalf("attempt %d: unexpected status %+v", attempt, status)
		}
		r.retryAfter = time.Time{}
	}
}

func TestInterruptedBackupIsRetried(t *testing.T) {
	r := newRunner(t, &fakeRepository{}, newBackup("b", 0, bestgresv1.BGBackupStatus{
		Phase: bestgresv1.BackupRunning, Pod: "main-1", Attempts: 1}))
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.retryAfter = time.Time{}
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := getBackup(t, r, "b").Status; status.Phase != bestgresv1.BackupCompleted || status.Attempts != 2 {
		t.Errorf("unexpected status %+v", status)
	}
}

func TestStoredBackupIsNotTakenAgain(t *testing.T) {
	repo := &fakeRepository{backups: []string{`{"label":"L","annotation":{"bgbackup-uid":"b"},"timestamp":{"stop":1}}`}}
	r := newRunner(t, repo, newBackup("b", 0, bestgresv1.BGBackupStatus{Phase: bestgresv1.BackupRunning, Attempts: 1}))
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := getBackup(t, r, "b").Status; status.Phase != bestgresv1.BackupCompleted || status.Label != "L" {
		t.Errorf("unexpected status %+v", status)
	}
	if strings.Contains(strings.Join(repo.calls, " "), "backup") {
		t.Errorf("the backup was taken again: %v", repo.calls)
	}
}

func TestArchiveProblemsAreReported(t *testing.T) {
	r := newRunner(t, &fakeRepository{fail: map[string]error{"stanza-create": errors.New("wrong database")}})
	if err := r.step(context.Background()); err == nil {
		t.Error("no error for an unusable repository")
	}
	if status := getStatus(t, r); status.Archiving || !strings.Contains(status.Message, "wrong database") {
		t.Errorf("unexpected status %+v", status)
	}

	r = newRunner(t, &fakeRepository{})
	r.archiver = func() (archiverStats, error) { return archiverStats{LastArchived: 100, LastFailed: 200}, nil }
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := getStatus(t, r); status.Archiving || status.Message == "" {
		t.Errorf("unexpected status %+v", status)
	}
}

func TestExpiredScheduledBackupsAreRemoved(t *testing.T) {
	completed := func(label string) bestgresv1.BGBackupStatus {
		return bestgresv1.BGBackupStatus{Phase: bestgresv1.BackupCompleted, Label: label}
	}
	manual := newBackup("manual", 9*time.Hour, completed("gone"))
	manual.Labels = nil
	repo := &fakeRepository{backups: []string{`{"label":"kept","timestamp":{"stop":1}}`}}
	r := newRunner(t, repo, manual,
		newBackup("expired", 8*time.Hour, completed("gone")),
		newBackup("stored", 7*time.Hour, completed("kept")),
		newBackup("recent", time.Minute, completed("gone")))
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	backups, err := r.listBackups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range backups {
		names = append(names, b.Name)
	}
	if got := strings.Join(names, " "); got != "manual stored recent" {
		t.Errorf("left with %q", got)
	}
}

func TestRepositoryAfterAnUpgrade(t *testing.T) {
	for name, test := range map[string]struct {
		from     string
		upgraded bool
	}{
		"of this cluster":    {"7100000000000000001", true},
		"of another cluster": {"7100000000000000002", false},
		"without an upgrade": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			upgraded := false
			r := newRunner(t, &fakeRepository{})
			r.current = &bestgresv1.BGCluster{}
			if test.from != "" {
				r.current.Status.Upgrade = &bestgresv1.UpgradeStatus{FromSystemID: test.from}
			}
			r.pgbackrest = func(args ...string) (string, error) {
				switch args[len(args)-1] {
				case "stanza-create":
					return "", errors.New("the stanza belongs to another database")
				case "stanza-upgrade":
					upgraded = true
				}
				return `[{"name":"db","db":[{"id":1,"system-id":7000000000000000000},{"id":2,"system-id":7100000000000000001}]}]`, nil
			}
			if err := r.prepareStanza(); (err == nil) != test.upgraded || upgraded != test.upgraded {
				t.Errorf("err = %v, upgraded = %v", err, upgraded)
			}
		})
	}
}

func TestANewRepositoryIsPrepared(t *testing.T) {
	repo := &fakeRepository{}
	r := newRunner(t, repo)
	config := "path=/old"
	r.readConfig = func() string { return config }
	created := func() (n int) {
		if err := r.step(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, call := range repo.calls {
			if call == "stanza-create" {
				n++
			}
		}
		return n
	}
	created()
	if n := created(); n != 1 {
		t.Errorf("the repository was prepared %d times", n)
	}
	config = "path=/new"
	if n := created(); n != 2 {
		t.Errorf("after the path changed, repositories were prepared %d times", n)
	}
}

func TestDeletedBackupsAreReportedWhileTheDatabaseIsIdle(t *testing.T) {
	repo := &fakeRepository{}
	r := newRunner(t, repo, newBackup("first", time.Minute, bestgresv1.BGBackupStatus{}))
	r.archiver = func() (archiverStats, error) { return archiverStats{LastArchived: 300}, nil }
	step := func() *bestgresv1.ClusterBackupStatus {
		r.nextStatus = time.Time{}
		if err := r.step(context.Background()); err != nil {
			t.Fatal(err)
		}
		return getStatus(t, r)
	}
	repo.fail = map[string]error{"backup": errors.New("no space")}
	if status := step(); status.Message != "" {
		t.Errorf("before the first backup: %q", status.Message)
	}
	repo.fail, r.retryAfter = nil, time.Time{}
	if status := step(); status.Message != "" || status.LastBackup == "" {
		t.Errorf("with a backup: %+v", status)
	}
	repo.backups = nil
	for range 2 {
		if status := step(); !strings.Contains(status.Message, "no backup in the repository any more") || status.EarliestRestoreTime != nil {
			t.Errorf("after the backups were deleted: %+v", status)
		}
	}
}
