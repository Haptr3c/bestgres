// bgdbops_controller.go

package controllers

import (
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
