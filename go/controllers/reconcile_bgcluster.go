package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	initializedAnnotation = "bgcluster.bestgres.io/initialized"
	bgClusterPartOfLabel  = "bgcluster.bestgres.io/part-of"
	bgClusterRoleLabel    = "bgcluster.bestgres.io/role"
	coordinatorRole       = "coordinator"
	workerRole            = "worker"

	// deletingAnnotation marks a worker whose volumes are being deleted. It never comes back, not
	// even if it is wanted again: a new worker takes its place.
	deletingAnnotation = "bgshardedcluster.bestgres.io/deleting"
)

func (r *BGShardedClusterReconciler) reconcileCoordinator(ctx context.Context, sharded *bestgresv1.BGShardedCluster) error {
	spec := sharded.Spec.Coordinator
	spec.Extensions, spec.Audit, spec.TLS, spec.Users, spec.Vault = sharded.Spec.Extensions, sharded.Spec.Audit, sharded.Spec.TLS, sharded.Spec.Users, sharded.Spec.Vault
	spec.Authentication = sharded.Spec.Authentication
	if restoring(sharded) {
		spec.Restore = &sharded.Spec.Restore.Coordinator
	}
	if followsShardedSource(sharded) {
		spec.Standby = memberStandby(sharded, sharded.Spec.Standby.Coordinator)
	}
	return r.reconcileMember(ctx, sharded, topology.CoordinatorName(sharded.Name), topology.CoordinatorGroup, spec)
}

// reconcileWorkers creates and updates the wanted workers and retires the others. It returns the
// names of the wanted workers and the Citus groups of the workers that are still being retired.
func (r *BGShardedClusterReconciler) reconcileWorkers(ctx context.Context, sharded *bestgresv1.BGShardedCluster, report *topology.Report) (wanted []string, retiring []int, err error) {
	// While the version changes, the set of workers stays as it is
	stopping, changing, err := r.changingMembers(ctx, sharded)
	if err != nil {
		return nil, nil, err
	}
	for index := 0; index < int(sharded.Spec.Shards); index++ {
		name := topology.WorkerName(sharded.Name, index)
		if changing {
			if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: sharded.Namespace}, &bestgresv1.BGCluster{}); errors.IsNotFound(err) {
				wanted = append(wanted, name)
				continue
			} else if err != nil {
				return nil, nil, err
			}
		}
		spec := sharded.Spec.Workers
		spec.Extensions, spec.Audit, spec.TLS, spec.Users, spec.Vault = sharded.Spec.Extensions, sharded.Spec.Audit, sharded.Spec.TLS, sharded.Spec.Users, sharded.Spec.Vault
		spec.Authentication = sharded.Spec.Authentication
		// More workers than the source had start empty
		if restoring(sharded) && index < len(sharded.Spec.Restore.Workers) {
			spec.Restore = &sharded.Spec.Restore.Workers[index]
		}
		if followsShardedSource(sharded) && index < len(sharded.Spec.Standby.Workers) {
			spec.Standby = memberStandby(sharded, sharded.Spec.Standby.Workers[index])
		}
		if err := r.reconcileMember(ctx, sharded, name, topology.WorkerGroup(index), spec); err != nil {
			return nil, nil, err
		}
		wanted = append(wanted, name)
	}

	workers := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, workers, client.InNamespace(sharded.Namespace),
		client.MatchingLabels{bgClusterPartOfLabel: sharded.Name, bgClusterRoleLabel: workerRole}); err != nil {
		return nil, nil, err
	}
	for i := range workers.Items {
		worker := &workers.Items[i]
		group, known := citusGroup(worker)
		if !known || !metav1.IsControlledBy(worker, sharded) {
			continue
		}
		if isBeingDeleted(worker) {
			if err := r.deleteWorker(ctx, worker, group); err != nil {
				return nil, nil, err
			}
		}
		if topology.WorkerIndex(group) < int(sharded.Spec.Shards) {
			continue
		}
		if !isBeingDeleted(worker) && worker.DeletionTimestamp == nil && !stopping {
			retire := func() error { return r.retireWorker(ctx, sharded, worker, group, report) }
			if followsShardedSource(sharded) {
				retire = func() error { return r.retireStandbyWorker(ctx, sharded, worker, group) }
			}
			if err := retire(); err != nil {
				return nil, nil, err
			}
		}
		retiring = append(retiring, group)
	}
	sort.Ints(retiring)
	return wanted, retiring, nil
}

// retireWorker removes a worker in steps, so that no shard is ever lost:
//  1. The coordinator pod moves all shards away and removes the worker from Citus.
//  2. The worker is scaled down. Until then, Patroni can register it in Citus again, and it could
//     receive new shards.
//  3. When the coordinator confirms that it is still not registered, now that it is scaled down and
//     has no pods, the worker is marked and then deleted with its volumes.
func (r *BGShardedClusterReconciler) retireWorker(ctx context.Context, sharded *bestgresv1.BGShardedCluster, worker *bestgresv1.BGCluster, group int, report *topology.Report) error {
	logger := log.FromContext(ctx)

	// Only trust a report about the current spec
	if report == nil || report.Generation != sharded.Generation {
		return nil
	}

	registered := report.Find(group)
	instances := worker.Spec.Instances
	if registered == nil {
		instances = 0
	} else if registered.Placements > 0 {
		// It was registered again and got shards while it was shutting down. Start over.
		instances = sharded.Spec.Workers.Instances
	}
	if instances != worker.Spec.Instances {
		logger.Info("Scaling retired worker", "BGCluster.Name", worker.Name, "Instances", instances)
		worker.Spec.Instances = instances
		return r.Update(ctx, worker)
	}
	if instances > 0 || !report.IsGone(topology.StoppedWorker{Group: group, UID: worker.UID, Generation: worker.Generation}) {
		return nil
	}

	return r.markAndDeleteWorker(ctx, worker, group)
}

func (r *BGShardedClusterReconciler) markAndDeleteWorker(ctx context.Context, worker *bestgresv1.BGCluster, group int) error {
	// The update fails if the worker has changed, for example because it is wanted again
	if worker.Annotations == nil {
		worker.Annotations = map[string]string{}
	}
	worker.Annotations[deletingAnnotation] = "true"
	if err := r.Update(ctx, worker); err != nil {
		return err
	}
	log.FromContext(ctx).Info("Deleting retired worker and its volumes", "BGCluster.Name", worker.Name)
	return r.deleteWorker(ctx, worker, group)
}

func isBeingDeleted(worker *bestgresv1.BGCluster) bool {
	return worker.Annotations[deletingAnnotation] != ""
}

// deleteWorker deletes a marked worker, last of all, and everything that a new worker with the same
// number must not find. It reads without the cache, which could miss a volume, or after a restart
// still show a worker that has already been replaced.
func (r *BGShardedClusterReconciler) deleteWorker(ctx context.Context, worker *bestgresv1.BGCluster, group int) error {
	current := &bestgresv1.BGCluster{}
	if err := r.uncached().Get(ctx, client.ObjectKeyFromObject(worker), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.UID != worker.UID || !isBeingDeleted(current) {
		return nil
	}

	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.uncached().List(ctx, claims, client.InNamespace(worker.Namespace), client.MatchingLabels(labelsForBGCluster(worker))); err != nil {
		return err
	}
	for i := range claims.Items {
		if err := r.Delete(ctx, &claims.Items[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	configMaps := &corev1.ConfigMapList{}
	if err := r.uncached().List(ctx, configMaps, client.InNamespace(worker.Namespace), client.MatchingLabels{
		"cluster-name":      patroniScope(worker),
		topology.GroupLabel: strconv.Itoa(group),
	}); err != nil {
		return err
	}
	for i := range configMaps.Items {
		if err := r.Delete(ctx, &configMaps.Items[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return client.IgnoreNotFound(r.Delete(ctx, worker, client.Preconditions{UID: &worker.UID}))
}

// changingMembers tells whether members are being stopped for a new major version, and whether any
// still runs another image than wanted. A new worker could have another version than the others then.
func (r *BGShardedClusterReconciler) changingMembers(ctx context.Context, sharded *bestgresv1.BGShardedCluster) (stopping, changing bool, err error) {
	members := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, members, client.InNamespace(sharded.Namespace), client.MatchingLabels{bgClusterPartOfLabel: sharded.Name}); err != nil {
		return false, false, err
	}
	for i := range members.Items {
		member := &members.Items[i]
		image := wantedImage(sharded.Spec.Workers.Image)
		if member.Labels[bgClusterRoleLabel] == coordinatorRole {
			image = wantedImage(sharded.Spec.Coordinator.Image)
		}
		stopping = stopping || member.Status.Upgrade.IsStopping()
		changing = changing || upgradeRunning(member) || member.Status.Image != "" && member.Status.Image != image
	}
	return stopping, changing, nil
}

func (r *BGShardedClusterReconciler) reconcileMember(ctx context.Context, sharded *bestgresv1.BGShardedCluster, name string, group int, spec bestgresv1.BGClusterSpec) error {
	logger := log.FromContext(ctx)

	member := &bestgresv1.BGCluster{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: sharded.Namespace}, member)
	if errors.IsNotFound(err) {
		role := workerRole
		if group == topology.CoordinatorGroup {
			role = coordinatorRole
		}
		member = &bestgresv1.BGCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: sharded.Namespace,
				Labels: map[string]string{
					bgClusterPartOfLabel: sharded.Name,
					bgClusterRoleLabel:   role,
					topology.GroupLabel:  strconv.Itoa(group),
				},
				Annotations: map[string]string{topology.DatabaseAnnotation: sharded.Spec.GetDatabase()},
			},
			Spec: spec,
		}
		if isRestoreDrill(sharded) {
			member.Labels[bestgresv1.RestoreDrillLabel] = sharded.Labels[bestgresv1.RestoreDrillLabel]
		}
		if err := ctrl.SetControllerReference(sharded, member, r.Scheme); err != nil {
			return err
		}
		logger.Info("Creating a new BGCluster", "BGCluster.Name", name)
		return r.Create(ctx, member)
	}
	if err != nil {
		return err
	}

	if !metav1.IsControlledBy(member, sharded) {
		return fmt.Errorf("BGCluster %s exists and does not belong to this BGShardedCluster", name)
	}
	// Only read when a member is created
	spec.Restore = member.Spec.Restore
	if spec.Standby == nil || member.Spec.Standby == nil {
		spec.Standby = member.Spec.Standby
	} else {
		// All members are promoted together, see reconcileStandby
		spec.Standby.Promote = member.Spec.Standby.Promote
	}
	if member.DeletionTimestamp != nil || isBeingDeleted(member) || equality.Semantic.DeepEqual(member.Spec, spec) {
		return nil
	}
	member.Spec = spec
	logger.Info("Updating BGCluster", "BGCluster.Name", name)
	return r.Update(ctx, member)
}

// legacyMembers returns the members that were created before Patroni managed Citus
func (r *BGShardedClusterReconciler) legacyMembers(ctx context.Context, sharded *bestgresv1.BGShardedCluster) ([]string, error) {
	members := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, members, client.InNamespace(sharded.Namespace),
		client.MatchingLabels{bgClusterPartOfLabel: sharded.Name}); err != nil {
		return nil, err
	}
	names := []string{}
	for i := range members.Items {
		if isLegacyShardedMember(&members.Items[i]) {
			names = append(names, members.Items[i].Name)
		}
	}
	return names, nil
}

// readReport returns what the coordinator primary last said about Citus, or nil if there is none
func readReport(ctx context.Context, c client.Client, namespace, shardedCluster string) (*topology.Report, error) {
	coordinator := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: topology.CoordinatorName(shardedCluster)}}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels(roleSelectorForBGCluster(coordinator, primaryRole))); err != nil {
		return nil, err
	}
	for _, pod := range pods.Items {
		encoded := pod.Annotations[topology.ReportAnnotation]
		if encoded == "" || pod.DeletionTimestamp != nil {
			continue
		}
		report := &topology.Report{}
		if err := json.Unmarshal([]byte(encoded), report); err != nil {
			return nil, fmt.Errorf("failed to parse the report of pod %s: %w", pod.Name, err)
		}
		return report, nil
	}
	return nil, nil
}
