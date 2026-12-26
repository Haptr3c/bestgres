package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"

	"github.com/prometheus/client_golang/prometheus/testutil"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var drillsStart = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// drillTest carries out drills. The test plays the other controllers and the Jobs.
type drillTest struct {
	*testing.T
	client.Client
	r   *RestoreDrillReconciler
	now time.Time
}

func newDrillTest(t *testing.T, objects ...client.Object) *drillTest {
	c, scheme := newFakeClient(t, objects...)
	test := &drillTest{T: t, Client: c, now: drillsStart}
	test.r = &RestoreDrillReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return test.now }}
	return test
}

// step runs the controller once and returns the drill. It is nil when the drill is gone.
func (d *drillTest) step(name string) *bestgresv1.BGRestoreDrill {
	d.Helper()
	if _, err := d.r.Reconcile(context.Background(), request(name)); err != nil {
		d.Fatalf("reconcile %s: %v", name, err)
	}
	drill := &bestgresv1.BGRestoreDrill{}
	err := d.Get(context.Background(), request(name).NamespacedName, drill)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		d.Fatal(err)
	}
	return drill
}

func (d *drillTest) expect(name string, phase bestgresv1.RestoreDrillPhase, message string) *bestgresv1.BGRestoreDrill {
	d.Helper()
	drill := d.step(name)
	if drill.Status.Phase != phase || !strings.Contains(drill.Status.Message, message) {
		d.Fatalf("got %s %q, want %s %q", drill.Status.Phase, drill.Status.Message, phase, message)
	}
	return drill
}

func (d *drillTest) exists(name string, object client.Object) bool {
	d.Helper()
	err := d.Get(context.Background(), types.NamespacedName{Name: name, Namespace: testNamespace}, object)
	if client.IgnoreNotFound(err) != nil {
		d.Fatal(err)
	}
	return err == nil
}

func (d *drillTest) create(objects ...client.Object) {
	d.Helper()
	for _, object := range objects {
		if err := d.Create(context.Background(), object); err != nil {
			d.Fatal(err)
		}
	}
}

// finish ends a Job with a result
func (d *drillTest) finish(name string, result dbjob.Result, condition batchv1.JobConditionType) {
	d.Helper()
	job := get(d.T, d.Client, name, &batchv1.Job{})
	message, err := json.Marshal(result)
	if err != nil {
		d.Fatal(err)
	}
	d.create(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-pod", Namespace: testNamespace, Labels: map[string]string{"job-name": name, batchv1.JobNameLabel: name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Message: string(message), FinishedAt: metav1.NewTime(d.now)}}}}},
	})
	job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
	if err := d.Status().Update(context.Background(), job); err != nil {
		d.Fatal(err)
	}
}

func drillSourceCluster() *bestgresv1.BGCluster {
	source := newCluster("db", 3)
	source.UID = "source"
	source.Spec.Audit = &bestgresv1.AuditSpec{Role: "auditor"}
	source.Spec.Backup = &bestgresv1.BackupSpec{Repository: bestgresv1.BackupRepository{S3: bestgresv1.S3Repository{Bucket: "b"}}}
	source.Status.Backup = &bestgresv1.ClusterBackupStatus{LastBackup: "20260101-000000F"}
	return source
}

func newDrill(name string, minutes int) *bestgresv1.BGRestoreDrill {
	return &bestgresv1.BGRestoreDrill{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: types.UID(name + "-0123456789-uid"),
			CreationTimestamp: metav1.NewTime(drillsStart.Add(time.Duration(minutes) * time.Minute))},
		Spec: bestgresv1.BGRestoreDrillSpec{BGCluster: "db"},
	}
}

// restoring brings a drill to the point where the temporary cluster exists
func (d *drillTest) restoring(name string) *bestgresv1.BGRestoreDrill {
	d.Helper()
	d.expect(name, bestgresv1.RestoreDrillPending, "making a restore point")
	drill := d.expect(name, bestgresv1.RestoreDrillPending, "making a restore point")
	d.finish(drill.Status.Cluster+"-mark", dbjob.Result{RestorePoint: &dbjob.RestorePoint{Name: "point", Timeline: 4, Time: drillsStart}}, batchv1.JobComplete)
	return d.expect(name, bestgresv1.RestoreDrillRestoring, "")
}

func (d *drillTest) setReady(name string) {
	d.Helper()
	copied := get(d.T, d.Client, name, &bestgresv1.BGCluster{})
	copied.Status.Phase = bestgresv1.ClusterReady
	if err := d.Status().Update(context.Background(), copied); err != nil {
		d.Fatal(err)
	}
}

func TestRestoreDrill(t *testing.T) {
	spec := newDrill("one", 0)
	spec.Spec.Checks = []bestgresv1.RestoreDrillCheck{{Name: "rows", SQL: "SELECT true"}}
	d := newDrillTest(t, drillSourceCluster(), spec)

	// The backup is chosen before the restore point exists, so it is certainly older
	drill := d.expect("one", bestgresv1.RestoreDrillPending, "making a restore point")
	if drill.Status.Restore == nil || drill.Status.Restore.BackupLabel != "20260101-000000F" || d.exists(drill.Status.Cluster+"-mark", &batchv1.Job{}) {
		t.Fatalf("the backup has to be in the status before the Job starts: %+v", drill.Status)
	}
	// A newer backup does not change the choice
	source := get(t, d.Client, "db", &bestgresv1.BGCluster{})
	source.Status.Backup.LastBackup = "20260101-120000F"
	if err := d.Status().Update(context.Background(), source); err != nil {
		t.Fatal(err)
	}
	drill = d.restoring("one")

	copied := get(t, d.Client, drill.Status.Cluster, &bestgresv1.BGCluster{})
	restore := copied.Spec.Restore
	if restore.BackupLabel != "20260101-000000F" || restore.TargetName != "point" || restore.TargetTimeline != 4 || restore.Repository.Path == "" {
		t.Errorf("wrong restore: %+v", restore)
	}
	if copied.Spec.Instances != 1 || copied.Spec.Backup != nil || copied.Spec.Audit == nil || !isRestoreDrill(copied) || !metav1.IsControlledBy(copied, drill) {
		t.Errorf("wrong temporary cluster: %+v", copied)
	}

	d.now = d.now.Add(90 * time.Second)
	d.setReady(copied.Name)
	if drill = d.expect("one", bestgresv1.RestoreDrillVerifying, ""); drill.Status.RestoreSeconds != 90 {
		t.Errorf("the restore took %d seconds", drill.Status.RestoreSeconds)
	}
	d.expect("one", bestgresv1.RestoreDrillVerifying, "checking the restored data of "+copied.Name)
	job := get(t, d.Client, copied.Name+"-verify", &batchv1.Job{})
	encoded := ""
	for _, variable := range job.Spec.Template.Spec.Containers[0].Env {
		if variable.Name == dbjob.SpecVariable {
			encoded = variable.Value
		}
		if variable.Name == dbjob.HostVariable && variable.Value != copied.Name {
			t.Errorf("the checks run in %s", variable.Value)
		}
	}
	if !strings.Contains(encoded, `"checkData":true`) || !strings.Contains(encoded, "SELECT true") {
		t.Errorf("wrong checks: %s", encoded)
	}
	d.finish(job.Name, dbjob.Result{Message: "fine", DatabaseBytes: 42}, batchv1.JobComplete)
	if drill = d.expect("one", bestgresv1.RestoreDrillSucceeded, "fine"); drill.Status.DatabaseBytes != 42 || drill.Status.CompletionTime == nil {
		t.Errorf("wrong result: %+v", drill.Status)
	}
}

func TestRestoreDrillCleansUpOnlyItsOwn(t *testing.T) {
	d := newDrillTest(t, drillSourceCluster(), newDrill("one", 0))
	name := d.restoring("one").Status.Cluster
	owned := func(cluster string) map[string]string {
		return map[string]string{bestgresv1.RestoreDrillLabel: cluster}
	}
	claim := func(name string, labels map[string]string) client.Object {
		return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: labels}}
	}
	d.create(
		claim("pgdata-"+name+"-0", owned(name)), claim("pgdata-db-0", map[string]string{bgClusterNameLabel: "db"}), claim("pgdata-other-0", owned("drill-other")),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name + "-config", Namespace: testNamespace, Labels: map[string]string{"cluster-name": name}}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: testNamespace, Labels: map[string]string{"cluster-name": "db"}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: testNamespace, Labels: owned(name)}})

	if err := d.Delete(context.Background(), newDrill("one", 0)); err != nil {
		t.Fatal(err)
	}
	d.step("one") // deletes the cluster
	if d.exists(name, &bestgresv1.BGCluster{}) {
		t.Error("the temporary cluster is still there")
	}
	if d.step("one") == nil || !d.exists("pgdata-"+name+"-0", &corev1.PersistentVolumeClaim{}) {
		t.Fatal("volumes must stay until the pods are gone")
	}
	if err := d.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: testNamespace}}); err != nil {
		t.Fatal(err)
	}
	d.step("one")
	if d.step("one") != nil {
		t.Error("the drill is still there")
	}
	claims, configMaps := &corev1.PersistentVolumeClaimList{}, &corev1.ConfigMapList{}
	if err := d.List(context.Background(), claims); err != nil {
		t.Fatal(err)
	}
	if err := d.List(context.Background(), configMaps); err != nil {
		t.Fatal(err)
	}
	if len(claims.Items) != 2 || len(configMaps.Items) != 1 || !d.exists("db", &bestgresv1.BGCluster{}) {
		t.Errorf("wrong objects are left: %v %v", claims.Items, configMaps.Items)
	}
}

func TestRestoreDrillLeavesAForeignClusterAlone(t *testing.T) {
	drill := newDrill("one", 0)
	foreign := newCluster(drillClusterName(drill), 1)
	d := newDrillTest(t, drillSourceCluster(), drill, foreign)
	d.restoring("one")
	if err := d.Delete(context.Background(), newDrill("one", 0)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		d.step("one")
	}
	if !d.exists(foreign.Name, &bestgresv1.BGCluster{}) {
		t.Error("a cluster that the drill did not create was deleted")
	}
}

func TestRestoreDrillFailures(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*bestgresv1.BGCluster)
		message string
	}{
		"no backups": {func(c *bestgresv1.BGCluster) { c.Spec.Backup = nil }, "backups are not turned on"},
		"standby":    {func(c *bestgresv1.BGCluster) { c.Spec.Standby = &bestgresv1.StandbySpec{} }, "is a standby"},
		"member":     {func(c *bestgresv1.BGCluster) { c.Labels = map[string]string{bgClusterPartOfLabel: "sh"} }, "Set bgShardedCluster to sh"},
		"temporary":  {func(c *bestgresv1.BGCluster) { c.Labels = map[string]string{bestgresv1.RestoreDrillLabel: "x"} }, "temporary cluster of another drill"},
	} {
		t.Run(name, func(t *testing.T) {
			source := drillSourceCluster()
			test.prepare(source)
			newDrillTest(t, source, newDrill("one", 0)).expect("one", bestgresv1.RestoreDrillFailed, test.message)
		})
	}
	t.Run("no source", func(t *testing.T) {
		newDrillTest(t, newDrill("one", 0)).expect("one", bestgresv1.RestoreDrillFailed, "no BGCluster db")
	})
	t.Run("restore point", func(t *testing.T) {
		d := newDrillTest(t, drillSourceCluster(), newDrill("one", 0))
		d.step("one")
		drill := d.step("one")
		d.finish(drill.Status.Cluster+"-mark", dbjob.Result{Message: "no archive"}, batchv1.JobFailed)
		d.expect("one", bestgresv1.RestoreDrillFailed, "cannot make a restore point in db: no archive")
	})
	t.Run("restore", func(t *testing.T) {
		d := newDrillTest(t, drillSourceCluster(), newDrill("one", 0))
		cluster := d.restoring("one").Status.Cluster
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: cluster + "-0", Namespace: testNamespace, Labels: map[string]string{bestgresv1.RestoreDrillLabel: cluster}}}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 2}}
		d.create(pod)
		d.expect("one", bestgresv1.RestoreDrillRestoring, "")
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: 3, LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "recovery ended before configured recovery target was reached"}}}}
		if err := d.Status().Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		d.expect("one", bestgresv1.RestoreDrillFailed, "3 times in "+cluster+"-0: recovery ended before configured recovery target was reached")
	})
	t.Run("damage", func(t *testing.T) {
		d := newDrillTest(t, drillSourceCluster(), newDrill("one", 0))
		cluster := d.restoring("one").Status.Cluster
		d.setReady(cluster)
		d.step("one")
		d.step("one")
		d.finish(cluster+"-verify", dbjob.Result{Message: "damaged"}, batchv1.JobFailed)
		d.expect("one", bestgresv1.RestoreDrillFailed, cluster+": damaged")
	})
	t.Run("cluster deleted", func(t *testing.T) {
		d := newDrillTest(t, drillSourceCluster(), newDrill("one", 0))
		cluster := d.restoring("one").Status.Cluster
		if err := d.Delete(context.Background(), get(t, d.Client, cluster, &bestgresv1.BGCluster{})); err != nil {
			t.Fatal(err)
		}
		d.expect("one", bestgresv1.RestoreDrillFailed, "was deleted")
	})
	t.Run("timeout", func(t *testing.T) {
		drill := newDrill("one", 0)
		drill.Spec.Timeout = "1h"
		d := newDrillTest(t, drillSourceCluster(), drill)
		d.restoring("one")
		d.now = d.now.Add(time.Hour)
		d.expect("one", bestgresv1.RestoreDrillRestoring, "")
		d.now = d.now.Add(time.Second)
		d.expect("one", bestgresv1.RestoreDrillFailed, "not finished after 1h0m0s")
	})
}

func TestRestoreDrillsOfAClusterRunOneAtATime(t *testing.T) {
	d := newDrillTest(t, drillSourceCluster(), newDrill("first", 0), newDrill("second", 1))
	if drill := d.expect("second", bestgresv1.RestoreDrillPending, "waiting for the end of drill first"); drill.Status.StartTime != nil {
		t.Error("the time that the drill waits must not count")
	}
	d.restoring("first")
	if err := d.Delete(context.Background(), newDrill("first", 0)); err != nil {
		t.Fatal(err)
	}
	d.step("second")
	d.expect("second", bestgresv1.RestoreDrillPending, "waiting for the end of drill first") // until it is cleaned up
	for range 3 {
		d.step("first")
	}
	d.expect("second", bestgresv1.RestoreDrillPending, "making a restore point")
}

// The temporary cluster must not get settings that have effects outside of it. A new field of the spec has
// to be added here, after a decision whether drills need it.
func TestDrillMemberSpecOnlyHasKnownFields(t *testing.T) {
	source := newCluster("db", 3)
	value := reflect.ValueOf(&source.Spec).Elem()
	for i := range value.NumField() {
		if field := value.Field(i); field.Kind() == reflect.Pointer {
			field.Set(reflect.New(field.Type().Elem()))
		}
	}
	source.Spec.BootstrapSQL = []string{"x"}
	source.Spec.Extensions = []bestgresv1.ExtensionSpec{{Name: "vector"}} // added by the caller, as running
	spec := drillMemberSpec(source, &bestgresv1.RestoreDrillSettings{StorageClass: "cheap"})
	if spec.VolumeSpec.StorageClass != "cheap" || spec.VolumeSpec.PersistentVolumeSize != "1Gi" {
		t.Errorf("wrong volumes: %+v", spec.VolumeSpec)
	}
	copied, known := []string{}, []string{"Instances", "ReplicationMode", "VolumeSpec", "Image", "PatroniLogLevel", "Resources", "Postgresql", "Scheduling", "NetworkPolicy"}
	value = reflect.ValueOf(spec)
	for i := range value.NumField() {
		if !value.Field(i).IsZero() {
			copied = append(copied, value.Type().Field(i).Name)
		}
	}
	for _, name := range copied {
		if !slices.Contains(known, name) {
			t.Errorf("the temporary cluster gets the field %s", name)
		}
	}
}

func TestDrillPodsAreMarked(t *testing.T) {
	copied := newCluster("drill-x", 1)
	copied.Labels = map[string]string{bestgresv1.RestoreDrillLabel: "drill-x"}
	c, scheme := newFakeClient(t, copied)
	r := &BGClusterReconciler{Client: c, Scheme: scheme, Namespace: testNamespace}
	set := r.createStatefulSetObject(copied, "")
	if set.Labels[bestgresv1.RestoreDrillLabel] != "drill-x" || set.Spec.Template.Labels[bestgresv1.RestoreDrillLabel] != "drill-x" {
		t.Error("the pods have no label, so the cleanup does not wait for them")
	}
	for _, claim := range set.Spec.VolumeClaimTemplates {
		if claim.Labels[bestgresv1.RestoreDrillLabel] != "drill-x" {
			t.Errorf("volume %s would stay", claim.Name)
		}
	}
	for _, claim := range r.createStatefulSetObject(newCluster("db", 1), "").Spec.VolumeClaimTemplates {
		if claim.Labels != nil {
			t.Error("volumes of other clusters must not change, because Kubernetes refuses that for a StatefulSet that exists")
		}
	}
}

func shardedDrillObjects() (*bestgresv1.BGShardedCluster, []client.Object) {
	member := *drillSourceCluster().Spec.DeepCopy()
	member.Audit = nil
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace, UID: "sh"},
		Spec:       bestgresv1.BGShardedClusterSpec{Shards: 2, Database: "app", Coordinator: member, Workers: member, Audit: &bestgresv1.AuditSpec{}},
		Status:     bestgresv1.BGShardedClusterStatus{Status: shardedClusterReady},
	}
	objects := []client.Object{sharded}
	for _, name := range shardedMemberNames("sh", 2) {
		cluster := drillSourceCluster()
		cluster.Name, cluster.UID = name, types.UID(name)
		objects = append(objects, cluster)
	}
	return sharded, objects
}

func TestShardedRestoreDrill(t *testing.T) {
	_, objects := shardedDrillObjects()
	spec := newDrill("one", 0)
	spec.Spec.BGCluster, spec.Spec.BGShardedCluster = "", "sh"
	spec.Spec.Checks = []bestgresv1.RestoreDrillCheck{{Name: "rows", SQL: "SELECT true"}}
	d := newDrillTest(t, append(objects, spec)...)

	drill := d.expect("one", bestgresv1.RestoreDrillPending, "making a restore point")
	point := get(t, d.Client, drill.Status.RestorePoint, &bestgresv1.BGRestorePoint{})
	d.expect("one", bestgresv1.RestoreDrillPending, "making a restore point")
	point.Status = bestgresv1.BGRestorePointStatus{Phase: bestgresv1.RestorePointCompleted, Time: ptr.To(metav1.NewTime(drillsStart)),
		Restore: &bestgresv1.ShardedRestoreSpec{Workers: make([]bestgresv1.RestoreSpec, 2)}}
	if err := d.Status().Update(context.Background(), point); err != nil {
		t.Fatal(err)
	}
	d.expect("one", bestgresv1.RestoreDrillRestoring, "")
	copied := get(t, d.Client, drill.Status.Cluster, &bestgresv1.BGShardedCluster{})
	if copied.Spec.Shards != 2 || copied.Spec.Database != "app" || copied.Spec.Restore == nil || !isRestoreDrill(copied) ||
		copied.Spec.Audit == nil || copied.Spec.Coordinator.Audit != nil || copied.Spec.Workers.Audit != nil || copied.Spec.Coordinator.Backup != nil || copied.Spec.Workers.Backup != nil || copied.Spec.RestorePointSchedule != "" {
		t.Errorf("wrong temporary cluster: %+v", copied.Spec)
	}
	copied.Status.Status = shardedClusterReady
	if err := d.Status().Update(context.Background(), copied); err != nil {
		t.Fatal(err)
	}
	names := shardedMemberNames(copied.Name, 2)
	for _, name := range names {
		member := newCluster(name, 1)
		member.UID = types.UID(name)
		d.create(member)
	}
	d.expect("one", bestgresv1.RestoreDrillVerifying, "")
	d.expect("one", bestgresv1.RestoreDrillVerifying, strings.Join(names, ", "))
	for i, name := range names {
		job := get(t, d.Client, name+"-verify", &batchv1.Job{})
		if checks := strings.Contains(fmt.Sprint(job.Spec.Template.Spec.Containers[0].Env), "SELECT true"); checks != (i == 0) {
			t.Errorf("%s runs the checks: %v", name, checks)
		}
		d.finish(name+"-verify", dbjob.Result{Message: "fine", DatabaseBytes: 10}, batchv1.JobComplete)
	}
	if drill = d.expect("one", bestgresv1.RestoreDrillSucceeded, "all 3 members"); drill.Status.DatabaseBytes != 30 {
		t.Errorf("wrong size %d", drill.Status.DatabaseBytes)
	}
}

func scheduledSource() *bestgresv1.BGCluster {
	source := drillSourceCluster()
	source.CreationTimestamp = metav1.NewTime(drillsStart)
	source.Spec.RestoreDrill = &bestgresv1.RestoreDrillSchedule{Schedule: "0 * * * *",
		RestoreDrillSettings: bestgresv1.RestoreDrillSettings{StorageClass: "cheap", Timeout: "1h"}}
	return source
}

func TestScheduledRestoreDrills(t *testing.T) {
	c, scheme := newFakeClient(t, scheduledSource())
	r := &RestoreDrillScheduler{Client: c, Scheme: scheme}
	at := func(minutes int) string {
		t.Helper()
		r.Now = func() time.Time { return drillsStart.Add(time.Duration(minutes) * time.Minute) }
		if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
			t.Fatal(err)
		}
		list := &bestgresv1.BGRestoreDrillList{}
		if err := c.List(context.Background(), list); err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, drill := range list.Items {
			names = append(names, strings.TrimPrefix(drill.Name, "db-drill-20260101"))
		}
		return strings.Join(names, " ")
	}
	if got := at(10); got != "" {
		t.Errorf("a drill for the time before the schedule existed: %q", got)
	}
	if got := at(61); got != "1300" {
		t.Errorf("got %q", got)
	}
	// The fake API server does not set it
	created := get(t, c, "db-drill-202601011300", &bestgresv1.BGRestoreDrill{})
	created.CreationTimestamp = metav1.NewTime(drillsStart.Add(time.Hour))
	if err := c.Update(context.Background(), created); err != nil {
		t.Fatal(err)
	}
	if got := at(121); got != "1300" {
		t.Errorf("a second drill started while the first runs: %q", got)
	}
	drill := get(t, c, "db-drill-202601011300", &bestgresv1.BGRestoreDrill{})
	if drill.Spec.BGCluster != "db" || drill.Spec.StorageClass != "cheap" || !metav1.IsControlledBy(drill, get(t, c, "db", &bestgresv1.BGCluster{})) {
		t.Errorf("wrong drill: %+v", drill)
	}
	drill.Status = bestgresv1.BGRestoreDrillStatus{Phase: bestgresv1.RestoreDrillFailed, Message: "why", CompletionTime: ptr.To(metav1.NewTime(drillsStart.Add(122 * time.Minute)))}
	if err := c.Status().Update(context.Background(), drill); err != nil {
		t.Fatal(err)
	}
	if got := at(123); got != "1300 1400" {
		t.Errorf("got %q", got)
	}
	summary := get(t, c, "db", &bestgresv1.BGCluster{}).Status.RestoreDrill
	if summary.Last != drill.Name || summary.Result != bestgresv1.RestoreDrillFailed || summary.Message != "why" || summary.LastSuccessTime != nil {
		t.Errorf("wrong summary: %+v", summary)
	}
}

func TestSummaryOutlivesTheDrills(t *testing.T) {
	over := func(name string, minutes int, phase bestgresv1.RestoreDrillPhase) *bestgresv1.BGRestoreDrill {
		drill := newDrill(name, minutes)
		drill.Status = bestgresv1.BGRestoreDrillStatus{Phase: phase, RestoreSeconds: int64(minutes), CompletionTime: ptr.To(metav1.NewTime(drillsStart.Add(time.Duration(minutes) * time.Minute)))}
		return drill
	}
	running := newDrill("running", 9)
	summary := summarizeDrills(nil, []*bestgresv1.BGRestoreDrill{running, over("bad", 3, bestgresv1.RestoreDrillFailed), over("good", 2, bestgresv1.RestoreDrillSucceeded), over("old", 1, bestgresv1.RestoreDrillSucceeded)})
	if summary.Last != "bad" || summary.Result != bestgresv1.RestoreDrillFailed || summary.RestoreSeconds != 2 {
		t.Errorf("wrong summary: %+v", summary)
	}
	if later := summarizeDrills(summary, nil); !reflect.DeepEqual(later, summary) {
		t.Errorf("the summary changed to %+v", later)
	}
}

func TestOldScheduledDrillsAreDeleted(t *testing.T) {
	objects, drills := []client.Object{}, []*bestgresv1.BGRestoreDrill{}
	add := func(name string, minutes int, phase bestgresv1.RestoreDrillPhase, scheduled bool, finalizers ...string) {
		drill := newDrill(name, minutes)
		drill.Status.Phase, drill.Finalizers = phase, finalizers
		if scheduled {
			drill.Labels = map[string]string{bestgresv1.ScheduledRestoreDrillLabel: "true"}
		}
		objects, drills = append(objects, drill), append(drills, drill)
	}
	add("failed", 0, bestgresv1.RestoreDrillFailed, true)
	add("mine", 0, bestgresv1.RestoreDrillSucceeded, false)
	add("dirty", 1, bestgresv1.RestoreDrillSucceeded, true, drillFinalizer)
	add("old", 2, bestgresv1.RestoreDrillSucceeded, true)
	for i := range drillHistory {
		add(fmt.Sprintf("new-%d", i), 3+i, bestgresv1.RestoreDrillSucceeded, true)
	}
	c, scheme := newFakeClient(t, objects...)
	r := &RestoreDrillScheduler{Client: c, Scheme: scheme}
	if err := r.prune(context.Background(), drills, drillsStart.Add(10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	list := &bestgresv1.BGRestoreDrillList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, drill := range list.Items {
		names = append(names, drill.Name)
	}
	if got := strings.Join(names, " "); got != "dirty failed mine new-0 new-1 new-2" {
		t.Errorf("got %q", got)
	}
}

func TestOverdueDrillsAndMetrics(t *testing.T) {
	source := scheduledSource()
	source.Status.RestoreDrill = &bestgresv1.RestoreDrillSummary{ScheduledSince: ptr.To(metav1.NewTime(drillsStart.Add(10 * time.Minute)))}
	overdue := func(minutes int) bool {
		return drillOverdue(clusterDrillSource(source), drillsStart.Add(time.Duration(minutes)*time.Minute))
	}
	// Due at 13:00 and 14:00, and a drill may take an hour
	if overdue(180) || !overdue(181) {
		t.Error("overdue at the wrong time")
	}
	source.Status.RestoreDrill.LastSuccessTime, source.Status.RestoreDrill.RestoreSeconds = ptr.To(metav1.NewTime(drillsStart.Add(65*time.Minute))), 30
	source.Status.RestoreDrill.Result = bestgresv1.RestoreDrillSucceeded
	if overdue(240) || !overdue(241) {
		t.Error("overdue at the wrong time after a success")
	}
	temporary, plain := newCluster("drill-x", 1), newCluster("plain", 1)
	temporary.Labels = map[string]string{bestgresv1.RestoreDrillLabel: "drill-x"}
	c, _ := newFakeClient(t, source, temporary, plain)
	expected := fmt.Sprintf(`
# HELP bestgres_cluster_restore_drill_failed Whether the latest finished restore drill failed
# TYPE bestgres_cluster_restore_drill_failed gauge
bestgres_cluster_restore_drill_failed{bgcluster="db"} 0
# HELP bestgres_cluster_restore_drill_last_success_time_seconds When a restore drill last succeeded, as Unix time
# TYPE bestgres_cluster_restore_drill_last_success_time_seconds gauge
bestgres_cluster_restore_drill_last_success_time_seconds{bgcluster="db"} %d
# HELP bestgres_cluster_restore_drill_overdue Whether restore drills are scheduled, but none succeeded for more than one interval
# TYPE bestgres_cluster_restore_drill_overdue gauge
bestgres_cluster_restore_drill_overdue{bgcluster="db"} 1
# HELP bestgres_cluster_restore_drill_restore_duration_seconds How long the restore took in the latest successful drill
# TYPE bestgres_cluster_restore_drill_restore_duration_seconds gauge
bestgres_cluster_restore_drill_restore_duration_seconds{bgcluster="db"} 30
`, drillsStart.Add(65*time.Minute).Unix())
	collector := &ClusterCollector{Client: c, Namespace: testNamespace}
	if err := testutil.CollectAndCompare(collector, strings.NewReader(expected),
		"bestgres_cluster_restore_drill_failed", "bestgres_cluster_restore_drill_last_success_time_seconds",
		"bestgres_cluster_restore_drill_overdue", "bestgres_cluster_restore_drill_restore_duration_seconds"); err != nil {
		t.Error(err)
	}
	if problems, err := testutil.CollectAndLint(collector); err != nil || len(problems) > 0 {
		t.Errorf("metric names: %v %v", problems, err)
	}
}
