package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	historyFile = "/data/history.jsonl"
	stopFile    = "/data/stop"
	doneFile    = "/data/done" // the history is complete
	// Lists would grow forever, so every epoch starts new ones
	epoch        = 2 * time.Second
	keysPerEpoch = 16
	connectLimit = 2 * time.Second
	// opLimit is how long a client waits before it gives up on an operation without knowing the outcome
	opLimit = 5 * time.Second
	// cancelAfter is when every other client asks the server to cancel, as the query timeouts of many
	// drivers do. A commit that waits for a replica then reports success, with a warning.
	cancelAfter = 3 * time.Second

	// The timeline comes from the write position, because the control file only knows it after a checkpoint
	where = `CASE WHEN pg_is_in_recovery() THEN 0 ELSE ('x' || lpad(substr(pg_walfile_name(pg_current_wal_insert_lsn()), 1, 8), 16, '0'))::bit(64)::bigint END,
		host(inet_server_addr()), pg_is_in_recovery()`
	appendSQL = `INSERT INTO failure_lists AS l VALUES ($1, ARRAY[$2::bigint])
		ON CONFLICT (k) DO UPDATE SET v = l.v || excluded.v RETURNING v, ` + where
	// In a sharded cluster the workers run these, and Citus refuses to ask them where they are
	shardedAppendSQL = `INSERT INTO failure_lists AS l VALUES ($1, ARRAY[$2::bigint])
		ON CONFLICT (k) DO UPDATE SET v = l.v || excluded.v RETURNING v`
	shardedReadSQL = `SELECT v FROM failure_lists WHERE k = $1`

	readSQL = `SELECT coalesce((SELECT v FROM failure_lists WHERE k = $1), '{}'), ` + where
)

// connection is a database connection that remembers warnings about replication
type connection struct {
	*pgx.Conn
	unreplicated bool
}

func connect(host string) (*connection, error) {
	c := &connection{}
	config, err := pgx.ParseConfig(fmt.Sprintf("host=%s user=postgres dbname=%s %s target_session_attrs=any", host, database(), encryption()))
	if err != nil {
		return nil, err
	}
	if config.User, config.Password, err = login(); err != nil {
		return nil, err
	}
	config.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if strings.Contains(n.Message, "synchronous replication") || strings.Contains(n.Detail, "might not have been replicated") {
			c.unreplicated = true
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectLimit)
	defer cancel()
	c.Conn, err = pgx.ConnectConfig(ctx, config)
	return c, err
}

// login reads the user and password again for every connection, as docs/users.md asks applications to do
func login() (string, string, error) {
	if password, err := os.ReadFile("/login/superuser-password"); err == nil {
		return "postgres", string(password), nil
	}
	name, err := os.ReadFile("/login/username")
	if err != nil {
		return "", "", err
	}
	password, err := os.ReadFile("/login/password")
	return string(name), string(password), err
}

// encryption verifies the server if the cluster has a CA
func encryption() string {
	if _, err := os.Stat("/ca/ca.crt"); err != nil {
		return "sslmode=require"
	}
	return "sslmode=verify-ca sslrootcert=/ca/ca.crt"
}

func database() string {
	if name := os.Getenv("PGDATABASE"); name != "" {
		return name
	}
	return "postgres"
}

// load runs the clients until the stop file appears. Each worker stays with one target, and with one
// connection for as long as it works, like an application with a connection pool.
func load(targets []string, workersPerTarget int, pause time.Duration, sharded bool) error {
	file, err := os.Create(historyFile)
	if err != nil {
		return err
	}
	defer file.Close()
	out := bufio.NewWriter(file)
	var lock sync.Mutex
	encoder := json.NewEncoder(out)
	record := func(op Op) {
		lock.Lock()
		defer lock.Unlock()
		_ = encoder.Encode(op)
	}

	ctx, stop := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	id := 0
	for range workersPerTarget {
		for _, target := range targets {
			id++
			worker := id
			workers.Go(func() { work(ctx, worker, target, pause, sharded, record) })
		}
	}
	for {
		if _, err := os.Stat(stopFile); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	stop()
	workers.Wait()
	if err := out.Flush(); err != nil {
		return err
	}
	return os.WriteFile(doneFile, nil, 0o600)
}

// clearFiles removes the traces of the previous load
func clearFiles() error {
	for _, name := range []string{stopFile, doneFile, historyFile} {
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func work(ctx context.Context, id int, target string, pause time.Duration, sharded bool, record func(Op)) {
	var conn *connection
	for n := int64(1); ctx.Err() == nil; n++ {
		time.Sleep(time.Duration(rand.Int64N(int64(2*pause) + 1)))
		now := time.Now()
		op := Op{
			Worker: id, Target: target, Kind: "append", Start: now.UnixNano(),
			Key:   now.UnixNano()/int64(epoch)*keysPerEpoch + rand.Int64N(keysPerEpoch),
			Value: int64(id)<<40 | n,
		}
		if rand.IntN(4) == 0 {
			op.Kind, op.Value = "read", 0
		}
		if conn == nil {
			var err error
			if conn, err = connect(target); err != nil {
				conn = nil
				op.Outcome, op.Error, op.End = "fail", "connect: "+err.Error(), time.Now().UnixNano()
				record(op)
				time.Sleep(200 * time.Millisecond)
				continue
			}
			op.Start = time.Now().UnixNano()
		}
		conn.unreplicated = false
		var err error
		ops := []Op{op}
		cancelLater := time.AfterFunc(cancelAfter, conn.cancel)
		if id%2 == 0 {
			cancelLater.Stop()
		}
		if sharded {
			ops, err = conn.runSharded(op)
		} else {
			err = conn.run(&ops[0])
		}
		end := time.Now().UnixNano()
		cancelLater.Stop()
		for _, op := range ops {
			op.End, op.Outcome, op.Unreplicated = end, "ok", conn.unreplicated
			if err != nil {
				op.Outcome, op.Error = outcomeOf(err), err.Error()
			}
			record(op)
		}
		if err != nil {
			_ = conn.PgConn().Conn().Close()
			conn = nil
		}
	}
	if conn != nil {
		_ = conn.PgConn().Conn().Close()
	}
}

func (c *connection) cancel() {
	ctx, cancel := context.WithTimeout(context.Background(), connectLimit)
	defer cancel()
	_ = c.PgConn().CancelRequest(ctx)
}

func (o *Op) saw(list []int64) { o.Length, o.Digest = len(list), digest(list) }

func (c *connection) run(op *Op) error {
	ctx, cancel := context.WithTimeout(context.Background(), opLimit)
	defer cancel()
	sql, args := readSQL, []any{op.Key}
	if op.Kind == "append" {
		sql, args = appendSQL, []any{op.Key, op.Value}
	}
	var list []int64
	err := c.QueryRow(ctx, sql, args...).Scan(&list, &op.Timeline, &op.Server, &op.Replica)
	op.saw(list)
	return err
}

// runSharded appends the value to two lists in one transaction. They are often on different workers,
// where only a two-phase commit keeps them together.
func (c *connection) runSharded(op Op) ([]Op, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opLimit)
	defer cancel()
	var list []int64
	if op.Kind == "read" {
		err := c.QueryRow(ctx, shardedReadSQL, op.Key).Scan(&list)
		if errors.Is(err, pgx.ErrNoRows) {
			err = nil
		}
		op.saw(list)
		return []Op{op}, err
	}

	// Always in the same order, so that transactions do not deadlock
	first, second := op, op
	first.Key = op.Key / keysPerEpoch * keysPerEpoch
	first.Key += rand.Int64N(keysPerEpoch - 1)
	second.Key = first.Key + 1 + rand.Int64N(keysPerEpoch-1-first.Key%keysPerEpoch)
	ops := []Op{first, second}
	tx, err := c.Begin(ctx)
	if err != nil {
		return ops, err
	}
	for i := range ops {
		ops[i].Pair = true
		if err := tx.QueryRow(ctx, shardedAppendSQL, ops[i].Key, op.Value).Scan(&list); err != nil {
			return ops, err
		}
		ops[i].saw(list)
	}
	return ops, tx.Commit(ctx)
}

// outcomeOf tells whether a failed operation can have been applied. Only errors that Postgres raises
// before it commits rule that out.
func outcomeOf(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "25006" { // the server is a replica
		return "fail"
	}
	return "unknown"
}

// setup creates the table. In a sharded cluster it is spread over the workers. Two errors go away by themselves:
//   - Citus refuses to change distributed tables until every node knows the new address of an instance that was
//     replaced. It tells them in up to about two minutes, see docs/sharding.md.
//   - For two minutes after a failover, Linux may still send a connection through the Service to the old primary: if
//     the client uses a port again, the connection takes the route of the one that had this port before.
func setup(target string, sharded bool) error {
	for start := time.Now(); ; time.Sleep(time.Second) {
		err := createTable(target, sharded)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			return err
		}
		outOfSync := pgErr.Code == "55000" && time.Since(start) < 3*time.Minute
		readOnly := pgErr.Code == "25006" && time.Since(start) < 30*time.Second
		if !outOfSync && !readOnly {
			return err
		}
	}
}

func createTable(target string, sharded bool) error {
	conn, err := connect(target)
	if err != nil {
		return err
	}
	ctx := context.Background()
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "DROP TABLE IF EXISTS failure_lists"); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "CREATE TABLE failure_lists (k bigint PRIMARY KEY, v bigint[] NOT NULL)"); err != nil {
		return err
	}
	if !sharded {
		return nil
	}
	_, err = conn.Exec(ctx, "SELECT create_distributed_table('failure_lists', 'k')")
	return err
}

// ping writes something, to find out whether writes work
func ping(target string) error {
	conn, err := connect(target)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opLimit)
	defer cancel()
	_, err = conn.Exec(ctx, "CREATE TABLE IF NOT EXISTS failure_ping (); DROP TABLE failure_ping")
	return err
}

// dump prints every list of a server. With primary it refuses to read from a replica, which may lack the last
// writes. See setup for how one could answer.
func dump(target string, sharded, primary bool) error {
	conn, err := connect(target)
	if err != nil {
		return err
	}
	var replica bool
	if err := conn.QueryRow(context.Background(), "SELECT pg_is_in_recovery()").Scan(&replica); err != nil {
		return err
	}
	if primary && replica {
		return fmt.Errorf("a replica answered")
	}
	if sharded {
		// A commit that a failure interrupted is finished by Citus later. That has to happen by itself.
		var open string
		err := conn.QueryRow(context.Background(), `SELECT string_agg(result, ',') FROM run_command_on_workers(
			'SELECT count(*) FROM pg_prepared_xacts')`).Scan(&open)
		if err != nil {
			return err
		}
		if strings.Trim(open, "0,") != "" {
			return fmt.Errorf("prepared transactions on the workers: %s", open)
		}
	}
	rows, err := conn.Query(context.Background(), "SELECT k, v FROM failure_lists ORDER BY k")
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	for rows.Next() {
		var l list
		if err := rows.Scan(&l.Key, &l.Values); err != nil {
			return err
		}
		if err := encoder.Encode(l); err != nil {
			return err
		}
	}
	return rows.Err()
}

type list struct {
	Key    int64   `json:"k"`
	Values []int64 `json:"v"`
}
