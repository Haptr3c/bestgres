package controllers

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/topology"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func newOperation(name, cluster, op string, created time.Time) *bestgresv1.BGDbOps {
	return &bestgresv1.BGDbOps{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: types.UID(name + "-0123456789"), CreationTimestamp: metav1.NewTime(created)},
		Spec: bestgresv1.BGDbOpsSpec{BGCluster: cluster, Op: op,
			OperationOptions: bestgresv1.OperationOptions{MaxRetries: 2}},
	}
}

func reconcileOperation(t *testing.T, r *BGDbOpsReconciler, name string) *bestgresv1.BGDbOps {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), request(name)); err != nil {
		t.Fatal(err)
	}
	return get(t, r.Client, name, &bestgresv1.BGDbOps{})
}

func TestDbJobLifecycle(t *testing.T) {
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)
	first := newOperation("first", "db", "vacuum", now.Add(-time.Minute))
	second := newOperation("second", "db", "repack", now)
	other := newOperation("other", "db2", "repack", now)
	c, scheme := newFakeClient(t, newCluster("db", 1), newCluster("db2", 1), first, second, other)
	r := &BGDbOpsReconciler{Client: c, Scheme: scheme}

	if got := reconcileOperation(t, r, "second").Status; got.Status != dbOpsPending || got.Message != "waiting for first" {
		t.Errorf("second operation on the same cluster: %+v", got)
	}
	if got := reconcileOperation(t, r, "other").Status.Status; got != dbOpsInProgress {
		t.Errorf("operation on another cluster: %q", got)
	}

	reconcileOperation(t, r, "first")
	reconcileOperation(t, r, "first")
	job := get(t, c, uniqueName(first), &batchv1.Job{})
	if *job.Spec.BackoffLimit != 2 || !metav1.IsControlledBy(job, first) {
		t.Errorf("unexpected Job: %+v", job)
	}
	for key := range job.Spec.Template.Labels {
		if key == bgClusterNameLabel || key == "cluster-name" {
			t.Errorf("the pod looks like a database instance, label %s", key)
		}
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "job-pod", Namespace: testNamespace, Labels: map[string]string{batchv1.JobNameLabel: job.Name}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Message: `{"message": "connection lost"}`}}}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	job.Status.Failed = 1
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := reconcileOperation(t, r, "first").Status; got.Status != dbOpsInProgress || got.Retries != 1 || got.Message != "trying again after: connection lost" {
		t.Errorf("after a failed attempt: %+v", got)
	}

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got := reconcileOperation(t, r, "first").Status; got.Status != dbOpsFailed || got.Retries != 0 || got.Message != "connection lost" || got.FinishedAt == nil {
		t.Errorf("after a permanent failure: %+v", got)
	}
	if got := reconcileOperation(t, r, "second").Status.Status; got != dbOpsInProgress {
		t.Errorf("the next operation did not start: %q", got)
	}
}

func TestDbJobProblems(t *testing.T) {
	cluster := newCluster("db", 1)
	for name, test := range map[string]struct {
		benchmark *bestgresv1.BenchmarkSpec
		problem   bool
	}{
		"defaults":            {nil, false},
		"too large":           {&bestgresv1.BenchmarkSpec{DatabaseSize: resource.MustParse("600Mi")}, true},
		"writes to a replica": {&bestgresv1.BenchmarkSpec{Target: "replicas"}, true},
		"no replica":          {&bestgresv1.BenchmarkSpec{Target: "replicas", Workload: "select-only"}, true},
	} {
		op := newOperation("op", "db", "benchmark", time.Now())
		op.Spec.Benchmark = test.benchmark
		if got := dbJobProblem(op, cluster); (got != "") != test.problem {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

func TestDbJobKnowsShardedMembers(t *testing.T) {
	member := newCluster("sh-worker-0", 1)
	member.Labels = map[string]string{bgClusterPartOfLabel: "sh", topology.GroupLabel: "1"}
	member.Annotations = map[string]string{topology.DatabaseAnnotation: "app"}
	job, err := createDbJob("job", newOperation("op", "sh-worker-0", "vacuum", time.Now()), member)
	if err != nil {
		t.Fatal(err)
	}
	spec := dbjob.Spec{}
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == dbjob.SpecVariable {
			if err := json.Unmarshal([]byte(env.Value), &spec); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !spec.Sharded || spec.Coordinator || spec.DefaultDatabase != "app" {
		t.Errorf("unexpected spec: %+v", spec)
	}
}

func TestShardedBenchmarkRunsOnTheCoordinator(t *testing.T) {
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace},
		Status:     bestgresv1.BGShardedClusterStatus{CoordinatorCluster: "sh-coordinator", WorkerClusters: []string{"sh-worker-0"}},
	}
	op := &bestgresv1.BGShardedDbOps{
		ObjectMeta: metav1.ObjectMeta{Name: "bench", Namespace: testNamespace, UID: "uid-bench"},
		Spec:       bestgresv1.BGShardedDbOpsSpec{BGShardedCluster: "sh", BGDbOpsClusterSpec: bestgresv1.BGDbOpsClusterSpec{Op: "benchmark"}},
	}
	c, scheme := newFakeClient(t, sharded, op)
	r := &BGShardedDbOpsReconciler{Client: c, Scheme: scheme}
	reconcile := func() bestgresv1.BGShardedDbOpsStatus {
		if _, err := r.Reconcile(context.Background(), request("bench")); err != nil {
			t.Fatal(err)
		}
		return get(t, c, "bench", &bestgresv1.BGShardedDbOps{}).Status
	}
	reconcile()
	children := &bestgresv1.BGDbOpsList{}
	if err := c.List(context.Background(), children); err != nil {
		t.Fatal(err)
	}
	if len(children.Items) != 1 || children.Items[0].Spec.BGCluster != "sh-coordinator" {
		t.Fatalf("unexpected operations: %+v", children.Items)
	}
	child := &children.Items[0]
	child.Status = bestgresv1.BGDbOpsStatus{Status: dbOpsCompleted, Message: "fast", Benchmark: &bestgresv1.BenchmarkResult{Transactions: 7}}
	if err := c.Status().Update(context.Background(), child); err != nil {
		t.Fatal(err)
	}
	if got := reconcile(); got.Status != dbOpsCompleted || got.Message != "fast" || got.Benchmark == nil || got.Benchmark.Transactions != 7 {
		t.Errorf("unexpected status: %+v", got)
	}
}
