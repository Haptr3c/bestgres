package controller

import (
	"context"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/audit"
	"bestgres/topology"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	auditLogDirectory = "/run/postgresql/log"
	auditPollInterval = 5 * time.Second
	// auditCheckInterval is how often it is checked again when all was fine
	auditCheckInterval = time.Minute
)

// auditor keeps audit logging working on one instance, and reports whether it does
type auditor struct {
	// spec is what this pod should record. It is nil without audit logging.
	spec *bestgresv1.AuditSpec
	// problem is why PostgreSQL runs without it nevertheless
	problem string
	// log is nil if PostgreSQL logs to the standard error output
	log *audit.Log

	// prepared are the databases that have the right extension, since this instance became the primary
	prepared  map[string]bool
	nextCheck time.Time
	reported  string

	// Replaced in tests
	query     func(ctx context.Context, database, sql string) (string, error)
	isPrimary func() bool
	report    func(state string) error
}

// configureAudit adds audit logging to the configuration that the main process reads from its
// environment. Without the library PostgreSQL would not start, so it then runs without, and the status of
// the cluster says so.
func configureAudit(c client.Client, reason *failureReason) (*auditor, error) {
	a := &auditor{
		query:     queryPsql,
		isPrimary: func() bool { return patroniAnswersOK("/primary") },
		report: func(state string) error {
			return updateAnnotations(c, podName, namespace, map[string]string{topology.AuditAnnotation: state})
		},
	}
	env := os.Getenv(audit.EnvVar)
	if env == "" {
		return a, nil
	}
	var err error
	if a.spec, err = audit.Parse(env); err != nil {
		return nil, err
	}
	if !audit.HasLibrary("/") {
		a.problem = "the database image has no pgAudit, use a newer one"
		log.Printf("Audit: %s", a.problem)
		return a, nil
	}
	const variable = "SPILO_CONFIGURATION"
	config, err := audit.AddConfiguration(os.Getenv(variable), a.spec, auditLogDirectory)
	if err != nil {
		return nil, err
	}
	if a.log, err = audit.OpenLog(auditLogDirectory, reason.watch(os.Stdout)); err != nil {
		return nil, err
	}
	return a, os.Setenv(variable, config)
}

// closeLog passes on the last entries when PostgreSQL has ended
func (a *auditor) closeLog() {
	if a.log != nil {
		a.log.Close()
	}
}

func (a *auditor) run() {
	for {
		a.step(context.Background())
		time.Sleep(auditPollInterval)
	}
}

func (a *auditor) step(ctx context.Context) {
	if !a.isPrimary() {
		if a.prepared != nil {
			a.prepared, a.nextCheck = nil, time.Time{}
		}
	} else if a.prepared == nil {
		a.prepared, a.nextCheck = map[string]bool{}, time.Time{}
	}
	if time.Now().Before(a.nextCheck) {
		return
	}
	state, err := a.check(ctx)
	if err != nil {
		log.Printf("Audit: %v", err)
		state = err.Error()
	}
	if a.spec != nil && state != a.reported {
		if err := a.report(state); err != nil {
			log.Printf("Audit: failed to report the state: %v", err)
			return
		}
		a.reported = state
	}
	if err == nil {
		a.nextCheck = time.Now().Add(auditCheckInterval)
	}
}

// check returns audit.Active, or why this instance does not record what it should
func (a *auditor) check(ctx context.Context) (string, error) {
	if a.prepared != nil {
		if err := a.prepareDatabases(ctx); err != nil {
			return "", err
		}
	}
	if a.spec == nil || a.problem != "" {
		return a.problem, nil
	}
	// The value for the whole instance. It can be changed for single users and databases on purpose.
	output, err := a.query(ctx, "postgres", "SELECT coalesce((SELECT reset_val FROM pg_settings WHERE name = 'pgaudit.log'), '')")
	if err != nil {
		return "", err
	}
	if got, want := strings.TrimSpace(output), audit.Classes(a.spec); got != want {
		return fmt.Sprintf("pgaudit.log is %q instead of %q, check ALTER SYSTEM and the settings of the user postgres", got, want), nil
	}
	return audit.Active, nil
}

// removeAuditSQL is quiet, and works in a server that did not load the library
const removeAuditSQL = `SET event_triggers = off;
SET pgaudit.log = 'none';
SET citus.enable_ddl_propagation = off;
BEGIN;
DROP EXTENSION IF EXISTS pgaudit;
`

// prepareDatabases creates the extension, which adds the name of the object to entries about DDL. Every
// member of a sharded cluster does it for itself. template1 passes it on to new databases.
//
// Without audit logging it removes the extension, for example from a restored database. Its event triggers
// need the library, so all DDL would fail. The extension holds no data, and has no scripts for updates from
// one major version to the next, so that also replaces an old version.
func (a *auditor) prepareDatabases(ctx context.Context) error {
	output, err := a.query(ctx, "postgres",
		"SELECT oid, encode(convert_to(datname, 'UTF8'), 'hex') FROM pg_database WHERE datallowconn AND datconnlimit <> -2 ORDER BY oid")
	if err != nil {
		return err
	}
	enabled := a.spec != nil && a.problem == ""
	if !enabled {
		libraries, err := a.query(ctx, "postgres", "SHOW shared_preload_libraries")
		if err != nil {
			return err
		}
		if strings.Contains(libraries, audit.Library) {
			return nil // set up by the user, with an extension image
		}
	}
	for _, line := range strings.Fields(output) {
		oid, encoded, _ := strings.Cut(line, "|")
		if a.prepared[oid] {
			continue
		}
		decoded, err := hex.DecodeString(encoded)
		if err != nil {
			return fmt.Errorf("unexpected output of psql: %w", err)
		}
		database := string(decoded)
		output, err := a.query(ctx, database, `SELECT coalesce((SELECT extversion FROM pg_extension WHERE extname = 'pgaudit'), ''),
  coalesce((SELECT default_version FROM pg_available_extensions WHERE name = 'pgaudit'), '')`)
		if err != nil {
			return fmt.Errorf("database %s: %w", database, err)
		}
		installed, available, _ := strings.Cut(strings.TrimSpace(output), "|")
		sql := ""
		if enabled && installed != available {
			// In pg_catalog, so that the owner of a database cannot remove it together with a schema
			sql = removeAuditSQL + "CREATE EXTENSION pgaudit SCHEMA pg_catalog;\nCOMMIT;"
		} else if !enabled && installed != "" {
			sql = removeAuditSQL + "COMMIT;"
		}
		if sql != "" {
			log.Printf("Audit: changing pgAudit in database %s from version %q (available: %q, wanted: %v)", database, installed, available, enabled)
			if _, err := a.query(ctx, database, sql); err != nil {
				return fmt.Errorf("database %s: %w", database, err)
			}
		}
		a.prepared[oid] = true
	}
	return nil
}
