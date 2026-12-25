// reconcile_bgshardeddbops.go

package controllers

import (
	"context"
	"fmt"

	bestgresv1 "bestgres/api/v1"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// This function is called every time a BGShardedDbOps resource is created, updated, or deleted.
// It manages the lifecycle of BGDbOps resources for each BGCluster in the sharded setup.
func (r *BGShardedDbOpsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the BGShardedDbOps instance
	// If it doesn't exist, it may have been deleted after the reconciliation request.
	// In that case, we don't need to do anything.
	bgShardedDbOps := &bestgresv1.BGShardedDbOps{}
	err := r.Get(ctx, req.NamespacedName, bgShardedDbOps)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if isDbOpsFinished(bgShardedDbOps.Status.Status) {
		return ctrl.Result{}, nil
	}

	// Fetch the target BGShardedCluster
	// We need this to get the names of the coordinator and worker clusters
	bgShardedCluster := &bestgresv1.BGShardedCluster{}
	err = r.Get(ctx, types.NamespacedName{Name: bgShardedDbOps.Spec.BGShardedCluster, Namespace: bgShardedDbOps.Namespace}, bgShardedCluster)
	if err != nil {
		logger.Error(err, "Unable to fetch BGShardedCluster", "BGShardedCluster", bgShardedDbOps.Spec.BGShardedCluster)
		return ctrl.Result{}, err
	}

	if bgShardedCluster.Status.CoordinatorCluster == "" {
		logger.Info("BGShardedCluster is not set up yet", "BGShardedCluster", bgShardedCluster.Name)
		return ctrl.Result{RequeueAfter: restartPollInterval}, nil
	}

	// Create a BGDbOps for every member cluster and combine their results
	members := append([]string{bgShardedCluster.Status.CoordinatorCluster}, bgShardedCluster.Status.WorkerClusters...)
	completed := 0
	failure := ""
	for _, member := range members {
		child, err := r.ensureBGDbOps(ctx, bgShardedDbOps, member)
		if err != nil {
			return ctrl.Result{}, err
		}
		switch child.Status.Status {
		case dbOpsCompleted:
			completed++
		case dbOpsFailed:
			failure = fmt.Sprintf("%s: %s", member, child.Status.Message)
		}
	}

	status := dbOpsInProgress
	message := fmt.Sprintf("%d of %d clusters completed", completed, len(members))
	if failure != "" {
		status, message = dbOpsFailed, failure
	} else if completed == len(members) {
		status = dbOpsCompleted
	}
	if bgShardedDbOps.Status.Status == status && bgShardedDbOps.Status.Message == message {
		return ctrl.Result{}, nil
	}
	bgShardedDbOps.Status.Status = status
	bgShardedDbOps.Status.Message = message
	logger.Info("BGShardedDbOps status changed", "Status", status, "Message", message)
	return ctrl.Result{}, r.Status().Update(ctx, bgShardedDbOps)
}

// ensureBGDbOps gets or creates the BGDbOps resource for a specific BGCluster within the sharded setup
// It copies the relevant fields from the BGShardedDbOps to create a new BGDbOps
func (r *BGShardedDbOpsReconciler) ensureBGDbOps(ctx context.Context, bgShardedDbOps *bestgresv1.BGShardedDbOps, bgClusterName string) (*bestgresv1.BGDbOps, error) {
	logger := log.FromContext(ctx)

	// Create a new BGDbOps resource
	// The name is a combination of the BGShardedDbOps name and the BGCluster name
	bgDbOps := &bestgresv1.BGDbOps{
		ObjectMeta: ctrl.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", bgShardedDbOps.Name, bgClusterName),
			Namespace: bgShardedDbOps.Namespace,
		},
		Spec: bestgresv1.BGDbOpsSpec{
			BGCluster:  bgClusterName,
			Op:         bgShardedDbOps.Spec.BGDbOpsClusterSpec.Op,
			MaxRetries: bgShardedDbOps.Spec.BGDbOpsClusterSpec.MaxRetries,
			Benchmark:  bgShardedDbOps.Spec.BGDbOpsClusterSpec.Benchmark,
			Repack:     bgShardedDbOps.Spec.BGDbOpsClusterSpec.Repack,
			Restart:    bgShardedDbOps.Spec.BGDbOpsClusterSpec.Restart,
			Vacuum:     bgShardedDbOps.Spec.BGDbOpsClusterSpec.Vacuum,
		},
	}

	if err := ctrl.SetControllerReference(bgShardedDbOps, bgDbOps, r.Scheme); err != nil {
		return nil, err
	}

	existing := &bestgresv1.BGDbOps{}
	err := r.Get(ctx, client.ObjectKeyFromObject(bgDbOps), existing)
	if err == nil {
		return existing, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return nil, err
	}

	// The cache may not show a child that was just created, so an existing one is fine
	if err := r.Create(ctx, bgDbOps); client.IgnoreAlreadyExists(err) != nil {
		return nil, err
	}
	logger.Info("Created BGDbOps", "BGDbOps", bgDbOps.Name)
	return bgDbOps, nil
}
