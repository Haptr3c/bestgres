package controllers

import (
	"context"
	"path"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// extensionVolumes mounts the extension images. Kubernetes pulls them like container images.
func extensionVolumes(bgCluster *bestgresv1.BGCluster) []corev1.Volume {
	volumes := []corev1.Volume{}
	for _, extension := range bgCluster.Spec.Extensions {
		volumes = append(volumes, corev1.Volume{
			Name: extensions.VolumeName(extension.Name),
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
				Reference:  extension.Image,
				PullPolicy: extension.ImagePullPolicy,
			}},
		})
	}
	return volumes
}

func extensionVolumeMounts(bgCluster *bestgresv1.BGCluster) []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{}
	for _, extension := range bgCluster.Spec.Extensions {
		mounts = append(mounts, corev1.VolumeMount{
			Name:      extensions.VolumeName(extension.Name),
			MountPath: path.Join(extensions.MountDir, extension.Name),
			ReadOnly:  true,
		})
	}
	return mounts
}

func extensionEnv(bgCluster *bestgresv1.BGCluster) []corev1.EnvVar {
	if len(bgCluster.Spec.Extensions) == 0 {
		return nil
	}
	// Encoding plain strings cannot fail
	value, _ := extensions.Env(bgCluster.Spec.Extensions)
	return []corev1.EnvVar{{Name: extensions.EnvVar, Value: value}}
}

// replaceStuckPods deletes outdated pods that never started, for example because of a typo in the
// name of an image. A StatefulSet waits for such a pod forever, even when the mistake is corrected.
func (r *BGClusterReconciler) replaceStuckPods(ctx context.Context, sts *appsv1.StatefulSet, pods []corev1.Pod) error {
	if sts.Status.ObservedGeneration != sts.Generation || sts.Status.UpdateRevision == "" {
		return nil
	}
	for i := range pods {
		pod := &pods[i]
		revision := pod.Labels[appsv1.ControllerRevisionHashLabelKey]
		if revision == "" || revision == sts.Status.UpdateRevision || pod.DeletionTimestamp != nil || hasStarted(pod) {
			continue
		}
		ctrl.LoggerFrom(ctx).Info("Replacing outdated pod that never started", "Pod.Name", pod.Name)
		err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// hasStarted tells whether the database container ever ran, so whether there can be a database
func hasStarted(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodPending {
		return true
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.State.Waiting == nil || status.LastTerminationState.Terminated != nil || status.RestartCount > 0 {
			return true
		}
	}
	return false
}
