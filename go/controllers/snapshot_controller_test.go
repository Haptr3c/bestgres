package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func snapshotReconciler(t *testing.T, funcs interceptor.Funcs, objects ...client.Object) *SnapshotReconciler {
	t.Helper()
	_, scheme := newFakeClient(t)
	scheme.AddKnownTypeWithName(volumeSnapshotKind, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(volumeSnapshotKind.GroupVersion().WithKind("VolumeSnapshotList"), &unstructured.UnstructuredList{})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(funcs).
		WithStatusSubresource(&bestgresv1.BGCluster{}, &bestgresv1.BGBackup{}).Build()
	return &SnapshotReconciler{Client: c, Scheme: scheme}
}

func (r *SnapshotReconciler) run(t *testing.T) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "main", Namespace: "ns"}})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func snapshotCluster() *bestgresv1.BGCluster {
	cluster := backupCluster()
	cluster.Spec.Instances = 2
	cluster.Spec.VolumeSpec.PersistentVolumeSize = "10Gi"
	cluster.Spec.Backup.Snapshots = &bestgresv1.SnapshotSettings{ClassName: "fast", Keep: 2}
	return cluster
}

func requestedSnapshot(name string, step bestgresv1.SnapshotStep) *bestgresv1.BGBackup {
	return &bestgresv1.BGBackup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", UID: types.UID("uid-" + name), CreationTimestamp: metav1.NewTime(backupClusterCreated.Add(time.Hour))},
		Spec:       bestgresv1.BGBackupSpec{BGCluster: "main", Type: bestgresv1.BackupSnapshot},
		Status: bestgresv1.BGBackupStatus{Phase: bestgresv1.BackupRunning, Attempts: 1, Pod: "main-1",
			Snapshot: &bestgresv1.SnapshotStatus{Step: step}},
	}
}

func volumeSnapshot(backup *bestgresv1.BGBackup, age time.Duration, complete bool) *unstructured.Unstructured {
	s := newVolumeSnapshot()
	s.SetName(fmt.Sprintf("%s-%.8s-1", backup.Name, backup.UID))
	s.SetNamespace("ns")
	s.SetUID(types.UID("snapshot-" + backup.Name))
	s.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-age).Truncate(time.Second)))
	s.SetLabels(map[string]string{snapshotClusterLabel: "uid", snapshotBackupLabel: string(backup.UID)})
	if complete {
		s.SetAnnotations(map[string]string{snapshotRestoreAnnotation: "{}"})
	}
	return s
}

func (r *SnapshotReconciler) names(t *testing.T) string {
	t.Helper()
	list, err := r.snapshots(context.Background(), snapshotCluster())
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for i := range list {
		names = append(names, strings.SplitN(list[i].GetName(), "-", 2)[0])
	}
	return strings.Join(names, " ")
}

func getBackupStatus(t *testing.T, c client.Client, name string) bestgresv1.BGBackupStatus {
	t.Helper()
	backup := &bestgresv1.BGBackup{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "ns"}, backup); err != nil {
		t.Fatal(err)
	}
	return backup.Status
}

func TestVolumeSnapshotFromRequestToCompletion(t *testing.T) {
	ctx := context.Background()
	r := snapshotReconciler(t, interceptor.Funcs{}, snapshotCluster(), requestedSnapshot("b", bestgresv1.SnapshotRequested))
	storage := func(status map[string]any) {
		t.Helper()
		list, err := r.snapshots(ctx, snapshotCluster())
		if err != nil || len(list) != 1 {
			t.Fatalf("%d snapshots, %v", len(list), err)
		}
		list[0].Object["status"] = status
		if err := r.Update(ctx, &list[0]); err != nil {
			t.Fatal(err)
		}
	}

	if r.run(t).RequeueAfter != snapshotPollInterval {
		t.Error("the operator does not wait for the snapshot")
	}
	r.run(t) // must not create a second one
	list, _ := r.snapshots(ctx, snapshotCluster())
	if len(list) != 1 || len(list[0].GetOwnerReferences()) != 0 {
		t.Fatalf("snapshots: %v", list)
	}
	source, _, _ := unstructured.NestedString(list[0].Object, "spec", "source", "persistentVolumeClaimName")
	class, _, _ := unstructured.NestedString(list[0].Object, "spec", "volumeSnapshotClassName")
	if source != "pgdata-main-1" || class != "fast" {
		t.Errorf("volume %q, class %q", source, class)
	}

	storage(map[string]any{"error": map[string]any{"message": "quota"}})
	r.run(t)
	if status := getBackupStatus(t, r.Client, "b"); status.Snapshot.Message != "quota" || status.Snapshot.Step != bestgresv1.SnapshotRequested {
		t.Errorf("status: %+v", status.Snapshot)
	}
	storage(map[string]any{"creationTime": "2026-01-02T03:04:05Z", "readyToUse": false})
	r.run(t)
	status := getBackupStatus(t, r.Client, "b")
	if status.Snapshot.Step != bestgresv1.SnapshotTaken || !status.Snapshot.Time.Equal(ptr.To(metav1.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))) {
		t.Fatalf("status: %+v", status.Snapshot)
	}

	// The pod ends the backup mode, while the storage still copies
	backup := &bestgresv1.BGBackup{}
	if err := r.Get(ctx, types.NamespacedName{Name: "b", Namespace: "ns"}, backup); err != nil {
		t.Fatal(err)
	}
	backup.Status.Snapshot.Step, backup.Status.Snapshot.LabelFile = bestgresv1.SnapshotArchived, "label"
	if err := r.Status().Update(ctx, backup); err != nil {
		t.Fatal(err)
	}
	if r.run(t).RequeueAfter != snapshotCopyInterval || getBackupStatus(t, r.Client, "b").Phase != bestgresv1.BackupRunning {
		t.Error("the backup completed before the snapshot is ready")
	}
	storage(map[string]any{"creationTime": "2026-01-02T03:04:05Z", "readyToUse": true, "restoreSize": "10Gi"})
	r.run(t)
	status = getBackupStatus(t, r.Client, "b")
	want := bestgresv1.SnapshotSource{Name: "b-uid-b-1", ID: "uid-b-1", LabelFile: "label"}
	if status.Phase != bestgresv1.BackupCompleted || status.Restore == nil || *status.Restore.Snapshot != want || status.DatabaseBytes != 10<<30 {
		t.Fatalf("status: %+v", status)
	}
	if status.Restore.Repository.Path == "" || status.Restore.Repository.S3.Bucket != "b" {
		t.Errorf("repository: %+v", status.Restore.Repository)
	}
	list, _ = r.snapshots(ctx, snapshotCluster())
	restore := &bestgresv1.RestoreSpec{}
	if err := json.Unmarshal([]byte(list[0].GetAnnotations()[snapshotRestoreAnnotation]), restore); err != nil || *restore.Snapshot != want {
		t.Errorf("the VolumeSnapshot does not say how to restore it: %v %+v", err, restore)
	}
}

func TestVolumeSnapshotIsRefused(t *testing.T) {
	createFails := func(err error) interceptor.Funcs {
		return interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
			if object.GetObjectKind().GroupVersionKind() == volumeSnapshotKind {
				return err
			}
			return c.Create(ctx, object, options...)
		}}
	}
	for name, test := range map[string]struct {
		funcs  interceptor.Funcs
		change func(*bestgresv1.BGBackup)
		others []client.Object
		want   string
	}{
		"no CRDs":             {funcs: createFails(&meta.NoKindMatchError{GroupKind: volumeSnapshotKind.GroupKind()}), want: "no VolumeSnapshots"},
		"not allowed":         {funcs: createFails(errors.NewForbidden(schema.GroupResource{Resource: "volumesnapshots"}, "b", fmt.Errorf("quota used"))), want: "quota used"},
		"volume of another":   {change: func(b *bestgresv1.BGBackup) { b.Status.Pod = "other-0" }, want: "not a pod of this cluster"},
		"second for a backup": {change: func(b *bestgresv1.BGBackup) { b.Status.Attempts = 2 }, others: []client.Object{volumeSnapshot(requestedSnapshot("b", ""), 0, true)}, want: "has a snapshot already"},
	} {
		t.Run(name, func(t *testing.T) {
			backup := requestedSnapshot("b", bestgresv1.SnapshotRequested)
			if test.change != nil {
				test.change(backup)
			}
			r := snapshotReconciler(t, test.funcs, append(test.others, snapshotCluster(), backup)...)
			r.run(t)
			status := getBackupStatus(t, r.Client, "b").Snapshot
			if status.Step != bestgresv1.SnapshotRefused || !strings.Contains(status.Message, test.want) {
				t.Errorf("status: %+v", status)
			}
			if list, _ := r.snapshots(context.Background(), snapshotCluster()); len(list) != len(test.others) {
				t.Errorf("%d snapshots", len(list))
			}
		})
	}
}

func TestVolumeSnapshotDeletedBeforeCompletion(t *testing.T) {
	backup := requestedSnapshot("b", bestgresv1.SnapshotArchived)
	backup.Status.Snapshot.Name = "b-uid-b-1"
	r := snapshotReconciler(t, interceptor.Funcs{}, snapshotCluster(), backup)
	r.run(t)
	if status := getBackupStatus(t, r.Client, "b"); status.Phase != bestgresv1.BackupFailed || !strings.Contains(status.Error, "was deleted") {
		t.Errorf("status: %+v", status)
	}
}

func TestOldVolumeSnapshotsAreDeleted(t *testing.T) {
	completed := func(name string) *bestgresv1.BGBackup {
		b := requestedSnapshot(name, bestgresv1.SnapshotArchived)
		b.Status.Phase, b.Status.Restore, b.Status.Snapshot.Name = bestgresv1.BackupCompleted, &bestgresv1.RestoreSpec{}, name+"-uid-"+name+"-1"
		return b
	}
	failed, running := requestedSnapshot("f", ""), requestedSnapshot("r", bestgresv1.SnapshotTaken)
	failed.Status.Phase, failed.Status.Snapshot = bestgresv1.BackupPending, nil
	running.Status.Snapshot.Name = "r-uid-r-1"
	foreign := volumeSnapshot(requestedSnapshot("x", ""), 99*time.Hour, true)
	foreign.SetLabels(map[string]string{snapshotClusterLabel: "predecessor"})

	// c has no BGBackup any more, which must not matter
	objects := []client.Object{completed("a"), completed("b"), completed("d"), failed, running, foreign,
		volumeSnapshot(completed("a"), 4*time.Hour, true), volumeSnapshot(completed("b"), 3*time.Hour, true), volumeSnapshot(completed("c"), 2*time.Hour, true),
		volumeSnapshot(failed, time.Hour, false), volumeSnapshot(running, time.Minute, false)}
	r := snapshotReconciler(t, interceptor.Funcs{}, append(objects, snapshotCluster())...)
	r.run(t)
	if got := r.names(t); got != "b c r" {
		t.Errorf("left: %s", got)
	}
	for name, want := range map[string]bestgresv1.BackupPhase{"a": bestgresv1.BackupExpired, "b": bestgresv1.BackupCompleted, "d": bestgresv1.BackupExpired, "r": bestgresv1.BackupRunning} {
		if status := getBackupStatus(t, r.Client, name); status.Phase != want || (status.Restore != nil) != (want == bestgresv1.BackupCompleted) {
			t.Errorf("%s: %+v", name, status)
		}
	}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(foreign), newVolumeSnapshot()); err != nil {
		t.Errorf("the snapshot of an earlier cluster: %v", err)
	}

	// Without the setting nobody said how many to keep
	cluster := snapshotCluster()
	cluster.Spec.Backup.Snapshots = nil
	r = snapshotReconciler(t, interceptor.Funcs{}, append(objects, cluster)...)
	r.run(t)
	if got := r.names(t); got != "a b c r" {
		t.Errorf("left without the setting: %s", got)
	}
}

func TestVolumeIsMadeFromSnapshot(t *testing.T) {
	ctx := context.Background()
	restored := func(change func(*bestgresv1.BGCluster)) *bestgresv1.BGCluster {
		c := snapshotCluster()
		c.Spec.Backup = nil
		c.Spec.Restore = &bestgresv1.RestoreSpec{Snapshot: &bestgresv1.SnapshotSource{Name: "b-uid-b-1", ID: "uid-b-1", LabelFile: "l"}}
		if change != nil {
			change(c)
		}
		return c
	}
	snapshot := volumeSnapshot(requestedSnapshot("b", ""), 0, true)
	snapshot.Object["status"] = map[string]any{"restoreSize": "10Gi"}
	claim := func(name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: labelsForBGCluster(restored(nil))}}
	}
	deleted := claim("pgdata-main-1")
	deleted.DeletionTimestamp, deleted.Finalizers = ptr.To(metav1.Now()), []string{"kubernetes.io/pvc-protection"}

	for name, test := range map[string]struct {
		change  func(*bestgresv1.BGCluster)
		objects []client.Object
		problem string
		created bool
	}{
		"new cluster":               {objects: []client.Object{snapshot}, created: true},
		"no snapshot":               {problem: "there is no VolumeSnapshot"},
		"volume too small":          {change: func(c *bestgresv1.BGCluster) { c.Spec.VolumeSpec.PersistentVolumeSize = "9Gi" }, objects: []client.Object{snapshot}, problem: "at least 10Gi"},
		"volume of a second pod":    {objects: []client.Object{snapshot, claim("pgdata-main-1")}},
		"old volume being deleted":  {objects: []client.Object{snapshot, deleted}, problem: "to go away"},
		"cluster had data":          {change: func(c *bestgresv1.BGCluster) { c.Annotations = map[string]string{initializedAnnotation: "true"} }, objects: []client.Object{snapshot}},
		"restore from a repository": {change: func(c *bestgresv1.BGCluster) { c.Spec.Restore.Snapshot = nil }, objects: []client.Object{snapshot}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := restored(test.change)
			s := snapshotReconciler(t, interceptor.Funcs{}, append(test.objects, cluster)...)
			r := &BGClusterReconciler{Client: s.Client, Scheme: s.Scheme}
			err := r.reconcileRestoredVolume(ctx, cluster)
			if test.problem == "" && err != nil || test.problem != "" && (err == nil || !strings.Contains(err.Error(), test.problem)) {
				t.Errorf("problem: %v", err)
			}
			created := &corev1.PersistentVolumeClaim{}
			err = r.Get(ctx, types.NamespacedName{Name: "pgdata-main-0", Namespace: "ns"}, created)
			if (err == nil) != test.created {
				t.Fatalf("volume: %v", err)
			}
			if test.created && (created.Spec.DataSource == nil || created.Spec.DataSource.Name != "b-uid-b-1" || created.Spec.DataSource.Kind != "VolumeSnapshot" ||
				created.Spec.Resources.Requests.Storage().String() != "10Gi") {
				t.Errorf("spec: %+v", created.Spec)
			}
		})
	}
}

func TestSnapshotSchedule(t *testing.T) {
	cluster := backupCluster(bestgresv1.BackupSchedule{Cron: "0 * * * *", Type: bestgresv1.BackupSnapshot})
	if _, err := reconcileBackup(backupReconciler(t, cluster, credentials("k")), backupClusterCreated.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "needs backup.snapshots") {
		t.Errorf("a schedule for snapshots without the settings: %v", err)
	}

	cluster.Spec.Backup.Snapshots = &bestgresv1.SnapshotSettings{Keep: 3}
	manual := requestedSnapshot("manual", bestgresv1.SnapshotTaken)
	r := backupReconciler(t, cluster, credentials("k"), manual)
	for range 2 {
		if _, err := reconcileBackup(r, backupClusterCreated.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	// The repository gets its first backup in spite of the snapshot
	if names := backupNames(t, r); names != "main-initial main-snapshot-202601011300 manual" {
		t.Errorf("backups: %s", names)
	}
}
