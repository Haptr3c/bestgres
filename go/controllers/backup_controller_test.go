package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var backupClusterCreated = time.Date(2026, 1, 1, 12, 30, 0, 0, time.UTC)

func backupCluster(schedules ...bestgresv1.BackupSchedule) *bestgresv1.BGCluster {
	return &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "ns", UID: "uid", CreationTimestamp: metav1.NewTime(backupClusterCreated)},
		Spec: bestgresv1.BGClusterSpec{Backup: &bestgresv1.BackupSpec{
			Repository: bestgresv1.BackupRepository{S3: bestgresv1.S3Repository{
				Bucket: "b", Region: "r", Endpoint: "e", CredentialsSecret: "creds",
			}},
			Schedules: schedules,
		}},
	}
}

func credentials(id string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "creds", Namespace: "ns"},
		Data:       map[string][]byte{"access-key-id": []byte(id), "secret-access-key": []byte("s")},
	}
}

func backupReconciler(t *testing.T, objects ...client.Object) *BackupReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&bestgresv1.BGCluster{}, &bestgresv1.BGBackup{}).Build()
	return &BackupReconciler{Client: c, Scheme: scheme}
}

func reconcileBackup(r *BackupReconciler, now time.Time) (ctrl.Result, error) {
	r.Now = func() time.Time { return now }
	return r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "main", Namespace: "ns"}})
}

func backupNames(t *testing.T, r *BackupReconciler) string {
	t.Helper()
	list := &bestgresv1.BGBackupList{}
	if err := r.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range list.Items {
		names = append(names, b.Name)
	}
	return strings.Join(names, " ")
}

func TestScheduledBackups(t *testing.T) {
	r := backupReconciler(t, credentials("id"), backupCluster(bestgresv1.BackupSchedule{Cron: "0 * * * *", Type: "incremental"}))

	at := func(minutes int) time.Time { return backupClusterCreated.Add(time.Duration(minutes) * time.Minute) }
	for _, step := range []struct {
		minutes int
		want    string
		next    time.Duration
	}{
		{1, "main-initial", 29 * time.Minute},
		{2, "main-initial", 28 * time.Minute}, // 12:00 was before the cluster existed
		{31, "main-incremental-202601011300 main-initial", 59 * time.Minute},
		{32, "main-incremental-202601011300 main-initial", 58 * time.Minute},
	} {
		result, err := reconcileBackup(r, at(step.minutes))
		if err != nil {
			t.Fatal(err)
		}
		if got := backupNames(t, r); got != step.want || result.RequeueAfter != step.next {
			t.Errorf("after %d minutes: got %q and next in %v, want %q and %v", step.minutes, got, result.RequeueAfter, step.want, step.next)
		}
	}
}

func TestBackupsOfADeletedNamesakeDoNotCount(t *testing.T) {
	started := metav1.NewTime(backupClusterCreated.Add(-time.Hour))
	old := &bestgresv1.BGBackup{ObjectMeta: metav1.ObjectMeta{Name: "old", Namespace: "ns"},
		Spec: bestgresv1.BGBackupSpec{BGCluster: "main"}, Status: bestgresv1.BGBackupStatus{StartTime: &started}}
	r := backupReconciler(t, credentials("id"), old, backupCluster())
	if _, err := reconcileBackup(r, backupClusterCreated); err != nil {
		t.Fatal(err)
	}
	if got := backupNames(t, r); got != "main-initial old" {
		t.Errorf("got %q", got)
	}
}

func TestOldMissedScheduleIsSkipped(t *testing.T) {
	existing := &bestgresv1.BGBackup{ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: "ns"}, Spec: bestgresv1.BGBackupSpec{BGCluster: "main"}}
	r := backupReconciler(t, credentials("id"), existing, backupCluster(bestgresv1.BackupSchedule{Cron: "0 2 * * *", Type: "full"}))
	if _, err := reconcileBackup(r, time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if got := backupNames(t, r); got != "mine" {
		t.Errorf("got %q", got)
	}
}

func TestRotatedCredentialsReachThePods(t *testing.T) {
	r := backupReconciler(t, credentials("old"), backupCluster())
	conf := func() string {
		if _, err := reconcileBackup(r, backupClusterCreated); err != nil {
			t.Fatal(err)
		}
		s := &corev1.Secret{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: "main-pgbackrest", Namespace: "ns"}, s); err != nil {
			t.Fatal(err)
		}
		return string(s.Data[pgbackrest.ConfigKey])
	}
	if !strings.Contains(conf(), "repo1-s3-key=old\n") {
		t.Fatal("credentials are missing")
	}

	rotated := &corev1.Secret{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "creds", Namespace: "ns"}, rotated); err != nil {
		t.Fatal(err)
	}
	rotated.Data["access-key-id"] = []byte("new")
	if err := r.Update(context.Background(), rotated); err != nil {
		t.Fatal(err)
	}
	if got := r.clustersUsingSecret(context.Background(), rotated); len(got) != 1 || got[0].Name != "main" {
		t.Errorf("a changed secret updates %v", got)
	}
	if !strings.Contains(conf(), "repo1-s3-key=new\n") {
		t.Error("rotated credentials were not picked up")
	}
}

func TestBackupProblemsAreReported(t *testing.T) {
	unsafe := backupCluster()
	unsafe.Spec.Restore = &bestgresv1.RestoreSpec{Repository: unsafe.Spec.Backup.Repository}
	unsafe.Spec.Restore.Repository.Path = "/ns/main/uid" // the default path of this cluster's own backups

	for want, r := range map[string]*BackupReconciler{
		"same repository path": backupReconciler(t, credentials("id"), unsafe),
		"secret creds":         backupReconciler(t, backupCluster()),
		"backup schedule":      backupReconciler(t, credentials("id"), backupCluster(bestgresv1.BackupSchedule{Cron: "daily"})),
	} {
		if _, err := reconcileBackup(r, backupClusterCreated); err == nil {
			t.Errorf("%s: no error", want)
		}
		got := &bestgresv1.BGCluster{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: "main", Namespace: "ns"}, got); err != nil {
			t.Fatal(err)
		}
		if got.Status.Backup == nil || !strings.Contains(got.Status.Backup.Message, want) {
			t.Errorf("status does not mention %q: %+v", want, got.Status.Backup)
		}
	}
}
