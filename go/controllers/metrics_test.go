package controllers

import (
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestClusterMetrics(t *testing.T) {
	cluster := newCluster("db", 2)
	cluster.Spec.Backup = &bestgresv1.BackupSpec{Snapshots: &bestgresv1.SnapshotSettings{Keep: 3}}
	cluster.Status = bestgresv1.BGClusterStatus{
		Phase: bestgresv1.ClusterDegraded, ReadyInstances: 1, Backup: &bestgresv1.ClusterBackupStatus{Archiving: true},
	}
	backup := func(name string, phase bestgresv1.BackupPhase, at int64) *bestgresv1.BGBackup {
		moment := metav1.NewTime(time.Unix(at, 0))
		return &bestgresv1.BGBackup{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec:       bestgresv1.BGBackupSpec{BGCluster: "db"},
			Status:     bestgresv1.BGBackupStatus{Phase: phase, StartTime: &moment, CompletionTime: &moment},
		}
	}
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace},
		Status: bestgresv1.BGShardedClusterStatus{
			Status:    shardedClusterReady,
			Shards:    []bestgresv1.ShardStatus{{Name: "sh-worker-0", Placements: 32}},
			Rebalance: &bestgresv1.RebalanceStatus{State: "failed"},
		},
	}
	snapshot := func(name string, phase bestgresv1.BackupPhase, at int64) *bestgresv1.BGBackup {
		b := backup(name, phase, at)
		b.Spec.Type = bestgresv1.BackupSnapshot
		return b
	}
	c, _ := newFakeClient(t, cluster, sharded, snapshot("good-snapshot", bestgresv1.BackupCompleted, 5000), snapshot("bad-snapshot", bestgresv1.BackupFailed, 4000),
		backup("old", bestgresv1.BackupFailed, 1000), backup("good", bestgresv1.BackupCompleted, 2000), backup("bad", bestgresv1.BackupFailed, 3000))
	collector := &ClusterCollector{Client: c, Namespace: testNamespace}

	expected := `
# HELP bestgres_cluster_last_backup_failed Whether the latest finished backup failed
# TYPE bestgres_cluster_last_backup_failed gauge
bestgres_cluster_last_backup_failed{bgcluster="db"} 1
# HELP bestgres_cluster_last_backup_time_seconds When the newest backup completed, as Unix time
# TYPE bestgres_cluster_last_backup_time_seconds gauge
bestgres_cluster_last_backup_time_seconds{bgcluster="db"} 2000
# HELP bestgres_cluster_last_snapshot_failed Whether the latest finished volume snapshot failed. Only for clusters with spec.backup.snapshots.
# TYPE bestgres_cluster_last_snapshot_failed gauge
bestgres_cluster_last_snapshot_failed{bgcluster="db"} 0
# HELP bestgres_cluster_last_snapshot_time_seconds When the newest volume snapshot that can be restored was completed, as Unix time
# TYPE bestgres_cluster_last_snapshot_time_seconds gauge
bestgres_cluster_last_snapshot_time_seconds{bgcluster="db"} 5000
# HELP bestgres_cluster_phase 1 for the current phase of a BGCluster
# TYPE bestgres_cluster_phase gauge
bestgres_cluster_phase{bgcluster="db",phase="Creating"} 0
bestgres_cluster_phase{bgcluster="db",phase="Degraded"} 1
bestgres_cluster_phase{bgcluster="db",phase="Error"} 0
bestgres_cluster_phase{bgcluster="db",phase="Ready"} 0
bestgres_cluster_phase{bgcluster="db",phase="Stopped"} 0
bestgres_cluster_phase{bgcluster="db",phase="Unavailable"} 0
bestgres_cluster_phase{bgcluster="db",phase="Updating"} 0
bestgres_cluster_phase{bgcluster="db",phase="Upgrading"} 0
# HELP bestgres_cluster_restorable Whether the repository holds a backup to restore from. Only once a backup completed.
# TYPE bestgres_cluster_restorable gauge
bestgres_cluster_restorable{bgcluster="db"} 0
# HELP bestgres_cluster_wal_archiving Whether WAL reaches the backup repository. Only for clusters that make backups.
# TYPE bestgres_cluster_wal_archiving gauge
bestgres_cluster_wal_archiving{bgcluster="db"} 1
# HELP bestgres_sharded_cluster_rebalance_failed Whether the latest move of shards between workers failed
# TYPE bestgres_sharded_cluster_rebalance_failed gauge
bestgres_sharded_cluster_rebalance_failed{bgshardedcluster="sh"} 1
# HELP bestgres_sharded_cluster_shards Table shards on a worker
# TYPE bestgres_sharded_cluster_shards gauge
bestgres_sharded_cluster_shards{bgcluster="sh-worker-0",bgshardedcluster="sh"} 32
`
	if err := testutil.CollectAndCompare(collector, strings.NewReader(expected), "bestgres_cluster_phase",
		"bestgres_cluster_last_backup_failed", "bestgres_cluster_last_backup_time_seconds",
		"bestgres_cluster_last_snapshot_failed", "bestgres_cluster_last_snapshot_time_seconds", "bestgres_cluster_wal_archiving", "bestgres_cluster_restorable",
		"bestgres_sharded_cluster_rebalance_failed", "bestgres_sharded_cluster_shards"); err != nil {
		t.Error(err)
	}
	if problems, err := testutil.CollectAndLint(collector); err != nil || len(problems) > 0 {
		t.Errorf("metric names: %v %v", problems, err)
	}
}

func TestStandbyMetrics(t *testing.T) {
	standby := func(name string, status *bestgresv1.StandbyStatus) *bestgresv1.BGCluster {
		cluster := newCluster(name, 1)
		cluster.Spec.Backup, cluster.Spec.Standby, cluster.Status.Standby = &bestgresv1.BackupSpec{}, &bestgresv1.StandbySpec{}, status
		return cluster
	}
	reached := metav1.NewTime(time.Unix(1000, 0))
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace},
		Spec:       bestgresv1.BGShardedClusterSpec{Standby: &bestgresv1.ShardedStandbySpec{}},
		Status:     bestgresv1.BGShardedClusterStatus{Standby: &bestgresv1.ShardedStandbyStatus{RestorePointTime: &reached}},
	}
	c, _ := newFakeClient(t, sharded, standby("new", nil),
		standby("stuck", &bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyFollowing, Message: "cannot read the repository"}),
		standby("promoting", &bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyPromoting, Message: "waits for replicas"}),
		standby("promoted", &bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyPromoted, Message: "promoted with force"}))

	expected := `
# HELP bestgres_cluster_standby Whether the cluster follows another one and does not accept writes
# TYPE bestgres_cluster_standby gauge
bestgres_cluster_standby{bgcluster="new"} 1
bestgres_cluster_standby{bgcluster="promoted"} 0
bestgres_cluster_standby{bgcluster="promoting"} 1
bestgres_cluster_standby{bgcluster="stuck"} 1
# HELP bestgres_cluster_standby_problem Whether a standby cannot follow its source. Only for standbys.
# TYPE bestgres_cluster_standby_problem gauge
bestgres_cluster_standby_problem{bgcluster="new"} 0
bestgres_cluster_standby_problem{bgcluster="promoting"} 0
bestgres_cluster_standby_problem{bgcluster="stuck"} 1
# HELP bestgres_cluster_wal_archiving Whether WAL reaches the backup repository. Only for clusters that make backups.
# TYPE bestgres_cluster_wal_archiving gauge
bestgres_cluster_wal_archiving{bgcluster="promoted"} 0
# HELP bestgres_sharded_cluster_standby_restore_point_time_seconds Everything the source committed before this Unix time is in the standby
# TYPE bestgres_sharded_cluster_standby_restore_point_time_seconds gauge
bestgres_sharded_cluster_standby_restore_point_time_seconds{bgshardedcluster="sh"} 1000
`
	if err := testutil.CollectAndCompare(&ClusterCollector{Client: c, Namespace: testNamespace}, strings.NewReader(expected),
		"bestgres_cluster_standby", "bestgres_cluster_standby_problem", "bestgres_cluster_wal_archiving",
		"bestgres_sharded_cluster_standby_restore_point_time_seconds"); err != nil {
		t.Error(err)
	}
}
