package pooler

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"bestgres/pgbouncer"
	"bestgres/topology"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	adminDatabase         = "pgbouncer"
	microsecondsPerSecond = 1e6
)

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("bestgres_pooler_"+name, help, labels, prometheus.Labels{"bgcluster": os.Getenv(pgbouncer.ClusterVariable)})
}

var (
	upDesc         = desc("up", "Whether PgBouncer answers")
	clientsDesc    = desc("client_connections", "Client connections. Waiting ones have no server connection yet.", "database", "state")
	maxClientsDesc = desc("max_client_connections", "Limit of client connections")
	serversDesc    = desc("server_connections", "Connections to the database", "database", "state")
	maxWaitDesc    = desc("max_wait_seconds", "How long the first client in the queue has been waiting", "database")
	waitDesc       = desc("wait_seconds_total", "Time that clients waited for a server connection", "database")

	// Columns of SHOW STATS that are used as they are
	statistics = map[string]*prometheus.Desc{
		"total_xact_count":  desc("transactions_total", "Transactions", "database"),
		"total_query_count": desc("queries_total", "Queries", "database"),
		"total_received":    desc("received_bytes_total", "Data received", "database"),
		"total_sent":        desc("sent_bytes_total", "Data sent", "database"),
	}
)

// collector reads the admin console of the local PgBouncer
type collector struct {
	// show runs a SHOW command and returns its rows. Replaced in tests.
	show func(ctx context.Context, what string) ([]map[string]string, error)
}

func (c *collector) Describe(descs chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{upDesc, clientsDesc, maxClientsDesc, serversDesc, maxWaitDesc, waitDesc} {
		descs <- d
	}
	for _, d := range statistics {
		descs <- d
	}
}

func (c *collector) Collect(metrics chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	collected, err := c.collect(ctx)
	if err != nil {
		log.Printf("Metrics: %v", err)
		metrics <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 0)
		return
	}
	metrics <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 1)
	for _, metric := range collected {
		metrics <- metric
	}
}

func (c *collector) collect(ctx context.Context) ([]prometheus.Metric, error) {
	metrics := []prometheus.Metric{}
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		metrics = append(metrics, prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...))
	}

	config, err := c.show(ctx, "CONFIG")
	if err != nil {
		return nil, err
	}
	for _, row := range config {
		if row["key"] == "max_client_conn" {
			gauge(maxClientsDesc, number(row["value"]))
		}
	}

	// One pool per user and database. Users are added up, because there can be many.
	pools, err := c.show(ctx, "POOLS")
	if err != nil {
		return nil, err
	}
	type pool struct{ clientsActive, clientsWaiting, serversActive, serversIdle, maxWait float64 }
	databases := map[string]*pool{}
	for _, row := range pools {
		if row["database"] == adminDatabase {
			continue
		}
		p := databases[row["database"]]
		if p == nil {
			p = &pool{}
			databases[row["database"]] = p
		}
		p.clientsActive += number(row["cl_active"])
		p.clientsWaiting += number(row["cl_waiting"])
		p.serversActive += number(row["sv_active"])
		p.serversIdle += number(row["sv_idle"]) + number(row["sv_used"])
		p.maxWait = max(p.maxWait, number(row["maxwait"])+number(row["maxwait_us"])/microsecondsPerSecond)
	}
	for database, p := range databases {
		gauge(clientsDesc, p.clientsActive, database, "active")
		gauge(clientsDesc, p.clientsWaiting, database, "waiting")
		gauge(serversDesc, p.serversActive, database, "active")
		gauge(serversDesc, p.serversIdle, database, "idle")
		gauge(maxWaitDesc, p.maxWait, database)
	}

	stats, err := c.show(ctx, "STATS")
	if err != nil {
		return nil, err
	}
	for _, row := range stats {
		if row["database"] == adminDatabase {
			continue
		}
		counter := func(desc *prometheus.Desc, value float64) {
			metrics = append(metrics, prometheus.MustNewConstMetric(desc, prometheus.CounterValue, value, row["database"]))
		}
		for column, desc := range statistics {
			counter(desc, number(row[column]))
		}
		counter(waitDesc, number(row["total_wait_time"])/microsecondsPerSecond)
	}
	return metrics, nil
}

func number(text string) float64 {
	value, _ := strconv.ParseFloat(text, 64)
	return value
}

// show asks the admin console, which trusts the user that PgBouncer runs as on its socket
func show(ctx context.Context, what string) ([]map[string]string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "psql", "-X", "--csv", "-h", pgbouncer.RunDir, "-p", strconv.Itoa(pgbouncer.Port),
		"-U", "pgbouncer", "-d", adminDatabase, "-c", "SHOW "+what)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("SHOW %s failed: %w: %s", what, err, strings.TrimSpace(stderr.String()))
	}
	return parseRows(stdout.String())
}

func parseRows(output string) ([]map[string]string, error) {
	records, err := csv.NewReader(strings.NewReader(output)).ReadAll()
	if err != nil || len(records) == 0 {
		return nil, err
	}
	rows := []map[string]string{}
	for _, record := range records[1:] {
		row := map[string]string{}
		for i, column := range records[0] {
			row[column] = record[i]
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func serveMetrics() {
	registry := prometheus.NewRegistry()
	registry.MustRegister(&collector{show: show})
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{MaxRequestsInFlight: 5}))
	server := &http.Server{Addr: fmt.Sprintf(":%d", topology.MetricsPort), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("Metrics: %v", server.ListenAndServe())
}
