package controllers

import (
	"context"
	"fmt"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// minAvailable of the budget, or 0 if there is none
func minAvailable(t *testing.T, c client.Client, name string) int {
	t.Helper()
	budget := &policyv1.PodDisruptionBudget{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: testNamespace}, budget); errors.IsNotFound(err) {
		return 0
	} else if err != nil {
		t.Fatal(err)
	}
	return budget.Spec.MinAvailable.IntValue()
}

func TestDisruptionBudgetFollowsTheCluster(t *testing.T) {
	const synchronous = `{"synchronous_mode": "quorum"}`
	unschedulable := func(pod *corev1.Pod) {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable})
	}
	for name, test := range map[string]struct {
		instances, replicas int32 // wanted, and in the StatefulSet
		ready               []bool
		config              string
		standby             string // the synchronous replicas
		change              func(cluster *bestgresv1.BGCluster, pods []*corev1.Pod)
		rollout             rolloutStep
		want                int
	}{
		"all in sync":           {instances: 3, replicas: 3, ready: []bool{true, true, true}, config: synchronous, standby: "db-1,db-2", want: 2},
		"two instances":         {instances: 2, replicas: 2, ready: []bool{true, true}, config: synchronous, standby: "db-1", want: 1},
		"ready but not in sync": {instances: 3, replicas: 3, ready: []bool{true, true, true}, config: synchronous, standby: "db-1", want: 3},
		"asynchronous":          {instances: 2, replicas: 2, ready: []bool{true, true}, config: `{"synchronous_mode": false}`, want: 1},
		"standby cluster":       {instances: 2, replicas: 2, ready: []bool{true, true}, config: `{"synchronous_mode": "quorum", "standby_cluster": {"host": "db"}}`, want: 1},
		"a replica is starting": {instances: 3, replicas: 3, ready: []bool{true, true, false}, config: synchronous, standby: "db-1", want: 3},
		"a replica is missing":  {instances: 3, replicas: 3, ready: []bool{true, true}, config: synchronous, standby: "db-1,db-2", want: 3},
		"single instance":       {instances: 1, replicas: 1, ready: []bool{true}, config: synchronous, want: 0},
		"stopped":               {instances: 0, replicas: 0, config: synchronous, want: 0},
		"growing from one":      {instances: 3, replicas: 1, ready: []bool{true}, config: synchronous, want: 3},
		"shrinking to one":      {instances: 1, replicas: 2, ready: []bool{true, true}, config: synchronous, standby: "db-1", want: 2},
		"the operator restarts one": {instances: 3, replicas: 3, ready: []bool{true, true, true}, config: synchronous, standby: "db-1,db-2",
			rollout: rolloutStep{replace: &corev1.Pod{}}, want: 3},
		"during a handover": {instances: 3, replicas: 3, ready: []bool{true, true, true}, config: synchronous, standby: "db-1,db-2",
			rollout: rolloutStep{switchover: &corev1.Pod{}}, want: 3},
		"waiting for another member": {instances: 3, replicas: 3, ready: []bool{true, true, true}, config: synchronous, standby: "db-1,db-2",
			rollout: rolloutStep{message: "waiting for the restart of sh-coordinator"}, want: 2},
		// The budget of the ready ones is used up, and the broken one can leave its node
		"a replica without a node": {instances: 3, replicas: 3, ready: []bool{true, true, false}, config: synchronous, standby: "db-1",
			change: func(_ *bestgresv1.BGCluster, pods []*corev1.Pod) { unschedulable(pods[2]) }, want: 2},
		"no primary": {instances: 2, replicas: 2, ready: []bool{true, true}, config: synchronous, standby: "db-1",
			change: func(_ *bestgresv1.BGCluster, pods []*corev1.Pod) { pods[0].Labels[roleLabel] = replicaRole }, want: 2},
		"major upgrade": {instances: 3, replicas: 1, ready: []bool{true}, config: synchronous,
			change: func(cluster *bestgresv1.BGCluster, _ []*corev1.Pod) {
				cluster.Status.Upgrade = &bestgresv1.UpgradeStatus{Phase: bestgresv1.UpgradeStarting, MajorVersion: 19}
			}, want: 3},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cluster := newCluster("db", test.instances)
			pods, objects := []*corev1.Pod{}, []client.Object{}
			for i, ready := range test.ready {
				role := replicaRole
				if i == 0 {
					role = primaryRole
				}
				pods = append(pods, newPod(cluster, fmt.Sprintf("db-%d", i), role, time.Now(), ready))
				objects = append(objects, pods[i])
			}
			if test.change != nil {
				test.change(cluster, pods)
			}
			objects = append(objects, cluster, &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace}, Spec: appsv1.StatefulSetSpec{Replicas: &test.replicas}})
			c, scheme := newFakeClient(t, objects...)
			setPatroniState(t, c, "db-config", map[string]string{"config": test.config})
			setPatroniState(t, c, "db-sync", map[string]string{"leader": "db-0", "sync_standby": test.standby})
			r := &BGClusterReconciler{Client: c, Scheme: scheme}

			held, err := r.reconcileDisruptionBudget(ctx, cluster, test.rollout)
			if err != nil {
				t.Fatal(err)
			}
			if got := minAvailable(t, c, "db"); got != test.want {
				t.Errorf("minAvailable is %d, want %d", got, test.want)
			}
			if want := test.want > 0 && test.want == int(max(test.instances, test.replicas)); held != want {
				t.Errorf("held is %v, want %v", held, want)
			}
		})
	}
}

func TestDisruptionBudgetGoesWithTheReplicas(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 2)
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace}, Spec: appsv1.StatefulSetSpec{Replicas: ptr.To[int32](2)}}
	c, scheme := newFakeClient(t, cluster, sts)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		if _, err := r.reconcileDisruptionBudget(ctx, cluster, rolloutStep{}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	budget := get(t, c, "db", &policyv1.PodDisruptionBudget{})
	if !metav1.IsControlledBy(budget, cluster) {
		t.Error("the budget would stay when the cluster is deleted")
	}
	selector, err := metav1.LabelSelectorAsSelector(budget.Spec.Selector)
	if err != nil || !selector.Matches(labels.Set(newPod(cluster, "db-0", primaryRole, time.Now(), true).Labels)) {
		t.Errorf("the budget does not select the instances: %v", err)
	}
	// Kubernetes refuses to evict a pod that two budgets select
	if selector.Matches(labels.Set(poolerLabels(cluster))) {
		t.Error("the budget selects the poolers too")
	}
	reconcile()
	if again := get(t, c, "db", &policyv1.PodDisruptionBudget{}); again.ResourceVersion != budget.ResourceVersion {
		t.Error("the budget was written again without a change")
	}

	cluster.Spec.Instances, sts.Spec.Replicas = 1, ptr.To[int32](1)
	if err := c.Update(ctx, sts); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if got := minAvailable(t, c, "db"); got != 0 {
		t.Errorf("a single instance has a budget of %d", got)
	}
}

func TestDisruptionBudgetOfSomebodyElse(t *testing.T) {
	cluster := newCluster("db", 2)
	theirs := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace}}
	c, scheme := newFakeClient(t, cluster, theirs)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.reconcileDisruptionBudget(context.Background(), cluster, rolloutStep{}); err == nil {
		t.Error("the budget was taken over")
	}
}

// A rollout forbids evictions first, and stops nothing if a drain was faster
func TestRolloutHoldsTheDisruptionBudget(t *testing.T) {
	ctx := context.Background()
	for name, evicted := range map[string]bool{"without a drain": false, "a drain is faster": true} {
		t.Run(name, func(t *testing.T) {
			cluster := newCluster("db", 3)
			inner, scheme := newFakeClient(t, cluster)
			c := interceptor.NewClient(inner.(client.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.UpdateOption) error {
					if _, ok := object.(*policyv1.PodDisruptionBudget); ok && evicted {
						if err := c.Delete(ctx, get(t, inner, "db-1", &corev1.Pod{})); err != nil {
							t.Fatal(err)
						}
					}
					return c.Update(ctx, object, options...)
				},
			})
			r := &BGClusterReconciler{Client: c, Scheme: scheme}
			startRollout(t, r, cluster, "master", "replica", "replica")
			if _, err := r.setDisruptionBudget(ctx, cluster, 2); err != nil {
				t.Fatal(err)
			}

			step, err := r.reconcileRollout(ctx, cluster)
			if err != nil {
				t.Fatal(err)
			}
			if got := minAvailable(t, c, "db"); got != 3 {
				t.Errorf("minAvailable is %d during the restart", got)
			}
			pods := &corev1.PodList{}
			if err := c.List(ctx, pods); err != nil {
				t.Fatal(err)
			}
			if len(pods.Items) != 2 {
				t.Errorf("%d pods are left", len(pods.Items))
			}
			if (step.replace == nil) != evicted {
				t.Errorf("got the step %+v", step)
			}
		})
	}
}

func TestPoolerDisruptionBudget(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	for _, test := range []struct {
		pooler *bestgresv1.PoolerSpec
		exists bool
	}{{&bestgresv1.PoolerSpec{Instances: 2}, true}, {&bestgresv1.PoolerSpec{Instances: 1}, false}, {&bestgresv1.PoolerSpec{Instances: 3}, true}, {nil, false}} {
		cluster.Spec.Pooler = test.pooler
		if err := r.reconcilePoolerBudget(ctx, cluster); err != nil {
			t.Fatal(err)
		}
		budget := &policyv1.PodDisruptionBudget{}
		err := c.Get(ctx, client.ObjectKey{Name: "db-pooler", Namespace: testNamespace}, budget)
		if client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
		if (err == nil) != test.exists {
			t.Errorf("%+v: the budget exists: %v", test.pooler, err == nil)
		}
		if err == nil && budget.Spec.MaxUnavailable.IntValue() != 1 {
			t.Errorf("%+v: unexpected budget %+v", test.pooler, budget.Spec)
		}
	}
}

func TestClusterOfPatroniSync(t *testing.T) {
	standalone, worker := newCluster("db", 2), newCluster("sh-worker-0", 2)
	worker.Labels = map[string]string{bgClusterPartOfLabel: "sh", "citus-group": "1"}
	c, scheme := newFakeClient(t, standalone, worker)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	for name, want := range map[string]string{"db-sync": "db", patroniObjectPrefix(worker) + "-sync": "sh-worker-0", "db-leader": "", "other-sync": ""} {
		requests := r.clusterOfPatroniSync(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}})
		if got := len(requests); want == "" && got != 0 || want != "" && (got != 1 || requests[0].Name != want) {
			t.Errorf("%s leads to %v, want %q", name, requests, want)
		}
	}
}
