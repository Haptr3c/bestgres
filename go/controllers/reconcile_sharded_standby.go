package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// standbyRetirementInterval is how often to check whether a removed worker is stopped
const standbyRetirementInterval = 10 * time.Second

// followsShardedSource tells whether a sharded cluster is a standby, until all members are promoted
func followsShardedSource(sharded *bestgresv1.BGShardedCluster) bool {
	return sharded.Spec.Standby != nil &&
		(sharded.Status.Standby == nil || sharded.Status.Standby.Phase != bestgresv1.StandbyPromoted)
}

func memberStandby(sharded *bestgresv1.BGShardedCluster, repository bestgresv1.BackupRepository) *bestgresv1.StandbySpec {
	return &bestgresv1.StandbySpec{
		Repository:        repository,
		CredentialsSecret: sharded.Spec.Standby.CredentialsSecret,
		ProcessMax:        sharded.Spec.Standby.ProcessMax,
	}
}

// reconcileStandby moves all members of a standby from one restore point to the next, and promotes
// them when they all are at the same one. See topology.StandbyPoint.
func (r *BGShardedClusterReconciler) reconcileStandby(ctx context.Context, sharded *bestgresv1.BGShardedCluster, workers []string) error {
	// A target that moves after one member was promoted would make the shards different for good. So
	// nothing here is decided on old data, which the cache can have after a restart.
	if err := r.uncached().Get(ctx, client.ObjectKeyFromObject(sharded), sharded); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !followsShardedSource(sharded) {
		return nil // the change triggers this again
	}
	status := sharded.Status.DeepCopy()
	status.Status = shardedClusterStandby
	status.CoordinatorCluster = topology.CoordinatorName(sharded.Name)
	status.WorkerClusters = workers
	if status.Standby == nil {
		status.Standby = &bestgresv1.ShardedStandbyStatus{Phase: bestgresv1.StandbyCreating}
	}
	status.Standby.Message = ""

	members := []*bestgresv1.BGCluster{}
	for _, name := range append([]string{status.CoordinatorCluster}, workers...) {
		member := &bestgresv1.BGCluster{}
		if err := r.uncached().Get(ctx, types.NamespacedName{Name: name, Namespace: sharded.Namespace}, member); err != nil {
			// A member that was just deleted triggers this again
			return client.IgnoreNotFound(err)
		}
		// Workers that the source never had start empty, and have nothing to wait for
		if member.Spec.Standby != nil {
			members = append(members, member)
		}
	}
	if len(members) == 0 || members[0].Name != status.CoordinatorCluster {
		return fmt.Errorf("%s is not a standby", status.CoordinatorCluster)
	}

	if err := r.advanceStandby(ctx, sharded, members, status.Standby); err != nil {
		return err
	}
	status.Message = status.Standby.Message
	setCondition(&status.Conditions, sharded.Generation, bestgresv1.ConditionAvailable, false, "Standby", "a standby is read-only until it is promoted")
	return r.setStatus(ctx, sharded, status)
}

func (r *BGShardedClusterReconciler) advanceStandby(ctx context.Context, sharded *bestgresv1.BGShardedCluster, members []*bestgresv1.BGCluster, status *bestgresv1.ShardedStandbyStatus) error {
	if status.Phase == bestgresv1.StandbyPromoting {
		return r.promoteStandby(ctx, members, status)
	}

	// The coordinator gets its target first, so its target is never older than that of a worker
	target, err := standbyTarget(members[0])
	if err != nil {
		return err
	}

	point, err := r.newestStandbyPoint(ctx, sharded)
	if err != nil {
		return err
	}
	problem := ""
	if point != nil {
		problem = standbyPointProblem(sharded, point)
	}
	// The target does not move any more once a promotion was requested and all members have it
	shared := target != nil && target.Members == len(members)
	for _, member := range members {
		current, err := standbyTarget(member)
		if err != nil {
			return err
		}
		shared = shared && current != nil && current.Name == target.Name
	}
	if !shared || !sharded.Spec.Standby.Promote {
		if point != nil && problem == "" && (target == nil || point.Time.After(target.Time)) {
			first := point.Target(topology.CoordinatorGroup)
			if err := r.setStandbyTarget(ctx, members[0], first); err != nil {
				return err
			}
			target = &first
		}
	}
	if target == nil {
		status.Message = problem
		if problem == "" {
			status.Message = "waiting for the source's first restore point. The source needs restorePointSchedule"
		}
		return nil
	}

	if point == nil || point.Name != target.Name {
		// After a restart of the coordinator's pods, or during a promotion
		if point, err = r.recallStandbyPoint(ctx, sharded, target); err != nil {
			return err
		}
	}
	waiting := ""
	for group, member := range members {
		current, err := standbyTarget(member)
		if err != nil {
			return err
		}
		if current == nil || current.Name != target.Name {
			waiting = member.Name
			if point == nil || group >= len(point.Members) || (current != nil && current.Time.After(target.Time)) {
				continue // no member can go back
			}
			if err := r.setStandbyTarget(ctx, member, point.Target(group)); err != nil {
				return err
			}
			continue
		}
		reached := member.Status.Standby
		if reached == nil || reached.RestorePoint != target.Name {
			waiting = member.Name
			if reached != nil && reached.Message != "" {
				problem = member.Name + ": " + reached.Message
			}
		}
	}
	if target.Members > len(members) {
		// Without the worker that was removed from the spec, its shards would be missing
		waiting = "the cluster"
		problem = fmt.Sprintf("the source still had %d workers at restore point %s. If it is lost, "+
			"set shards and standby.workers to that before a promotion", target.Members-1, target.Name)
	}
	if waiting == "" {
		status.RestorePoint = target.Name
		moment := metav1.NewTime(target.Time.Truncate(time.Second))
		status.RestorePointTime = &moment
		if status.Phase == bestgresv1.StandbyCreating {
			status.Phase = bestgresv1.StandbyFollowing
		}
	}
	status.Message = problem
	if !sharded.Spec.Standby.Promote {
		return nil
	}
	if waiting != "" {
		if status.Message == "" {
			status.Message = fmt.Sprintf("the promotion waits for %s to reach restore point %s", waiting, target.Name)
		}
		return nil
	}
	// Is saved before the first member is promoted. From then on no target moves.
	status.Phase = bestgresv1.StandbyPromoting
	return nil
}

// promoteStandby promotes members that are all at the same restore point.
func (r *BGShardedClusterReconciler) promoteStandby(ctx context.Context, members []*bestgresv1.BGCluster, status *bestgresv1.ShardedStandbyStatus) error {
	for _, member := range members {
		target, err := standbyTarget(member)
		if err != nil {
			return err
		}
		if target == nil || target.Name != status.RestorePoint {
			status.Message = fmt.Sprintf("%s has left restore point %s, so it cannot be promoted with the others", member.Name, status.RestorePoint)
			return nil
		}
	}
	promoted := 0
	for _, member := range members {
		if !member.Spec.Standby.Promote {
			before := member.DeepCopy()
			member.Spec.Standby.Promote = true
			if err := r.Patch(ctx, member, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
		if member.Status.Standby != nil && member.Status.Standby.Phase == bestgresv1.StandbyPromoted {
			promoted++
		}
	}
	if promoted == len(members) {
		now := metav1.Now()
		status.Phase = bestgresv1.StandbyPromoted
		status.PromotionTime = &now
	}
	return nil
}

// newestStandbyPoint returns the newest restore point that a pod of the coordinator has found.
func (r *BGShardedClusterReconciler) newestStandbyPoint(ctx context.Context, sharded *bestgresv1.BGShardedCluster) (*topology.StandbyPoint, error) {
	return r.findStandbyPoint(ctx, sharded, func(newest, point *topology.StandbyPoint) bool {
		return newest == nil || point.Time.After(newest.Time)
	})
}

// recallStandbyPoint returns the restore point of a target, if a pod of the coordinator still has it.
func (r *BGShardedClusterReconciler) recallStandbyPoint(ctx context.Context, sharded *bestgresv1.BGShardedCluster, target *topology.StandbyTarget) (*topology.StandbyPoint, error) {
	return r.findStandbyPoint(ctx, sharded, func(_, point *topology.StandbyPoint) bool { return point.Name == target.Name })
}

func (r *BGShardedClusterReconciler) findStandbyPoint(ctx context.Context, sharded *bestgresv1.BGShardedCluster, better func(best, point *topology.StandbyPoint) bool) (*topology.StandbyPoint, error) {
	coordinator := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: topology.CoordinatorName(sharded.Name)}}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(sharded.Namespace), client.MatchingLabels(labelsForBGCluster(coordinator))); err != nil {
		return nil, err
	}
	var best *topology.StandbyPoint
	for _, pod := range pods.Items {
		encoded := pod.Annotations[topology.StandbyPointAnnotation]
		if encoded == "" {
			continue
		}
		point := &topology.StandbyPoint{}
		if err := json.Unmarshal([]byte(encoded), point); err != nil || len(point.Members) == 0 {
			return nil, fmt.Errorf("unexpected restore point on pod %s: %q", pod.Name, encoded)
		}
		if better(best, point) {
			best = point
		}
	}
	return best, nil
}

// standbyPointProblem returns why the members cannot move on to a restore point
func standbyPointProblem(sharded *bestgresv1.BGShardedCluster, point *topology.StandbyPoint) string {
	standby := sharded.Spec.Standby
	if source := len(point.Members) - 1; source != len(standby.Workers) {
		return fmt.Sprintf("the source has %d workers, but standby.workers has %d entries. "+
			"The standby stays at its restore point until they match", source, len(standby.Workers))
	}
	for group, repository := range append([]bestgresv1.BackupRepository{standby.Coordinator}, standby.Workers...) {
		if path := point.Members[group].Path; path != repository.Path {
			name := "standby.coordinator"
			if group != topology.CoordinatorGroup {
				name = fmt.Sprintf("standby.workers[%d]", topology.WorkerIndex(group))
			}
			return fmt.Sprintf("%s has the path %s, but the source uses %s", name, repository.Path, path)
		}
	}
	return ""
}

// standbyTarget returns how far a member may replay, or nil if it has no target yet
func standbyTarget(member *bestgresv1.BGCluster) (*topology.StandbyTarget, error) {
	encoded := member.Annotations[topology.StandbyTargetAnnotation]
	if encoded == "" {
		return nil, nil
	}
	target := &topology.StandbyTarget{}
	if err := json.Unmarshal([]byte(encoded), target); err != nil {
		return nil, fmt.Errorf("reading the restore point of %s: %w", member.Name, err)
	}
	return target, nil
}

// setStandbyTarget fails if the member has changed since it was read. Otherwise an operator that was
// slow could move it after another one has started the promotion.
func (r *BGShardedClusterReconciler) setStandbyTarget(ctx context.Context, member *bestgresv1.BGCluster, target topology.StandbyTarget) error {
	encoded, err := json.Marshal(target)
	if err != nil {
		return err
	}
	before := member.DeepCopy()
	if member.Annotations == nil {
		member.Annotations = map[string]string{}
	}
	member.Annotations[topology.StandbyTargetAnnotation] = string(encoded)
	return r.Patch(ctx, member, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

// retireStandbyWorker deletes the copy of a worker that the source has removed. Until all members are
// past the removal, a promotion still needs it.
func (r *BGShardedClusterReconciler) retireStandbyWorker(ctx context.Context, sharded *bestgresv1.BGShardedCluster, worker *bestgresv1.BGCluster, group int) error {
	names := []string{topology.CoordinatorName(sharded.Name)}
	for index := 0; index < int(sharded.Spec.Shards); index++ {
		names = append(names, topology.WorkerName(sharded.Name, index))
	}
	for _, name := range names {
		member := &bestgresv1.BGCluster{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: sharded.Namespace}, member); err != nil {
			return client.IgnoreNotFound(err)
		}
		target, err := standbyTarget(member)
		if err != nil {
			return err
		}
		if target == nil || target.Members > group || member.Status.Standby == nil || member.Status.Standby.RestorePoint != target.Name {
			return nil
		}
	}
	if worker.Spec.Instances != 0 {
		before := worker.DeepCopy()
		worker.Spec.Instances = 0
		return r.Patch(ctx, worker, client.MergeFrom(before))
	}
	// While it has pods, Patroni can create its ConfigMaps again. A new worker would find them.
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(worker), sts); client.IgnoreNotFound(err) != nil {
		return err
	} else if err == nil && (sts.Spec.Replicas == nil || *sts.Spec.Replicas != 0 || sts.Status.Replicas != 0) {
		return nil
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(worker.Namespace), client.MatchingLabels(labelsForBGCluster(worker))); err != nil {
		return err
	}
	if len(pods.Items) > 0 {
		return nil
	}
	return r.markAndDeleteWorker(ctx, worker, group)
}

// clustersOfSecret finds the owner of a Secret, and the clusters that take passwords from it
func (r *BGShardedClusterReconciler) clustersOfSecret(ctx context.Context, secret client.Object) []ctrl.Request {
	requests := ownerOf(secret, "BGShardedCluster")
	clusters := &bestgresv1.BGShardedClusterList{}
	if err := r.List(ctx, clusters, client.InNamespace(secret.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Unable to list sharded clusters for a changed secret")
		return requests
	}
	for i := range clusters.Items {
		spec := &clusters.Items[i].Spec
		if usesSecret(spec.Standby != nil && spec.Standby.CredentialsSecret == secret.GetName(), spec.Credentials, spec.Users, secret.GetName()) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&clusters.Items[i])})
		}
	}
	return requests
}
