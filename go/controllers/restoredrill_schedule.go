package controllers

import (
	"context"
	"fmt"
	"slices"
	"time"

	bestgresv1 "bestgres/api/v1"

	"github.com/robfig/cron/v3"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// drillHistory is how many scheduled drills to keep, for each result
const drillHistory = 3

// RestoreDrillScheduler creates the BGRestoreDrills that are due, reports the results in the status of
// the cluster, and deletes old scheduled drills. One is for BGClusters and one for BGShardedClusters.
type RestoreDrillScheduler struct {
	client.Client
	Scheme  *runtime.Scheme
	Sharded bool
	Now     func() time.Time
}

// drillSource is a cluster whose backups can be restored in drills
type drillSource struct {
	client.Object
	schedule *bestgresv1.RestoreDrillSchedule
	summary  **bestgresv1.RestoreDrillSummary
	// following is true for a standby, which has no backups of its own
	following bool
}

func (r *RestoreDrillScheduler) source(ctx context.Context, key types.NamespacedName) (*drillSource, error) {
	if r.Sharded {
		sharded := &bestgresv1.BGShardedCluster{}
		err := r.Get(ctx, key, sharded)
		return shardedDrillSource(sharded), err
	}
	bgCluster := &bestgresv1.BGCluster{}
	err := r.Get(ctx, key, bgCluster)
	return clusterDrillSource(bgCluster), err
}

func clusterDrillSource(bgCluster *bestgresv1.BGCluster) *drillSource {
	return &drillSource{bgCluster, bgCluster.Spec.RestoreDrill, &bgCluster.Status.RestoreDrill, followsSource(bgCluster)}
}

func shardedDrillSource(sharded *bestgresv1.BGShardedCluster) *drillSource {
	return &drillSource{sharded, sharded.Spec.RestoreDrill, &sharded.Status.RestoreDrill, followsShardedSource(sharded)}
}

// has tells whether this is a drill of the source, and not of a deleted one that had the same name
func (s *drillSource) has(drill *bestgresv1.BGRestoreDrill) bool {
	name := drill.Spec.BGCluster
	if _, sharded := s.Object.(*bestgresv1.BGShardedCluster); sharded {
		name = drill.Spec.BGShardedCluster
	}
	created := s.GetCreationTimestamp()
	return name == s.GetName() && !drill.CreationTimestamp.Before(&created)
}

func (r *RestoreDrillScheduler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	source, err := r.source(ctx, req.NamespacedName)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !source.GetDeletionTimestamp().IsZero() || isRestoreDrill(source) || source.GetLabels()[bgClusterPartOfLabel] != "" {
		return ctrl.Result{}, nil
	}
	if sharded, ok := source.Object.(*bestgresv1.BGShardedCluster); ok && sharded.Status.Status == "" {
		// The API server only takes a complete status. A change of it starts this again.
		return ctrl.Result{}, nil
	}
	list := &bestgresv1.BGRestoreDrillList{}
	if err := r.List(ctx, list, client.InNamespace(req.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	drills := []*bestgresv1.BGRestoreDrill{}
	for i := range list.Items {
		if source.has(&list.Items[i]) {
			drills = append(drills, &list.Items[i])
		}
	}

	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now().UTC()
	}
	before := source.DeepCopyObject().(client.Object)
	summary := summarizeDrills(*source.summary, drills)
	next, problem := time.Duration(0), error(nil)
	if source.schedule == nil {
		summary.ScheduledSince = nil
	} else {
		if summary.ScheduledSince == nil {
			summary.ScheduledSince = &metav1.Time{Time: now.Truncate(time.Second)}
		}
		next, problem = r.schedule(ctx, source, drills, summary.ScheduledSince.Time, now)
		if problem != nil && isTransient(problem) {
			return ctrl.Result{}, problem
		}
	}
	if problem != nil {
		summary.Message = problem.Error()
	}
	if equality.Semantic.DeepEqual(*summary, bestgresv1.RestoreDrillSummary{}) {
		summary = nil
	}
	if !equality.Semantic.DeepEqual(*source.summary, summary) {
		*source.summary = summary
		if err := r.Status().Patch(ctx, source.Object, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if problem != nil {
		return ctrl.Result{}, problem
	}
	return ctrl.Result{RequeueAfter: next}, r.prune(ctx, drills, now)
}

// summarizeDrills adds the newest results. Older ones stay, because their drills get deleted.
func summarizeDrills(before *bestgresv1.RestoreDrillSummary, drills []*bestgresv1.BGRestoreDrill) *bestgresv1.RestoreDrillSummary {
	summary := &bestgresv1.RestoreDrillSummary{}
	if before != nil {
		summary = before.DeepCopy()
	}
	for _, drill := range drills {
		status := &drill.Status
		if !drill.IsOver() || status.CompletionTime == nil {
			continue
		}
		if !status.CompletionTime.Before(summary.LastTime) {
			summary.Last, summary.LastTime = drill.Name, status.CompletionTime.DeepCopy()
			summary.Result, summary.Message = status.Phase, status.Message
		}
		if status.Phase == bestgresv1.RestoreDrillSucceeded && !status.CompletionTime.Before(summary.LastSuccessTime) {
			summary.LastSuccessTime, summary.RestoreSeconds = status.CompletionTime.DeepCopy(), status.RestoreSeconds
		}
	}
	return summary
}

// schedule creates the drill that is due and returns the time until the next one
func (r *RestoreDrillScheduler) schedule(ctx context.Context, source *drillSource, drills []*bestgresv1.BGRestoreDrill, since, now time.Time) (time.Duration, error) {
	schedule, err := cron.ParseStandard(source.schedule.Schedule)
	if err != nil {
		return 0, fmt.Errorf("invalid restoreDrill.schedule %q: %w", source.schedule.Schedule, err)
	}
	next := schedule.Next(now)
	if next.IsZero() {
		return 0, nil
	}
	wait := next.Sub(now)
	due := lastDue(schedule, now)
	if source.following || !due.After(since) {
		return wait, nil
	}
	for _, drill := range drills {
		if !drill.IsOver() {
			return wait, nil
		}
	}
	drill := &bestgresv1.BGRestoreDrill{
		ObjectMeta: metav1.ObjectMeta{
			Name:      source.GetName() + "-drill-" + due.Format("200601021504"),
			Namespace: source.GetNamespace(),
			Labels:    map[string]string{bestgresv1.ScheduledRestoreDrillLabel: "true"},
		},
		Spec: bestgresv1.BGRestoreDrillSpec{RestoreDrillSettings: *source.schedule.RestoreDrillSettings.DeepCopy()},
	}
	if r.Sharded {
		drill.Spec.BGShardedCluster = source.GetName()
	} else {
		drill.Spec.BGCluster = source.GetName()
	}
	if err := ctrl.SetControllerReference(source.Object, drill, r.Scheme); err != nil {
		return 0, err
	}
	return wait, client.IgnoreAlreadyExists(r.Create(ctx, drill))
}

// prune deletes old scheduled drills
func (r *RestoreDrillScheduler) prune(ctx context.Context, drills []*bestgresv1.BGRestoreDrill, now time.Time) error {
	slices.SortFunc(drills, func(a, b *bestgresv1.BGRestoreDrill) int {
		return b.CreationTimestamp.Compare(a.CreationTimestamp.Time)
	})
	kept := map[bestgresv1.RestoreDrillPhase]int{}
	for _, drill := range drills {
		if drill.Labels[bestgresv1.ScheduledRestoreDrillLabel] != "true" || !drill.IsOver() || !drill.DeletionTimestamp.IsZero() {
			continue
		}
		kept[drill.Status.Phase]++
		// A drill that is due would be created again if it is missing
		if kept[drill.Status.Phase] <= drillHistory || controllerutil.ContainsFinalizer(drill, drillFinalizer) ||
			now.Sub(drill.CreationTimestamp.Time) < 2*missedScheduleLimit {
			continue
		}
		if err := r.Delete(ctx, drill); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// drillOverdue tells whether the schedule came round twice without a success, for whatever reason
func drillOverdue(source *drillSource, now time.Time) bool {
	summary := *source.summary
	if source.schedule == nil || source.following || summary == nil || summary.ScheduledSince == nil {
		return false
	}
	schedule, err := cron.ParseStandard(source.schedule.Schedule)
	if err != nil {
		return true
	}
	since := summary.ScheduledSince.Time
	if success := summary.LastSuccessTime; success != nil && success.After(since) {
		since = success.Time
	}
	second := schedule.Next(schedule.Next(since.UTC()))
	return !second.IsZero() && now.After(second.Add(source.schedule.GetTimeout()))
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreDrillScheduler) SetupWithManager(mgr ctrl.Manager) error {
	name, object := "restoredrill-schedule", client.Object(&bestgresv1.BGCluster{})
	if r.Sharded {
		name, object = "restoredrill-schedule-sharded", &bestgresv1.BGShardedCluster{}
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		For(object).
		Watches(&bestgresv1.BGRestoreDrill{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, object client.Object) []reconcile.Request {
			drill := object.(*bestgresv1.BGRestoreDrill)
			source := drill.Spec.BGCluster
			if r.Sharded {
				source = drill.Spec.BGShardedCluster
			}
			if source == "" {
				return nil
			}
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: source, Namespace: drill.Namespace}}}
		})).
		Complete(r)
}
