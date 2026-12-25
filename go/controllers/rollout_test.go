package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func revisionPod(cluster *bestgresv1.BGCluster, name, role, revision string, ready bool) corev1.Pod {
	pod := newPod(cluster, name, role, time.Now(), ready)
	pod.Labels[appsv1.ControllerRevisionHashLabelKey] = revision
	return *pod
}

func TestNextRolloutStep(t *testing.T) {
	cluster := newCluster("db", 3)
	pod := func(name, role, revision string, ready bool) corev1.Pod {
		return revisionPod(cluster, name, role, revision, ready)
	}
	broken := pod("db-2", "", "old", false)
	broken.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}
	creating := pod("db-2", "", "old", false)
	creating.Status.Phase = corev1.PodPending
	creating.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}
	brokenNew := *broken.DeepCopy()
	brokenNew.Labels[appsv1.ControllerRevisionHashLabelKey] = "new"

	for name, test := range map[string]struct {
		pods                []corev1.Pod
		replace, switchover string
		done                bool
	}{
		"up to date":                  {pods: []corev1.Pod{pod("db-0", "master", "new", true), pod("db-1", "replica", "new", true), pod("db-2", "replica", "new", true)}, done: true},
		"replicas go first":           {pods: []corev1.Pod{pod("db-0", "replica", "old", true), pod("db-1", "replica", "new", true), pod("db-2", "master", "old", true)}, replace: "db-0"},
		"one at a time":               {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true), pod("db-2", "replica", "new", false)}},
		"missing pod":                 {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true)}},
		"surplus pod hides nothing":   {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-2", "replica", "old", true), pod("db-3", "replica", "old", true)}},
		"surplus pod goes first":      {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true), pod("db-2", "replica", "old", true), pod("db-3", "replica", "old", true)}},
		"primary hands over":          {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "new", true), pod("db-2", "replica", "new", true)}, switchover: "db-0"},
		"no primary":                  {pods: []corev1.Pod{pod("db-0", "replica", "old", true), pod("db-1", "replica", "new", true), pod("db-2", "replica", "new", true)}},
		"up to date, no primary":      {pods: []corev1.Pod{pod("db-0", "replica", "new", true), pod("db-1", "replica", "new", true), pod("db-2", "replica", "new", true)}},
		"broken old pod is replaced":  {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true), broken}, replace: "db-2"},
		"old pod that never ran":      {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true), creating}, replace: "db-2"},
		"broken new pod stops it":     {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true), brokenNew}},
		"copying pod is not replaced": {pods: []corev1.Pod{pod("db-0", "master", "old", true), pod("db-1", "replica", "old", true), pod("db-2", "replica", "old", false)}},
	} {
		t.Run(name, func(t *testing.T) {
			step := nextRolloutStep(test.pods, "new", "db", 3)
			nameOf := func(pod *corev1.Pod) string {
				if pod == nil {
					return ""
				}
				return pod.Name
			}
			if nameOf(step.replace) != test.replace || nameOf(step.switchover) != test.switchover || step.done != test.done {
				t.Errorf("got replace %q, switchover %q, done %v", nameOf(step.replace), nameOf(step.switchover), step.done)
			}
			if !step.done && step.message == "" {
				t.Error("no message")
			}
		})
	}

	if step := nextRolloutStep(nil, "new", "db", 0); !step.done {
		t.Errorf("a stopped cluster is not done: %+v", step)
	}
	single := []corev1.Pod{pod("db-0", "master", "old", true)}
	if step := nextRolloutStep(single, "new", "db", 1); step.replace == nil {
		t.Errorf("a single instance was not replaced: %+v", step)
	}
}

// startRollout creates a cluster with an outdated pod for every role
func startRollout(t *testing.T, r *BGClusterReconciler, cluster *bestgresv1.BGCluster, roles ...string) {
	t.Helper()
	ctx := context.Background()
	setPatroniState(t, r.Client, patroniObjectPrefix(cluster)+"-config", map[string]string{"initialize": "42"})
	if err := r.reconcileStatefulSet(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	sts := get(t, r.Client, cluster.Name, &appsv1.StatefulSet{})
	sts.Status.UpdateRevision = "new"
	if err := r.Client.Status().Update(ctx, sts); err != nil {
		t.Fatal(err)
	}
	for i, role := range roles {
		pod := revisionPod(cluster, cluster.Name+"-"+string(rune('0'+i)), role, "old", true)
		if err := r.Create(ctx, &pod); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSwitchoverRequest(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("sh-worker-0", 2)
	cluster.Labels = map[string]string{bgClusterPartOfLabel: "sh", topology.GroupLabel: "1"}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	request := func() *corev1.ConfigMap {
		if err := r.requestSwitchover(ctx, cluster, "sh-worker-0-1"); err != nil {
			t.Fatal(err)
		}
		return get(t, c, "sh-citus-1-failover", &corev1.ConfigMap{})
	}
	cm := request()
	// Patroni only sees ConfigMaps with these labels
	if cm.Annotations["leader"] != "sh-worker-0-1" || cm.Labels["cluster-name"] != "sh-citus" || cm.Labels[topology.GroupLabel] != "1" {
		t.Errorf("unexpected request: %+v", cm.ObjectMeta)
	}
	if again := request(); again.ResourceVersion != cm.ResourceVersion {
		t.Error("a pending request was written again")
	}
	delete(cm.Annotations, "leader")
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if cm = request(); cm.Annotations["leader"] == "" {
		t.Error("no new request after Patroni removed the last one")
	}
}

func TestShardedMembersTakeTurns(t *testing.T) {
	ctx := context.Background()
	member := func(name, group string) *bestgresv1.BGCluster {
		cluster := newCluster(name, 1)
		cluster.UID = types.UID("uid-" + name)
		cluster.Labels = map[string]string{bgClusterPartOfLabel: "sh", topology.GroupLabel: group}
		return cluster
	}
	first, second := member("sh-coordinator", "0"), member("sh-worker-0", "1")
	c, scheme := newFakeClient(t, first, second)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	startRollout(t, r, first, "master")
	startRollout(t, r, second, "master")

	for _, member := range []*bestgresv1.BGCluster{first, second} {
		if step, err := r.reconcileRollout(ctx, member); err != nil || step.replace != nil {
			t.Errorf("started before the other members could change: %+v, %v", step, err)
		}
	}
	r.revisionsSeen.Range(func(key, _ any) bool {
		r.revisionsSeen.Store(key, time.Now().Add(-time.Minute))
		return true
	})
	if step, err := r.reconcileRollout(ctx, second); err != nil || step.replace != nil || step.message != "waiting for the restart of sh-coordinator" {
		t.Errorf("the worker did not wait for the coordinator: %+v, %v", step, err)
	}
	if step, err := r.reconcileRollout(ctx, first); err != nil || step.replace == nil {
		t.Errorf("the coordinator did not restart: %+v, %v", step, err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "sh-coordinator-0", Namespace: testNamespace}, &corev1.Pod{}); !errors.IsNotFound(err) {
		t.Errorf("the pod still exists: %v", err)
	}
}

func TestRestartOperation(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	op := newOperation("op", "db", "restart", time.Now())
	c, scheme := newFakeClient(t, cluster, op, newPod(cluster, "db-0", "master", time.Now(), true))
	r := &BGDbOpsReconciler{Client: c, Scheme: scheme}
	reconcileOperation(t, r, "op") // records the start
	reconcileOperation(t, r, "op") // requests the restart
	requested := get(t, c, "db", &bestgresv1.BGCluster{}).Annotations[restartedAtAnnotation]
	if requested == "" {
		t.Fatal("no restart was requested")
	}
	template := (&BGClusterReconciler{}).createStatefulSetObject(get(t, c, "db", &bestgresv1.BGCluster{}), "db").Spec.Template
	if template.Annotations[restartedAtAnnotation] != requested {
		t.Error("the pod template does not change")
	}
	if got := reconcileOperation(t, r, "op").Status; got.Status != dbOpsInProgress || got.Message != "0 of 1 instances restarted" {
		t.Errorf("before the restart: %+v", got)
	}
	pod := get(t, c, "db-0", &corev1.Pod{})
	pod.Annotations = template.Annotations
	if err := c.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	if got := reconcileOperation(t, r, "op").Status.Status; got != dbOpsCompleted {
		t.Errorf("after the restart: %q", got)
	}
}

// An operation that failed because of a stale cache would not continue, although its work goes on
func TestStaleCacheDoesNotEndOperations(t *testing.T) {
	cluster := newCluster("db", 1)
	started := metav1.Now()
	restart, vacuum := newOperation("a", "db", "restart", time.Now()), newOperation("b", "db", "vacuum", time.Now())
	restart.Status = bestgresv1.BGDbOpsStatus{Status: dbOpsInProgress, StartedAt: &started}
	vacuum.Status = bestgresv1.BGDbOpsStatus{Status: dbOpsInProgress, StartedAt: &started, Job: uniqueName(vacuum)}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: uniqueName(vacuum), Namespace: testNamespace}}
	current, _ := newFakeClient(t, cluster, job, restart)

	// Neither the cluster, nor the Job, nor the restart is in the cache
	c, scheme := newFakeClient(t, vacuum)
	r := &BGDbOpsReconciler{Client: c, Scheme: scheme, APIReader: current}
	if got := reconcileOperation(t, r, "b").Status; got.Status != dbOpsInProgress {
		t.Errorf("running operation: %+v", got)
	}
	waiting := newOperation("c", "db", "restart", time.Now())
	if before, err := r.operationBefore(context.Background(), waiting); err != nil || before != "a" {
		t.Errorf("waits for %q, %v", before, err)
	}
	r.APIReader = nil
	if got := reconcileOperation(t, r, "b").Status; got.Status != dbOpsFailed {
		t.Errorf("the cache alone should not have shown the cluster: %+v", got)
	}
}

func TestVolumesGrow(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	claim := func(name string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: labelsForBGCluster(cluster)},
			Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}}},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
	}
	c, scheme := newFakeClient(t, cluster, claim("pgdata-db-0"), claim("controller-db-0"))
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if err := r.reconcileStatefulSet(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	size := func(name string) string {
		quantity := get(t, c, name, &corev1.PersistentVolumeClaim{}).Spec.Resources.Requests[corev1.ResourceStorage]
		return quantity.String()
	}
	reconcile := func() string {
		problem, err := r.reconcileVolumes(ctx, cluster)
		if err != nil {
			t.Fatal(err)
		}
		return problem
	}

	reconcile()
	get(t, c, "db", &appsv1.StatefulSet{}) // still there

	cluster.Spec.VolumeSpec.PersistentVolumeSize = "2Gi"
	if problem := reconcile(); problem != "" || size("pgdata-db-0") != "2Gi" || size("controller-db-0") != "1Gi" {
		t.Errorf("problem %q, sizes %s and %s", problem, size("pgdata-db-0"), size("controller-db-0"))
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), &appsv1.StatefulSet{}); !errors.IsNotFound(err) {
		t.Errorf("the StatefulSet was not replaced: %v", err)
	}

	cluster.Spec.VolumeSpec.PersistentVolumeSize = "1Gi"
	if problem := reconcile(); problem == "" || size("pgdata-db-0") != "2Gi" {
		t.Errorf("shrinking was not refused: problem %q, size %s", problem, size("pgdata-db-0"))
	}
}

// Allowing the StorageClass to grow volumes does not trigger the operator, so it has to try again
func TestRefusedVolumeGrowthIsRetried(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	cluster.Annotations = map[string]string{initializedAnnotation: "true"}
	c, scheme := newFakeClient(t, cluster, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pgdata-db-0", Namespace: testNamespace, Labels: labelsForBGCluster(cluster)},
		Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")}}},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	})
	refuse := true
	r := &BGClusterReconciler{Scheme: scheme, Client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, options ...client.PatchOption) error {
			if _, ok := object.(*corev1.PersistentVolumeClaim); ok && refuse {
				return errors.NewForbidden(corev1.Resource("persistentvolumeclaims"), object.GetName(), nil)
			}
			return c.Patch(ctx, object, patch, options...)
		},
	})}
	startRollout(t, r, cluster, "master")
	sts := get(t, c, "db", &appsv1.StatefulSet{})
	sts.Status.UpdateRevision = "old" // nothing left to roll out
	if err := c.Status().Update(ctx, sts); err != nil {
		t.Fatal(err)
	}
	reconcile := func() (ctrl.Result, string) {
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cluster)})
		if err != nil {
			t.Fatal(err)
		}
		return result, get(t, c, "db", &bestgresv1.BGCluster{}).Status.Message
	}

	if result, message := reconcile(); result.RequeueAfter != volumeRetryInterval || !strings.HasPrefix(message, "cannot grow volume") {
		t.Errorf("result %+v, message %q", result, message)
	}
	refuse = false
	if _, message := reconcile(); strings.HasPrefix(message, "cannot grow volume") {
		t.Errorf("message %q after the volume grew", message)
	}
}

// Taking both instances down could promote a replica that misses the last commits
func TestStaleCacheDoesNotStopTwoInstances(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 3)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	startRollout(t, r, cluster, "master", "replica", "replica")

	current, _ := newFakeClient(t, cluster)
	api := &BGClusterReconciler{Client: current, Scheme: scheme}
	startRollout(t, api, cluster, "master", "replica", "replica")
	if err := current.Delete(ctx, get(t, current, "db-2", &corev1.Pod{})); err != nil {
		t.Fatal(err)
	}

	r.APIReader = current
	if step, err := r.reconcileRollout(ctx, cluster); err != nil || step.replace != nil || step.switchover != nil {
		t.Errorf("continued while an instance is down: %+v, %v", step, err)
	}
	r.APIReader = nil
	if step, err := r.reconcileRollout(ctx, cluster); err != nil || step.replace == nil {
		t.Errorf("the cache alone should not have shown the problem: %+v, %v", step, err)
	}
}
