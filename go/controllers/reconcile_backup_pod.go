package controllers

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	corev1 "k8s.io/api/core/v1"
)

const pgbackrestVolume = "pgbackrest"

func usesPgbackrest(bgCluster *bestgresv1.BGCluster) bool {
	return bgCluster.Spec.Backup != nil || bgCluster.Spec.Restore != nil
}

func backupVolumes(bgCluster *bestgresv1.BGCluster) []corev1.Volume {
	if !usesPgbackrest(bgCluster) {
		return nil
	}
	// The database may run as any user, so the files are readable by all users in the pod.
	mode := int32(0444)
	return []corev1.Volume{{
		Name: pgbackrestVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  pgbackrest.SecretName(bgCluster.Name),
			DefaultMode: &mode,
		}},
	}}
}

func backupVolumeMounts(bgCluster *bestgresv1.BGCluster) []corev1.VolumeMount {
	if !usesPgbackrest(bgCluster) {
		return nil
	}
	return []corev1.VolumeMount{{Name: pgbackrestVolume, MountPath: pgbackrest.ConfigDir, ReadOnly: true}}
}

// addBackupConfiguration adds archiving and restore settings to the Patroni configuration.
func addBackupConfiguration(config map[string]interface{}, bgCluster *bestgresv1.BGCluster) {
	if bgCluster.Spec.Backup != nil {
		postgresql := section(config, "postgresql")
		parameters := section(postgresql, "parameters")
		parameters["archive_mode"] = "on"
		parameters["archive_command"] = pgbackrest.ArchivePushCommand()
		// Bounds how much an idle cluster can lose
		parameters["archive_timeout"] = "60s"
		section(postgresql, "recovery_conf")["restore_command"] = pgbackrest.ArchiveGetCommand()
	}

	if bgCluster.Spec.Restore != nil {
		_, sharded := citusGroup(bgCluster)
		bootstrap := section(config, "bootstrap")
		bootstrap["method"] = "pgbackrest_restore"
		bootstrap["pgbackrest_restore"] = map[string]interface{}{
			"command":                     pgbackrest.RestoreCommand(bgCluster.Spec.Restore, sharded),
			"no_params":                   true,
			"keep_existing_recovery_conf": true,
		}
	}
}

// section returns a nested part of the configuration, adding it if it is missing.
func section(config map[string]interface{}, name string) map[string]interface{} {
	if existing, ok := config[name].(map[string]interface{}); ok {
		return existing
	}
	added := map[string]interface{}{}
	config[name] = added
	return added
}
