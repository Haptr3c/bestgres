package controllers

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/audit"

	corev1 "k8s.io/api/core/v1"
)

func auditEnv(bgCluster *bestgresv1.BGCluster) []corev1.EnvVar {
	if bgCluster.Spec.Audit == nil {
		return nil
	}
	return []corev1.EnvVar{{Name: audit.EnvVar, Value: audit.Env(bgCluster.Spec.Audit)}}
}
