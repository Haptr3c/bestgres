package controllers

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/extensions"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	image18   = "postgres:18"
	image19   = "postgres:19"
	imageNext = "postgres:19-next"

	version18 = `{"message":"","version":"18.7","major":18,"citusVersion":"14.4-1"}`
	version19 = `{"message":"","version":"19.0","major":19,"citusVersion":"15.0-1"}`
)

// upgradeTest drives an upgrade by playing Kubernetes and Patroni
type upgradeTest struct {
	*testing.T
	client.Client
	scheme *runtime.Scheme
}

func newUpgradeTest(t *testing.T, instances int32, change func(*bestgresv1.BGCluster)) upgradeTest {
	cluster := newCluster("db", instances)
	cluster.Annotations = map[string]string{initializedAnnotation: "true"}
	cluster.Spec.Image.Tag = image19
	cluster.Status.Image = image18
	if change != nil {
		change(cluster)
	}
	c, scheme := newFakeClient(t, cluster,
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: testNamespace,
			Annotations: map[string]string{"initialize": "1", "history": "[]", "config": "{}"}}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-leader", Namespace: testNamespace,
			Annotations: map[string]string{"leader": "db-0", "transitions": "0", "optime": "4096"}}})
	return upgradeTest{t, c, scheme}
}

func (u upgradeTest) reconcile() *bestgresv1.BGCluster {
	u.Helper()
	r := &BGClusterReconciler{Client: u.Client, Scheme: u.scheme, Namespace: testNamespace}
	if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
		u.Fatal(err)
	}
	return get(u.T, u.Client, "db", &bestgresv1.BGCluster{})
}

func (u upgradeTest) expect(phase bestgresv1.UpgradePhase, replicas int32, image string) *bestgresv1.BGCluster {
	u.Helper()
	cluster := u.reconcile()
	if cluster.Status.Upgrade == nil || cluster.Status.Upgrade.Phase != phase {
		u.Fatalf("upgrade = %+v, want %s", cluster.Status.Upgrade, phase)
	}
	cluster = u.reconcile() // The StatefulSet follows the status
	sts := get(u.T, u.Client, "db", &appsv1.StatefulSet{})
	if *sts.Spec.Replicas != replicas || sts.Spec.Template.Spec.Containers[0].Image != image {
		u.Fatalf("%s: %d replicas of %s, want %d of %s", phase, *sts.Spec.Replicas, sts.Spec.Template.Spec.Containers[0].Image, replicas, image)
	}
	return cluster
}

// finishJob ends the only Job that is still open
func (u upgradeTest) finishJob(op string, condition batchv1.JobConditionType, result, before string) {
	u.Helper()
	jobs := &batchv1.JobList{}
	if err := u.List(context.Background(), jobs); err != nil {
		u.Fatal(err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if len(job.Status.Conditions) > 0 {
			continue
		}
		if !strings.Contains(job.Name, op) {
			u.Fatalf("Job %s is open, want %s", job.Name, op)
		}
		u.endJob(job, condition, result, before)
		return
	}
	u.Fatalf("no open Job for %s", op)
}

func (u upgradeTest) endJob(job *batchv1.Job, condition batchv1.JobConditionType, result, before string) {
	u.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job.Name, Namespace: testNamespace, Labels: map[string]string{batchv1.JobNameLabel: job.Name}}}
	terminated := func(name, message string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: message}}}
	}
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{terminated("database", result)}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{terminated("init", ""), terminated(runningImageContainer, before)}
	if err := u.Create(context.Background(), pod); err != nil {
		u.Fatal(err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
	if err := u.Status().Update(context.Background(), job); err != nil {
		u.Fatal(err)
	}
}

func (u upgradeTest) addPod(name, role, image string) *corev1.Pod {
	u.Helper()
	cluster := get(u.T, u.Client, "db", &bestgresv1.BGCluster{})
	pod := newPod(cluster, name, role, metav1.Now().Time, true)
	pod.Spec.Containers = []corev1.Container{{Name: "db", Image: image}}
	if err := u.Create(context.Background(), pod); err != nil {
		u.Fatal(err)
	}
	return pod
}

// lead records a primary like Patroni. An empty name is what is left after it stopped.
func (u upgradeTest) lead(member, name string, transitions int) {
	u.Helper()
	leader := get(u.T, u.Client, patroniObjectPrefix(get(u.T, u.Client, member, &bestgresv1.BGCluster{}))+"-leader", &corev1.ConfigMap{})
	leader.Annotations["leader"], leader.Annotations["transitions"] = name, fmt.Sprint(transitions)
	if name == "" {
		delete(leader.Annotations, "leader")
	}
	if err := u.Update(context.Background(), leader); err != nil {
		u.Fatal(err)
	}
}

func (u upgradeTest) setImage(name, image string) {
	u.Helper()
	cluster := get(u.T, u.Client, name, &bestgresv1.BGCluster{})
	cluster.Spec.Image.Tag = image
	if err := u.Update(context.Background(), cluster); err != nil {
		u.Fatal(err)
	}
}

func (u upgradeTest) remove(objects ...client.Object) {
	u.Helper()
	for _, object := range objects {
		if err := u.Delete(context.Background(), object); err != nil {
			u.Fatal(err)
		}
	}
}

func TestMajorUpgrade(t *testing.T) {
	u := newUpgradeTest(t, 2, nil)
	labels := map[string]string{bgClusterNameLabel: "db"}
	for _, name := range []string{"pgdata-db-0", "pgdata-db-1", "controller-db-1"} {
		if err := u.Create(context.Background(), &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: labels}}); err != nil {
			t.Fatal(err)
		}
	}
	first, second := u.addPod("db-0", "replica", image18), u.addPod("db-1", primaryRole, image18)
	setPatroniState(t, u.Client, "db-sync", map[string]string{"leader": "db-1", "sync_standby": "db-0", "quorum": "0"})

	u.expect(bestgresv1.UpgradeChecking, 2, image18)
	u.finishJob(dbjob.OpVersion, batchv1.JobComplete, version19, version18)
	u.expect(bestgresv1.UpgradePreparing, 2, image18)
	failover := get(t, u.Client, "db-failover", &corev1.ConfigMap{})
	if failover.Annotations["leader"] != "db-1" || failover.Annotations["member"] != "" {
		t.Fatalf("switchover request = %v", failover.Annotations)
	}

	first.Labels[roleLabel], second.Labels[roleLabel] = primaryRole, "replica"
	for _, pod := range []*corev1.Pod{first, second} {
		if err := u.Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
	}
	u.lead("db", "db-0", 1)
	u.expect(bestgresv1.UpgradeStopping, 1, image18) // the primary stops last
	u.remove(second)
	u.expect(bestgresv1.UpgradeStopping, 0, image18)
	u.remove(first)
	u.expect(bestgresv1.UpgradeConverting, 0, image18)
	u.finishJob(dbjob.OpUpgradeLink, batchv1.JobComplete, `{"message":"","systemID":"42"}`, "")
	u.expect(bestgresv1.UpgradeSwitching, 0, image18)
	u.finishJob(dbjob.OpUpgradeCommit, batchv1.JobComplete, `{"message":""}`, "")
	u.expect(bestgresv1.UpgradeStarting, 1, image19)

	config := get(t, u.Client, "db-config", &corev1.ConfigMap{})
	if config.Annotations["initialize"] != "42" || config.Annotations["history"] != "" || config.Annotations["config"] == "" {
		t.Errorf("Patroni state = %v", config.Annotations)
	}
	if err := u.Get(context.Background(), client.ObjectKey{Name: "db-leader", Namespace: testNamespace}, &corev1.ConfigMap{}); !errors.IsNotFound(err) {
		t.Errorf("the old leader is still recorded: %v", err)
	}
	get(t, u.Client, "pgdata-db-1", &corev1.PersistentVolumeClaim{})

	u.addPod("db-0", primaryRole, image19)
	u.reconcile()
	u.expect(bestgresv1.UpgradeFinishing, 2, image19)
	if err := u.Get(context.Background(), client.ObjectKey{Name: "pgdata-db-1", Namespace: testNamespace}, &corev1.PersistentVolumeClaim{}); !errors.IsNotFound(err) {
		t.Errorf("the volume of the replica was not deleted: %v", err)
	}
	get(t, u.Client, "pgdata-db-0", &corev1.PersistentVolumeClaim{})
	get(t, u.Client, "controller-db-1", &corev1.PersistentVolumeClaim{})

	u.finishJob(dbjob.OpUpgradeFinish, batchv1.JobComplete, `{"message":"1 extension updated"}`, "")
	cluster := u.expect(bestgresv1.UpgradeCompleted, 2, image19)
	if upgrade := cluster.Status.Upgrade; upgrade.FromSystemID != "1" || upgrade.SystemID != "42" {
		t.Errorf("system identifiers = %s, %s", upgrade.FromSystemID, upgrade.SystemID)
	}
	if want := "upgraded PostgreSQL from 18.7 to 19.0. 1 extension updated"; cluster.Status.Upgrade.Message != want || cluster.Status.Image != image19 {
		t.Errorf("status = %+v", cluster.Status)
	}
}

// Only the volume of the first instance is converted, and the others are deleted. So the upgrade must end
// if another instance was the primary in between, even if that one gave the role back.
func TestUpgradeEndsIfThePrimaryChanges(t *testing.T) {
	for name, change := range map[string]func(upgradeTest){
		"another primary":            func(u upgradeTest) { u.lead("db", "db-1", 1) },
		"another one that stopped":   func(u upgradeTest) { u.lead("db", "", 1) },
		"there and back":             func(u upgradeTest) { u.lead("db", "db-0", 2) },
		"no record of the primaries": func(u upgradeTest) { u.remove(get(u.T, u.Client, "db-leader", &corev1.ConfigMap{})) },
	} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, all stopped: %v", name, stopped), func(t *testing.T) {
				u := newUpgradeTest(t, 2, nil)
				first, second := u.addPod("db-0", primaryRole, image18), u.addPod("db-1", "replica", image18)
				u.expect(bestgresv1.UpgradeChecking, 2, image18)
				u.finishJob(dbjob.OpVersion, batchv1.JobComplete, version19, version18)
				u.reconcile()
				u.expect(bestgresv1.UpgradeStopping, 1, image18)
				if stopped {
					u.remove(second)
					u.expect(bestgresv1.UpgradeStopping, 0, image18)
					u.remove(first)
				}
				change(u)
				cluster := u.expect(bestgresv1.UpgradeFailed, 2, image18)
				if !strings.Contains(cluster.Status.Message, "the primary changed") {
					t.Errorf("message = %q", cluster.Status.Message)
				}
			})
		}
	}
}

func TestUpgradeCanBeTakenBackBeforeTheConversion(t *testing.T) {
	u := newUpgradeTest(t, 2, nil)
	first := u.addPod("db-0", primaryRole, image18) // the replica never starts
	u.expect(bestgresv1.UpgradeChecking, 2, image18)
	u.finishJob(dbjob.OpVersion, batchv1.JobComplete, version19, version18)
	u.expect(bestgresv1.UpgradePreparing, 2, image18)
	u.setImage("db", image18)
	u.reconcile()
	if cluster := u.reconcile(); cluster.Status.Upgrade != nil {
		t.Fatalf("upgrade = %+v", cluster.Status.Upgrade)
	}

	second := u.addPod("db-1", "replica", image18)
	time.Sleep(time.Until(first.CreationTimestamp.Add(2 * time.Second))) // Jobs are named after the second
	u.setImage("db", image19)
	u.expect(bestgresv1.UpgradeChecking, 2, image18)
	u.finishJob(dbjob.OpVersion, batchv1.JobComplete, version19, version18)
	u.reconcile()
	u.expect(bestgresv1.UpgradeStopping, 1, image18)
	u.remove(second)
	u.expect(bestgresv1.UpgradeStopping, 0, image18)
	// The node of the first one is gone, and its pod stays
	u.setImage("db", image18)
	u.reconcile()
	if cluster := u.reconcile(); cluster.Status.Upgrade != nil || *get(t, u.Client, "db", &appsv1.StatefulSet{}).Spec.Replicas != 2 {
		t.Fatalf("upgrade = %+v", cluster.Status.Upgrade)
	}
}

func TestFailedUpgradeRollsBack(t *testing.T) {
	u := newUpgradeTest(t, 1, nil)
	pod := u.addPod("db-0", primaryRole, image18)
	u.expect(bestgresv1.UpgradeChecking, 1, image18)
	u.finishJob(dbjob.OpVersion, batchv1.JobComplete, version19, version18)
	u.reconcile()
	u.expect(bestgresv1.UpgradeStopping, 0, image18)
	u.remove(pod)
	u.expect(bestgresv1.UpgradeConverting, 0, image18)
	u.finishJob(dbjob.OpUpgradeLink, batchv1.JobFailed, `{"message":"a library is missing"}`, "")
	u.expect(bestgresv1.UpgradeRollingBack, 0, image18)
	u.finishJob(dbjob.OpUpgradeRollback, batchv1.JobComplete, `{"message":""}`, "")
	cluster := u.expect(bestgresv1.UpgradeFailed, 1, image18)
	if !strings.Contains(cluster.Status.Message, "a library is missing") {
		t.Errorf("message = %q", cluster.Status.Message)
	}

	// Taking the change back clears the failure
	cluster.Spec.Image.Tag = image18
	if err := u.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	if cluster = u.reconcile(); cluster.Status.Upgrade != nil {
		t.Errorf("upgrade = %+v", cluster.Status.Upgrade)
	}
}

func TestImageChangesThatDoNotConvert(t *testing.T) {
	for name, test := range map[string]struct {
		from, to string
		result   batchv1.JobConditionType
		image    string
		phase    bestgresv1.UpgradePhase
	}{
		"same versions":    {version18, version18, batchv1.JobComplete, image19, ""},
		"newer Citus":      {version18, strings.Replace(version18, "14.4", "14.5", 1), batchv1.JobComplete, image19, bestgresv1.UpgradeFinishing},
		"older PostgreSQL": {version19, version18, batchv1.JobComplete, image18, bestgresv1.UpgradeFailed},
		"broken image":     {version18, "no PostgreSQL", batchv1.JobFailed, image18, bestgresv1.UpgradeFailed},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpgradeTest(t, 1, nil)
			u.addPod("db-0", primaryRole, image18)
			u.expect(bestgresv1.UpgradeChecking, 1, image18)
			u.finishJob(dbjob.OpVersion, test.result, test.to, test.from)
			cluster := u.reconcile()
			phase := bestgresv1.UpgradePhase("")
			if cluster.Status.Upgrade != nil {
				phase = cluster.Status.Upgrade.Phase
			}
			if cluster.Status.Image != test.image || phase != test.phase {
				t.Errorf("image %s, phase %q, want %s, %q", cluster.Status.Image, phase, test.image, test.phase)
			}
		})
	}
}

func TestImageIsNotCheckedBeforeTheFirstStart(t *testing.T) {
	u := newUpgradeTest(t, 1, func(cluster *bestgresv1.BGCluster) { cluster.Annotations = nil })
	cluster := u.reconcile()
	if cluster.Status.Image != image19 || cluster.Status.Upgrade != nil {
		t.Errorf("status = %+v", cluster.Status)
	}
}

// An extension only works with the major version that it was built for
func TestExtensionImagesChangeWithTheMajorVersion(t *testing.T) {
	vector := func(image string) []bestgresv1.ExtensionSpec {
		return []bestgresv1.ExtensionSpec{{Name: "pgvector", Image: image, SharedPreloadLibraries: []string{"vector"}}}
	}
	setup := func(t *testing.T, wanted []bestgresv1.ExtensionSpec) upgradeTest {
		u := newUpgradeTest(t, 1, func(cluster *bestgresv1.BGCluster) {
			cluster.Spec.Image.Tag = image18
			cluster.Spec.Extensions = vector("vector:18")
		})
		u.reconcile()
		cluster := get(t, u.Client, "db", &bestgresv1.BGCluster{})
		cluster.Spec.Image.Tag = image19
		cluster.Spec.Extensions = wanted
		if err := u.Update(t.Context(), cluster); err != nil {
			t.Fatal(err)
		}
		return u
	}
	inPods := func(u upgradeTest) string {
		specs := extensions.InTemplate(&get(u.T, u.Client, "db", &appsv1.StatefulSet{}).Spec.Template)
		if len(specs) != 1 || len(specs[0].SharedPreloadLibraries) != 1 {
			u.Fatalf("the pods have %+v", specs)
		}
		return specs[0].Image
	}

	t.Run("both", func(t *testing.T) {
		u := setup(t, vector("vector:19"))
		u.addPod("db-0", "master", image18)
		u.expect(bestgresv1.UpgradeChecking, 1, image18)
		if got := inPods(u); got != "vector:18" {
			t.Fatalf("the pods already have %s", got)
		}
		u.finishJob("version", batchv1.JobComplete, version19, version18)
		u.reconcile()
		cluster := get(t, u.Client, "db", &bestgresv1.BGCluster{})
		job, err := createUpgradeJob("link", cluster, dbjob.OpUpgradeLink)
		if err != nil {
			t.Fatal(err)
		}
		mounted := map[string]string{}
		for _, volume := range job.Spec.Template.Spec.Volumes {
			for _, mount := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
				if mount.Name == volume.Name && volume.Image != nil {
					mounted[mount.MountPath] = volume.Image.Reference
				}
			}
		}
		if len(mounted) != 2 || mounted["/extensions/pgvector"] != "vector:19" || mounted["/extensions-old/pgvector"] != "vector:18" {
			t.Errorf("the Job has %v", mounted)
		}
		// From the switch on
		cluster.Status.Image, cluster.Status.Upgrade.RunningExtensions = image19, cluster.Status.Upgrade.Extensions
		cluster.Status.Upgrade.Phase = bestgresv1.UpgradeStarting
		if err := u.Status().Update(t.Context(), cluster); err != nil {
			t.Fatal(err)
		}
		u.reconcile()
		if got := inPods(u); got != "vector:19" {
			t.Errorf("the pods still have %s", got)
		}
	})
	for name, wanted := range map[string][]bestgresv1.ExtensionSpec{"same image": vector("vector:18"), "no image": nil} {
		t.Run(name, func(t *testing.T) {
			u := setup(t, wanted)
			u.reconcile()
			u.finishJob("version", batchv1.JobComplete, version19, version18)
			cluster := u.expect(bestgresv1.UpgradeFailed, 1, image18)
			if !strings.Contains(cluster.Status.Upgrade.Message, "pgvector") || inPods(u) != "vector:18" {
				t.Errorf("message %q", cluster.Status.Upgrade.Message)
			}
			// Correcting the extensions is enough to try again
			cluster.Spec.Extensions = vector("vector:19")
			if err := u.Update(t.Context(), cluster); err != nil {
				t.Fatal(err)
			}
			u.expect(bestgresv1.UpgradeChecking, 1, image18)
		})
	}
}

// An update of the operator can bring a default image with a new major version, which must not take
// databases down
func TestDefaultImageDoesNotUpgradeTheDatabase(t *testing.T) {
	t.Setenv("DATABASE_IMAGE", image19)
	u := newUpgradeTest(t, 1, func(cluster *bestgresv1.BGCluster) { cluster.Spec.Image.Tag = "" })
	u.addPod("db-0", "master", image18)
	u.expect(bestgresv1.UpgradeChecking, 1, image18)
	u.finishJob("version", batchv1.JobComplete, version19, version18)
	cluster := u.expect(bestgresv1.UpgradeFailed, 1, image18)
	if cluster.Status.Phase != bestgresv1.ClusterReady || !strings.Contains(cluster.Status.Message, "set spec.image.tag to "+image19) {
		t.Errorf("%s: %q", cluster.Status.Phase, cluster.Status.Message)
	}

	cluster.Spec.Image.Tag = image19
	if err := u.Update(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	if upgrade := u.reconcile().Status.Upgrade; upgrade == nil || upgrade.Phase == bestgresv1.UpgradeFailed {
		t.Errorf("no second attempt: %+v", upgrade)
	}
}

func TestStandbyIsNotUpgraded(t *testing.T) {
	u := newUpgradeTest(t, 1, func(cluster *bestgresv1.BGCluster) {
		cluster.Spec.Standby = &bestgresv1.StandbySpec{CredentialsSecret: "source"}
	})
	if err := u.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: testNamespace},
		Data: map[string][]byte{"superuser-password": []byte("a"), "replication-password": []byte("b"), "admin-password": []byte("c")}}); err != nil {
		t.Fatal(err)
	}
	u.addPod("db-0", "master", image18)
	u.expect(bestgresv1.UpgradeChecking, 1, image18)
	u.finishJob("version", batchv1.JobComplete, version19, version18)
	if cluster := u.expect(bestgresv1.UpgradeFailed, 1, image18); !strings.Contains(cluster.Status.Message, "a standby needs the version of its source") {
		t.Errorf("message = %q", cluster.Status.Message)
	}
}
