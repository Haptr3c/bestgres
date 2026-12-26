package controllers

import (
	"context"
	"fmt"
	"reflect"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// A PodDisruptionBudget keeps kubectl drain, node upgrades and autoscalers from stopping more than one
// instance at a time. Kubernetes only looks at whether pods are ready, and that is not enough for a
// database: a replica that has just started is ready, but may not take over before it is in sync. So the
// operator changes the budget along with the state of the cluster:
//
//   - all instances are ready and in sync: one of them may be stopped, also the primary
//   - otherwise: none
//
// It also holds the budget while it stops an instance itself, because deleting a pod does not ask the
// budget. Kubernetes refuses evictions until it has seen a changed budget, so there is no gap.
//
// A single instance has no budget. It would block every drain forever.

// reconcileDisruptionBudget allows or forbids evictions. held tells whether they are forbidden, and the
// operator has to look again.
func (r *BGClusterReconciler) reconcileDisruptionBudget(ctx context.Context, bgCluster *bestgresv1.BGCluster, rollout rolloutStep) (held bool, err error) {
	instances, scaling, err := r.budgetInstances(ctx, bgCluster)
	if err != nil {
		return false, err
	}
	if instances < 2 {
		return false, r.deleteOwned(ctx, bgCluster, &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: bgCluster.Name, Namespace: bgCluster.Namespace}})
	}
	allowed := false
	if !scaling && !majorUpgradeRunning(bgCluster) && rollout.replace == nil && rollout.switchover == nil {
		if allowed, err = r.evictionAllowed(ctx, bgCluster, int(instances)); err != nil {
			return false, err
		}
	}
	minAvailable := instances
	if allowed {
		minAvailable--
	}
	_, err = r.setDisruptionBudget(ctx, bgCluster, minAvailable)
	return !allowed, err
}

// holdDisruptionBudget forbids evictions before the operator stops an instance. If that changed
// something, an instance may have been evicted just before, so the caller has to look at the pods again.
func (r *BGClusterReconciler) holdDisruptionBudget(ctx context.Context, bgCluster *bestgresv1.BGCluster) (changed bool, err error) {
	instances, _, err := r.budgetInstances(ctx, bgCluster)
	if err != nil || instances < 2 {
		return false, err
	}
	return r.setDisruptionBudget(ctx, bgCluster, instances)
}

// budgetInstances is the number of instances that the budget protects. While the number changes, it is
// the higher one.
func (r *BGClusterReconciler) budgetInstances(ctx context.Context, bgCluster *bestgresv1.BGCluster) (instances int32, scaling bool, err error) {
	wanted := wantedInstances(bgCluster)
	if majorUpgradeRunning(bgCluster) {
		wanted = bgCluster.Spec.Instances // all of them stop and come back
	}
	sts := &appsv1.StatefulSet{}
	if err := r.uncached().Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); err != nil {
		return wanted, true, client.IgnoreNotFound(err)
	}
	current := ptr.Deref(sts.Spec.Replicas, 1)
	return max(wanted, current), wanted != current, nil
}

// evictionAllowed tells whether the cluster can do without any one of its instances
func (r *BGClusterReconciler) evictionAllowed(ctx context.Context, bgCluster *bestgresv1.BGCluster, instances int) (bool, error) {
	list := &corev1.PodList{}
	if err := r.uncached().List(ctx, list, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return false, err
	}
	pods, primary, ready := list.Items, "", 0
	for i := range pods {
		if !podStarted(&pods[i]) {
			// It counts as unavailable, so the others are safe. Only the pod itself can be evicted, which a
			// drain needs if it can never start on its node.
			return true, nil
		}
		if isPodReady(&pods[i]) {
			ready++
		}
		if pods[i].Labels[roleLabel] == primaryRole {
			primary = pods[i].Name
		}
	}
	if primary == "" || ready != instances || len(pods) != instances {
		return false, nil
	}
	behind, err := r.memberNotInSync(ctx, bgCluster, primary)
	return behind == "", err
}

// setDisruptionBudget reads from the API server, because an old budget in the cache could look as if
// evictions were already forbidden
func (r *BGClusterReconciler) setDisruptionBudget(ctx context.Context, bgCluster *bestgresv1.BGCluster, minAvailable int32) (changed bool, err error) {
	budget := &policyv1.PodDisruptionBudget{}
	err = r.uncached().Get(ctx, client.ObjectKeyFromObject(bgCluster), budget)
	exists := err == nil
	if err != nil && !errors.IsNotFound(err) {
		return false, err
	}
	if exists && !metav1.IsControlledBy(budget, bgCluster) {
		return false, fmt.Errorf("PodDisruptionBudget %s already exists and does not belong to this cluster", budget.Name)
	}
	// The number and not maxUnavailable, which does not work while the StatefulSet is being replaced
	spec := policyv1.PodDisruptionBudgetSpec{
		MinAvailable: ptr.To(intstr.FromInt32(minAvailable)),
		Selector:     &metav1.LabelSelector{MatchLabels: labelsForBGCluster(bgCluster)},
	}
	if exists && reflect.DeepEqual(budget.Spec, spec) {
		return false, nil
	}
	budget.Name, budget.Namespace, budget.Labels, budget.Spec = bgCluster.Name, bgCluster.Namespace, labelsForBGCluster(bgCluster), spec
	if exists {
		return true, r.Update(ctx, budget)
	}
	if err := ctrl.SetControllerReference(bgCluster, budget, r.Scheme); err != nil {
		return false, err
	}
	return true, r.Create(ctx, budget)
}

// reconcilePoolerBudget lets one pooler go at a time. They have no state, so readiness says enough. One
// that does not work may always go.
func (r *BGClusterReconciler) reconcilePoolerBudget(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	budget := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: pgbouncer.Name(bgCluster.Name), Namespace: bgCluster.Namespace}}
	if bgCluster.Spec.Pooler == nil || bgCluster.Spec.Pooler.Instances < 2 {
		return r.deleteOwned(ctx, bgCluster, budget)
	}
	return r.apply(ctx, bgCluster, budget, func() {
		budget.Labels = poolerLabels(bgCluster)
		budget.Spec = policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable:             ptr.To(intstr.FromInt32(1)),
			Selector:                   &metav1.LabelSelector{MatchLabels: poolerLabels(bgCluster)},
			UnhealthyPodEvictionPolicy: ptr.To(policyv1.AlwaysAllow),
		}
	})
}

// synchronousReplicasChanged lets through the changes of Patroni's record of who may take over
var synchronousReplicasChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, after := e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()
		return before["leader"] != after["leader"] || before["sync_standby"] != after["sync_standby"]
	},
}

// clusterOfPatroniSync maps that record, a ConfigMap, to its BGCluster
func (r *BGClusterReconciler) clusterOfPatroniSync(ctx context.Context, object client.Object) []ctrl.Request {
	clusters := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, clusters, client.InNamespace(object.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Unable to list clusters for a change of the synchronous replicas")
		return nil
	}
	for i := range clusters.Items {
		if patroniObjectPrefix(&clusters.Items[i])+"-sync" == object.GetName() {
			return []ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(&clusters.Items[i])}}
		}
	}
	return nil
}
