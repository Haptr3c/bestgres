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

// restartPollInterval is how often a running operation is checked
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
		if upgradeRunning(bgCluster) {
			return ctrl.Result{RequeueAfter: dbOpsQueueInterval}, r.setStatus(ctx, bgDbOps, dbOpsPending, "waiting for the upgrade")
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
	// The cache may not show yet that another operation has started
	if err := r.uncached().List(ctx, all, client.InNamespace(bgDbOps.Namespace)); err != nil {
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

// reconcileRestart asks for a rollout of the BGCluster, see reconcileRollout, and follows it
func (r *BGDbOpsReconciler) reconcileRestart(ctx context.Context, bgDbOps *bestgresv1.BGDbOps, bgCluster *bestgresv1.BGCluster) (ctrl.Result, error) {
	poll := ctrl.Result{RequeueAfter: restartPollInterval}
	requested := bgDbOps.Status.StartedAt.UTC().Format(time.RFC3339)
	// Sorts by time. Keep a later request that did not come from a BGDbOps.
	if bgCluster.Annotations[restartedAtAnnotation] < requested {
		original := bgCluster.DeepCopy()
		if bgCluster.Annotations == nil {
			bgCluster.Annotations = map[string]string{}
		}
		bgCluster.Annotations[restartedAtAnnotation] = requested
		return poll, r.Patch(ctx, bgCluster, client.MergeFrom(original))
	}

	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return ctrl.Result{}, err
	}
	total := int(bgCluster.Spec.Instances)
	restarted := 0
	for i := range podList.Items {
		if podList.Items[i].Annotations[restartedAtAnnotation] >= requested && isPodReady(&podList.Items[i]) {
			restarted++
		}
	}
	message := fmt.Sprintf("%d of %d instances restarted", restarted, total)
	if restarted == total && len(podList.Items) == total {
		return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsCompleted, message)
	}
	return poll, r.setStatus(ctx, bgDbOps, dbOpsInProgress, message)
}
