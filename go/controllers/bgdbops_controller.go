// bgdbops_controller.go

package controllers

import (
	"context"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bestgresv1 "bestgres/api/v1"
)

// BGDbOpsReconciler reconciles a BGDbOps object
type BGDbOpsReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Namespace string
	// APIReader reads from the API server, for the few decisions that a stale cache must not make
	APIReader client.Reader
}

func (r *BGDbOpsReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// getCurrent only reports an object as missing if the API server does not have it either. An
// operation that ends because of that cannot continue later.
func (r *BGDbOpsReconciler) getCurrent(ctx context.Context, key types.NamespacedName, object client.Object) error {
	err := r.Get(ctx, key, object)
	if errors.IsNotFound(err) {
		return r.uncached().Get(ctx, key, object)
	}
	return err
}

//+kubebuilder:rbac:groups=bestgres.io,resources=bgdbops,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgdbops/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgdbops/finalizers,verbs=update,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgclusters,verbs=get;list;watch;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete,namespace="{{ .Release.Namespace }}"

// SetupWithManager sets up the controller with the Manager.
func (r *BGDbOpsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGDbOps{}).
		Owns(&batchv1.Job{}).
		Complete(r)
}
