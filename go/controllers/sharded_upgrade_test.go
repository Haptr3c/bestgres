package controllers

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/topology"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestShardedUpgradeIsAllOrNothing lets the members act in random order, and lets a random step fail
func TestShardedUpgradeIsAllOrNothing(t *testing.T) {
	for seed := range uint64(24) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewPCG(seed, 0))
			names := []string{"sh-coordinator", "sh-worker-0", "sh-worker-1"}
			failing := map[string]string{ // Job that fails, by operation and member
				"op":     []string{"", dbjob.OpVersion, dbjob.OpQuiesce, dbjob.OpUpgradeLink}[random.IntN(4)],
				"member": names[random.IntN(3)],
			}
			if failing["op"] == dbjob.OpQuiesce {
				failing["member"] = "sh-coordinator"
			}
			u := newShardedUpgradeTest(t, names)
			r := &BGClusterReconciler{Client: u.Client, Scheme: u.scheme, Namespace: testNamespace}

			for step := 0; ; step++ {
				if step == 2000 {
					t.Fatalf("stuck with failure %v: %s", failing, u.phases(names))
				}
				name := names[random.IntN(3)]
				if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: testNamespace}}); err != nil {
					t.Fatal(err)
				}
				u.play(name, random, failing)
				if ended := u.check(names); ended {
					break
				}
			}
			for _, name := range names {
				member := get(t, u.Client, name, &bestgresv1.BGCluster{})
				if converted := member.Status.Upgrade.Phase == bestgresv1.UpgradeCompleted; converted != (failing["op"] == "") {
					t.Errorf("failure %v: %s", failing, u.phases(names))
				}
			}
		})
	}
}

func TestWorkersStayAsTheyAreDuringAnUpgrade(t *testing.T) {
	ctx := context.Background()
	c, scheme := newFakeClient(t, newShardedCluster(1))
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, request("sh")); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	member := get(t, c, "sh-worker-0", &bestgresv1.BGCluster{})
	member.Status.Image = member.Spec.Image.Tag + "-old"
	if err := c.Status().Update(ctx, member); err != nil {
		t.Fatal(err)
	}
	sharded := get(t, c, "sh", &bestgresv1.BGShardedCluster{})
	sharded.Spec.Shards = 2
	if err := c.Update(ctx, sharded); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if exists(t, c, "sh-worker-1", &bestgresv1.BGCluster{}) {
		t.Error("a worker with a new image was added to members with the old one")
	}
	member = get(t, c, "sh-worker-0", &bestgresv1.BGCluster{})
	member.Status.Image = member.Spec.Image.Tag
	if err := c.Status().Update(ctx, member); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if !exists(t, c, "sh-worker-1", &bestgresv1.BGCluster{}) {
		t.Error("the new worker was not created after the upgrade")
	}
}

func newShardedUpgradeTest(t *testing.T, names []string) upgradeTest {
	objects := []client.Object{}
	for group, name := range names {
		member := newCluster(name, 1)
		member.UID = types.UID("uid-" + name)
		member.Labels = map[string]string{bgClusterPartOfLabel: "sh", topology.GroupLabel: fmt.Sprint(group)}
		member.Annotations = map[string]string{initializedAnnotation: "true", topology.DatabaseAnnotation: "app"}
		member.Spec.Image.Tag = image19
		member.Status.Image = image18
		objects = append(objects, member)
	}
	c, scheme := newFakeClient(t, objects...)
	u := upgradeTest{t, c, scheme}
	for _, name := range names {
		u.startPod(name, image18)
	}
	return u
}

func (u upgradeTest) startPod(member, image string) {
	pod := newPod(get(u.T, u.Client, member, &bestgresv1.BGCluster{}), member+"-0", primaryRole, metav1.Now().Time, true)
	pod.Annotations = map[string]string{topology.ReportAnnotation: "{}"}
	pod.Spec.Containers = []corev1.Container{{Name: "db", Image: image}}
	if err := u.Create(context.Background(), pod); err != nil {
		u.Fatal(err)
	}
}

func (u upgradeTest) phases(names []string) string {
	all := []string{}
	for _, name := range names {
		all = append(all, fmt.Sprintf("%s: %+v", name, get(u.T, u.Client, name, &bestgresv1.BGCluster{}).Status.Upgrade))
	}
	return strings.Join(all, "\n")
}

// play does what Kubernetes would do for a member, sometimes
func (u upgradeTest) play(name string, random *rand.Rand, failing map[string]string) {
	u.Helper()
	member := get(u.T, u.Client, name, &bestgresv1.BGCluster{})
	running := exists(u.T, u.Client, name+"-0", &corev1.Pod{})
	if random.IntN(2) == 0 && running != (wantedInstances(member) > 0) {
		if running {
			u.remove(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0", Namespace: testNamespace}})
		} else {
			u.startPod(name, member.Status.Image)
		}
	}
	jobs := &batchv1.JobList{}
	if err := u.List(context.Background(), jobs); err != nil {
		u.Fatal(err)
	}
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if len(job.Status.Conditions) > 0 || !strings.HasPrefix(job.Name, name) || random.IntN(2) == 0 {
			continue
		}
		condition := batchv1.JobComplete
		if failing["op"] != "" && strings.Contains(job.Name, "-"+failing["op"]+"-") && name == failing["member"] {
			condition = batchv1.JobFailed
		}
		u.endJob(job, condition, version19, version18)
		return
	}
}

// check fails if the members could damage each other
func (u upgradeTest) check(names []string) (ended bool) {
	u.Helper()
	ended = true
	committed, behind := false, false
	for _, name := range names {
		member := get(u.T, u.Client, name, &bestgresv1.BGCluster{})
		if member.Status.Upgrade == nil {
			ended = false
			continue
		}
		ended = ended && !upgradeRunning(member)
		committed = committed || reachedPhase(member, image19, bestgresv1.UpgradeSwitching)
		behind = behind || !reachedPhase(member, image19, bestgresv1.UpgradeConverted)
	}
	if committed && behind {
		u.Fatalf("a member was switched before all were converted:\n%s", u.phases(names))
	}
	return ended
}
