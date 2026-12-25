package controllers

import (
	"context"
	"fmt"
	"time"

	bestgresv1 "bestgres/api/v1"

	"github.com/robfig/cron/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// restoring tells whether new members have to be restored from backups
func restoring(sharded *bestgresv1.BGShardedCluster) bool {
	return sharded.Spec.Restore != nil && !sharded.Status.Initialized
}

// restoreProblem returns why a sharded cluster cannot be restored as asked
func restoreProblem(sharded *bestgresv1.BGShardedCluster) string {
	if !restoring(sharded) {
		return ""
	}
	if workers := len(sharded.Spec.Restore.Workers); int(sharded.Spec.Shards) < workers {
		return fmt.Sprintf("the restored data is on %d workers, so shards must be at least %d. It can be lowered when the cluster is ready", workers, workers)
	}
	// Its members would stay cut off from each other, see pgbackrest.RestoreCommand
	if sharded.Spec.Coordinator.Image.RunAsRoot || sharded.Spec.Workers.Image.RunAsRoot {
		return "restoring a sharded cluster needs the Bestgres database image"
	}
	return ""
}

// reconcileRestorePoints creates the BGRestorePoint that is due and returns the time until the next
// one. The coordinator makes the actual restore point.
func (r *BGShardedClusterReconciler) reconcileRestorePoints(ctx context.Context, sharded *bestgresv1.BGShardedCluster) (time.Duration, error) {
	if sharded.Spec.RestorePointSchedule == "" || !sharded.DeletionTimestamp.IsZero() {
		return 0, nil
	}
	schedule, err := cron.ParseStandard(sharded.Spec.RestorePointSchedule)
	if err != nil {
		return 0, fmt.Errorf("invalid restorePointSchedule: %w", err)
	}
	now := time.Now().UTC()
	next := schedule.Next(now)
	if next.IsZero() {
		return 0, nil
	}
	wait := next.Sub(now)

	due := lastDue(schedule, now)
	if !sharded.Status.Initialized || !due.After(sharded.CreationTimestamp.Time) {
		return wait, nil
	}
	points := &bestgresv1.BGRestorePointList{}
	if err := r.List(ctx, points, client.InNamespace(sharded.Namespace),
		client.MatchingLabels{bestgresv1.ScheduledRestorePointLabel: "true"}); err != nil {
		return 0, err
	}
	for _, point := range points.Items {
		// One that is late serves the same purpose
		if point.Spec.BGShardedCluster == sharded.Name && point.Status.Phase != bestgresv1.RestorePointCompleted {
			return wait, nil
		}
	}
	// It has no owner, because it is needed most after its cluster was deleted
	return wait, client.IgnoreAlreadyExists(r.Create(ctx, &bestgresv1.BGRestorePoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sharded.Name + "-" + due.Format("200601021504"),
			Namespace: sharded.Namespace,
			Labels:    map[string]string{bestgresv1.ScheduledRestorePointLabel: "true"},
		},
		Spec: bestgresv1.BGRestorePointSpec{BGShardedCluster: sharded.Name},
	}))
}
