package controllers

import (
	"context"
	"fmt"
	"time"

	bestgresv1 "bestgres/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	dataVolume = "pgdata"
	// volumeRetryInterval is how often growing a volume is tried again after Kubernetes refused it
	volumeRetryInterval = 30 * time.Second
)

// reconcileVolumes grows the data volumes when persistentVolumeSize was raised. The storage driver
// does the rest while the database keeps running. It returns a problem that the user has to solve.
func (r *BGClusterReconciler) reconcileVolumes(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	logger := ctrl.LoggerFrom(ctx)
	wanted, err := resource.ParseQuantity(bgCluster.Spec.VolumeSpec.PersistentVolumeSize)
	if err != nil {
		return fmt.Sprintf("persistentVolumeSize %q is not a size", bgCluster.Spec.VolumeSpec.PersistentVolumeSize), nil
	}

	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, claims, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return "", err
	}
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.Name != dataClaimName(bgCluster, claim.Name) || claim.DeletionTimestamp != nil || claim.Status.Phase != corev1.ClaimBound {
			continue
		}
		size := claim.Spec.Resources.Requests[corev1.ResourceStorage]
		switch size.Cmp(wanted) {
		case 1:
			return fmt.Sprintf("volumes cannot shrink from %s to %s", size.String(), wanted.String()), nil
		case 0:
			continue
		}
		original := claim.DeepCopy()
		claim.Spec.Resources.Requests[corev1.ResourceStorage] = wanted
		logger.Info("Growing volume", "PersistentVolumeClaim.Name", claim.Name, "From", size.String(), "To", wanted.String())
		if err := r.Patch(ctx, claim, client.MergeFrom(original)); errors.IsForbidden(err) || errors.IsInvalid(err) {
			return fmt.Sprintf("cannot grow volume %s: %v", claim.Name, err), nil
		} else if err != nil {
			return "", err
		}
	}

	return "", r.replaceStatefulSet(ctx, bgCluster, wanted)
}

// replaceStatefulSet deletes a StatefulSet if it differs in a field that cannot be changed, and
// leaves its pods running. The new one takes them over. New instances get their volume from the claim
// template, and version 0.1.0 started the pods one after the other.
func (r *BGClusterReconciler) replaceStatefulSet(ctx context.Context, bgCluster *bestgresv1.BGCluster, volumeSize resource.Quantity) error {
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	outdated := sts.Spec.PodManagementPolicy != appsv1.ParallelPodManagement
	for _, template := range sts.Spec.VolumeClaimTemplates {
		size := template.Spec.Resources.Requests[corev1.ResourceStorage]
		outdated = outdated || template.Name == dataVolume && size.Cmp(volumeSize) < 0
	}
	if !outdated || sts.DeletionTimestamp != nil || !metav1.IsControlledBy(sts, bgCluster) {
		return nil
	}
	ctrl.LoggerFrom(ctx).Info("Replacing the StatefulSet to change fields that are immutable")
	return client.IgnoreNotFound(r.Delete(ctx, sts,
		client.PropagationPolicy(metav1.DeletePropagationOrphan), client.Preconditions{UID: &sts.UID}))
}

// dataClaimName returns name if it is a data volume of the cluster, and something else if it is not
func dataClaimName(bgCluster *bestgresv1.BGCluster, name string) string {
	ordinal := 0
	if _, err := fmt.Sscanf(name, dataVolume+"-"+bgCluster.Name+"-%d", &ordinal); err != nil {
		return ""
	}
	return fmt.Sprintf("%s-%s-%d", dataVolume, bgCluster.Name, ordinal)
}
