package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

const testStats = `{"inRecovery": false, "startTime": 1700000000.5, "maxConnections": 100, "walBytes": 5000,
  "replayLag": null, "oldestTransaction": 12.5, "waitingForLocks": 1, "archived": 7, "archiveFailures": 2,
  "connections": [{"database": "app", "state": "idle", "count": 3}],
  "databases": [{"name": "app", "transactionAge": 900, "commits": 10, "rollbacks": 1, "rowsInserted": 4}],
  "replicas": [{"name": "db-1", "lagBytes": 64}, {"name": "new", "lagBytes": null}],
  "slots": [{"name": "db_1", "active": true, "retainedBytes": 128}]}`

func TestPgMetrics(t *testing.T) {
	queries := 0
	var failure error
	c := newPgCollector("db")
	c.disk = func() (float64, float64, error) { return 100, 40, nil }
	c.query = func(_ context.Context, sql string) (string, error) {
		if sql == sizeSQL {
			return `{"app": 4096}`, nil
		}
		queries++
		return testStats, failure
	}

	expected := `
# HELP bestgres_pg_connections Client connections
# TYPE bestgres_pg_connections gauge
bestgres_pg_connections{bgcluster="db",database="app",state="idle"} 3
# HELP bestgres_pg_replica_lag_bytes WAL that a streaming replica has not applied yet, as seen by the primary
# TYPE bestgres_pg_replica_lag_bytes gauge
bestgres_pg_replica_lag_bytes{bgcluster="db",replica="db-1"} 64
# HELP bestgres_pg_up Whether the database answers queries
# TYPE bestgres_pg_up gauge
bestgres_pg_up{bgcluster="db"} 1
# HELP bestgres_volume_available_bytes Free space on the data volume
# TYPE bestgres_volume_available_bytes gauge
bestgres_volume_available_bytes{bgcluster="db"} 40
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "bestgres_pg_connections",
		"bestgres_pg_replica_lag_bytes", "bestgres_pg_up", "bestgres_volume_available_bytes"); err != nil {
		t.Error(err)
	}
	if problems, err := testutil.CollectAndLint(c); err != nil || len(problems) > 0 {
		t.Errorf("metric names: %v %v", problems, err)
	}
	if queries != 1 {
		t.Errorf("two scrapes in a row caused %d queries", queries)
	}

	// Without a database only the volume can be measured
	failure = errors.New("connection refused")
	c.readAt = time.Time{}
	if count := testutil.CollectAndCount(c); count != 3 {
		t.Errorf("got %d metrics while the database is down, want 3", count)
	}
}

func TestMetricsOfPatroni(t *testing.T) {
	families, err := parseMetrics(strings.NewReader(`# HELP patroni_primary Value is 1 if this node is the leader, 0 otherwise.
# TYPE patroni_primary gauge
patroni_primary{scope="db",name="db-0"} 1
# HELP patroni_xlog_location Current location of the PostgreSQL transaction log, 0 if this node is not the leader.
# TYPE patroni_xlog_location counter
patroni_xlog_location{scope="db",name="db-0"} 50331968
`))
	if err != nil || len(families) != 2 || families[0].GetName() != "patroni_primary" || families[0].GetMetric()[0].GetGauge().GetValue() != 1 {
		t.Errorf("got %v %v", families, err)
	}
}
