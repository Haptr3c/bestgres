package job

import (
	"bestgres/api/v1"
	"bestgres/dbjob"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strconv"
	"time"
)

const (
	// bytesPerScale is the size of the pgbench tables and indexes for each step of the scale factor
	bytesPerScale = 15 << 20
	// replicaTimeout is how long the test data may take to reach the replicas
	replicaTimeout = 10 * time.Minute
)

// distributeSQL spreads the pgbench tables over the workers. Accounts and their history are together.
const distributeSQL = `
SELECT create_distributed_table('pgbench_accounts', 'aid');
SELECT create_distributed_table('pgbench_history', 'aid', colocate_with => 'pgbench_accounts');
SELECT create_distributed_table('pgbench_tellers', 'tid', colocate_with => 'none');
SELECT create_distributed_table('pgbench_branches', 'bid', colocate_with => 'none');`

func benchmark(ctx context.Context, db database, spec dbjob.Spec) (*dbjob.Result, error) {
	options := spec.Benchmark
	if options == nil {
		return nil, permanent("the benchmark settings are missing")
	}
	scale := scaleFactor(options)
	db = db.in(spec.DefaultDatabase)

	drop := "DROP SCHEMA IF EXISTS " + dbjob.Schema + " CASCADE"
	if _, err := db.query(ctx, drop+"; CREATE SCHEMA "+dbjob.Schema); err != nil {
		return nil, fmt.Errorf("creating the schema: %w", err)
	}
	defer db.cleanup(drop)
	db = db.with("search_path=" + dbjob.Schema)

	log.Printf("Creating test data with scale factor %d", scale)
	// Create the tables, distribute them while they are empty, and then load them
	if err := pgbench(ctx, db, io.Discard, "-i", "-I", "tp", "-s", fmt.Sprint(scale)); err != nil {
		return nil, fmt.Errorf("creating the tables: %w", err)
	}
	if spec.Sharded {
		if _, err := db.query(ctx, distributeSQL); err != nil {
			return nil, fmt.Errorf("distributing the tables: %w", err)
		}
	}
	if err := pgbench(ctx, db, io.Discard, "-i", "-I", "Gv", "-s", fmt.Sprint(scale)); err != nil {
		return nil, fmt.Errorf("loading the test data: %w", err)
	}

	target := db
	if options.Target == "replicas" {
		target.host = os.Getenv(dbjob.ReplicaHostVariable)
		if err := waitForReplica(ctx, db, target); err != nil {
			return nil, err
		}
	}

	log.Printf("Running %s for %s", options.Workload, options.Duration.Duration)
	var output bytes.Buffer
	err := pgbench(ctx, target, io.MultiWriter(os.Stdout, &output), "-n", "-b", options.Workload, "-P", "10",
		"-s", fmt.Sprint(scale), "-c", fmt.Sprint(options.Clients), "-j", fmt.Sprint(min(options.Threads, options.Clients)),
		"-T", fmt.Sprint(max(1, int(options.Duration.Seconds()))))
	if err != nil {
		return nil, err
	}
	result, err := parsePgbench(output.String())
	if err != nil {
		return nil, err
	}
	result.ScaleFactor = scale
	return &dbjob.Result{
		Message:   fmt.Sprintf("%s transactions per second, average latency %s ms", result.TransactionsPerSecond, result.LatencyAverageMs),
		Benchmark: result,
	}, nil
}

func scaleFactor(options *v1.BenchmarkSpec) int64 {
	return max(1, options.DatabaseSize.Value()/bytesPerScale)
}

// waitForReplica waits until a replica has replayed everything the primary has written so far
func waitForReplica(ctx context.Context, primary, replica database) error {
	position, err := primary.query(ctx, "SELECT pg_current_wal_lsn()")
	if err != nil {
		return err
	}
	deadline := time.Now().Add(replicaTimeout)
	for {
		reached, err := replica.query(ctx, "SELECT pg_last_wal_replay_lsn() >= "+quoteLiteral(position))
		if err == nil && reached == "t" {
			return nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return fmt.Errorf("no replica has caught up with the test data")
		}
		log.Print("Waiting for a replica to receive the test data")
		time.Sleep(5 * time.Second)
	}
}

func pgbench(ctx context.Context, db database, stdout io.Writer, args ...string) error {
	var stderr bytes.Buffer
	cmd := db.command(ctx, "pgbench", args...)
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
	if err := cmd.Run(); err != nil {
		return commandError(ctx, "pgbench", err, stderr.String())
	}
	return nil
}

var (
	pgbenchTPS       = regexp.MustCompile(`(?m)^tps = ([0-9.]+)`)
	pgbenchLatency   = regexp.MustCompile(`(?m)^latency average = ([0-9.]+) ms`)
	pgbenchProcessed = regexp.MustCompile(`(?m)^number of transactions actually processed: ([0-9]+)`)
	pgbenchFailed    = regexp.MustCompile(`(?m)^number of failed transactions: ([0-9]+)`)
)

func parsePgbench(output string) (*v1.BenchmarkResult, error) {
	find := func(pattern *regexp.Regexp) string {
		if match := pattern.FindStringSubmatch(output); match != nil {
			return match[1]
		}
		return ""
	}
	result := &v1.BenchmarkResult{LatencyAverageMs: find(pgbenchLatency)}
	tps, err := strconv.ParseFloat(find(pgbenchTPS), 64)
	if err != nil {
		return nil, fmt.Errorf("pgbench reported no result: %s", shorten(output))
	}
	result.TransactionsPerSecond = strconv.FormatFloat(tps, 'f', 1, 64)
	result.Transactions, _ = strconv.ParseInt(find(pgbenchProcessed), 10, 64)
	result.FailedTransactions, _ = strconv.ParseInt(find(pgbenchFailed), 10, 64)
	return result, nil
}
