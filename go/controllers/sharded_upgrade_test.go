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

// TestShardedUpgradeIsAllOrNothing lets the members act in random order, and lets a random step fail, the
// primary of a member change, or the image be set back
func TestShardedUpgradeIsAllOrNothing(t *testing.T) {
	for seed := range uint64(64) {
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
			event, eventStep, transitions := "", random.IntN(150), 0
			if failing["op"] == "" {
				event = []string{"", "failover", "image set back", "next image"}[random.IntN(4)]
			}
			changed := map[string]bool{} // members with a volume that can lack writes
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
				member := get(t, u.Client, name, &bestgresv1.BGCluster{})
				phase := bestgresv1.UpgradePhase("")
				if member.Status.Upgrade != nil {
					phase = member.Status.Upgrade.Phase
				}
				switch {
				case event == "failover" && step >= eventStep && transitions == 0 && exists(t, u.Client, name+"-0", &corev1.Pod{}):
					transitions = 2 // there and back
					u.lead(name, name+"-0", transitions)
					changed[name] = true
				case event == "image set back" && step >= eventStep && step < eventStep+30:
					u.setImage(name, image18)
				case event == "next image" && step >= eventStep && step < eventStep+30:
					u.setImage(name, imageNext)
				}
				if phase == bestgresv1.UpgradePreparing || phase == bestgresv1.UpgradeFailed {
					changed[name] = false // it has to be the primary again before the next step
				}
				if changed[name] && phase == bestgresv1.UpgradeConverting {
					t.Fatalf("a volume was converted that is not the latest:\n%s", u.phases(names))
				}
				ended := u.check(names, event != "" && event != "failover" && step > eventStep+30)
				if event == "next image" {
					for _, name := range names {
						ended = ended && get(t, u.Client, name, &bestgresv1.BGCluster{}).Status.Image == imageNext
					}
				}
				if ended {
					break
				}
			}
			images := map[string]bool{}
			for _, name := range names {
				if _, err := r.Reconcile(context.Background(), request(name)); err != nil {
					t.Fatal(err)
				}
				images[get(t, u.Client, name, &bestgresv1.BGCluster{}).Status.Image] = true
				if get(t, u.Client, name, &corev1.Service{}).Spec.Selector["bestgres.io/closed-for-upgrade"] != "" {
					t.Errorf("%s stays closed: %s", name, u.phases(names))
				}
			}
			if event != "" {
				if len(images) != 1 {
					t.Errorf("after %s: %s", event, u.phases(names))
				}
				return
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

// A replica that does not start must not close the cluster, and the image can be set back
func TestShardedClusterStaysOpenUntilAllMembersArePrepared(t *testing.T) {
	names := []string{"sh-coordinator", "sh-worker-0", "sh-worker-1"}
	u := newShardedUpgradeTest(t, names)
	member := get(t, u.Client, "sh-worker-1", &bestgresv1.BGCluster{})
	member.Spec.Instances = 2 // the second one never starts
	if err := u.Update(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	r := &BGClusterReconciler{Client: u.Client, Scheme: u.scheme, Namespace: testNamespace}
	random := rand.New(rand.NewPCG(1, 0))
	rounds := func() {
		t.Helper()
		for range 25 {
			for _, name := range names {
				if _, err := r.Reconcile(t.Context(), request(name)); err != nil {
					t.Fatal(err)
				}
				u.play(name, random, map[string]string{})
				if get(t, u.Client, name, &corev1.Service{}).Spec.Selector["bestgres.io/closed-for-upgrade"] != "" {
					t.Fatalf("%s is closed:\n%s", name, u.phases(names))
				}
			}
		}
	}
	rounds()
	for name, want := range map[string]bestgresv1.UpgradePhase{"sh-worker-0": bestgresv1.UpgradePrepared, "sh-worker-1": bestgresv1.UpgradePreparing} {
		if upgrade := get(t, u.Client, name, &bestgresv1.BGCluster{}).Status.Upgrade; upgrade == nil || upgrade.Phase != want {
			t.Fatalf("%s is not %s:\n%s", name, want, u.phases(names))
		}
	}
	for _, name := range names {
		u.setImage(name, image18)
	}
	rounds()
	for _, name := range names {
		if upgrade := get(t, u.Client, name, &bestgresv1.BGCluster{}).Status.Upgrade; upgrade != nil {
			t.Errorf("%s: %+v", name, upgrade)
		}
	}
}

// Once one member keeps clients out, a problem of another one ends the upgrade instead of making all wait
func TestShardedUpgradeEndsIfAPrimaryChangesWhileClosing(t *testing.T) {
	names := []string{"sh-coordinator", "sh-worker-0", "sh-worker-1"}
	u := newShardedUpgradeTest(t, names)
	for name, phase := range map[string]bestgresv1.UpgradePhase{names[0]: bestgresv1.UpgradeQuiescing, names[1]: bestgresv1.UpgradePrepared, names[2]: bestgresv1.UpgradePrepared} {
		member := get(t, u.Client, name, &bestgresv1.BGCluster{})
		leader := get(t, u.Client, patroniObjectPrefix(member)+"-leader", &corev1.ConfigMap{})
		now := metav1.Now()
		member.Status.Upgrade = &bestgresv1.UpgradeStatus{Phase: phase, Image: image19, FromVersion: "18.7", ToVersion: "19.0", MajorVersion: 19, LeaderTerm: leaderTerm(leader), StartedAt: &now}
		if err := u.Status().Update(t.Context(), member); err != nil {
			t.Fatal(err)
		}
	}
	u.lead(names[1], names[1]+"-1", 1) // and that stays so
	r := &BGClusterReconciler{Client: u.Client, Scheme: u.scheme, Namespace: testNamespace}
	for range 4 {
		for _, name := range names {
			if _, err := r.Reconcile(t.Context(), request(name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range names {
		if phase := get(t, u.Client, name, &bestgresv1.BGCluster{}).Status.Upgrade.Phase; phase != bestgresv1.UpgradeFailed {
			t.Errorf("%s is %s:\n%s", name, phase, u.phases(names))
		}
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
		objects = append(objects, member, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: patroniObjectPrefix(member) + "-leader", Namespace: testNamespace,
			Annotations: map[string]string{"leader": name + "-0", "transitions": "0", "optime": "4096"}}})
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
		versions := map[string]string{image18: version18, image19: version19, imageNext: version19}
		u.endJob(job, condition, versions[job.Spec.Template.Spec.Containers[0].Image], versions[member.Status.Image])
		return
	}
}

// check fails if the members could damage each other
func (u upgradeTest) check(names []string, setBack bool) (ended bool) {
	u.Helper()
	ended = true
	committed, behind := false, false
	for _, name := range names {
		member := get(u.T, u.Client, name, &bestgresv1.BGCluster{})
		if member.Status.Upgrade == nil {
			ended = ended && setBack
			continue // the image is the wanted one
		}
		ended = ended && !upgradeRunning(member)
		image := member.Status.Upgrade.Image
		committed = committed || upgradeRunning(member) && reachedPhase(member, image, bestgresv1.UpgradeSwitching)
		behind = behind || member.Status.Image == image18 && !(upgradeRunning(member) && reachedPhase(member, image, bestgresv1.UpgradeConverted))
	}
	if committed && behind {
		u.Fatalf("a member was switched before all were converted:\n%s", u.phases(names))
	}
	return ended
}
