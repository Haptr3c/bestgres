package controllers

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	bestgresv1 "bestgres/api/v1"
)

// BGClusterReconciler reconciles a BGCluster object
type BGClusterReconciler struct {
    client.Client
    Scheme *runtime.Scheme
	Namespace string
	Recorder  events.EventRecorder
	// APIReader reads from the API server, for the few decisions that a stale cache must not make
	APIReader client.Reader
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
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=pods;services;endpoints;secrets;serviceaccounts;configmaps,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch,namespace="{{ .Release.Namespace }}"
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
		return ctrl.Result{}, r.updateStatus(ctx, bgCluster, problem)
	}

	problem := r.reconcileResources(ctx, bgCluster)
	if problem != nil && (isTransient(problem) || !bgCluster.DeletionTimestamp.IsZero()) {
		return ctrl.Result{}, problem
	}
	if err := r.updateStatus(ctx, bgCluster, problem); err != nil {
		log.Error(err, "Failed to update the status", "BGCluster.Name", bgCluster.Name)
		if problem == nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, problem
}

// reconcileResources creates and updates everything that belongs to the cluster
func (r *BGClusterReconciler) reconcileResources(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	for _, step := range []struct {
		name      string
		reconcile func(context.Context, *bestgresv1.BGCluster) error
	}{
		{"headless Service", r.reconcileHeadlessService},
		// Pods read their configuration when they start, so it has to be there before the StatefulSet changes
		{"ConfigMaps", r.reconcileConfigMaps},
		{"StatefulSet", r.reconcileStatefulSet},
		{"Service", r.reconcileService},
		{"replica Service", r.reconcileReplicaService},
		{"credentials Secret", r.reconcileSecret},
		{"ServiceAccount", r.reconcileServiceAccount},
		{"Role", r.reconcileRole},
		{"RoleBinding", r.reconcileRoleBinding},
	} {
		if err := step.reconcile(ctx, bgCluster); err != nil {
			return fmt.Errorf("cannot apply the %s: %w", step.name, err)
		}
	}
	return nil
}

// bgClusterOfPod maps a pod to the BGCluster it belongs to
func bgClusterOfPod(_ context.Context, pod client.Object) []ctrl.Request {
	name := pod.GetLabels()[bgClusterNameLabel]
	if name == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: pod.GetNamespace()}}}
}

// SetupWithManager sets up the controller with the Manager.
func (r *BGClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGCluster{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.clustersOfSecret)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(bgClusterOfPod), builder.WithPredicates(podStateChanged)).
		Complete(r)
}
