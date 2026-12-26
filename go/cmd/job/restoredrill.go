package job

import (
	"bestgres/dbjob"
	"bestgres/pgbackrest"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	archiveTimeout = 10 * time.Minute
	// amcheckDamage is the exit code of pg_amcheck when it found damage
	amcheckDamage = 2
)

// makeRestorePoint marks a moment in the WAL of the source of a restore drill, and waits until that is in
// the backup repository. A restore to it fails if any WAL before it is missing. Every attempt uses a new
// name, because a restore stops at the first point with the name.
func makeRestorePoint(ctx context.Context, db database, prefix string) (*dbjob.Result, error) {
	// Transactions that ended before this are certainly included
	now := time.Now().UTC().Truncate(time.Second)
	name := fmt.Sprintf("%.40s-%d", prefix, time.Now().UnixNano())
	file, err := db.query(ctx, "SELECT pg_walfile_name(pg_create_restore_point("+quoteLiteral(name)+"))")
	if err != nil {
		return nil, fmt.Errorf("creating a restore point: %w", err)
	}
	// Finishes the file with the restore point, so that it is archived now
	last, err := db.query(ctx, "SELECT pg_walfile_name(pg_switch_wal())")
	if err != nil {
		return nil, fmt.Errorf("finishing the WAL file: %w", err)
	}
	if len(file) < pgbackrest.WALTimelineLength || !strings.HasPrefix(last, file[:pgbackrest.WALTimelineLength]) {
		return nil, errors.New("there was a failover")
	}
	timeline, err := strconv.ParseInt(file[:pgbackrest.WALTimelineLength], 16, 64)
	if err != nil {
		return nil, fmt.Errorf("unexpected WAL file name %q", file)
	}
	for start := time.Now(); ; {
		archived, err := db.query(ctx, "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver")
		if err != nil {
			return nil, err
		}
		if done, err := pgbackrest.WALArchived(last, archived); err != nil {
			return nil, err
		} else if done {
			break
		}
		if time.Since(start) > archiveTimeout {
			return nil, errors.New("WAL did not reach the backup repository in time")
		}
		log.Printf("Waiting until %s is archived", last)
		select {
		case <-ctx.Done():
			return nil, errors.New("the operation was cancelled")
		case <-time.After(2 * time.Second):
		}
	}
	return &dbjob.Result{
		Message:      "made restore point " + name,
		RestorePoint: &dbjob.RestorePoint{Name: name, Timeline: timeline, Time: now},
	}, nil
}

// verify checks a restored database
func verify(ctx context.Context, db database, spec dbjob.Spec) (*dbjob.Result, error) {
	options := spec.Verify
	if options == nil {
		options = &dbjob.VerifySpec{}
	}
	size, err := db.query(ctx, "SELECT sum(pg_database_size(oid))::bigint FROM pg_database")
	if err != nil {
		return nil, err
	}
	result := &dbjob.Result{}
	if result.DatabaseBytes, err = strconv.ParseInt(size, 10, 64); err != nil {
		return nil, fmt.Errorf("unexpected database size: %w", err)
	}

	done := []string{}
	if options.CheckData {
		if err := checkData(ctx, db); err != nil {
			return nil, err
		}
		databases, err := db.databases(ctx, "", nil, "")
		if err != nil {
			return nil, err
		}
		done = append(done, "no damage in "+plural(len(databases), "database"))
	}
	for _, check := range options.Checks {
		log.Printf("Check %q", check.Name)
		name := check.Database
		if name == "" {
			name = spec.DefaultDatabase
		}
		output, err := db.in(name).query(ctx, check.SQL)
		if err != nil {
			return nil, fmt.Errorf("check %q: %w", check.Name, err)
		}
		if output != "t" {
			return nil, permanent("check %q did not return true but %q", check.Name, shortenTo(output, 100))
		}
	}
	if len(options.Checks) > 0 {
		done = append(done, plural(len(options.Checks), "check")+" passed")
	}
	if len(done) == 0 {
		done = append(done, "the database accepts connections")
	}
	result.Message = strings.Join(done, ", ")
	return result, nil
}

// checkData reads all tables and B-tree indexes, and looks for damage. The restored database is
// temporary, so adding the extension for that does no harm.
func checkData(ctx context.Context, db database) error {
	log.Print("Looking for damage")
	// Every member of a sharded cluster checks its own shards
	cmd := db.with("citus.enable_ddl_propagation=off", showShards).
		command(ctx, "pg_amcheck", "--all", "--install-missing", "--no-password", "--jobs=2")
	stdout, stderr := &beginning{}, &beginning{}
	cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stdout, stdout), io.MultiWriter(os.Stderr, stderr)
	err := cmd.Run()
	if err == nil {
		return nil
	}
	exit := &exec.ExitError{}
	if ctx.Err() == nil && errors.As(err, &exit) && exit.ExitCode() == amcheckDamage {
		return permanent("the restored database is damaged: %s", strings.Join(strings.Fields(shortenTo(stdout.String(), 500)), " "))
	}
	return commandError(ctx, "pg_amcheck", err, stderr.String())
}

// beginning keeps the start of an output, which can be very long
type beginning struct{ bytes.Buffer }

func (b *beginning) Write(data []byte) (int, error) {
	if room := 4096 - b.Len(); room > 0 {
		b.Buffer.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}
