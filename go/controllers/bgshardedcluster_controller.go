package controllers

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	shardedClusterStandby     = "Standby"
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
	// APIReader reads from the API server, for the few decisions that a stale cache must not make
	APIReader client.Reader
	// Vault is shared by all reconcilers
	Vault *Vault
}

func (r *BGShardedClusterReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardedclusters,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardedclusters/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardedclusters/finalizers,verbs=update,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgclusters,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgshardeddbops,verbs=get;list;watch,namespace="{{ .Release.Namespace }}"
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
	if err := reconcileVaultAccount(ctx, r.Client, r.Scheme, bgShardedCluster, bgShardedCluster.Spec.Vault); err != nil {
		return ctrl.Result{}, fmt.Errorf("creating the ServiceAccount for Vault: %w", err)
	}
	credentials, err := r.reconcileSecret(ctx, bgShardedCluster)
	if err != nil {
		logger.Error(err, "Failed to reconcile credentials Secret")
		return ctrl.Result{}, err
	}
	users, nextUsers, err := r.reconcileUsers(ctx, bgShardedCluster)
	if err != nil {
		logger.Error(err, "Failed to reconcile the database users")
		return ctrl.Result{}, err
	}
	nextAccess := soonest(credentials.next, nextUsers)

	if bgShardedCluster.Spec.Authentication != nil {
		if err := reconcileClientCA(ctx, r.Client, r.Scheme, bgShardedCluster, topology.Scope(bgShardedCluster.Name)+"-client-ca"); err != nil {
			logger.Error(err, "Failed to reconcile the CA for pods")
			return ctrl.Result{}, err
		}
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

	if err := r.dropOldRebalanceRequest(ctx, bgShardedCluster); err != nil {
		logger.Error(err, "Failed to remove an old rebalance request")
		return ctrl.Result{}, err
	}

	// Reconcile worker BGClusters
	workerClusters, retiring, err := r.reconcileWorkers(ctx, bgShardedCluster, report)
	if err != nil {
		logger.Error(err, "Failed to reconcile worker BGClusters")
		return ctrl.Result{}, err
	}

	if followsShardedSource(bgShardedCluster) {
		next := time.Duration(0)
		if len(retiring) > 0 {
			next = standbyRetirementInterval
		}
		return ctrl.Result{RequeueAfter: soonest(next, nextAccess)}, r.reconcileStandby(ctx, bgShardedCluster, workerClusters)
	}

	next, err := r.reconcileRestorePoints(ctx, bgShardedCluster)
	problem := ""
	if err != nil {
		logger.Error(err, "Failed to schedule restore points")
		problem = err.Error()
	}
	problem = cmp.Or(problem, credentials.problem)

	// Update status
	if err := r.updateStatus(ctx, bgShardedCluster, workerClusters, retiring, report, users, problem); err != nil {
		logger.Error(err, "Failed to update BGShardedCluster status")
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: soonest(next, nextAccess)}, err
}

// dropOldRebalanceRequest removes the request of an operation that has finished or was deleted. The
// coordinator pod only remembers in memory which request it has handled, so it would run the
// rebalance again after a restart or failover.
func (r *BGShardedClusterReconciler) dropOldRebalanceRequest(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster) error {
	coordinator := &bestgresv1.BGCluster{}
	key := types.NamespacedName{Name: topology.CoordinatorName(bgShardedCluster.Name), Namespace: bgShardedCluster.Namespace}
	if err := r.Get(ctx, key, coordinator); err != nil {
		return client.IgnoreNotFound(err)
	}
	request, exists := coordinator.Annotations[topology.RebalanceRequestAnnotation]
	if !exists {
		return nil
	}
	if pending, err := isRebalancePending(ctx, r.Client, bgShardedCluster.Namespace, request); err != nil || pending {
		return err
	}
	delete(coordinator.Annotations, topology.RebalanceRequestAnnotation)
	// Fails if the next operation has just replaced the request
	return r.Update(ctx, coordinator)
}

func (r *BGShardedClusterReconciler) updateStatus(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster, workerClusters []string, retiring []int, report *topology.Report, users []bestgresv1.UserStatus, problem string) error {
	status := &bestgresv1.BGShardedClusterStatus{
		Status:             shardedClusterReady,
		CoordinatorCluster: topology.CoordinatorName(bgShardedCluster.Name),
		WorkerClusters:     workerClusters,
		Message:            problem,
		Standby:            bgShardedCluster.Status.Standby,
		RestoreDrill:       bgShardedCluster.Status.RestoreDrill,
		Conditions:         bgShardedCluster.Status.DeepCopy().Conditions,
		Users:              users,
	}
	available := true
	notAudited := []string{}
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
		if upgrade := member.Status.Upgrade; err == nil && upgrade != nil && upgradeRunning(member) {
			progressing("upgrading " + name + ": " + upgrade.Message)
		} else if err == nil && upgrade != nil && upgrade.Phase == bestgresv1.UpgradeFailed && status.Message == "" {
			// The cluster keeps running with the old image
			status.Message = name + ": " + upgrade.Message
		}
		// A member that was just created may not be in the cache yet
		if err != nil || member.Annotations[initializedAnnotation] != "true" || member.Status.ReadyInstances < member.Spec.Instances ||
			member.Status.Phase == bestgresv1.ClusterUpdating || member.Status.Phase == bestgresv1.ClusterUpgrading {
			message := "waiting for " + name
			if member.Status.Message != "" {
				message += ": " + member.Status.Message
			}
			progressing(message)
		}
		if !meta.IsStatusConditionTrue(member.Status.Conditions, bestgresv1.ConditionAvailable) {
			available = false
		}
		if audited := meta.FindStatusCondition(member.Status.Conditions, bestgresv1.ConditionAudited); audited == nil {
			notAudited = append(notAudited, name)
		} else if audited.Status != metav1.ConditionTrue {
			notAudited = append(notAudited, name+": "+audited.Message)
			if audited.Reason == "NotRecording" && status.Message == "" {
				status.Message = "audit logging does not work on " + audited.Message
			}
		}
		for _, extension := range member.Status.Extensions {
			if !extension.Ready && status.Message == "" {
				status.Message = "extension " + extension.Name + ": " + extension.Message
			}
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
	if status.Message == "" {
		status.Message = userProblem(users)
	}
	if bgShardedCluster.Spec.Audit == nil {
		meta.RemoveStatusCondition(&status.Conditions, bestgresv1.ConditionAudited)
	} else if len(notAudited) > 0 {
		setCondition(&status.Conditions, bgShardedCluster.Generation, bestgresv1.ConditionAudited, false, "NotRecording", strings.Join(notAudited, "; "))
	} else {
		setCondition(&status.Conditions, bgShardedCluster.Generation, bestgresv1.ConditionAudited, true, "Recording", "")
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
		recordPhase(r.Recorder, bgShardedCluster, status.Status, status.Message, status.Status != shardedClusterError && status.Status != shardedClusterUnsupported)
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

// operationToShardedCluster maps a BGShardedDbOps to its BGShardedCluster
func operationToShardedCluster(_ context.Context, operation client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: operation.GetNamespace(), Name: operation.(*bestgresv1.BGShardedDbOps).Spec.BGShardedCluster,
	}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *BGShardedClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGShardedCluster{}).
		Owns(&bestgresv1.BGCluster{}).
		Watches(&bestgresv1.BGShardedDbOps{}, handler.EnqueueRequestsFromMapFunc(operationToShardedCluster)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(coordinatorPodToShardedCluster),
			builder.WithPredicates(predicate.Or(annotationChanged(topology.ReportAnnotation),
				annotationChanged(topology.StandbyPointAnnotation), roleChanged()))).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.clustersOfSecret)).
		Complete(r)
}

// annotationChanged ignores updates that leave the annotation alone. Patroni updates other
// annotations of every pod all the time.
func annotationChanged(annotation string) predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetAnnotations()[annotation] != e.ObjectNew.GetAnnotations()[annotation]
	}}
}
