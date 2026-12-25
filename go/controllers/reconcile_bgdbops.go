package controllers

import (
	"context"
	"fmt"
	"time"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Values of the status field of BGDbOps and BGShardedDbOps
const (
	dbOpsPending    = "Pending"
	dbOpsInProgress = "In Progress"
	dbOpsCompleted  = "Completed"
	dbOpsFailed     = "Failed"
)

// restartPollInterval is how often a running restart checks on its pods
const restartPollInterval = 5 * time.Second

// dbOpsQueueInterval is how often a waiting operation checks whether it can start
const dbOpsQueueInterval = 10 * time.Second

func (r *BGDbOpsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	bgDbOps := &bestgresv1.BGDbOps{}
	if err := r.Get(ctx, req.NamespacedName, bgDbOps); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if isDbOpsFinished(bgDbOps.Status.Status) || bgDbOps.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	bgCluster := &bestgresv1.BGCluster{}
	err := r.getCurrent(ctx, types.NamespacedName{Name: bgDbOps.Spec.BGCluster, Namespace: bgDbOps.Namespace}, bgCluster)
	if errors.IsNotFound(err) && bgDbOps.Status.StartedAt != nil {
		return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsFailed, "the BGCluster was deleted")
	} else if errors.IsNotFound(err) {
		return ctrl.Result{RequeueAfter: dbOpsQueueInterval}, r.setStatus(ctx, bgDbOps, dbOpsPending,
			fmt.Sprintf("BGCluster %s does not exist", bgDbOps.Spec.BGCluster))
	} else if err != nil {
		return ctrl.Result{}, err
	}

	if bgDbOps.Status.StartedAt == nil {
		if before, err := r.operationBefore(ctx, bgDbOps); err != nil {
			return ctrl.Result{}, err
		} else if before != "" {
			return ctrl.Result{RequeueAfter: dbOpsQueueInterval}, r.setStatus(ctx, bgDbOps, dbOpsPending, "waiting for "+before)
		}
		now := metav1.Now()
		bgDbOps.Status.StartedAt = &now
		return ctrl.Result{RequeueAfter: time.Second}, r.setStatus(ctx, bgDbOps, dbOpsInProgress, bgDbOps.Spec.Op+" started")
	}

	if bgDbOps.Spec.Op == bestgresv1.OpRestart {
		return r.reconcileRestart(ctx, bgDbOps, bgCluster)
	}
	return r.reconcileDbJob(ctx, bgDbOps, bgCluster)
}

// operationBefore returns the name of an operation on the same cluster that has to finish first
func (r *BGDbOpsReconciler) operationBefore(ctx context.Context, bgDbOps *bestgresv1.BGDbOps) (string, error) {
	all := &bestgresv1.BGDbOpsList{}
	if err := r.List(ctx, all, client.InNamespace(bgDbOps.Namespace)); err != nil {
		return "", err
	}
	for i := range all.Items {
		other := &all.Items[i]
		if other.UID == bgDbOps.UID || other.Spec.BGCluster != bgDbOps.Spec.BGCluster || isDbOpsFinished(other.Status.Status) {
			continue
		}
		created, otherCreated := bgDbOps.CreationTimestamp.Time, other.CreationTimestamp.Time
		if other.Status.StartedAt != nil || otherCreated.Before(created) || (otherCreated.Equal(created) && other.Name < bgDbOps.Name) {
			return other.Name, nil
		}
	}
	return "", nil
}

func isDbOpsFinished(status string) bool {
	return status == dbOpsCompleted || status == dbOpsFailed
}

func (r *BGDbOpsReconciler) setStatus(ctx context.Context, bgDbOps *bestgresv1.BGDbOps, status, message string) error {
	bgDbOps.Status.Status = status
	bgDbOps.Status.Message = message
	if isDbOpsFinished(status) {
		now := metav1.Now()
		bgDbOps.Status.FinishedAt = &now
	}
	stored := &bestgresv1.BGDbOps{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(bgDbOps), stored); err != nil {
		return client.IgnoreNotFound(err)
	}
	if equality.Semantic.DeepEqual(stored.Status, bgDbOps.Status) {
		return nil
	}
	log.FromContext(ctx).Info("BGDbOps status changed", "Status", status, "Message", message)
	return r.Status().Update(ctx, bgDbOps)
}

// reconcileRestart restarts the pods of a BGCluster one at a time, replicas before the primary.
// It only moves on when every pod it already restarted is ready again.
func (r *BGDbOpsReconciler) reconcileRestart(ctx context.Context, bgDbOps *bestgresv1.BGDbOps, bgCluster *bestgresv1.BGCluster) (ctrl.Result, error) {
	// The cache can still show a pod as ready that was just deleted. Going by it could stop the primary
	// while a replica is down, and that replica could then take over without the last commits.
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	podList := &corev1.PodList{}
	if err := reader.List(ctx, podList, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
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
	// The precondition keeps this from deleting the replacement pod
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
