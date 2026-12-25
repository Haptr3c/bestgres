// reconcile_bgshardeddbops.go

package controllers

import (
	"context"
	"fmt"
	"strings"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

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

	if bgShardedDbOps.Spec.BGDbOpsClusterSpec.Op == bestgresv1.OpRebalance {
		return r.reconcileRebalance(ctx, bgShardedDbOps)
	}

	// Create a BGDbOps for every member cluster and combine their results. The coordinator runs a
	// benchmark, because it knows where the shards of the test tables are.
	members := []string{bgShardedCluster.Status.CoordinatorCluster}
	op := bgShardedDbOps.Spec.BGDbOpsClusterSpec.Op
	if op != bestgresv1.OpBenchmark {
		members = append(members, bgShardedCluster.Status.WorkerClusters...)
	} else if benchmark := bgShardedDbOps.Spec.BGDbOpsClusterSpec.Benchmark; benchmark != nil && benchmark.Target == "replicas" {
		return ctrl.Result{}, r.setStatus(ctx, bgShardedDbOps, dbOpsFailed, "a sharded cluster can only be measured through its primaries")
	}
	completed := 0
	failures := []string{}
	last := &bestgresv1.BGDbOps{}
	for _, member := range members {
		child, err := r.ensureBGDbOps(ctx, bgShardedDbOps, member)
		if err != nil {
			return ctrl.Result{}, err
		}
		last = child
		switch child.Status.Status {
		case dbOpsCompleted:
			completed++
		case dbOpsFailed:
			failures = append(failures, fmt.Sprintf("%s: %s", member, child.Status.Message))
		}
		// Restarting all members at once would make the whole database unavailable
		if op == bestgresv1.OpRestart && child.Status.Status != dbOpsCompleted {
			break
		}
	}

	status := dbOpsInProgress
	message := fmt.Sprintf("%d of %d clusters completed", completed, len(members))
	if len(members) == 1 && last.Status.Message != "" {
		message = last.Status.Message
		bgShardedDbOps.Status.Benchmark = last.Status.Benchmark
	}
	if completed == len(members) {
		status = dbOpsCompleted
	} else if len(failures) > 0 {
		message = fmt.Sprintf("%s, %d failed: %s", message, len(failures), strings.Join(failures, "; "))
		if completed+len(failures) == len(members) || op == bestgresv1.OpRestart {
			status = dbOpsFailed
		}
	}
	result := ctrl.Result{}
	if status == dbOpsInProgress {
		// Nothing tells us when a member is removed from the cluster in the meantime
		result.RequeueAfter = dbOpsQueueInterval
	}
	return result, r.setStatus(ctx, bgShardedDbOps, status, message)
}

func (r *BGShardedDbOpsReconciler) setStatus(ctx context.Context, bgShardedDbOps *bestgresv1.BGShardedDbOps, status, message string) error {
	if bgShardedDbOps.Status.Status == status && bgShardedDbOps.Status.Message == message {
		return nil
	}
	bgShardedDbOps.Status.Status = status
	bgShardedDbOps.Status.Message = message
	log.FromContext(ctx).Info("BGShardedDbOps status changed", "Status", status, "Message", message)
	return r.Status().Update(ctx, bgShardedDbOps)
}

// reconcileRebalance asks the coordinator pod for a rebalance and follows its progress. Requests
// are handled one after the other.
func (r *BGShardedDbOpsReconciler) reconcileRebalance(ctx context.Context, bgShardedDbOps *bestgresv1.BGShardedDbOps) (ctrl.Result, error) {
	shardedName := bgShardedDbOps.Spec.BGShardedCluster
	poll := ctrl.Result{RequeueAfter: restartPollInterval}
	coordinator := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: topology.CoordinatorName(shardedName), Namespace: bgShardedDbOps.Namespace}, coordinator); err != nil {
		return ctrl.Result{}, err
	}
	report, err := readReport(ctx, r.Client, bgShardedDbOps.Namespace, shardedName)
	if err != nil {
		return ctrl.Result{}, err
	}

	id := string(bgShardedDbOps.UID)
	current := coordinator.Annotations[topology.RebalanceRequestAnnotation]
	if current != id {
		if busy, err := r.isRebalancePending(ctx, bgShardedDbOps, current); err != nil {
			return ctrl.Result{}, err
		} else if busy {
			return poll, r.setStatus(ctx, bgShardedDbOps, dbOpsInProgress, "waiting for another rebalance operation")
		}
		if coordinator.Annotations == nil {
			coordinator.Annotations = map[string]string{}
		}
		coordinator.Annotations[topology.RebalanceRequestAnnotation] = id
		if err := r.Update(ctx, coordinator); err != nil {
			return ctrl.Result{}, err
		}
		return poll, r.setStatus(ctx, bgShardedDbOps, dbOpsInProgress, "rebalance requested")
	}

	if report == nil || report.Request == nil || report.Request.ID != id {
		return poll, r.setStatus(ctx, bgShardedDbOps, dbOpsInProgress, "waiting for the coordinator to start the rebalance")
	}
	switch report.Request.State {
	case topology.RequestFinished:
		return ctrl.Result{}, r.setStatus(ctx, bgShardedDbOps, dbOpsCompleted, report.Request.Message)
	case topology.RequestFailed:
		return ctrl.Result{}, r.setStatus(ctx, bgShardedDbOps, dbOpsFailed, report.Request.Message)
	}
	message := "rebalance is running"
	if report.Rebalance != nil {
		message = fmt.Sprintf("%d of %d shard moves completed", report.Rebalance.Done, report.Rebalance.Total)
	}
	return poll, r.setStatus(ctx, bgShardedDbOps, dbOpsInProgress, message)
}

// isRebalancePending tells whether the operation with the given UID exists and has not finished
func (r *BGShardedDbOpsReconciler) isRebalancePending(ctx context.Context, bgShardedDbOps *bestgresv1.BGShardedDbOps, uid string) (bool, error) {
	all := &bestgresv1.BGShardedDbOpsList{}
	if err := r.List(ctx, all, client.InNamespace(bgShardedDbOps.Namespace)); err != nil {
		return false, err
	}
	for _, other := range all.Items {
		if string(other.UID) == uid {
			return !isDbOpsFinished(other.Status.Status), nil
		}
	}
	return false, nil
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
			BGCluster:        bgClusterName,
			Op:               bgShardedDbOps.Spec.BGDbOpsClusterSpec.Op,
			OperationOptions: *bgShardedDbOps.Spec.BGDbOpsClusterSpec.OperationOptions.DeepCopy(),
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
