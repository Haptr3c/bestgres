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
	cluster.Spec.Backup = &bestgresv1.BackupSpec{}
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
	c, _ := newFakeClient(t, cluster, sharded,
		backup("old", bestgresv1.BackupFailed, 1000), backup("good", bestgresv1.BackupCompleted, 2000), backup("bad", bestgresv1.BackupFailed, 3000))
	collector := &ClusterCollector{Client: c, Namespace: testNamespace}

	expected := `
# HELP bestgres_cluster_last_backup_failed Whether the latest finished backup failed
# TYPE bestgres_cluster_last_backup_failed gauge
bestgres_cluster_last_backup_failed{bgcluster="db"} 1
# HELP bestgres_cluster_last_backup_time_seconds When the newest backup completed, as Unix time
# TYPE bestgres_cluster_last_backup_time_seconds gauge
bestgres_cluster_last_backup_time_seconds{bgcluster="db"} 2000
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
# HELP bestgres_cluster_wal_archiving Whether WAL reaches the backup repository. Only for clusters with backups.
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
		"bestgres_cluster_last_backup_failed", "bestgres_cluster_last_backup_time_seconds", "bestgres_cluster_wal_archiving",
		"bestgres_sharded_cluster_rebalance_failed", "bestgres_sharded_cluster_shards"); err != nil {
		t.Error(err)
	}
	if problems, err := testutil.CollectAndLint(collector); err != nil || len(problems) > 0 {
		t.Errorf("metric names: %v %v", problems, err)
	}
}
