package controller

import (
	"context"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/audit"
)

// auditDatabase answers the queries of the auditor
type auditDatabase struct {
	installed map[string]string
	setting   string
	libraries string
	changes   []string
}

func (d *auditDatabase) query(_ context.Context, database, sql string) (string, error) {
	switch {
	case strings.Contains(sql, "FROM pg_database"):
		output := ""
		for i, name := range []string{"template1", "app"} {
			output += fmt.Sprintf("%d|%s\n", i, hex.EncodeToString([]byte(name)))
		}
		return output, nil
	case strings.Contains(sql, "shared_preload_libraries"):
		return d.libraries + "\n", nil
	case strings.Contains(sql, "pg_available_extensions"):
		return d.installed[database] + "|18.1\n", nil
	case strings.Contains(sql, "pg_settings"):
		return d.setting + "\n", nil
	case strings.Contains(sql, "CREATE EXTENSION"):
		d.installed[database] = "18.1"
		d.changes = append(d.changes, "create in "+database)
	case strings.Contains(sql, "DROP EXTENSION"):
		delete(d.installed, database)
		d.changes = append(d.changes, "drop in "+database)
	default:
		return "", fmt.Errorf("unexpected: %s", sql)
	}
	return "", nil
}

func TestAuditor(t *testing.T) {
	spec := &bestgresv1.AuditSpec{Classes: []string{"write"}}
	tests := []struct {
		name     string
		spec     *bestgresv1.AuditSpec
		problem  string
		replica  bool
		database auditDatabase
		changes  []string
		state    string
	}{
		{name: "new cluster", spec: spec, database: auditDatabase{setting: "write"},
			changes: []string{"create in template1", "create in app"}, state: audit.Active},
		{name: "replicas change nothing", spec: spec, replica: true, database: auditDatabase{setting: "write"}, state: audit.Active},
		{name: "another version is replaced", spec: spec, database: auditDatabase{setting: "write", installed: map[string]string{"template1": "18.1", "app": "17.0"}},
			changes: []string{"create in app"}, state: audit.Active},
		{name: "turned off with ALTER SYSTEM", spec: spec, replica: true, database: auditDatabase{setting: "none"},
			state: `pgaudit.log is "none" instead of "write", check ALTER SYSTEM and the settings of the user postgres`},
		{name: "no audit logging any more", database: auditDatabase{installed: map[string]string{"app": "18.1"}}, changes: []string{"drop in app"}},
		{name: "the image has no library", spec: spec, problem: "old image", database: auditDatabase{installed: map[string]string{"app": "18.1"}},
			changes: []string{"drop in app"}, state: "old image"},
		{name: "an extension image of the user", database: auditDatabase{installed: map[string]string{"app": "18.1"}, libraries: "pg_cron,pgaudit"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.database.installed == nil {
				test.database.installed = map[string]string{}
			}
			state := ""
			a := &auditor{spec: test.spec, problem: test.problem, query: test.database.query,
				isPrimary: func() bool { return !test.replica }, report: func(s string) error { state = s; return nil }}
			for range 2 { // nothing is done twice
				a.step(context.Background())
			}
			if !reflect.DeepEqual(test.database.changes, test.changes) || state != test.state {
				t.Errorf("got %v and %q, want %v and %q", test.database.changes, state, test.changes, test.state)
			}
		})
	}
}

func TestAuditorChecksAgainAfterAPromotion(t *testing.T) {
	database := auditDatabase{setting: "write", installed: map[string]string{}}
	primary := false
	a := &auditor{spec: &bestgresv1.AuditSpec{Classes: []string{"write"}}, query: database.query,
		isPrimary: func() bool { return primary }, report: func(string) error { return nil }}
	a.step(context.Background())
	primary = true
	a.step(context.Background())
	if len(database.changes) != 2 {
		t.Errorf("the new primary did not create the extension: %v", database.changes)
	}
}
