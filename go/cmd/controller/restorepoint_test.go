package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"
	"bestgres/topology"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testWAL = "000000010000000000000007"

// fakeCitus answers like a coordinator with a number of workers.
type fakeCitus struct {
	groups   string
	archived []string // last archived WAL of every member, for each time it is asked
	created  []string
	// published are the names of the files for standbys
	published []string
	before    string // WAL file before the restore point, testWAL if empty
	joining   string // groups once the restore point was made, if they change
}

func (f *fakeCitus) query(_ context.Context, database, sql string) (string, error) {
	perNode := func(result string) string {
		nodes := []string{}
		for _, group := range strings.Split(f.groups, ",") {
			nodes = append(nodes, fmt.Sprintf(`"%s":{"success":true,"result":%q}`, group, result))
		}
		return "{" + strings.Join(nodes, ",") + "}"
	}
	switch {
	case database != "app":
		return "", fmt.Errorf("wrong database %q", database)
	case strings.Contains(sql, "citus_create_restore_point"):
		f.created = append(f.created, strings.Split(sql, "'")[1])
		if f.joining != "" {
			f.groups = f.joining
		}
		return "0/7000000", nil
	case strings.Contains(sql, "pg_current_wal_insert_lsn"):
		if f.before != "" {
			return perNode("0/6000028 " + f.before), nil
		}
		return perNode("0/7000028 " + testWAL), nil
	case strings.Contains(sql, "pg_switch_wal"):
		return perNode("0/7000100 " + testWAL), nil
	case strings.Contains(sql, "wal_segment_size"):
		return "16777216\n", nil
	case strings.Contains(sql, "last_archived_wal"):
		last := f.archived[0]
		if len(f.archived) > 1 {
			f.archived = f.archived[1:]
		}
		return perNode(last), nil
	}
	return f.groups + "\n", nil
}

func testMember(name string, earliest time.Time) *bestgresv1.BGCluster {
	since := metav1.NewTime(earliest.Truncate(time.Second))
	return &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: "uid"},
		Spec:       bestgresv1.BGClusterSpec{Backup: &bestgresv1.BackupSpec{}},
		Status: bestgresv1.BGClusterStatus{Backup: &bestgresv1.ClusterBackupStatus{
			Archiving: true, LastBackup: "backup-of-" + name, Path: "/ns/" + name + "/uid", EarliestRestoreTime: &since,
		}},
	}
}

func newRestorePointRunner(t *testing.T, citus *fakeCitus, objects ...client.Object) *restorePointRunner {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: "ns"}, Spec: bestgresv1.BGShardedClusterSpec{Shards: 1},
	}
	return &restorePointRunner{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, sharded)...).
			WithStatusSubresource(&bestgresv1.BGRestorePoint{}).Build(),
		sharded:   types.NamespacedName{Name: "sh", Namespace: "ns"},
		database:  "app",
		query:     citus.query,
		isPrimary: func() bool { return true },
		sleep:     func(time.Duration) {},
		publish: func(point *topology.StandbyPoint, position topology.LSN) error {
			citus.published = append(citus.published, standbyPointFileName(point, position))
			return nil
		},
	}
}

func newRestorePoint(name string) *bestgresv1.BGRestorePoint {
	return &bestgresv1.BGRestorePoint{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: map[string]string{bestgresv1.ScheduledRestorePointLabel: "true"}},
		Spec:       bestgresv1.BGRestorePointSpec{BGShardedCluster: "sh"},
	}
}

func stepAndGet(t *testing.T, r *restorePointRunner, name string) bestgresv1.BGRestorePointStatus {
	t.Helper()
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	point := &bestgresv1.BGRestorePoint{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "ns"}, point); err != nil {
		t.Fatal(err)
	}
	return point.Status
}

func TestRestorePointDescribesHowToRestoreEveryMember(t *testing.T) {
	citus := &fakeCitus{groups: "0,1", archived: []string{"", "000000010000000000000006", testWAL}}
	r := newRestorePointRunner(t, citus, newRestorePoint("p"),
		testMember("sh-coordinator", time.Now()), testMember("sh-worker-0", time.Now()))
	status := stepAndGet(t, r, "p")
	if status.Phase != bestgresv1.RestorePointCompleted || status.Restore == nil || status.Time == nil {
		t.Fatalf("status: %+v", status)
	}
	if len(citus.archived) != 1 {
		t.Error("it did not wait for the WAL to be archived")
	}
	coordinator, worker := status.Restore.Coordinator, status.Restore.Workers[0]
	if coordinator.Repository.Path != "/ns/sh-coordinator/uid" || worker.Repository.Path != "/ns/sh-worker-0/uid" ||
		worker.BackupLabel != "backup-of-sh-worker-0" || worker.TargetName != citus.created[0] || coordinator.TargetName != citus.created[0] ||
		coordinator.TargetTimeline != 1 || worker.TargetTimeline != 1 {
		t.Errorf("restore: %+v, created %v", status.Restore, citus.created)
	}
	if len(citus.published) != 1 || citus.published[0] != testWAL+".00000001.backup" {
		t.Errorf("published %v", citus.published)
	}
}

func TestRestorePointWaitsUntilItWouldBeUsable(t *testing.T) {
	good := func() *bestgresv1.BGCluster { return testMember("sh-worker-0", time.Now()) }
	off, empty, stuck := good(), good(), good()
	off.Spec.Backup = nil
	empty.Status.Backup.LastBackup = ""
	stuck.Status.Backup.Archiving = false
	for name, test := range map[string]struct {
		worker  *bestgresv1.BGCluster
		groups  string
		message string
	}{
		"backups off":       {off, "0,1", "not turned on for sh-worker-0"},
		"no backup":         {empty, "0,1", "no backup yet"},
		"not archiving":     {stuck, "0,1", "not archiving"},
		"worker is joining": {good(), "0", "added or removed"},
		"worker is leaving": {good(), "0,1,2", "added or removed"},
	} {
		citus := &fakeCitus{groups: test.groups, archived: []string{testWAL}}
		r := newRestorePointRunner(t, citus, newRestorePoint("p"), testMember("sh-coordinator", time.Now()), test.worker)
		status := stepAndGet(t, r, "p")
		if status.Phase != bestgresv1.RestorePointPending || !strings.Contains(status.Message, test.message) || len(citus.created) > 0 {
			t.Errorf("%s: %+v, created %v", name, status, citus.created)
		}
	}
}

func TestRestorePointStartsOverUnderANewNameAfterFailover(t *testing.T) {
	citus := &fakeCitus{groups: "0,1", archived: []string{"000000020000000000000008", testWAL}}
	r := newRestorePointRunner(t, citus, newRestorePoint("p"),
		testMember("sh-coordinator", time.Now()), testMember("sh-worker-0", time.Now()))
	if status := stepAndGet(t, r, "p"); status.Phase != bestgresv1.RestorePointPending || status.Restore != nil {
		t.Errorf("after the failover: %+v", status)
	}
	r.retryAfter = time.Time{}
	if status := stepAndGet(t, r, "p"); status.Phase != bestgresv1.RestorePointCompleted || status.Message != "" {
		t.Errorf("second attempt: %+v", status)
	}
	if len(citus.created) != 2 || citus.created[0] == citus.created[1] {
		t.Errorf("names: %v", citus.created)
	}
}

func TestWalArchived(t *testing.T) {
	for last, want := range map[string]bool{
		"":                         false,
		"000000010000000000000006": false,
		testWAL:                    true,
		"000000010000000100000000": true,
		"00000001.history":         false,
		"000000010000000000000006.00000028.backup": false,
	} {
		if got, err := pgbackrest.WALArchived(testWAL, last); err != nil || got != want {
			t.Errorf("%q: %v, %v", last, got, err)
		}
	}
	// Right after a failover, the last file is from the old timeline until the first new one is full
	for _, last := range []string{"000000010000000000000008", "000000010000000000000007.partial"} {
		if got, err := pgbackrest.WALArchived("000000020000000000000007", last); err != nil || got {
			t.Errorf("%q: %v, %v", last, got, err)
		}
	}
	for _, last := range []string{"000000020000000000000008", testWAL + ".partial"} {
		if _, err := pgbackrest.WALArchived(testWAL, last); err == nil {
			t.Errorf("%q: no error", last)
		}
	}
}

func TestScheduledRestorePointsGoWithTheirBackups(t *testing.T) {
	completed := func(name string, age time.Duration, path string) *bestgresv1.BGRestorePoint {
		point := newRestorePoint(name)
		made := metav1.NewTime(time.Now().Add(-age).Truncate(time.Second))
		spec := bestgresv1.RestoreSpec{Repository: bestgresv1.BackupRepository{Path: path}}
		point.Status = bestgresv1.BGRestorePointStatus{Phase: bestgresv1.RestorePointCompleted, Time: &made,
			Restore: &bestgresv1.ShardedRestoreSpec{Coordinator: spec, Workers: []bestgresv1.RestoreSpec{spec}}}
		return point
	}
	manual := completed("manual", 3*time.Hour, "/ns/sh-worker-0/uid")
	manual.Labels = nil
	r := newRestorePointRunner(t, &fakeCitus{groups: "0,1"},
		completed("expired", 3*time.Hour, "/ns/sh-worker-0/uid"), completed("usable", time.Hour, "/ns/sh-worker-0/uid"),
		completed("of-deleted-cluster", 3*time.Hour, "/ns/sh-worker-0/old"), manual,
		testMember("sh-coordinator", time.Now().Add(-9*time.Hour)), testMember("sh-worker-0", time.Now().Add(-2*time.Hour)))
	if err := r.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	list := &bestgresv1.BGRestorePointList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, point := range list.Items {
		names = append(names, point.Name)
	}
	if got := strings.Join(names, ","); got != "manual,of-deleted-cluster,usable" {
		t.Errorf("left: %s", got)
	}
}

func TestOnlyOurOwnFenceIsLifted(t *testing.T) {
	for setting, want := range map[string]int{"sslmode=require": 1, "sslmode=verify-ca sslrootcert=/bestgres-restoring": 7} {
		calls := 0
		err := liftCitusFence(context.Background(), func(context.Context, string, string) (string, error) {
			calls++
			return setting, nil
		})
		if err != nil || calls != want {
			t.Errorf("%s: %d calls, %v", setting, calls, err)
		}
	}
}

func TestRestorePointThatMayMissAMemberStartsOver(t *testing.T) {
	for want, citus := range map[string]*fakeCitus{
		"added or removed":     {groups: "0,1", joining: "0,1,2", archived: []string{testWAL}},
		"there was a failover": {groups: "0,1", before: "00000000" + testWAL[8:], archived: []string{testWAL}},
	} {
		r := newRestorePointRunner(t, citus, newRestorePoint("p"),
			testMember("sh-coordinator", time.Now()), testMember("sh-worker-0", time.Now()))
		status := stepAndGet(t, r, "p")
		if status.Phase != bestgresv1.RestorePointPending || !strings.Contains(status.Message, want) || len(citus.created) != 1 {
			t.Errorf("%s: %+v", want, status)
		}
	}
}

func TestRestorePointOffersSnapshots(t *testing.T) {
	member := func(name string) *bestgresv1.BGCluster {
		m := testMember(name, time.Now())
		m.Spec.Backup.Snapshots = &bestgresv1.SnapshotSettings{Keep: 3}
		return m
	}
	snapshot := func(name, cluster string, age time.Duration, path string) *bestgresv1.BGBackup {
		b := newSnapshotBackup(name, 0, bestgresv1.BGBackupStatus{Phase: bestgresv1.BackupCompleted, Attempts: 1, StartTime: &metav1.Time{Time: time.Now().Add(-age).Truncate(time.Second)}})
		b.UID, b.Spec.BGCluster = types.UID(name), cluster
		b.Status.Restore = &bestgresv1.RestoreSpec{Snapshot: &bestgresv1.SnapshotSource{Name: "vs-" + name, ID: b.SnapshotID()}}
		b.Status.Restore.Repository.Path = path
		return b
	}
	objects := []client.Object{newRestorePoint("p"), member("sh-coordinator"), member("sh-worker-0"),
		snapshot("c-old", "sh-coordinator", 2*time.Hour, "/ns/sh-coordinator/uid"), snapshot("c-new", "sh-coordinator", time.Hour, "/ns/sh-coordinator/uid"),
		snapshot("c-elsewhere", "sh-coordinator", time.Minute, "/other")}
	archived := func() *fakeCitus { return &fakeCitus{groups: "0,1", archived: []string{testWAL}} }

	// One member without a snapshot is enough to need the repository
	status := stepAndGet(t, newRestorePointRunner(t, archived(), objects...), "p")
	if status.Phase != bestgresv1.RestorePointCompleted || status.RestoreFromSnapshots != nil {
		t.Fatalf("status: %+v", status)
	}

	r := newRestorePointRunner(t, archived(), append(objects, snapshot("w", "sh-worker-0", 3*time.Hour, "/ns/sh-worker-0/uid"))...)
	status = stepAndGet(t, r, "p")
	if status.RestoreFromSnapshots == nil || status.Restore.Coordinator.BackupLabel == "" {
		t.Fatalf("status: %+v", status)
	}
	coordinator, worker := status.RestoreFromSnapshots.Coordinator, status.RestoreFromSnapshots.Workers[0]
	if coordinator.Snapshot.Name != "vs-c-new" || worker.Snapshot.Name != "vs-w" || coordinator.BackupLabel != "" ||
		coordinator.TargetName == "" || coordinator.TargetName != status.Restore.Coordinator.TargetName {
		t.Errorf("restore: %+v", status.RestoreFromSnapshots)
	}

	expired := &bestgresv1.BGBackup{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "w", Namespace: "ns"}, expired); err != nil {
		t.Fatal(err)
	}
	expired.Status.Phase, expired.Status.Restore = bestgresv1.BackupExpired, nil
	if err := r.Update(context.Background(), expired); err != nil {
		t.Fatal(err)
	}
	r.nextSnapshotCheck = time.Time{}
	if status = stepAndGet(t, r, "p"); status.RestoreFromSnapshots != nil || status.Restore == nil {
		t.Errorf("status after a snapshot expired: %+v", status)
	}
}
