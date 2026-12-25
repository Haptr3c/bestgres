package controllers

import (
	"context"
	"reflect"
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	bestgresv1 "bestgres/api/v1"
)

// BGClusterReconciler reconciles a BGCluster object
type BGClusterReconciler struct {
    client.Client
    Scheme *runtime.Scheme
	Namespace string
	// APIReader reads from the API server, for the few decisions that a stale cache must not make
	APIReader client.Reader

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
//+kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=pods;services;endpoints;secrets;serviceaccounts;configmaps,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;patch,namespace="{{ .Release.Namespace }}"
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

    // Create or update resources
    if err := r.reconcileHeadlessService(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
	volumeProblem, err := r.reconcileVolumes(ctx, bgCluster)
	if err != nil {
		return ctrl.Result{}, err
	}
    if err := r.reconcileStatefulSet(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
    if err := r.reconcileService(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
	if err := r.reconcileConfigMaps(ctx, bgCluster); err != nil {
		return ctrl.Result{}, err
	}
    if err := r.reconcileReplicaService(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
    if err := r.reconcileSecret(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
    if err := r.reconcileServiceAccount(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
    if err := r.reconcileRole(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }
    if err := r.reconcileRoleBinding(ctx, bgCluster); err != nil {
        return ctrl.Result{}, err
    }

	rollout, err := r.reconcileRollout(ctx, bgCluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	message := rollout.message
	if volumeProblem != "" {
		message = volumeProblem
	}

    // Update status
    podList := &corev1.PodList{}
    listOpts := []client.ListOption{
        client.InNamespace(req.Namespace),
        client.MatchingLabels(labelsForBGCluster(bgCluster)),
    }
    if err = r.List(ctx, podList, listOpts...); err != nil {
        log.Error(err, "Failed to list pods", "BGCluster.Namespace", bgCluster.Namespace, "BGCluster.Name", bgCluster.Name)
        return ctrl.Result{}, err
    }
    podNames := getPodNames(podList.Items)

    // TODO test this, might break stuff
    bgCluster = refreshContext(bgCluster, r.Client)

    // Changes to the StatefulSet status trigger this reconciler, so the count stays current
    sts := &appsv1.StatefulSet{}
    if err := r.Get(ctx, req.NamespacedName, sts); client.IgnoreNotFound(err) != nil {
        return ctrl.Result{}, err
    }
    readyInstances := sts.Status.ReadyReplicas

    if !reflect.DeepEqual(podNames, bgCluster.Status.Nodes) || readyInstances != bgCluster.Status.ReadyInstances || message != bgCluster.Status.Message {
        bgCluster.Status.Nodes = podNames
        bgCluster.Status.ReadyInstances = readyInstances
        bgCluster.Status.Message = message
        err := r.Status().Update(ctx, bgCluster)
        if err != nil {
            log.Error(err, "Error in bgCluster.Status.Update")
            return ctrl.Result{}, err
        }
    }

	if !rollout.done {
		return ctrl.Result{RequeueAfter: rolloutPollInterval}, nil
	}
	if volumeProblem != "" {
		// The solution can be outside the cluster, such as in the StorageClass
		return ctrl.Result{RequeueAfter: volumeRetryInterval}, nil
	}
    return ctrl.Result{}, nil
}

// bgClusterOfPod maps a pod to the BGCluster it belongs to
func bgClusterOfPod(_ context.Context, pod client.Object) []ctrl.Request {
	name := pod.GetLabels()[bgClusterNameLabel]
	if name == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: name, Namespace: pod.GetNamespace()}}}
}

var initializedChanged = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetAnnotations()[initializedAnnotation] != e.ObjectNew.GetAnnotations()[initializedAnnotation]
	},
}

// SetupWithManager sets up the controller with the Manager.
func (r *BGClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGCluster{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		// Pods report that they are initialized through an annotation
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(bgClusterOfPod), builder.WithPredicates(initializedChanged)).
		Complete(r)
}
