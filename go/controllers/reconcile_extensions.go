package controllers

import (
	"fmt"
	"strings"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"

	corev1 "k8s.io/api/core/v1"
)

func extensionVolumes(bgCluster *bestgresv1.BGCluster) []corev1.Volume {
	volumes, _ := extensions.Mounts(runningExtensions(bgCluster), extensions.MountDir)
	return volumes
}

func extensionVolumeMounts(bgCluster *bestgresv1.BGCluster) []corev1.VolumeMount {
	_, mounts := extensions.Mounts(runningExtensions(bgCluster), extensions.MountDir)
	return mounts
}

func extensionEnv(bgCluster *bestgresv1.BGCluster) []corev1.EnvVar {
	if len(runningExtensions(bgCluster)) == 0 {
		return nil
	}
	// Encoding plain strings cannot fail
	value, _ := extensions.Env(runningExtensions(bgCluster))
	return []corev1.EnvVar{{Name: extensions.EnvVar, Value: value}}
}

// runningExtensions are the extension images of the pods. They change together with the database image,
// because an extension only works with the major version that it was built for.
func runningExtensions(bgCluster *bestgresv1.BGCluster) []bestgresv1.ExtensionSpec {
	if upgrade := bgCluster.Status.Upgrade; upgrade != nil && (upgradeRunning(bgCluster) || bgCluster.Status.Image != wantedImage(bgCluster.Spec.Image)) {
		return upgrade.RunningExtensions
	}
	return bgCluster.Spec.Extensions
}

// extensionProblem returns why the extensions cannot follow to another major version
func extensionProblem(running, wanted []bestgresv1.ExtensionSpec, major int) string {
	images := map[string]string{}
	for _, extension := range wanted {
		images[extension.Name] = extension.Image
	}
	problems := []string{}
	for _, extension := range running {
		switch image, found := images[extension.Name]; {
		case !found:
			problems = append(problems, fmt.Sprintf("spec.extensions no longer has %s. If nothing needs it, drop it from the database and remove the entry before the upgrade", extension.Name))
		case image == extension.Image:
			problems = append(problems, fmt.Sprintf("the extension %s needs an image for PostgreSQL %d. Change spec.extensions and spec.image together", extension.Name, major))
		}
	}
	return strings.Join(problems, ". ")
}
