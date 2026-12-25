package controllers

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"

	corev1 "k8s.io/api/core/v1"
)

func extensionVolumes(bgCluster *bestgresv1.BGCluster) []corev1.Volume {
	volumes, _ := extensions.Mounts(bgCluster.Spec.Extensions, extensions.MountDir)
	return volumes
}

func extensionVolumeMounts(bgCluster *bestgresv1.BGCluster) []corev1.VolumeMount {
	_, mounts := extensions.Mounts(bgCluster.Spec.Extensions, extensions.MountDir)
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
