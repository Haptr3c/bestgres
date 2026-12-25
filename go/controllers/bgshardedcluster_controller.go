package controllers

import (
	"context"
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"
)

const (
	shardedClusterReady       = "Ready"
	shardedClusterProgressing = "Progressing"
	shardedClusterUnsupported = "Unsupported"
	shardedClusterError       = "Error"
)

// Values of the state field of a shard
const (
	shardJoining  = "Joining"
	shardActive   = "Active"
	shardDraining = "Draining"
	shardRemoving = "Removing"
)

// BGShardedClusterReconciler reconciles a BGShardedCluster object
type BGShardedClusterReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Namespace string
	Recorder  events.EventRecorder
}

//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardedclusters,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardedclusters/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardedclusters/finalizers,verbs=update,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgclusters,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgrestorepoints,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgrestorepoints/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;delete,namespace="{{ .Release.Namespace }}"

func (r *BGShardedClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	bgShardedCluster := &bestgresv1.BGShardedCluster{}
	err := r.Get(ctx, req.NamespacedName, bgShardedCluster)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	result, err := r.reconcileCluster(ctx, bgShardedCluster)
	if err == nil || isTransient(err) || !bgShardedCluster.DeletionTimestamp.IsZero() {
		return result, err
	}
	status := bgShardedCluster.Status.DeepCopy()
	status.Status = shardedClusterError
	status.Message = err.Error()
	if statusErr := r.setStatus(ctx, bgShardedCluster, status); statusErr != nil {
		log.FromContext(ctx).Error(statusErr, "Failed to report the problem in the status")
	}
	return result, err
}

func (r *BGShardedClusterReconciler) reconcileCluster(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	legacy, err := r.legacyMembers(ctx, bgShardedCluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(legacy) > 0 {
		status := bgShardedCluster.Status.DeepCopy()
		status.Status = shardedClusterUnsupported
		status.Message = "created by an older version of the operator. Create a new BGShardedCluster and move the data there"
		return ctrl.Result{}, r.setStatus(ctx, bgShardedCluster, status)
	}

	if problem := restoreProblem(bgShardedCluster); problem != "" {
		status := bgShardedCluster.Status.DeepCopy()
		status.Status = shardedClusterUnsupported
		status.Message = problem
		return ctrl.Result{}, r.setStatus(ctx, bgShardedCluster, status)
	}

	// The shared credentials must exist before any member starts
	if err := r.reconcileSecret(ctx, bgShardedCluster); err != nil {
		logger.Error(err, "Failed to reconcile credentials Secret")
		return ctrl.Result{}, err
	}

	report, err := readReport(ctx, r.Client, bgShardedCluster.Namespace, bgShardedCluster.Name)
	if err != nil {
		logger.Error(err, "Failed to read the Citus topology")
		return ctrl.Result{}, err
	}

	// Reconcile coordinator BGCluster
	if err := r.reconcileCoordinator(ctx, bgShardedCluster); err != nil {
		logger.Error(err, "Failed to reconcile coordinator BGCluster")
		return ctrl.Result{}, err
	}

	// Reconcile worker BGClusters
	workerClusters, retiring, err := r.reconcileWorkers(ctx, bgShardedCluster, report)
	if err != nil {
		logger.Error(err, "Failed to reconcile worker BGClusters")
		return ctrl.Result{}, err
	}

	next, err := r.reconcileRestorePoints(ctx, bgShardedCluster)
	problem := ""
	if err != nil {
		logger.Error(err, "Failed to schedule restore points")
		problem = err.Error()
	}

	// Update status
	if err := r.updateStatus(ctx, bgShardedCluster, workerClusters, retiring, report, problem); err != nil {
		logger.Error(err, "Failed to update BGShardedCluster status")
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: next}, err
}

func (r *BGShardedClusterReconciler) updateStatus(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster, workerClusters []string, retiring []int, report *topology.Report, problem string) error {
	status := &bestgresv1.BGShardedClusterStatus{
		Status:             shardedClusterReady,
		CoordinatorCluster: topology.CoordinatorName(bgShardedCluster.Name),
		WorkerClusters:     workerClusters,
		Message:            problem,
		Conditions:         bgShardedCluster.Status.DeepCopy().Conditions,
	}
	available := true
	progressing := func(message string) {
		if status.Message == "" {
			status.Message = message
		}
		status.Status = shardedClusterProgressing
	}

	for _, name := range append([]string{status.CoordinatorCluster}, workerClusters...) {
		member := &bestgresv1.BGCluster{}
		err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: bgShardedCluster.Namespace}, member)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		// A member that was just created may not be in the cache yet
		if err != nil || member.Annotations[initializedAnnotation] != "true" || member.Status.ReadyInstances < member.Spec.Instances {
			message := "waiting for " + name
			if member.Status.Message != "" {
				message += ": " + member.Status.Message
			}
			progressing(message)
		}
		if !meta.IsStatusConditionTrue(member.Status.Conditions, bestgresv1.ConditionAvailable) {
			available = false
		}
	}

	if report == nil {
		progressing("waiting for the coordinator to report")
		report = &topology.Report{}
	}
	if report.Error != "" {
		status.Message = report.Error
	}
	for index, name := range workerClusters {
		shard := bestgresv1.ShardStatus{Name: name, Group: int32(topology.WorkerGroup(index)), State: shardJoining}
		if group := report.Find(topology.WorkerGroup(index)); group != nil {
			shard.State = shardActive
			shard.Placements = int32(group.Placements)
		} else {
			progressing(name + " is joining Citus")
		}
		status.Shards = append(status.Shards, shard)
	}
	for _, group := range retiring {
		shard := bestgresv1.ShardStatus{
			Name: topology.WorkerName(bgShardedCluster.Name, topology.WorkerIndex(group)), Group: int32(group), State: shardRemoving,
		}
		if registered := report.Find(group); registered != nil && registered.Placements > 0 {
			shard.State = shardDraining
			shard.Placements = int32(registered.Placements)
			progressing(fmt.Sprintf("draining %s, %d shards left", shard.Name, registered.Placements))
		} else {
			progressing("removing " + shard.Name)
		}
		status.Shards = append(status.Shards, shard)
	}
	if rebalance := report.Rebalance; rebalance != nil {
		status.Rebalance = &bestgresv1.RebalanceStatus{
			State: rebalance.State, Done: int32(rebalance.Done), Total: int32(rebalance.Total), Message: rebalance.Message,
		}
	}
	if available {
		setCondition(&status.Conditions, bgShardedCluster.Generation, bestgresv1.ConditionAvailable, true, "PrimariesReady", "the coordinator and all workers accept writes")
	} else {
		setCondition(&status.Conditions, bgShardedCluster.Generation, bestgresv1.ConditionAvailable, false, "PrimaryMissing", "the coordinator or a worker does not accept writes")
	}
	status.Initialized = bgShardedCluster.Status.Initialized || status.Status == shardedClusterReady
	return r.setStatus(ctx, bgShardedCluster, status)
}

func (r *BGShardedClusterReconciler) setStatus(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster, status *bestgresv1.BGShardedClusterStatus) error {
	if status.WorkerClusters == nil {
		status.WorkerClusters = []string{}
	}
	status.Message = shorten(status.Message)
	status.ObservedGeneration = bgShardedCluster.Generation
	setCondition(&status.Conditions, bgShardedCluster.Generation, bestgresv1.ConditionReady, status.Status == shardedClusterReady, status.Status, status.Message)
	if reflect.DeepEqual(*status, bgShardedCluster.Status) {
		return nil
	}
	before := bgShardedCluster.Status.Status
	bgShardedCluster.Status = *status
	if err := r.Status().Update(ctx, bgShardedCluster); err != nil {
		return err
	}
	if status.Status != before {
		recordPhase(r.Recorder, bgShardedCluster, status.Status, status.Message, status.Status == shardedClusterReady || status.Status == shardedClusterProgressing)
	}
	return nil
}

// roleChanged lets through failovers. The report of the new primary counts from then on.
func roleChanged() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetLabels()[roleLabel] != e.ObjectNew.GetLabels()[roleLabel]
	}}
}

// coordinatorPodToShardedCluster maps a pod of a coordinator to its BGShardedCluster
func coordinatorPodToShardedCluster(_ context.Context, pod client.Object) []reconcile.Request {
	if pod.GetLabels()[bgClusterRoleLabel] != coordinatorRole {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: pod.GetNamespace(), Name: pod.GetLabels()[bgClusterPartOfLabel],
	}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *BGShardedClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGShardedCluster{}).
		Owns(&bestgresv1.BGCluster{}).
		Owns(&corev1.Secret{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(coordinatorPodToShardedCluster),
			builder.WithPredicates(predicate.Or(annotationChanged(topology.ReportAnnotation), roleChanged()))).
		Complete(r)
}

// annotationChanged ignores updates that leave the annotation alone. Patroni updates other
// annotations of every pod all the time.
func annotationChanged(annotation string) predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetAnnotations()[annotation] != e.ObjectNew.GetAnnotations()[annotation]
	}}
}
