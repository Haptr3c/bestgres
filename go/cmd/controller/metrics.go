package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"

	"bestgres/monitoring"
	"bestgres/topology"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const (
	dataVolume = "/home/postgres/pgdata"
	// metricsMinInterval protects the database from frequent scrapes
	metricsMinInterval = 5 * time.Second
	metricsTimeout     = 8 * time.Second
	// Measuring the size of a database looks at every file, which is slow for very large ones
	sizeInterval = 5 * time.Minute
	sizeTimeout  = 4 * time.Minute
)

// The numbers come from the statistics views, so reading them does not get slower with the amount of data
const statsSQL = `
SET statement_timeout = '7s';
SELECT json_build_object(
  'inRecovery', pg_is_in_recovery(),
  'startTime', extract(epoch FROM pg_postmaster_start_time()),
  'maxConnections', current_setting('max_connections')::int,
  'walBytes', CASE WHEN pg_is_in_recovery() THEN NULL ELSE pg_wal_lsn_diff(pg_current_wal_lsn(), '0/0') END,
  'replayLag', CASE WHEN NOT pg_is_in_recovery() THEN NULL
                    WHEN pg_last_wal_receive_lsn() = pg_last_wal_replay_lsn() THEN 0
                    ELSE extract(epoch FROM now() - pg_last_xact_replay_timestamp()) END,
  'oldestTransaction', (SELECT coalesce(max(extract(epoch FROM now() - xact_start)), 0)
                          FROM pg_stat_activity WHERE backend_type = 'client backend'),
  'waitingForLocks', (SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'),
  'connections', (SELECT coalesce(json_agg(c), '[]') FROM (
      SELECT coalesce(datname, '') AS database, coalesce(state, 'unknown') AS state, count(*) AS count
        FROM pg_stat_activity WHERE backend_type = 'client backend' GROUP BY 1, 2) c),
  'databases', (SELECT coalesce(json_agg(d), '[]') FROM (
      SELECT d.datname AS name, age(d.datfrozenxid) AS "transactionAge", s.xact_commit AS commits,
             s.xact_rollback AS rollbacks, s.blks_read AS "blocksRead", s.blks_hit AS "blocksHit",
             s.tup_returned AS "rowsReturned", s.tup_fetched AS "rowsFetched", s.tup_inserted AS "rowsInserted",
             s.tup_updated AS "rowsUpdated", s.tup_deleted AS "rowsDeleted", s.temp_bytes AS "tempBytes", s.deadlocks
        FROM pg_database d JOIN pg_stat_database s ON s.datid = d.oid WHERE NOT d.datistemplate) d),
  'replicas', (SELECT coalesce(json_agg(r), '[]') FROM (
      SELECT application_name AS name, min(pg_wal_lsn_diff(sent_lsn, replay_lsn)) AS "lagBytes"
        FROM pg_stat_replication WHERE state = 'streaming' GROUP BY 1) r),
  'slots', (SELECT coalesce(json_agg(s), '[]') FROM (
      SELECT slot_name AS name, active,
             pg_wal_lsn_diff(CASE WHEN pg_is_in_recovery() THEN pg_last_wal_replay_lsn() ELSE pg_current_wal_lsn() END,
                             restart_lsn) AS "retainedBytes"
        FROM pg_replication_slots WHERE restart_lsn IS NOT NULL) s),
  'archived', (SELECT archived_count FROM pg_stat_archiver),
  'archiveFailures', (SELECT failed_count FROM pg_stat_archiver)
)`

const sizeSQL = `
SET statement_timeout = '230s';
SELECT coalesce(json_object_agg(datname, pg_database_size(oid)), '{}') FROM pg_database WHERE NOT datistemplate`

// pgStats is the result of statsSQL
type pgStats struct {
	InRecovery        bool     `json:"inRecovery"`
	StartTime         float64  `json:"startTime"`
	MaxConnections    float64  `json:"maxConnections"`
	WALBytes          *float64 `json:"walBytes"`
	ReplayLag         *float64 `json:"replayLag"`
	OldestTransaction float64  `json:"oldestTransaction"`
	WaitingForLocks   float64  `json:"waitingForLocks"`
	Archived          float64  `json:"archived"`
	ArchiveFailures   float64  `json:"archiveFailures"`
	Connections       []struct {
		Database string  `json:"database"`
		State    string  `json:"state"`
		Count    float64 `json:"count"`
	} `json:"connections"`
	Databases []struct {
		Name           string  `json:"name"`
		TransactionAge float64 `json:"transactionAge"`
		Commits        float64 `json:"commits"`
		Rollbacks      float64 `json:"rollbacks"`
		BlocksRead     float64 `json:"blocksRead"`
		BlocksHit      float64 `json:"blocksHit"`
		RowsReturned   float64 `json:"rowsReturned"`
		RowsFetched    float64 `json:"rowsFetched"`
		RowsInserted   float64 `json:"rowsInserted"`
		RowsUpdated    float64 `json:"rowsUpdated"`
		RowsDeleted    float64 `json:"rowsDeleted"`
		TempBytes      float64 `json:"tempBytes"`
		Deadlocks      float64 `json:"deadlocks"`
	} `json:"databases"`
	Replicas []struct {
		Name     string   `json:"name"`
		LagBytes *float64 `json:"lagBytes"`
	} `json:"replicas"`
	Slots []struct {
		Name          string   `json:"name"`
		Active        bool     `json:"active"`
		RetainedBytes *float64 `json:"retainedBytes"`
	} `json:"slots"`
}

// metricDesc describes one metric. All of them carry the name of the BGCluster.
type metricDesc struct {
	desc *prometheus.Desc
	kind prometheus.ValueType
}

// pgCollector reads the local database when Prometheus asks for metrics
type pgCollector struct {
	descs map[string]metricDesc

	mutex   sync.Mutex
	stats   *pgStats // nil while the database does not answer
	readAt  time.Time
	sizes   map[string]float64
	sizedAt time.Time
	sizing  bool

	// Replaced in tests
	query func(ctx context.Context, sql string) (string, error)
	disk  func() (size, available float64, err error)
}

func newPgCollector(clusterName string) *pgCollector {
	c := &pgCollector{
		descs: map[string]metricDesc{},
		query: func(ctx context.Context, sql string) (string, error) { return queryPsql(ctx, "postgres", sql) },
		disk:  dataVolumeUsage,
	}
	add := func(kind prometheus.ValueType, name, help string, labels ...string) {
		c.descs[name] = metricDesc{kind: kind, desc: prometheus.NewDesc("bestgres_"+name, help, labels, prometheus.Labels{"bgcluster": clusterName})}
	}
	gauge := func(name, help string, labels ...string) { add(prometheus.GaugeValue, name, help, labels...) }
	counter := func(name, help string, labels ...string) { add(prometheus.CounterValue, name, help, labels...) }

	gauge("pg_up", "Whether the database answers queries")
	gauge("pg_in_recovery", "Whether the instance is a replica")
	gauge("pg_start_time_seconds", "When the database started, as Unix time")
	gauge("pg_max_connections", "Limit of client connections")
	gauge("pg_connections", "Client connections", "database", "state")
	gauge("pg_oldest_transaction_seconds", "Age of the oldest open transaction of a client")
	gauge("pg_lock_waiters", "Sessions that wait for a lock")
	counter("pg_wal_bytes_total", "WAL written by the primary")
	gauge("pg_replay_lag_seconds", "How far the data of this replica is behind the WAL it received")
	gauge("pg_replica_lag_bytes", "WAL that a streaming replica has not applied yet, as seen by the primary", "replica")
	gauge("pg_slot_retained_bytes", "WAL that is kept for a replication slot", "slot")
	gauge("pg_slot_active", "Whether a replication slot is in use", "slot")
	counter("pg_wal_archived_total", "WAL files that were archived")
	counter("pg_wal_archive_failures_total", "Failed attempts to archive a WAL file")
	gauge("pg_database_size_bytes", "Size of a database, measured every few minutes", "database")
	gauge("pg_database_transaction_age", "Age of the oldest transaction ID. Writes stop shortly before 2^31.", "database")
	counter("pg_database_commits_total", "Committed transactions", "database")
	counter("pg_database_rollbacks_total", "Rolled back transactions", "database")
	counter("pg_database_blocks_read_total", "Blocks read from outside of shared_buffers", "database")
	counter("pg_database_blocks_hit_total", "Blocks found in shared_buffers", "database")
	counter("pg_database_rows_total", "Rows by operation", "database", "operation")
	counter("pg_database_temp_bytes_total", "Data written to temporary files", "database")
	counter("pg_database_deadlocks_total", "Deadlocks", "database")
	gauge("volume_size_bytes", "Size of the data volume")
	gauge("volume_available_bytes", "Free space on the data volume")
	return c
}

func (c *pgCollector) Describe(descs chan<- *prometheus.Desc) {
	for _, d := range c.descs {
		descs <- d.desc
	}
}

func (c *pgCollector) Collect(metrics chan<- prometheus.Metric) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	send := func(name string, value float64, labels ...string) {
		d := c.descs[name]
		metrics <- prometheus.MustNewConstMetric(d.desc, d.kind, value, labels...)
	}

	// Also without a database, which can be down because the volume is full
	if size, available, err := c.disk(); err == nil {
		send("volume_size_bytes", size)
		send("volume_available_bytes", available)
	}

	if time.Since(c.readAt) >= metricsMinInterval {
		stats, err := c.read()
		if err != nil {
			log.Printf("Metrics: %v", err)
		}
		c.stats = stats
		c.readAt = time.Now()
	}
	stats := c.stats
	send("pg_up", boolValue(stats != nil))
	if stats == nil {
		return
	}
	c.measureSizes()
	for database, size := range c.sizes {
		send("pg_database_size_bytes", size, database)
	}

	send("pg_in_recovery", boolValue(stats.InRecovery))
	send("pg_start_time_seconds", stats.StartTime)
	send("pg_max_connections", stats.MaxConnections)
	send("pg_oldest_transaction_seconds", stats.OldestTransaction)
	send("pg_lock_waiters", stats.WaitingForLocks)
	send("pg_wal_archived_total", stats.Archived)
	send("pg_wal_archive_failures_total", stats.ArchiveFailures)
	if stats.WALBytes != nil {
		send("pg_wal_bytes_total", *stats.WALBytes)
	}
	if stats.ReplayLag != nil {
		send("pg_replay_lag_seconds", *stats.ReplayLag)
	}
	for _, connection := range stats.Connections {
		send("pg_connections", connection.Count, connection.Database, connection.State)
	}
	for _, replica := range stats.Replicas {
		if replica.LagBytes != nil {
			send("pg_replica_lag_bytes", *replica.LagBytes, replica.Name)
		}
	}
	for _, slot := range stats.Slots {
		send("pg_slot_active", boolValue(slot.Active), slot.Name)
		if slot.RetainedBytes != nil {
			send("pg_slot_retained_bytes", *slot.RetainedBytes, slot.Name)
		}
	}
	for _, db := range stats.Databases {
		send("pg_database_transaction_age", db.TransactionAge, db.Name)
		send("pg_database_commits_total", db.Commits, db.Name)
		send("pg_database_rollbacks_total", db.Rollbacks, db.Name)
		send("pg_database_blocks_read_total", db.BlocksRead, db.Name)
		send("pg_database_blocks_hit_total", db.BlocksHit, db.Name)
		send("pg_database_temp_bytes_total", db.TempBytes, db.Name)
		send("pg_database_deadlocks_total", db.Deadlocks, db.Name)
		send("pg_database_rows_total", db.RowsReturned, db.Name, "returned")
		send("pg_database_rows_total", db.RowsFetched, db.Name, "fetched")
		send("pg_database_rows_total", db.RowsInserted, db.Name, "inserted")
		send("pg_database_rows_total", db.RowsUpdated, db.Name, "updated")
		send("pg_database_rows_total", db.RowsDeleted, db.Name, "deleted")
	}
}

func (c *pgCollector) read() (*pgStats, error) {
	ctx, cancel := context.WithTimeout(context.Background(), metricsTimeout)
	defer cancel()
	output, err := c.query(ctx, statsSQL)
	if err != nil {
		return nil, fmt.Errorf("failed to read the statistics: %w", err)
	}
	stats := &pgStats{}
	if err := json.Unmarshal([]byte(output), stats); err != nil {
		return nil, fmt.Errorf("failed to parse the statistics: %w", err)
	}
	return stats, nil
}

// measureSizes updates the database sizes in the background. The caller holds the mutex.
func (c *pgCollector) measureSizes() {
	if c.sizing || time.Since(c.sizedAt) < sizeInterval {
		return
	}
	c.sizing = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sizeTimeout)
		defer cancel()
		sizes := map[string]float64{}
		output, err := c.query(ctx, sizeSQL)
		if err == nil {
			err = json.Unmarshal([]byte(output), &sizes)
		}
		c.mutex.Lock()
		defer c.mutex.Unlock()
		c.sizing = false
		c.sizedAt = time.Now()
		if err != nil {
			log.Printf("Metrics: failed to measure the databases: %v", err)
			return
		}
		c.sizes = sizes
	}()
}

func dataVolumeUsage() (size, available float64, err error) {
	stat := syscall.Statfs_t{}
	if err := syscall.Statfs(dataVolume, &stat); err != nil {
		return 0, 0, err
	}
	return float64(stat.Blocks) * float64(stat.Bsize), float64(stat.Bavail) * float64(stat.Bsize), nil
}

func boolValue(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

// serveMetrics answers Prometheus until the process ends
func serveMetrics(collector prometheus.Collector) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collector)
	all := prometheus.Gatherers{registry, prometheus.GathererFunc(patroniMetrics)}
	monitoring.Serve(topology.MetricsPort, promhttp.HandlerFor(all, promhttp.HandlerOpts{MaxRequestsInFlight: 5, ErrorHandling: promhttp.ContinueOnError}))
}

// patroniMetrics are nothing if Patroni does not answer. bestgres_pg_up tells about that.
func patroniMetrics() ([]*dto.MetricFamily, error) {
	response, err := getPatroni(context.Background(), "/metrics", metricsTimeout/2)
	if err != nil {
		return nil, nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, nil
	}
	return parseMetrics(response.Body)
}

func parseMetrics(text io.Reader) ([]*dto.MetricFamily, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	byName, err := parser.TextToMetricFamilies(text)
	if err != nil {
		return nil, fmt.Errorf("reading the metrics of Patroni: %w", err)
	}
	families := []*dto.MetricFamily{}
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		families = append(families, byName[name])
	}
	return families, nil
}
