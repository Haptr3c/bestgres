package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newShardedCluster(shards int32) *bestgresv1.BGShardedCluster {
	return &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace, UID: "uid-sharded", Generation: 1},
		Spec: bestgresv1.BGShardedClusterSpec{
			Shards: shards, Database: "app", Coordinator: newCluster("", 1).Spec, Workers: newCluster("", 2).Spec,
		},
	}
}

// setReport stores a report the way the primary of the coordinator does
func setReport(t *testing.T, c client.Client, sharded string, report *topology.Report) {
	t.Helper()
	ctx := context.Background()
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := get(t, c, topology.CoordinatorName(sharded), &bestgresv1.BGCluster{})
	pod := newPod(coordinator, coordinator.Name+"-0", primaryRole, time.Now(), true)
	pod.Annotations = map[string]string{topology.ReportAnnotation: string(encoded)}
	if err := c.Delete(ctx, pod.DeepCopy()); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, c client.Client, name string, object client.Object) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: testNamespace}, object)
	if err != nil && !errors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestShardedMembersShareScopeAndDifferInGroup(t *testing.T) {
	ctx := context.Background()
	c, scheme := newFakeClient(t, newShardedCluster(2))
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	members := &BGClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}

	for group, name := range []string{"sh-coordinator", "sh-worker-0", "sh-worker-1"} {
		if _, err := members.Reconcile(ctx, request(name)); err != nil {
			t.Fatal(err)
		}
		template := get(t, c, name, &appsv1.StatefulSet{}).Spec.Template
		if got := template.Labels[topology.GroupLabel]; got != fmt.Sprint(group) {
			t.Errorf("%s: group label is %q", name, got)
		}
		if got := template.Labels["cluster-name"]; got != "sh-citus" {
			t.Errorf("%s: cluster-name label is %q", name, got)
		}
		for _, env := range template.Spec.Containers[0].Env {
			if env.Name == "SCOPE" && env.Value != "sh-citus" {
				t.Errorf("%s: scope is %q", name, env.Value)
			}
		}
		config := get(t, c, name+"-postgres-config", &corev1.ConfigMap{}).Data["postgres.yaml"]
		if !strings.Contains(config, fmt.Sprintf("citus:\n  database: app\n  group: %d\n", group)) {
			t.Errorf("%s: no Citus settings in\n%s", name, config)
		}
	}
}

func TestStandaloneClusterHasNoCitusSettings(t *testing.T) {
	cluster := newCluster("db", 1)
	config, err := (&BGClusterReconciler{}).createSpiloConfiguration(cluster, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(config, "citus") || patroniScope(cluster) != "db" {
		t.Errorf("scope %s, configuration:\n%s", patroniScope(cluster), config)
	}
}

// Spilo analyzes all tables when a primary starts, and Citus must not repeat that on other members
func TestSpiloAnalyzesOnlyLocally(t *testing.T) {
	for _, test := range []struct{ sharded, spilo bool }{{true, true}, {true, false}, {false, true}} {
		cluster := newCluster("sh-worker-0", 1)
		cluster.Spec.Image.RunAsRoot = test.spilo
		if test.sharded {
			cluster.Labels = map[string]string{topology.GroupLabel: "1"}
		}
		text, err := (&BGClusterReconciler{}).createSpiloConfiguration(cluster, true)
		if err != nil {
			t.Fatal(err)
		}
		config := struct {
			Postgresql struct {
				Callbacks map[string]string `yaml:"callbacks"`
			} `yaml:"postgresql"`
		}{}
		if err := yaml.Unmarshal([]byte(text), &config); err != nil {
			t.Fatal(err)
		}
		script := config.Postgresql.Callbacks["on_role_change"]
		if changed := script == spiloRoleChange; changed != (test.sharded && test.spilo) || !changed && script != "" {
			t.Errorf("%+v: got %q", test, script)
		}
	}
}

func TestShrinkingDeletesWorkerOnlyWhenEmptyAndUnregistered(t *testing.T) {
	ctx := context.Background()
	c, scheme := newFakeClient(t, newShardedCluster(2))
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func() bestgresv1.BGShardedClusterStatus {
		t.Helper()
		if _, err := r.Reconcile(ctx, request("sh")); err != nil {
			t.Fatal(err)
		}
		return get(t, c, "sh", &bestgresv1.BGShardedCluster{}).Status
	}
	reconcile()

	// What the worker leaves behind, next to the same things of a worker that stays
	for index, name := range []string{"sh-worker-0", "sh-worker-1"} {
		worker := get(t, c, name, &bestgresv1.BGCluster{})
		for _, object := range []client.Object{
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pgdata-" + name + "-0", Labels: labelsForBGCluster(worker)}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("sh-citus-%d-config", index+1),
				Labels: map[string]string{"cluster-name": "sh-citus", topology.GroupLabel: fmt.Sprint(index + 1)}}},
		} {
			object.SetNamespace(testNamespace)
			if err := c.Create(ctx, object); err != nil {
				t.Fatal(err)
			}
		}
	}

	sharded := get(t, c, "sh", &bestgresv1.BGShardedCluster{})
	sharded.Spec.Shards = 1
	sharded.Generation = 2
	if err := c.Update(ctx, sharded); err != nil {
		t.Fatal(err)
	}

	group := func(number, placements int) topology.Group {
		return topology.Group{Group: number, Placements: placements}
	}
	// How the coordinator found the worker before it read the groups
	const (
		notStopped     = iota
		stoppedEarlier // scaled down, but the BGCluster has changed since
		stopped
	)
	steps := []struct {
		name          string
		generation    int64
		groups        []topology.Group
		worker        int
		wantInstances int32 // -1 if the worker must be gone
		wantState     string
	}{
		{"a report about the old spec proves nothing", 1, []topology.Group{group(1, 4)}, notStopped, 2, shardRemoving},
		{"still has shards", 2, []topology.Group{group(1, 4), group(2, 4)}, notStopped, 2, shardDraining},
		{"empty but registered", 2, []topology.Group{group(1, 8), group(2, 0)}, notStopped, 2, shardRemoving},
		{"unregistered", 2, []topology.Group{group(1, 8)}, notStopped, 0, shardRemoving},
		{"the same report, now that it is scaled down", 2, []topology.Group{group(1, 8)}, notStopped, 0, shardRemoving},
		{"registered again while stopping", 2, []topology.Group{group(1, 7), group(2, 1)}, notStopped, 2, shardDraining},
		{"unregistered again", 2, []topology.Group{group(1, 8)}, stoppedEarlier, 0, shardRemoving},
		{"stopped before it was started again", 2, []topology.Group{group(1, 8)}, stoppedEarlier, 0, shardRemoving},
		{"stopped but registered", 2, []topology.Group{group(1, 8), group(2, 0)}, stopped, 0, shardRemoving},
		{"stopped and unregistered", 2, []topology.Group{group(1, 8)}, stopped, -1, shardRemoving},
	}
	for _, step := range steps {
		before := get(t, c, "sh-worker-1", &bestgresv1.BGCluster{})
		report := topology.Report{Generation: step.generation, Groups: step.groups}
		switch step.worker {
		case stoppedEarlier:
			report.Stopped = []topology.StoppedWorker{{Group: 2, UID: before.UID, Generation: before.Generation - 1}}
		case stopped:
			report.Stopped = []topology.StoppedWorker{{Group: 2, UID: before.UID, Generation: before.Generation}}
		}
		setReport(t, c, "sh", &report)
		status := reconcile()
		if len(status.Shards) != 2 || status.Shards[1].State != step.wantState || status.Status != shardedClusterProgressing {
			t.Errorf("%s: status %+v", step.name, status)
		}
		worker := &bestgresv1.BGCluster{}
		if kept := exists(t, c, "sh-worker-1", worker); kept != (step.wantInstances >= 0) {
			t.Fatalf("%s: worker exists: %v", step.name, kept)
		} else if kept && worker.Spec.Instances != step.wantInstances {
			t.Errorf("%s: %d instances, want %d", step.name, worker.Spec.Instances, step.wantInstances)
		} else if kept && worker.Spec.Instances != before.Spec.Instances {
			// The API server does this, but not the fake client
			worker.Generation++
			if err := c.Update(ctx, worker); err != nil {
				t.Fatal(err)
			}
		}
		if kept := exists(t, c, "pgdata-sh-worker-1-0", &corev1.PersistentVolumeClaim{}); kept != (step.wantInstances >= 0) {
			t.Fatalf("%s: volume exists: %v", step.name, kept)
		}
	}
	if exists(t, c, "sh-citus-2-config", &corev1.ConfigMap{}) {
		t.Error("the Patroni state of the deleted worker is still there")
	}
	if !exists(t, c, "sh-worker-0", &bestgresv1.BGCluster{}) || !exists(t, c, "pgdata-sh-worker-0-0", &corev1.PersistentVolumeClaim{}) ||
		!exists(t, c, "sh-citus-1-config", &corev1.ConfigMap{}) {
		t.Error("something of the worker that stays was deleted")
	}
	if status := reconcile(); len(status.Shards) != 1 || !reflect.DeepEqual(status.WorkerClusters, []string{"sh-worker-0"}) {
		t.Errorf("status after the worker is gone: %+v", status)
	}
}

func TestStaleCacheDoesNotDeleteTheVolumesOfANewWorker(t *testing.T) {
	ctx := context.Background()
	sharded := newShardedCluster(1)
	current, scheme := newFakeClient(t, sharded)
	if _, err := (&BGShardedClusterReconciler{Client: current, Scheme: scheme}).Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}
	worker := get(t, current, "sh-worker-0", &bestgresv1.BGCluster{})
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "pgdata-sh-worker-0-0", Namespace: testNamespace, Labels: labelsForBGCluster(worker),
	}}
	if err := current.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}

	// After a restart the cache can still show the worker that the new one replaced
	old := worker.DeepCopy()
	old.UID = "uid-old"
	old.Annotations[deletingAnnotation] = "true"
	cached := interceptor.NewClient(current.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
			if workers, ok := list.(*bestgresv1.BGClusterList); ok {
				workers.Items = []bestgresv1.BGCluster{*old}
				return nil
			}
			return c.List(ctx, list, options...)
		},
	})
	r := &BGShardedClusterReconciler{Client: cached, Scheme: scheme, APIReader: current}
	if _, _, err := r.reconcileWorkers(ctx, sharded, nil); err != nil {
		t.Fatal(err)
	}
	if !exists(t, current, "pgdata-sh-worker-0-0", &corev1.PersistentVolumeClaim{}) {
		t.Error("the volume of the new worker was deleted")
	}
}

func TestWorkerWantedAgainIsScaledBackUp(t *testing.T) {
	ctx := context.Background()
	sharded := newShardedCluster(2)
	c, scheme := newFakeClient(t, sharded)
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}
	worker := get(t, c, "sh-worker-1", &bestgresv1.BGCluster{})
	worker.Spec.Instances = 0
	if err := c.Update(ctx, worker); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}
	if got := get(t, c, "sh-worker-1", &bestgresv1.BGCluster{}).Spec.Instances; got != 2 {
		t.Errorf("got %d instances", got)
	}
}

func TestOldShardedClusterIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	old := newCluster("sh-worker-0", 1)
	old.Labels = map[string]string{bgClusterPartOfLabel: "sh", bgClusterRoleLabel: workerRole}
	c, scheme := newFakeClient(t, newShardedCluster(2), old)
	if _, err := (&BGShardedClusterReconciler{Client: c, Scheme: scheme}).Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}
	if _, err := (&BGClusterReconciler{Client: c, Scheme: scheme}).Reconcile(ctx, request("sh-worker-0")); err != nil {
		t.Fatal(err)
	}
	if status := get(t, c, "sh", &bestgresv1.BGShardedCluster{}).Status; status.Status != shardedClusterUnsupported || status.Message == "" {
		t.Errorf("status: %+v", status)
	}
	if exists(t, c, "sh-coordinator", &bestgresv1.BGCluster{}) || exists(t, c, "sh-worker-0", &appsv1.StatefulSet{}) {
		t.Error("the operator changed a cluster it does not support")
	}
}

func TestRebalanceOperationsRunOneAfterTheOther(t *testing.T) {
	ctx := context.Background()
	sharded := newShardedCluster(1)
	operation := func(name string) *bestgresv1.BGShardedDbOps {
		return &bestgresv1.BGShardedDbOps{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: "uid-op"},
			Spec:       bestgresv1.BGShardedDbOpsSpec{BGShardedCluster: "sh", BGDbOpsClusterSpec: bestgresv1.BGDbOpsClusterSpec{Op: "rebalance"}},
		}
	}
	first, second := operation("first"), operation("second")
	second.UID = "uid-second"
	c, scheme := newFakeClient(t, sharded, first, second)
	if _, err := (&BGShardedClusterReconciler{Client: c, Scheme: scheme}).Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}
	r := &BGShardedDbOpsReconciler{Client: c, Scheme: scheme}
	status := func(name string) string {
		t.Helper()
		if _, err := r.Reconcile(ctx, request(name)); err != nil {
			t.Fatal(err)
		}
		return get(t, c, name, &bestgresv1.BGShardedDbOps{}).Status.Status
	}
	requested := func() string {
		t.Helper()
		if _, err := (&BGShardedClusterReconciler{Client: c, Scheme: scheme}).Reconcile(ctx, request("sh")); err != nil {
			t.Fatal(err)
		}
		return get(t, c, "sh-coordinator", &bestgresv1.BGCluster{}).Annotations[topology.RebalanceRequestAnnotation]
	}

	if got := status("first"); got != dbOpsInProgress || requested() != "uid-op" {
		t.Errorf("first: status %q, requested %q", got, requested())
	}
	if got := status("second"); got != dbOpsInProgress || requested() != "uid-op" {
		t.Errorf("second must wait: status %q, requested %q", got, requested())
	}
	setReport(t, c, "sh", &topology.Report{Request: &topology.Request{ID: "uid-op", State: topology.RequestRunning}})
	if got := status("first"); got != dbOpsInProgress {
		t.Errorf("first while running: %q", got)
	}
	setReport(t, c, "sh", &topology.Report{Request: &topology.Request{ID: "uid-op", State: topology.RequestFinished}})
	if got := status("first"); got != dbOpsCompleted {
		t.Errorf("first when finished: %q", got)
	}
	if got := requested(); got != "" {
		t.Errorf("request %q would run again after a restart of the coordinator", got)
	}
	if status("second"); requested() != "uid-second" {
		t.Error("second did not get its turn")
	}
	setReport(t, c, "sh", &topology.Report{Request: &topology.Request{ID: "uid-second", State: topology.RequestFailed, Message: "no primary key"}})
	if got := status("second"); got != dbOpsFailed || get(t, c, "second", &bestgresv1.BGShardedDbOps{}).Status.Message != "no primary key" {
		t.Errorf("second when failed: %q", got)
	}

	third := operation("third")
	third.UID = "uid-third"
	if err := c.Create(ctx, third); err != nil {
		t.Fatal(err)
	}
	if status("third"); requested() != "uid-third" {
		t.Error("third was not requested")
	}
	if err := c.Delete(ctx, third); err != nil {
		t.Fatal(err)
	}
	if got := requested(); got != "" {
		t.Errorf("request %q of a deleted operation is still there", got)
	}
}

func TestOnlyTheCoordinatorMayReadOtherMembers(t *testing.T) {
	ctx := context.Background()
	c, scheme := newFakeClient(t, newShardedCluster(1))
	if _, err := (&BGShardedClusterReconciler{Client: c, Scheme: scheme}).Reconcile(ctx, request("sh")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"sh-coordinator": true, "sh-worker-0": false} {
		member := get(t, c, name, &bestgresv1.BGCluster{})
		if err := (&BGClusterReconciler{Client: c, Scheme: scheme}).reconcileRole(ctx, member); err != nil {
			t.Fatal(err)
		}
		for _, resource := range []string{"statefulsets", "bgclusters"} {
			allowed := false
			for _, rule := range get(t, c, name, &rbacv1.Role{}).Rules {
				allowed = allowed || rule.Resources[0] == resource && len(rule.ResourceNames) == 0
			}
			if allowed != want {
				t.Errorf("%s may read all %s: %v", name, resource, allowed)
			}
		}
	}
}

func TestStatefulSetRecordsTheGenerationItWasMadeFrom(t *testing.T) {
	cluster := newCluster("db", 1)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	for _, generation := range []int64{3, 4} {
		cluster.Generation = generation
		if err := r.reconcileStatefulSet(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		if got := get(t, c, "db", &appsv1.StatefulSet{}).Annotations[topology.ClusterGenerationAnnotation]; got != fmt.Sprint(generation) {
			t.Errorf("got %q, want %d", got, generation)
		}
	}
}
