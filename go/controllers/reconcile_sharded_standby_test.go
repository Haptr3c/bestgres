package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type shardedStandbyFixture struct {
	t *testing.T
	client.Client
	r *BGShardedClusterReconciler
}

func newShardedStandby(t *testing.T, workers int, objects ...client.Object) *shardedStandbyFixture {
	t.Helper()
	cluster := newShardedCluster(int32(workers))
	cluster.Spec.Standby = &bestgresv1.ShardedStandbySpec{
		Coordinator: bestgresv1.BackupRepository{Path: "/source/0"}, CredentialsSecret: "source",
	}
	for group := 1; group <= workers; group++ {
		cluster.Spec.Standby.Workers = append(cluster.Spec.Standby.Workers, bestgresv1.BackupRepository{Path: fmt.Sprintf("/source/%d", group)})
	}
	secret := sourceSecret()
	secret.Namespace = testNamespace
	c, scheme := newFakeClient(t, append(objects, cluster, secret)...)
	return &shardedStandbyFixture{t: t, Client: c, r: &BGShardedClusterReconciler{Client: c, APIReader: c, Scheme: scheme}}
}

func (f *shardedStandbyFixture) reconcile() bestgresv1.BGShardedClusterStatus {
	f.t.Helper()
	if _, err := f.r.Reconcile(context.Background(), request("sh")); err != nil {
		f.t.Fatal(err)
	}
	return get(f.t, f.Client, "sh", &bestgresv1.BGShardedCluster{}).Status
}

func (f *shardedStandbyFixture) change(change func(spec *bestgresv1.BGShardedClusterSpec)) {
	f.t.Helper()
	cluster := get(f.t, f.Client, "sh", &bestgresv1.BGShardedCluster{})
	change(&cluster.Spec)
	if err := f.Update(context.Background(), cluster); err != nil {
		f.t.Fatal(err)
	}
}

func (f *shardedStandbyFixture) member(group int) *bestgresv1.BGCluster {
	f.t.Helper()
	name := "sh-coordinator"
	if group > 0 {
		name = topology.WorkerName("sh", group-1)
	}
	return get(f.t, f.Client, name, &bestgresv1.BGCluster{})
}

// find makes the coordinator's pod report restore point number n of a source with some workers
func (f *shardedStandbyFixture) find(n, workers int) {
	f.t.Helper()
	point := &topology.StandbyPoint{Name: fmt.Sprintf("rp%d", n), Time: time.Unix(int64(1000*n), 0).UTC(), SegmentSize: 16 << 20}
	for group := 0; group <= workers; group++ {
		point.Members = append(point.Members, topology.StandbyPosition{Path: fmt.Sprintf("/source/%d", group), Timeline: "00000001"})
	}
	encoded, err := json.Marshal(point)
	if err != nil {
		f.t.Fatal(err)
	}
	pod := newPod(f.member(0), "sh-coordinator-0", primaryRole, time.Now(), true)
	pod.Annotations = map[string]string{topology.StandbyPointAnnotation: string(encoded)}
	if err := f.Delete(context.Background(), pod.DeepCopy()); client.IgnoreNotFound(err) != nil {
		f.t.Fatal(err)
	}
	if err := f.Create(context.Background(), pod); err != nil {
		f.t.Fatal(err)
	}
}

// report sets what the pods of a member say
func (f *shardedStandbyFixture) report(group int, phase bestgresv1.StandbyPhase, restorePoint string) {
	f.t.Helper()
	member := f.member(group)
	member.Status.Standby = &bestgresv1.StandbyStatus{Phase: phase, RestorePoint: restorePoint}
	if err := f.Status().Update(context.Background(), member); err != nil {
		f.t.Fatal(err)
	}
}

// targets returns the restore point of every member, and which of them are to be promoted
func (f *shardedStandbyFixture) targets(members int) string {
	f.t.Helper()
	all := []string{}
	for group := 0; group < members; group++ {
		member := f.member(group)
		target, err := standbyTarget(member)
		if err != nil {
			f.t.Fatal(err)
		}
		text := "-"
		if target != nil {
			text = target.Name
			if target.Path != fmt.Sprintf("/source/%d", group) {
				f.t.Errorf("member %d got the target of %s", group, target.Path)
			}
		}
		if member.Spec.Standby != nil && member.Spec.Standby.Promote {
			text += "!"
		}
		all = append(all, text)
	}
	return strings.Join(all, " ")
}

func (f *shardedStandbyFixture) expectTargets(want string) {
	f.t.Helper()
	if got := f.targets(len(strings.Fields(want))); got != want {
		f.t.Errorf("targets are %q, expected %q", got, want)
	}
}

func TestShardedStandbyIsPromotedAtOneRestorePoint(t *testing.T) {
	f := newShardedStandby(t, 2)
	status := f.reconcile()
	if status.Status != "Standby" || status.Standby.Phase != bestgresv1.StandbyCreating || !strings.Contains(status.Message, "first restore point") {
		t.Errorf("unexpected status %+v, %+v", status, status.Standby)
	}
	for group := 0; group <= 2; group++ {
		if standby := f.member(group).Spec.Standby; standby == nil || standby.Repository.Path != fmt.Sprintf("/source/%d", group) || standby.Promote {
			t.Errorf("member %d has standby %+v", group, standby)
		}
	}
	secret := get(t, f.Client, "sh-credentials", &corev1.Secret{})
	if string(secret.Data["superuser-password"]) != "a" {
		t.Error("the standby does not use the passwords of its source")
	}

	f.find(1, 2)
	f.reconcile()
	f.expectTargets("rp1 rp1 rp1")
	f.report(0, bestgresv1.StandbyFollowing, "rp1")
	f.report(1, bestgresv1.StandbyFollowing, "rp1")
	if status = f.reconcile(); status.Standby.RestorePoint != "" || status.Standby.Phase != bestgresv1.StandbyCreating {
		t.Errorf("one member is missing, but the status is %+v", status.Standby)
	}
	f.report(2, bestgresv1.StandbyFollowing, "rp1")
	if status = f.reconcile(); status.Standby.RestorePoint != "rp1" || status.Standby.RestorePointTime.Unix() != 1000 || status.Standby.Phase != bestgresv1.StandbyFollowing {
		t.Errorf("unexpected status %+v", status.Standby)
	}

	// The promotion waits for the members to get to the same restore point, and no newer one counts
	f.find(2, 2)
	f.reconcile()
	f.expectTargets("rp2 rp2 rp2")
	f.report(0, bestgresv1.StandbyFollowing, "rp2")
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby.Promote = true })
	f.find(3, 2)
	if status = f.reconcile(); status.Standby.RestorePoint != "rp1" || !strings.Contains(status.Message, "sh-worker-") {
		t.Errorf("unexpected status %+v", status.Standby)
	}
	f.expectTargets("rp2 rp2 rp2")
	f.report(1, bestgresv1.StandbyFollowing, "rp2")
	f.report(2, bestgresv1.StandbyFollowing, "rp2")
	if status = f.reconcile(); status.Standby.Phase != bestgresv1.StandbyPromoting || status.Standby.RestorePoint != "rp2" {
		t.Errorf("unexpected status %+v", status.Standby)
	}
	f.find(4, 2)
	f.reconcile()
	f.expectTargets("rp2! rp2! rp2!")

	f.report(0, bestgresv1.StandbyPromoted, "rp2")
	f.report(1, bestgresv1.StandbyPromoted, "rp2")
	if status = f.reconcile(); status.Standby.Phase != bestgresv1.StandbyPromoting {
		t.Errorf("one member is not promoted yet, but the phase is %s", status.Standby.Phase)
	}
	f.report(2, bestgresv1.StandbyPromoted, "rp2")
	if status = f.reconcile(); status.Standby.Phase != bestgresv1.StandbyPromoted || status.Standby.PromotionTime == nil {
		t.Errorf("unexpected status %+v", status.Standby)
	}

	// From now on it is a normal cluster
	if status = f.reconcile(); status.Status != "Progressing" || status.Standby.Phase != bestgresv1.StandbyPromoted {
		t.Errorf("unexpected status %+v", status)
	}
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby, spec.Shards = nil, 3 })
	f.reconcile()
	f.expectTargets("rp2! rp2! rp2! -")
	if f.member(3).Spec.Standby != nil {
		t.Error("a new worker of a promoted cluster follows the old source")
	}
}

func TestShardedStandbyFinishesHandingOutARestorePointBeforePromotion(t *testing.T) {
	f := newShardedStandby(t, 2)
	f.reconcile()
	f.find(1, 2)
	f.reconcile()
	// The operator stopped after the coordinator got rp2, and by now the coordinator only knows rp3
	coordinator := f.member(0)
	point := topology.StandbyPoint{Name: "rp2", Time: time.Unix(2000, 0), Members: []topology.StandbyPosition{{Path: "/source/0"}}}
	if err := f.r.setStandbyTarget(context.Background(), coordinator, point.Target(0)); err != nil {
		t.Fatal(err)
	}
	f.find(3, 2)
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby.Promote = true })
	f.reconcile()
	f.expectTargets("rp3 rp3 rp3")
}

func TestShardedStandbyFollowsWorkersOfItsSource(t *testing.T) {
	f := newShardedStandby(t, 1, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "pgdata-sh-worker-1-0", Namespace: testNamespace, Labels: labelsForBGCluster(newCluster("sh-worker-1", 1)),
	}})
	f.reconcile()
	f.find(1, 1)
	f.reconcile()
	f.report(0, bestgresv1.StandbyFollowing, "rp1")
	f.report(1, bestgresv1.StandbyFollowing, "rp1")

	f.find(2, 2)
	if status := f.reconcile(); !strings.Contains(status.Message, "source has 2 workers") || status.Standby.RestorePoint != "rp1" {
		t.Errorf("unexpected status %+v", status.Standby)
	}
	f.expectTargets("rp1 rp1")
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) {
		spec.Shards = 2
		spec.Standby.Workers = append(spec.Standby.Workers, bestgresv1.BackupRepository{Path: "/source/9"})
	})
	if status := f.reconcile(); !strings.Contains(status.Message, "standby.workers[1] has the path /source/9") {
		t.Errorf("unexpected message %q", status.Message)
	}
	f.expectTargets("rp1 rp1 -")
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby.Workers[1].Path = "/source/2" })
	f.reconcile()
	f.expectTargets("rp2 rp2 rp2")
	for group := 0; group <= 2; group++ {
		f.report(group, bestgresv1.StandbyFollowing, "rp2")
	}

	// The copy of a removed worker is needed until all members are past the removal
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) {
		spec.Shards, spec.Standby.Workers = 1, spec.Standby.Workers[:1]
	})
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby.Promote = true })
	f.reconcile()
	if status := f.reconcile(); status.Standby.Phase != bestgresv1.StandbyFollowing || !strings.Contains(status.Message, "still had 2 workers") {
		t.Errorf("a promotion without the shards of one worker started: %+v", status.Standby)
	}
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby.Promote = false })
	f.find(3, 1)
	f.reconcile()
	f.expectTargets("rp3 rp3 rp2")
	f.report(0, bestgresv1.StandbyFollowing, "rp3")
	f.reconcile()
	if !exists(t, f.Client, "sh-worker-1", &bestgresv1.BGCluster{}) {
		t.Fatal("the worker was deleted too early")
	}
	f.report(1, bestgresv1.StandbyFollowing, "rp3")
	pod := newPod(f.member(2), "sh-worker-1-0", primaryRole, time.Now(), true)
	if err := f.Create(context.Background(), pod.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.reconcile()
	if !exists(t, f.Client, "sh-worker-1", &bestgresv1.BGCluster{}) || f.member(2).Spec.Instances != 0 {
		t.Fatal("the worker has to be stopped before it is deleted")
	}
	if err := f.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	if exists(t, f.Client, "sh-worker-1", &bestgresv1.BGCluster{}) || exists(t, f.Client, "pgdata-sh-worker-1-0", &corev1.PersistentVolumeClaim{}) {
		t.Error("the removed worker is still there")
	}
	if status := f.reconcile(); status.Standby.RestorePoint != "rp3" || status.Message != "" {
		t.Errorf("unexpected status %+v", status.Standby)
	}
}

func TestShardedStandbyWaitsForPasswords(t *testing.T) {
	f := newShardedStandby(t, 1)
	secret := sourceSecret()
	secret.Namespace = testNamespace
	if err := f.Delete(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if _, err := f.r.Reconcile(context.Background(), request("sh")); err == nil {
		t.Fatal("the missing Secret was not noticed")
	}
	if status := get(t, f.Client, "sh", &bestgresv1.BGShardedCluster{}).Status; !strings.Contains(status.Message, `"source" not found`) {
		t.Errorf("unexpected message %q", status.Message)
	}
	members := &bestgresv1.BGClusterList{}
	if err := f.List(context.Background(), members); err != nil || meta.LenList(members) != 0 {
		t.Errorf("members were created without passwords: %d, %v", meta.LenList(members), err)
	}
	if requests := f.r.clustersOfSecret(context.Background(), secret); len(requests) != 1 || requests[0].Name != "sh" {
		t.Errorf("a new Secret starts %v", requests)
	}
}

// staleClient returns members as they were when it was made, like a cache that is behind
type staleClient struct {
	client.Client
	members map[string]*bestgresv1.BGCluster
}

func (c *staleClient) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if member, found := c.members[key.Name]; found {
		if target, ok := object.(*bestgresv1.BGCluster); ok {
			member.DeepCopyInto(target)
			return nil
		}
	}
	return c.Client.Get(ctx, key, object, options...)
}

func TestShardedPromotionDoesNotTrustTheCache(t *testing.T) {
	f := newShardedStandby(t, 1)
	f.reconcile()
	f.find(1, 1)
	f.reconcile()
	f.report(0, bestgresv1.StandbyFollowing, "rp1")
	f.report(1, bestgresv1.StandbyFollowing, "rp1")
	stale := &staleClient{Client: f.Client, members: map[string]*bestgresv1.BGCluster{"sh-coordinator": f.member(0), "sh-worker-0": f.member(1)}}
	// The members are on their way to the next restore point, but the cache does not have that yet
	f.find(2, 1)
	f.reconcile()
	f.expectTargets("rp2 rp2")
	f.change(func(spec *bestgresv1.BGShardedClusterSpec) { spec.Standby.Promote = true })
	f.r.Client = stale
	if status := f.reconcile(); status.Standby.Phase == bestgresv1.StandbyPromoting {
		t.Error("the promotion started while the members were between two restore points")
	}
}

func TestShardedStandbyTargetsNeverGoBack(t *testing.T) {
	f := newShardedStandby(t, 1)
	f.reconcile()
	f.find(2, 1)
	f.reconcile()
	f.expectTargets("rp2 rp2")

	// An operator that has not seen the last change cannot make one
	old := f.member(1)
	f.report(1, bestgresv1.StandbyFollowing, "rp2")
	if err := f.r.setStandbyTarget(context.Background(), old, topology.StandbyTarget{Name: "rp1"}); !apierrors.IsConflict(err) {
		t.Errorf("a stale member was changed: %v", err)
	}

	worker := f.member(1)
	ahead := topology.StandbyTarget{Name: "rp3", Time: time.Unix(3000, 0), Members: 2, StandbyPosition: topology.StandbyPosition{Path: "/source/1"}}
	if err := f.r.setStandbyTarget(context.Background(), worker, ahead); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.expectTargets("rp2 rp3")

	// Shards at different points are never promoted
	cluster := get(t, f.Client, "sh", &bestgresv1.BGShardedCluster{})
	cluster.Status.Standby.Phase, cluster.Status.Standby.RestorePoint = bestgresv1.StandbyPromoting, "rp2"
	if err := f.Status().Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	if status := f.reconcile(); !strings.Contains(status.Message, "sh-worker-0 has left restore point rp2") {
		t.Errorf("unexpected status %+v", status.Standby)
	}
	f.expectTargets("rp2 rp3")
}
