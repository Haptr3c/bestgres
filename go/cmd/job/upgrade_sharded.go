package job

import (
	"bestgres/dbjob"
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	// quiesceTimeout is how long clients may keep coming back, and transactions may take to end
	quiesceTimeout = 3 * time.Minute
	// citusUpdateTimeout covers the time until the other members run the new image
	citusUpdateTimeout = time.Hour
)

// onAllNodes runs a query that returns one value on every node of a sharded cluster
func onAllNodes(ctx context.Context, db database, sql string) ([]string, error) {
	rows, err := db.lines(ctx, "SELECT success, replace(result, E'\\n', ' ') FROM run_command_on_all_nodes("+quoteLiteral(sql)+")")
	if err != nil {
		return nil, err
	}
	results := []string{}
	for _, row := range rows {
		success, result, _ := strings.Cut(row, "|")
		if success != "t" {
			return nil, fmt.Errorf("a node does not answer: %s", result)
		}
		results = append(results, result)
	}
	return results, nil
}

// quiesce runs on the coordinator before the members of a sharded cluster stop for an upgrade.
// pg_upgrade refuses prepared transactions, and only running nodes can find out how those of Citus
// have to end. New clients are already kept out, because the Services lead nowhere.
func quiesce(ctx context.Context, db database) (*dbjob.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, quiesceTimeout)
	defer cancel()
	err := eachCitusDatabase(ctx, db, func(db database) error {
		active, err := db.lines(ctx, "SELECT 1 FROM pg_dist_background_job WHERE state IN ('scheduled', 'running', 'cancelling', 'failing')")
		if err != nil {
			return err
		}
		if len(active) > 0 {
			return permanent("a shard rebalance is running")
		}
		// Connections between the nodes end with the client that caused them
		for quiet := 0; quiet < 2; {
			clients, err := onAllNodes(ctx, db, `SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
				WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()
				AND application_name NOT LIKE 'citus_%' AND application_name NOT LIKE 'Patroni%' AND application_name NOT LIKE 'bestgres %'`)
			if err != nil {
				return err
			}
			quiet++
			for _, count := range clients {
				if count != "0" {
					quiet = 0
				}
			}
			log.Printf("Ended client connections on each node: %s", strings.Join(clients, ", "))
			if err := pause(ctx); err != nil {
				return fmt.Errorf("clients keep connecting: %w", err)
			}
		}
		for {
			if _, err := onAllNodes(ctx, db, "SELECT recover_prepared_transactions()"); err != nil {
				return err
			}
			remaining, err := onAllNodes(ctx, db, "SELECT coalesce(min(gid), '') FROM pg_prepared_xacts")
			if err != nil {
				return err
			}
			gid := strings.Join(remaining, "")
			if gid == "" {
				return nil
			}
			log.Printf("Waiting for the prepared transaction %s", gid)
			if err := pause(ctx); err != nil {
				return permanent("there are prepared transactions, such as %q. Commit or roll them back first", gid)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return &dbjob.Result{Message: "no transactions are left"}, nil
}

func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Second):
		return nil
	}
}

// finishCitus tells Citus that all nodes have the new version of the extension, once that is true
func finishCitus(ctx context.Context, db database) error {
	ctx, cancel := context.WithTimeout(ctx, citusUpdateTimeout)
	defer cancel()
	return eachCitusDatabase(ctx, db, func(db database) error {
		for {
			versions, err := onAllNodes(ctx, db, "SELECT extversion FROM pg_extension WHERE extname = 'citus'")
			if err == nil && allEqual(versions) {
				break
			}
			log.Printf("Waiting until all nodes have the same version of Citus: %s %v", strings.Join(versions, ", "), err)
			if err := pause(ctx); err != nil {
				return fmt.Errorf("not all nodes have the same version of Citus: %s", strings.Join(versions, ", "))
			}
		}
		_, err := db.query(ctx, "CALL citus_finish_citus_upgrade()")
		return err
	})
}

func allEqual(values []string) bool {
	for _, value := range values {
		if value != values[0] {
			return false
		}
	}
	return true
}
