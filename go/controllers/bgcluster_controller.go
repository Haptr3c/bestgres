package controllers

import (
	"context"
	"fmt"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"
)

// BGClusterReconciler reconciles a BGCluster object
type BGClusterReconciler struct {
    client.Client
    Scheme *runtime.Scheme
	Namespace string
	Recorder  events.EventRecorder
	// APIReader reads from the API server, for the few decisions that a stale cache must not make
	APIReader client.Reader
	// Vault is shared by all reconcilers
	Vault *Vault

	revisionsSeen sync.Map // see changedJustNow
}

func (r *BGClusterReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

//+kubebuilder:rbac:groups=bestgres.io,resources=bgclusters,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgclusters/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgclusters/finalizers,verbs=update,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=apps,resources=statefulsets;deployments,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=pods;services;secrets;serviceaccounts;configmaps,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;create;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"

func (r *BGClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
    log := ctrl.LoggerFrom(ctx)

    bgCluster := &bestgresv1.BGCluster{}
    err := r.Get(ctx, req.NamespacedName, bgCluster)
    if err != nil {
        return ctrl.Result{}, client.IgnoreNotFound(err)
    }

    // The BGShardedCluster reports what to do about these. Changing anything would break them.
    if isLegacyShardedMember(bgCluster) {
        return ctrl.Result{}, nil
    }

	if ready, err := r.cleanUpPredecessor(ctx, bgCluster); err != nil {
		return ctrl.Result{}, err
	} else if !ready {
		log.Info("Waiting for the pods of a deleted BGCluster with the same name", "BGCluster.Name", bgCluster.Name)
		return ctrl.Result{RequeueAfter: restartPollInterval}, nil
	}

	// Retrying does not help here, and a change of the specification starts a new attempt
	if problem := specProblem(bgCluster); problem != nil {
		return ctrl.Result{}, r.updateStatus(ctx, bgCluster, clusterState{problem: problem})
	}

	state := r.reconcileResources(ctx, bgCluster)
	if state.problem != nil && (isTransient(state.problem) || !bgCluster.DeletionTimestamp.IsZero()) {
		return ctrl.Result{}, state.problem
	}
	if err := r.updateStatus(ctx, bgCluster, state); err != nil {
		log.Error(err, "Failed to update the status", "BGCluster.Name", bgCluster.Name)
		if state.problem == nil {
			return ctrl.Result{}, err
		}
	}
	switch {
	case state.problem != nil:
		return ctrl.Result{}, state.problem
	case !state.rollout.done || state.budgetHeld || upgradeRunning(bgCluster):
		return ctrl.Result{RequeueAfter: soonest(rolloutPollInterval, state.next)}, nil
	case state.volumeProblem != "":
		// The solution can be outside the cluster, such as in the StorageClass
		return ctrl.Result{RequeueAfter: soonest(volumeRetryInterval, state.next)}, nil
	}
	return ctrl.Result{RequeueAfter: soonest(state.next, state.tls.wait)}, nil
}

// reconcileResources creates and updates everything that belongs to the cluster, and replaces
// outdated pods
func (r *BGClusterReconciler) reconcileResources(ctx context.Context, bgCluster *bestgresv1.BGCluster) (state clusterState) {
	configMaps := func(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
		return r.reconcileConfigMaps(ctx, bgCluster, state.tls.verify)
	}
	for _, step := range []struct {
		name      string
		reconcile func(context.Context, *bestgresv1.BGCluster) error
	}{
		// Before there are pods to protect
		{"NetworkPolicies", r.reconcileNetworkPolicies},
		{"headless Service", r.reconcileHeadlessService},
		{"ServiceAccount for Vault", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
			if bgCluster.Labels[bgClusterPartOfLabel] != "" {
				return nil // Members use the one of the BGShardedCluster
			}
			return reconcileVaultAccount(ctx, r.Client, r.Scheme, bgCluster, bgCluster.Spec.Vault)
		}},
		{"TLS certificates", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) (err error) {
			state.tls, err = r.reconcileTLS(ctx, bgCluster)
			return err
		}},
		// Pods read their configuration when they start, so it has to be there before the StatefulSet changes
		{"ConfigMaps", configMaps},
		{"database image", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
			message, err := r.reconcileUpgrade(ctx, bgCluster)
			if upgrade := bgCluster.Status.Upgrade; upgrade != nil && upgrade.Phase != bestgresv1.UpgradeCompleted {
				state.upgrade = message
			}
			return err
		}},
		{"volume size", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) (err error) {
			state.volumeProblem, err = r.reconcileVolumes(ctx, bgCluster)
			return err
		}},
		{"authentication", r.reconcileAuthentication}, // before the pods that mount its Secret
		{"volume from the snapshot", r.reconcileRestoredVolume}, // before the StatefulSet creates an empty one
		{"StatefulSet", r.reconcileStatefulSet},
		{"Service", r.reconcileService},
		{"replica Service", r.reconcileReplicaService},
		{"credentials Secret", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
			credentials, err := r.reconcileSecret(ctx, bgCluster)
			state.credentialsProblem, state.next = credentials.problem, soonest(state.next, credentials.next)
			return err
		}},
		{"ServiceAccount", r.reconcileServiceAccount},
		{"Role", r.reconcileRole},
		{"RoleBinding", r.reconcileRoleBinding},
		{"ConfigMaps", configMaps}, // after the Role, which becomes an owner of some of them
		{"end of a stuck switchover", r.clearStuckSwitchover},
		{"changes to the pods", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) (err error) {
			state.rollout, err = r.reconcileRollout(ctx, bgCluster)
			return err
		}},
		{"disruption budget", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) (err error) {
			state.budgetHeld, err = r.reconcileDisruptionBudget(ctx, bgCluster, state.rollout)
			return err
		}},
		{"connection pooler", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
			next, err := r.reconcilePooler(ctx, bgCluster, state.tls.verify)
			state.next = soonest(state.next, next)
			return err
		}},
		{"disruption budget of the pooler", r.reconcilePoolerBudget},
		{"database users", func(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
			users, next, err := r.reconcileUsers(ctx, bgCluster)
			state.users, state.next = users, soonest(state.next, next)
			return err
		}},
	} {
		if err := step.reconcile(ctx, bgCluster); err != nil {
			state.problem = fmt.Errorf("cannot apply the %s: %w", step.name, err)
			return state
		}
		if state.tls.missing {
			return state // Pods cannot start without a certificate
		}
	}
	return state
}

// bgClusterOfPod maps a pod to the BGCluster it belongs to
func bgClusterOfPod(_ context.Context, pod client.Object) []ctrl.Request {
	name := pod.GetLabels()[bgClusterNameLabel]
	if name == "" {
		name = pod.GetLabels()[poolerLabel]
	}
	if name == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: pod.GetNamespace()}}}
}

var createdOrDeleted = predicate.Funcs{UpdateFunc: func(event.UpdateEvent) bool { return false }}

// bgClusterOfBackup and coordinatorOfRestorePoint map to the BGCluster whose Role lists the name
func bgClusterOfBackup(_ context.Context, backup client.Object) []ctrl.Request {
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: backup.(*bestgresv1.BGBackup).Spec.BGCluster, Namespace: backup.GetNamespace()}}}
}

func coordinatorOfRestorePoint(_ context.Context, point client.Object) []ctrl.Request {
	name := topology.CoordinatorName(point.(*bestgresv1.BGRestorePoint).Spec.BGShardedCluster)
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: point.GetNamespace()}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *BGClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGCluster{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&appsv1.Deployment{}).
		Owns(&batchv1.Job{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&networkingv1.NetworkPolicy{}).
		// Kubernetes updates the status whenever a pod becomes ready, which the watch of the pods sees too
		Owns(&policyv1.PodDisruptionBudget{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.clusterOfPatroniSync), builder.WithPredicates(synchronousReplicasChanged)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.clustersOfSecret)).
		Watches(&bestgresv1.BGBackup{}, handler.EnqueueRequestsFromMapFunc(bgClusterOfBackup), builder.WithPredicates(createdOrDeleted)).
		Watches(&bestgresv1.BGRestorePoint{}, handler.EnqueueRequestsFromMapFunc(coordinatorOfRestorePoint), builder.WithPredicates(createdOrDeleted)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(bgClusterOfPod), builder.WithPredicates(podStateChanged)).
		Complete(r)
}
