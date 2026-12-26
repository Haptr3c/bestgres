package controllers

import (
	"context"
	"fmt"
	"sort"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// restartedAtAnnotation on a BGCluster restarts its pods when it changes, like the one that
	// kubectl rollout restart sets on a Deployment
	restartedAtAnnotation = "bestgres.io/restarted-at"

	rolloutPollInterval = 5 * time.Second
	shardedRolloutDelay = 8 * time.Second
)

// rolloutStep is the next step of a rollout. Without a pod to act on, message says what it waits for.
type rolloutStep struct {
	done       bool
	message    string
	updating   string // how far the rollout is, or empty if no pod is outdated
	replace    *corev1.Pod
	switchover *corev1.Pod // the primary that has to hand over to a replica
}

// reconcileRollout replaces pods that were made from an older pod template. The StatefulSet leaves
// that to us (OnDelete), because it does not know which pod is the primary, and stops for good when a
// new pod cannot start.
func (r *BGClusterReconciler) reconcileRollout(ctx context.Context, bgCluster *bestgresv1.BGCluster) (rolloutStep, error) {
	logger := ctrl.LoggerFrom(ctx)
	step, _, err := rolloutStepOf(ctx, r.Client, bgCluster)
	if err != nil || step.replace == nil && step.switchover == nil {
		return step, err
	}
	// The cache can still show a pod as ready that was just deleted. Going by it could stop the primary
	// while a replica is down, and that replica could then take over without the last commits.
	step, revision, err := rolloutStepOf(ctx, r.uncached(), bgCluster)
	if err != nil || step.replace == nil && step.switchover == nil {
		return step, err
	}
	if step.replace == nil || podStarted(step.replace) {
		if r.changedJustNow(bgCluster, revision) {
			return rolloutStep{message: "about to restart", updating: step.updating}, nil
		}
		if before, err := r.memberBefore(ctx, bgCluster); err != nil {
			return rolloutStep{}, err
		} else if before != "" {
			return rolloutStep{message: "waiting for the restart of " + before, updating: step.updating}, nil
		}
	}

	if step.switchover != nil {
		if behind, err := r.memberNotInSync(ctx, bgCluster, step.switchover.Name); err != nil {
			return rolloutStep{}, err
		} else if behind != "" {
			return rolloutStep{message: "waiting for " + behind + " to be in sync", updating: step.updating}, nil
		}
	}
	if step.replace == nil || podStarted(step.replace) {
		if changed, err := r.holdDisruptionBudget(ctx, bgCluster); err != nil {
			return rolloutStep{}, err
		} else if changed {
			// Look again, a node drain may have taken an instance just before
			now, _, err := rolloutStepOf(ctx, r.uncached(), bgCluster)
			if err != nil {
				return rolloutStep{}, err
			}
			if !samePod(now.replace, step.replace) || !samePod(now.switchover, step.switchover) {
				return rolloutStep{message: "about to restart", updating: now.updating}, nil
			}
		}
	}

	if step.switchover != nil {
		logger.Info("Requesting a switchover", "Leader", step.switchover.Name)
		return step, r.requestSwitchover(ctx, bgCluster, step.switchover.Name)
	}
	logger.Info("Replacing outdated pod", "Pod.Name", step.replace.Name)
	// The precondition keeps this from deleting the replacement pod
	return step, client.IgnoreNotFound(r.Delete(ctx, step.replace, client.Preconditions{UID: &step.replace.UID}))
}

func samePod(a, b *corev1.Pod) bool {
	return a == nil && b == nil || a != nil && b != nil && a.UID == b.UID
}

// rolloutStepOf also returns the revision that the pods should have
func rolloutStepOf(ctx context.Context, reader client.Reader, bgCluster *bestgresv1.BGCluster) (rolloutStep, string, error) {
	sts := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); err != nil {
		return rolloutStep{message: "waiting for the StatefulSet"}, "", client.IgnoreNotFound(err)
	}
	if sts.Status.ObservedGeneration < sts.Generation || sts.Status.UpdateRevision == "" ||
		sts.Annotations[restartedAtAnnotation] != bgCluster.Annotations[restartedAtAnnotation] {
		return rolloutStep{message: "waiting for the StatefulSet"}, "", nil
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return rolloutStep{}, "", err
	}
	step := nextRolloutStep(pods.Items, sts.Status.UpdateRevision, bgCluster.Name, int(*sts.Spec.Replicas))
	if wanted := wantedInstances(bgCluster); step.done && wanted != *sts.Spec.Replicas {
		// Look again soon: what nextReplicas waits for can be a state of Patroni, which causes no event
		step = rolloutStep{message: fmt.Sprintf("changing from %d to %d instances", *sts.Spec.Replicas, wanted)}
	}
	return step, sts.Status.UpdateRevision, nil
}

// nextRolloutStep replaces one pod at a time, replicas before the primary, and only while all other
// pods are ready.
func nextRolloutStep(pods []corev1.Pod, revision, statefulSet string, instances int) rolloutStep {
	var primary *corev1.Pod
	outdated := []*corev1.Pod{}
	waitingFor := ""
	sort.Slice(pods, func(i, j int) bool { return pods[i].Name > pods[j].Name })
	for i := range pods {
		pod := &pods[i]
		if pod.Labels[roleLabel] == primaryRole {
			primary = pod
		}
		if pod.DeletionTimestamp == nil && pod.Labels[appsv1.ControllerRevisionHashLabelKey] != revision {
			outdated = append(outdated, pod)
		}
		if !isPodReady(pod) {
			waitingFor = pod.Name
		}
	}

	progress := ""
	if len(outdated) > 0 {
		progress = fmt.Sprintf("%d of %d instances updated", max(0, instances-len(outdated)), instances)
	}

	// The new template may be the fix for a pod that cannot start, and there is nothing to lose
	for _, pod := range outdated {
		if !podStarted(pod) {
			return rolloutStep{replace: pod, message: "replacing " + pod.Name + ", which could not start", updating: progress}
		}
	}
	if waitingFor == "" {
		waitingFor = missingPod(pods, statefulSet, instances)
	}
	// Without a primary it is not done, so that the operator looks again and can clear a stuck switchover
	if len(outdated) == 0 && len(pods) == instances && waitingFor == "" && (primary != nil || instances == 0) {
		return rolloutStep{done: true}
	}
	if waitingFor != "" {
		return rolloutStep{message: "waiting for " + waitingFor + " to be ready", updating: progress}
	}
	if len(pods) != instances {
		return rolloutStep{message: fmt.Sprintf("waiting for scaling down to %d instances", instances), updating: progress}
	}

	if primary == nil {
		return rolloutStep{message: "waiting for a primary", updating: progress}
	}

	for _, pod := range outdated {
		if pod != primary {
			return rolloutStep{replace: pod, message: progress + ", restarting " + pod.Name, updating: progress}
		}
	}
	// Only the primary is left, and all replicas are ready
	if instances > 1 {
		return rolloutStep{switchover: primary, message: progress + ", switching over from " + primary.Name, updating: progress}
	}
	return rolloutStep{replace: primary, message: progress + ", restarting " + primary.Name, updating: progress}
}

// missingPod returns the first pod that does not exist. Counting pods is not enough, because one that
// is about to be removed by scaling down can make up for it.
func missingPod(pods []corev1.Pod, statefulSet string, instances int) string {
	exists := map[string]bool{}
	for i := range pods {
		exists[pods[i].Name] = true
	}
	for i := 0; i < instances; i++ {
		if name := fmt.Sprintf("%s-%d", statefulSet, i); !exists[name] {
			return name
		}
	}
	return ""
}

// podStarted tells whether the database container is running. A pod that waits to start again after
// a crash has not started either. One that runs but is not ready may be copying the database.
func podStarted(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return true
	}
	if neverStarted(pod) {
		return false
	}
	for _, status := range pod.Status.InitContainerStatuses {
		if status.State.Waiting != nil && isStartFailure(status.State.Waiting.Reason) {
			return false
		}
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Waiting != nil && isStartFailure(status.State.Waiting.Reason) {
			return false
		}
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Reason == corev1.PodReasonUnschedulable {
			return false
		}
	}
	return true
}

// neverStarted tells whether the database container never ran. Missing images of extensions, which
// are volumes, can keep it in ContainerCreating.
func neverStarted(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodPending {
		return false
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Waiting == nil || status.LastTerminationState.Terminated != nil || status.RestartCount > 0 {
			return false
		}
	}
	return true
}

func isStartFailure(reason string) bool {
	return reason != "" && reason != "ContainerCreating" && reason != "PodInitializing"
}

// requestSwitchover asks Patroni to hand over, in the way that patronictl does. Patroni elects a replica
// that has all confirmed writes, and removes the request when it is done, or when no replica is good
// enough. The request must not name a candidate: with quorum replication Patroni promotes a named one
// without that check, even if it lacks confirmed writes that only other replicas have.
func (r *BGClusterReconciler) requestSwitchover(ctx context.Context, bgCluster *bestgresv1.BGCluster, leader string) error {
	request := map[string]string{"leader": leader}
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: patroniObjectPrefix(bgCluster) + "-failover", Namespace: bgCluster.Namespace}
	err := r.Get(ctx, key, cm)
	if errors.IsNotFound(err) {
		labels := map[string]string{"application": "spilo", "cluster-name": patroniScope(bgCluster)}
		if group := bgCluster.Labels[topology.GroupLabel]; group != "" {
			labels[topology.GroupLabel] = group
		}
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels, Annotations: request}}
		if err := ctrl.SetControllerReference(bgCluster, cm, r.Scheme); err != nil {
			return err
		}
		return r.Create(ctx, cm)
	}
	if err != nil {
		return err
	}
	if cm.Annotations["leader"] != "" || cm.Annotations["member"] != "" {
		return nil // Patroni has not handled the last request yet
	}
	if cm.Annotations == nil {
		cm.Annotations = map[string]string{}
	}
	for key, value := range request {
		cm.Annotations[key] = value
	}
	return r.Update(ctx, cm)
}

// changedJustNow delays the rollout of a new revision in a sharded cluster for a moment. All members
// usually change together, and memberBefore has to see that.
func (r *BGClusterReconciler) changedJustNow(bgCluster *bestgresv1.BGCluster, revision string) bool {
	if _, sharded := citusGroup(bgCluster); !sharded {
		return false
	}
	seen, _ := r.revisionsSeen.LoadOrStore(string(bgCluster.UID)+revision, time.Now())
	return time.Since(seen.(time.Time)) < shardedRolloutDelay
}

// memberBefore returns a member of the same sharded cluster that has to finish its rollout first.
// They go one after the other, the coordinator first.
func (r *BGClusterReconciler) memberBefore(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	group, sharded := citusGroup(bgCluster)
	if !sharded {
		return "", nil
	}
	members := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, members, client.InNamespace(bgCluster.Namespace),
		client.MatchingLabels{bgClusterPartOfLabel: bgCluster.Labels[bgClusterPartOfLabel]}); err != nil {
		return "", err
	}
	for i := range members.Items {
		member := &members.Items[i]
		other, known := citusGroup(member)
		if !known || other >= group {
			continue
		}
		// Its new image is still being checked
		upcoming := member.Status.Image != wantedImage(member.Spec.Image) && upgradeRunning(member)
		if step, _, err := rolloutStepOf(ctx, r.uncached(), member); err != nil {
			return "", err
		} else if upcoming || !step.done {
			return member.Name, nil
		}
	}
	return "", nil
}
