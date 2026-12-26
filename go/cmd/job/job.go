// Package job carries out one operation on a database, in a pod of its own.
package job

import (
	"bestgres/access"
	"bestgres/dbjob"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	terminationMessagePath = "/dev/termination-log"
	// maxMessage keeps the result well below the 4096 bytes that Kubernetes reads
	maxMessage = 1000
	// connectTimeout covers a failover or restart that is going on
	connectTimeout = 5 * time.Minute
	// cleanupTimeout has to fit into the default termination grace period of 30 seconds
	cleanupTimeout = 20 * time.Second
)

// permanentError is an error that trying again cannot fix
type permanentError struct{ error }

func permanent(format string, args ...any) error {
	return permanentError{fmt.Errorf(format, args...)}
}

// Run is the main entry point
func Run() {
	log.SetFlags(log.Ldate | log.Ltime)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	result, err := run(ctx)
	if err != nil {
		log.Printf("Failed: %v", err)
		result = &dbjob.Result{Message: err.Error()}
	} else {
		log.Printf("Finished: %s", result.Message)
	}
	result.Message = shorten(result.Message)
	encoded, _ := json.Marshal(result)
	if writeErr := os.WriteFile(terminationMessagePath, encoded, 0o644); writeErr != nil {
		log.Printf("Cannot write the result: %v", writeErr)
	}
	if errors.As(err, &permanentError{}) {
		os.Exit(dbjob.ExitPermanent)
	} else if err != nil {
		os.Exit(1)
	}
}

func run(ctx context.Context) (*dbjob.Result, error) {
	spec := dbjob.Spec{}
	if err := json.Unmarshal([]byte(os.Getenv(dbjob.SpecVariable)), &spec); err != nil {
		return nil, permanent("cannot read %s: %w", dbjob.SpecVariable, err)
	}
	if err := unpackSpilo(ctx); err != nil {
		return nil, err
	}
	switch spec.Op {
	case dbjob.OpVersion:
		return serverVersion(ctx)
	case dbjob.OpCopyServer:
		return copyServer(os.Getenv(dbjob.DataDirVariable))
	case dbjob.OpUpgradeLink, dbjob.OpUpgradeCommit, dbjob.OpUpgradeRollback:
		return runUpgrade(ctx, spec.Op, spec.LastPosition)
	}
	db := database{host: os.Getenv(dbjob.HostVariable), name: "postgres"}
	if err := db.wait(ctx); err != nil {
		return nil, err
	}
	switch spec.Op {
	case "vacuum":
		return vacuum(ctx, db, spec)
	case "repack":
		return repack(ctx, db, spec)
	case "benchmark":
		return benchmark(ctx, db, spec)
	case dbjob.OpUpgradeFinish:
		return finishUpgrade(ctx, db, spec)
	case dbjob.OpQuiesce:
		return quiesce(ctx, db)
	case dbjob.OpRestorePoint:
		return makeRestorePoint(ctx, db, spec.RestorePoint)
	case dbjob.OpVerify:
		return verify(ctx, db, spec)
	}
	return nil, permanent("unknown operation %q", spec.Op)
}

// unpackSpilo unpacks the programs of Spilo, which are compressed until its own start script runs
func unpackSpilo(ctx context.Context) error {
	const archive = "/a.tar.xz"
	if _, err := os.Stat(archive); err != nil {
		return nil
	}
	if output, err := exec.CommandContext(ctx, "tar", "xpJf", archive, "-C", "/").CombinedOutput(); err != nil {
		return fmt.Errorf("unpacking the image: %w: %s", err, shorten(string(output)))
	}
	return nil
}

// program finds a PostgreSQL program. Spilo does not have all of them in the PATH.
func program(name string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	found, _ := filepath.Glob("/usr/lib/postgresql/*/bin/" + name)
	if len(found) == 0 {
		return name
	}
	sort.Strings(found)
	return found[len(found)-1]
}

// database is a connection target. The user comes from PGUSER, and the password from a file.
type database struct {
	host    string
	name    string
	options []string // server settings, as name=value
}

func (d database) in(name string) database {
	d.name = name
	return d
}

func (d database) with(options ...string) database {
	d.options = append(append([]string{}, d.options...), options...)
	return d
}

// command prepares a PostgreSQL client program. It is killed when the operation is cancelled.
func (d database) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, program(name), args...)
	// Without the interval, the server would only notice that we are gone when a statement ends
	options := "-c client_connection_check_interval=10s"
	for _, option := range d.options {
		options += " -c " + option
	}
	cmd.Env = append(os.Environ(), "PGHOST="+d.host, "PGDATABASE="+d.name, "PGOPTIONS="+options,
		"PGCONNECT_TIMEOUT=10", "PGAPPNAME=bestgres "+name)
	// Read each time, because it can change while the Job runs
	if password, err := os.ReadFile(filepath.Join(access.CredentialsDir, access.SuperuserKey)); err == nil {
		cmd.Env = append(cmd.Env, "PGPASSWORD="+string(password))
	}
	return cmd
}

// query runs SQL and returns the unaligned output
func (d database) query(ctx context.Context, sql string) (string, error) {
	cmd := d.command(ctx, "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-f", "-")
	cmd.Stdin = strings.NewReader(sql)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(&stderr, os.Stderr)
	if err := cmd.Run(); err != nil {
		return "", commandError(ctx, "psql", err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// lines runs SQL and returns the rows of the output
func (d database) lines(ctx context.Context, sql string) ([]string, error) {
	output, err := d.query(ctx, sql)
	if err != nil || output == "" {
		return nil, err
	}
	return strings.Split(output, "\n"), nil
}

func (d database) wait(ctx context.Context) error {
	deadline := time.Now().Add(connectTimeout)
	for {
		_, err := d.query(ctx, "SELECT 1")
		if err == nil || ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
		log.Print("Waiting for the database")
		time.Sleep(5 * time.Second)
	}
}

// cleanup runs SQL even if the operation was cancelled
func (d database) cleanup(sql string) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if _, err := d.query(ctx, sql); err != nil {
		log.Printf("Cleaning up: %v", err)
	}
}

// databases returns the database that was asked for, or all of them
func (d database) databases(ctx context.Context, name string, tables []string, fallback string) ([]string, error) {
	if name == "" && len(tables) > 0 {
		name = fallback
	}
	if name == "" {
		return d.lines(ctx, "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY 1")
	}
	found, err := d.lines(ctx, "SELECT 1 FROM pg_database WHERE datallowconn AND datname = "+quoteLiteral(name))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, permanent("database %q does not exist", name)
	}
	return []string{name}, nil
}

func commandError(ctx context.Context, name string, err error, stderr string) error {
	if ctx.Err() != nil {
		return errors.New("the operation was cancelled")
	}
	for _, line := range strings.Split(stderr, "\n") {
		for _, marker := range []string{"FATAL:", "ERROR:", "error:"} {
			if _, message, found := strings.Cut(line, marker); found {
				return errors.New(strings.TrimSpace(message))
			}
		}
	}
	return fmt.Errorf("%s: %w: %s", name, err, shorten(stderr))
}

func shorten(text string) string { return shortenTo(text, maxMessage) }

func shortenTo(text string, limit int) string {
	text = strings.TrimSpace(text)
	if len(text) > limit {
		text = strings.ToValidUTF8(text[:limit], "") + "..."
	}
	return text
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func plural(count int, noun string) string {
	if count == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", count, noun)
}
