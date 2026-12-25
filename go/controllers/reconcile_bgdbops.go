package controllers

import (
	"context"
	"fmt"
	"time"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Values of the status field of BGDbOps and BGShardedDbOps
const (
	dbOpsInProgress = "In Progress"
	dbOpsCompleted  = "Completed"
	dbOpsFailed     = "Failed"
)

// bgDbOpsCompletedAnnotation marked finished operations before the status field was used
const bgDbOpsCompletedAnnotation = "bgdbops.bestgres.io/completed"

// restartPollInterval is how often a running restart checks on its pods
const restartPollInterval = 5 * time.Second

func (r *BGDbOpsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	bgDbOps := &bestgresv1.BGDbOps{}
	if err := r.Get(ctx, req.NamespacedName, bgDbOps); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if isDbOpsFinished(bgDbOps.Status.Status) || bgDbOps.Annotations[bgDbOpsCompletedAnnotation] == "true" {
		return ctrl.Result{}, nil
	}

	switch bgDbOps.Spec.Op {
	case "restart":
		return r.reconcileRestart(ctx, bgDbOps)
	default:
		return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsFailed, fmt.Sprintf("operation %q is not implemented yet", bgDbOps.Spec.Op))
	}
}

func isDbOpsFinished(status string) bool {
	return status == dbOpsCompleted || status == dbOpsFailed
}

func (r *BGDbOpsReconciler) setStatus(ctx context.Context, bgDbOps *bestgresv1.BGDbOps, status, message string) error {
	if bgDbOps.Status.Status == status && bgDbOps.Status.Message == message {
		return nil
	}
	log.FromContext(ctx).Info("BGDbOps status changed", "Status", status, "Message", message)
	bgDbOps.Status.Status = status
	bgDbOps.Status.Message = message
	return r.Status().Update(ctx, bgDbOps)
}

// reconcileRestart restarts the pods of a BGCluster one at a time, replicas before the primary.
// It only moves on when every pod it already restarted is ready again.
func (r *BGDbOpsReconciler) reconcileRestart(ctx context.Context, bgDbOps *bestgresv1.BGDbOps) (ctrl.Result, error) {
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: bgDbOps.Spec.BGCluster, Namespace: bgDbOps.Namespace}, bgCluster); err != nil {
		return ctrl.Result{}, err
	}

	if bgDbOps.Status.StartedAt == nil {
		now := metav1.Now()
		bgDbOps.Status.StartedAt = &now
		return ctrl.Result{RequeueAfter: time.Second}, r.setStatus(ctx, bgDbOps, dbOpsInProgress, "restart started")
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return ctrl.Result{}, err
	}

	next, restarted, waiting := nextPodToRestart(podList.Items, bgDbOps.Status.StartedAt.Time)
	total := int(bgCluster.Spec.Instances)
	progress := fmt.Sprintf("%d of %d instances restarted", restarted, total)

	if waiting || len(podList.Items) < total {
		return ctrl.Result{RequeueAfter: restartPollInterval}, r.setStatus(ctx, bgDbOps, dbOpsInProgress, progress)
	}
	if next == nil {
		return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsCompleted, progress)
	}

	if err := r.setStatus(ctx, bgDbOps, dbOpsInProgress, progress); err != nil {
		return ctrl.Result{}, err
	}
	log.FromContext(ctx).Info("Restarting pod", "Pod.Name", next.Name)
	// The precondition stops a stale cache from deleting the replacement pod
	err := r.Delete(ctx, next, client.Preconditions{UID: &next.UID})
	return ctrl.Result{RequeueAfter: restartPollInterval}, client.IgnoreNotFound(err)
}

// nextPodToRestart picks the next pod created before startedAt. waiting is true while a pod is
// shutting down or a restarted pod is not ready yet. restarted counts restarted pods that are ready.
func nextPodToRestart(pods []corev1.Pod, startedAt time.Time) (next *corev1.Pod, restarted int, waiting bool) {
	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil {
			waiting = true
			continue
		}
		// Timestamps have a resolution of one second. A pod created in the starting second counts as old.
		if pod.CreationTimestamp.Time.After(startedAt) {
			if isPodReady(pod) {
				restarted++
			} else {
				waiting = true
			}
			continue
		}
		if next == nil || (next.Labels[roleLabel] == primaryRole && pod.Labels[roleLabel] != primaryRole) {
			next = pod
		}
	}
	if waiting {
		next = nil
	}
	return next, restarted, waiting
}
