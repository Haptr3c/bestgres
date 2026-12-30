package controllers

import (
	"context"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

func operatorDesc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("bestgres_"+name, help, labels, nil)
}

var (
	clusterPhaseDesc     = operatorDesc("cluster_phase", "1 for the current phase of a BGCluster", "bgcluster", "phase")
	clusterInstancesDesc = operatorDesc("cluster_instances", "Wanted instances", "bgcluster")
	clusterReadyDesc     = operatorDesc("cluster_ready_instances", "Ready instances", "bgcluster")
	clusterAvailableDesc = operatorDesc("cluster_available", "Whether the database accepts writes", "bgcluster")
	standbyDesc          = operatorDesc("cluster_standby", "Whether the cluster follows another one and does not accept writes", "bgcluster")
	standbyProblemDesc   = operatorDesc("cluster_standby_problem", "Whether a standby cannot follow its source. Only for standbys.", "bgcluster")
	archivingDesc        = operatorDesc("cluster_wal_archiving", "Whether WAL reaches the backup repository. Only for clusters that make backups.", "bgcluster")
	backupTimeDesc       = operatorDesc("cluster_last_backup_time_seconds", "When the newest backup completed, as Unix time", "bgcluster")
	backupFailedDesc     = operatorDesc("cluster_last_backup_failed", "Whether the latest finished backup failed", "bgcluster")
	snapshotTimeDesc     = operatorDesc("cluster_last_snapshot_time_seconds", "When the newest volume snapshot that can be restored was completed, as Unix time", "bgcluster")
	snapshotFailedDesc   = operatorDesc("cluster_last_snapshot_failed", "Whether the latest finished volume snapshot failed. Only for clusters with spec.backup.snapshots.", "bgcluster")
	restorableDesc       = operatorDesc("cluster_restorable", "Whether the repository holds a backup to restore from. Only once a backup completed.", "bgcluster")
	certificateStartDesc = operatorDesc("cluster_certificate_start_time_seconds", "From when the server certificate is valid, as Unix time", "bgcluster", "server")
	certificateEndDesc   = operatorDesc("cluster_certificate_end_time_seconds", "Until when the server certificate is valid, as Unix time", "bgcluster", "server")
	backupLockedDesc     = operatorDesc("cluster_backup_locked", "Whether Object Lock protects the backups as asked. Only with spec.backup.objectLock, once there is a backup.", "bgcluster")
	drillDescs           = newDrillDescs("cluster", "bgcluster")

	shardedReadyDesc     = operatorDesc("sharded_cluster_ready", "Whether all members are ready and no shard waits to be moved", "bgshardedcluster")
	shardedAvailableDesc = operatorDesc("sharded_cluster_available", "Whether the coordinator and all workers accept writes", "bgshardedcluster")
	shardedShardsDesc    = operatorDesc("sharded_cluster_shards", "Table shards on a worker", "bgshardedcluster", "bgcluster")
	rebalanceFailedDesc  = operatorDesc("sharded_cluster_rebalance_failed", "Whether the latest move of shards between workers failed", "bgshardedcluster")
	shardedDrillDescs    = newDrillDescs("sharded_cluster", "bgshardedcluster")
	restorePointTimeDesc = operatorDesc("sharded_cluster_standby_restore_point_time_seconds",
		"Everything the source committed before this Unix time is in the standby", "bgshardedcluster")
)

// drillMetricDescs are about the restore drills of one kind of cluster
type drillMetricDescs struct{ success, duration, failed, overdue *prometheus.Desc }

func newDrillDescs(prefix, label string) drillMetricDescs {
	return drillMetricDescs{
		success:  operatorDesc(prefix+"_restore_drill_last_success_time_seconds", "When a restore drill last succeeded, as Unix time", label),
		duration: operatorDesc(prefix+"_restore_drill_restore_duration_seconds", "How long the restore took in the latest successful drill", label),
		failed:   operatorDesc(prefix+"_restore_drill_failed", "Whether the latest finished restore drill failed", label),
		overdue:  operatorDesc(prefix+"_restore_drill_overdue", "Whether restore drills are scheduled, but none succeeded for more than one interval", label),
	}
}

// ClusterCollector turns the resources in the operator's cache into metrics
type ClusterCollector struct {
	Client    client.Client
	Namespace string
}

func (c *ClusterCollector) Describe(descs chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{
		clusterPhaseDesc, clusterInstancesDesc, clusterReadyDesc, clusterAvailableDesc, standbyDesc, standbyProblemDesc, archivingDesc, backupTimeDesc, backupFailedDesc, snapshotTimeDesc, snapshotFailedDesc, restorableDesc, backupLockedDesc,
		certificateStartDesc, certificateEndDesc,
		shardedReadyDesc, shardedAvailableDesc, shardedShardsDesc, rebalanceFailedDesc, restorePointTimeDesc,
		drillDescs.success, drillDescs.duration, drillDescs.failed, drillDescs.overdue,
		shardedDrillDescs.success, shardedDrillDescs.duration, shardedDrillDescs.failed, shardedDrillDescs.overdue,
	} {
		descs <- desc
	}
}

func (c *ClusterCollector) Collect(metrics chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.collect(ctx, metrics); err != nil {
		log.Log.WithName("metrics").Error(err, "Failed to read the clusters")
		metrics <- prometheus.NewInvalidMetric(clusterPhaseDesc, err)
	}
}

func (c *ClusterCollector) collect(ctx context.Context, metrics chan<- prometheus.Metric) error {
	send := func(desc *prometheus.Desc, value float64, labels ...string) {
		metrics <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	sendDrills := func(descs drillMetricDescs, source *drillSource) {
		summary := *source.summary
		if source.schedule == nil && summary == nil {
			return
		}
		if summary != nil && summary.LastSuccessTime != nil {
			send(descs.success, float64(summary.LastSuccessTime.Unix()), source.GetName())
			send(descs.duration, float64(summary.RestoreSeconds), source.GetName())
		}
		send(descs.failed, boolValue(summary != nil && summary.Result == bestgresv1.RestoreDrillFailed), source.GetName())
		send(descs.overdue, boolValue(drillOverdue(source, time.Now())), source.GetName())
	}
	clusters := &bestgresv1.BGClusterList{}
	if err := c.Client.List(ctx, clusters, client.InNamespace(c.Namespace)); err != nil {
		return err
	}
	backups := &bestgresv1.BGBackupList{}
	if err := c.Client.List(ctx, backups, client.InNamespace(c.Namespace)); err != nil {
		return err
	}
	shardedClusters := &bestgresv1.BGShardedClusterList{}
	if err := c.Client.List(ctx, shardedClusters, client.InNamespace(c.Namespace)); err != nil {
		return err
	}

	for i := range clusters.Items {
		cluster := &clusters.Items[i]
		if isRestoreDrill(cluster) {
			continue // The BGRestoreDrill reports what goes wrong
		}
		sendDrills(drillDescs, clusterDrillSource(cluster))
		for _, phase := range bestgresv1.ClusterPhases {
			send(clusterPhaseDesc, boolValue(cluster.Status.Phase == phase), cluster.Name, string(phase))
		}
		send(clusterInstancesDesc, float64(cluster.Spec.Instances), cluster.Name)
		send(clusterReadyDesc, float64(cluster.Status.ReadyInstances), cluster.Name)
		send(clusterAvailableDesc, boolValue(meta.IsStatusConditionTrue(cluster.Status.Conditions, bestgresv1.ConditionAvailable)), cluster.Name)

		for _, server := range tlsServers(cluster) {
			secret := &corev1.Secret{}
			err := c.Client.Get(ctx, client.ObjectKey{Name: servedSecretName(server.name), Namespace: cluster.Namespace}, secret)
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			// Without a certificate, the status says why
			if from, to, err := certs.Validity(secret.Data[certs.CertificateKey]); err == nil {
				kind := "pooler"
				if server.database {
					kind = "database"
				}
				send(certificateStartDesc, float64(from.Unix()), cluster.Name, kind)
				send(certificateEndDesc, float64(to.Unix()), cluster.Name, kind)
			}
		}

		standby := cluster.Status.Standby
		following := cluster.Spec.Standby != nil && (standby == nil || standby.Phase != bestgresv1.StandbyPromoted)
		send(standbyDesc, boolValue(following), cluster.Name)
		if following {
			// While it is promoted, the message says what that waits for
			send(standbyProblemDesc, boolValue(standby != nil && standby.Message != "" && standby.Phase != bestgresv1.StandbyPromoting), cluster.Name)
		}

		// A standby starts its own backups when it is promoted
		if cluster.Spec.Backup == nil || following {
			continue
		}
		send(archivingDesc, boolValue(cluster.Status.Backup != nil && cluster.Status.Backup.Archiving), cluster.Name)
		newest, failed := lastBackup(cluster, backups.Items, false)
		if !newest.IsZero() {
			send(backupTimeDesc, float64(newest.Unix()), cluster.Name)
			send(restorableDesc, boolValue(cluster.Status.Backup != nil && cluster.Status.Backup.EarliestRestoreTime != nil), cluster.Name)
		}
		send(backupFailedDesc, boolValue(failed), cluster.Name)
		if cluster.Spec.Backup.Snapshots != nil {
			newest, failed := lastBackup(cluster, backups.Items, true)
			if !newest.IsZero() {
				send(snapshotTimeDesc, float64(newest.Unix()), cluster.Name)
			}
			send(snapshotFailedDesc, boolValue(failed), cluster.Name)
		}
		if status := cluster.Status.Backup; cluster.Spec.Backup.ObjectLock != nil && status != nil && status.ObjectLock != nil {
			send(backupLockedDesc, boolValue(status.ObjectLock.Locked), cluster.Name)
		}
	}

	for i := range shardedClusters.Items {
		sharded := &shardedClusters.Items[i]
		if isRestoreDrill(sharded) {
			continue
		}
		sendDrills(shardedDrillDescs, shardedDrillSource(sharded))
		send(shardedReadyDesc, boolValue(sharded.Status.Status == shardedClusterReady), sharded.Name)
		send(shardedAvailableDesc, boolValue(meta.IsStatusConditionTrue(sharded.Status.Conditions, bestgresv1.ConditionAvailable)), sharded.Name)
		send(rebalanceFailedDesc, boolValue(sharded.Status.Rebalance != nil && sharded.Status.Rebalance.State == "failed"), sharded.Name)
		if standby := sharded.Status.Standby; followsShardedSource(sharded) && standby != nil && standby.RestorePointTime != nil {
			send(restorePointTimeDesc, float64(standby.RestorePointTime.Unix()), sharded.Name)
		}
		for _, shard := range sharded.Status.Shards {
			send(shardedShardsDesc, float64(shard.Placements), sharded.Name, shard.Name)
		}
	}
	return nil
}

// lastBackup returns when the newest backup completed, and whether a later one failed. It looks either at
// snapshots or at the other backups.
func lastBackup(cluster *bestgresv1.BGCluster, backups []bestgresv1.BGBackup, snapshots bool) (completed time.Time, failed bool) {
	var failure time.Time
	for i := range backups {
		backup := &backups[i]
		if (backup.Spec.Type == bestgresv1.BackupSnapshot) != snapshots || !backup.BelongsTo(cluster) || backup.Status.StartTime == nil {
			continue
		}
		switch backup.Status.Phase {
		case bestgresv1.BackupCompleted:
			if at := backup.Status.CompletionTime; at != nil && at.After(completed) {
				completed = at.Time
			}
		case bestgresv1.BackupFailed:
			if at := backup.Status.StartTime; at.After(failure) {
				failure = at.Time
			}
		}
	}
	return completed, failure.After(completed)
}

func boolValue(value bool) float64 {
	if value {
		return 1
	}
	return 0
}
