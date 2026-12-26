package controllers

import (
	"context"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func newRestoredCluster(shards int32) *bestgresv1.BGShardedCluster {
	sharded := newShardedCluster(shards)
	member := func(path string) bestgresv1.RestoreSpec {
		return bestgresv1.RestoreSpec{Repository: bestgresv1.BackupRepository{Path: path}, TargetName: "point"}
	}
	sharded.Spec.Restore = &bestgresv1.ShardedRestoreSpec{
		Coordinator: member("/c"), Workers: []bestgresv1.RestoreSpec{member("/w0"), member("/w1")},
	}
	return sharded
}

func restorePath(t *testing.T, c client.Client, name string) string {
	t.Helper()
	if restore := get(t, c, name, &bestgresv1.BGCluster{}).Spec.Restore; restore != nil {
		return restore.Repository.Path
	}
	return ""
}

func TestEveryMemberIsRestoredFromItsOwnBackupsOnce(t *testing.T) {
	ctx := context.Background()
	c, scheme := newFakeClient(t, newRestoredCluster(3))
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, request("sh")); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	for name, want := range map[string]string{"sh-coordinator": "/c", "sh-worker-0": "/w0", "sh-worker-1": "/w1", "sh-worker-2": ""} {
		if got := restorePath(t, c, name); got != want {
			t.Errorf("%s is restored from %q, want %q", name, got, want)
		}
	}

	// Once the cluster has been ready, a worker that is created again must not get old data
	sharded := get(t, c, "sh", &bestgresv1.BGShardedCluster{})
	sharded.Status.Initialized = true
	if err := c.Status().Update(ctx, sharded); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, get(t, c, "sh-worker-1", &bestgresv1.BGCluster{})); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if got := restorePath(t, c, "sh-worker-1"); got != "" {
		t.Errorf("the new worker is restored from %q", got)
	}
	// The setting of the others stays, because their pods must not change
	if got := restorePath(t, c, "sh-worker-0"); got != "/w0" {
		t.Errorf("the restore setting of worker 0 changed to %q", got)
	}
	if !get(t, c, "sh", &bestgresv1.BGShardedCluster{}).Status.Initialized {
		t.Error("the status forgot that the cluster was ready")
	}
}

func TestRestoreThatWouldLoseShardsIsRefused(t *testing.T) {
	spilo := newRestoredCluster(2)
	spilo.Spec.Workers.Image.RunAsRoot = true
	for want, sharded := range map[string]*bestgresv1.BGShardedCluster{"at least 2": newRestoredCluster(1), "Bestgres database image": spilo} {
		c, scheme := newFakeClient(t, sharded)
		if _, err := (&BGShardedClusterReconciler{Client: c, Scheme: scheme}).Reconcile(context.Background(), request("sh")); err != nil {
			t.Fatal(err)
		}
		status := get(t, c, "sh", &bestgresv1.BGShardedCluster{}).Status
		if status.Status != shardedClusterUnsupported || !strings.Contains(status.Message, want) {
			t.Errorf("status: %+v", status)
		}
		if exists(t, c, "sh-coordinator", &bestgresv1.BGCluster{}) {
			t.Error("a member was created")
		}
	}
}

func TestOnlyShardedRestoresBlockConnectionsBetweenMembers(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Restore = &bestgresv1.RestoreSpec{}
	for _, sharded := range []bool{false, true} {
		if sharded {
			cluster.Labels = map[string]string{bgClusterPartOfLabel: "sh", topology.GroupLabel: "0"}
		}
		config, err := (&BGClusterReconciler{}).createSpiloConfiguration(cluster, true)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(config, "citus.node_conninfo") != sharded {
			t.Errorf("sharded %v:\n%s", sharded, config)
		}
	}
}

func TestRestorePointSchedule(t *testing.T) {
	ctx := context.Background()
	sharded := newShardedCluster(1)
	sharded.Spec.RestorePointSchedule = "* * * * *"
	sharded.Status.Initialized = true
	c, scheme := newFakeClient(t, sharded)
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	points := func() []bestgresv1.BGRestorePoint {
		t.Helper()
		wait, err := r.reconcileRestorePoints(ctx, sharded)
		if err != nil || wait <= 0 {
			t.Fatalf("wait %v, error %v", wait, err)
		}
		list := &bestgresv1.BGRestorePointList{}
		if err := c.List(ctx, list); err != nil {
			t.Fatal(err)
		}
		return list.Items
	}
	first := points()
	if len(first) != 1 || first[0].Spec.BGShardedCluster != "sh" || len(first[0].OwnerReferences) != 0 {
		t.Fatalf("points: %+v", first)
	}

	// An unfinished one is enough
	late := first[0].DeepCopy()
	late.ObjectMeta = metav1.ObjectMeta{Name: "late", Namespace: testNamespace, Labels: first[0].Labels}
	if err := c.Delete(ctx, &first[0]); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, late); err != nil {
		t.Fatal(err)
	}
	if got := points(); len(got) != 1 || got[0].Name != "late" {
		t.Errorf("points: %+v", got)
	}

	sharded.Spec.RestorePointSchedule = "nonsense"
	if _, err := r.reconcileRestorePoints(ctx, sharded); err == nil {
		t.Error("an invalid schedule gave no error")
	}
}
