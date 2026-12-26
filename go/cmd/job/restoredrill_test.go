package job

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"bestgres/api/v1"
	"bestgres/dbjob"
)

// fakePrograms replaces PostgreSQL client programs with shell scripts
func fakePrograms(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestMakeRestorePoint(t *testing.T) {
	psql := func(switched, archived string) map[string]string {
		return map[string]string{"psql": `case "$(cat)" in
*pg_create_restore_point*) echo 0000000A0000000000000003;;
*pg_switch_wal*) echo ` + switched + `;;
*pg_stat_archiver*) echo ` + archived + `;;
esac`}
	}
	fakePrograms(t, psql("0000000A0000000000000004", "0000000A0000000000000004"))
	result, err := makeRestorePoint(context.Background(), database{}, "drill-x")
	if err != nil {
		t.Fatal(err)
	}
	if point := result.RestorePoint; point.Timeline != 10 || !strings.HasPrefix(point.Name, "drill-x-") || point.Time.IsZero() {
		t.Errorf("wrong restore point: %+v", point)
	}
	again, err := makeRestorePoint(context.Background(), database{}, "drill-x")
	if err != nil || again.RestorePoint.Name == result.RestorePoint.Name {
		t.Errorf("a second attempt has to use another name: %v", err)
	}
	for name, scripts := range map[string]map[string]string{
		"before the switch":  psql("0000000B0000000000000004", "0000000B0000000000000004"),
		"before the archive": psql("0000000A0000000000000004", "0000000B0000000000000004"),
	} {
		fakePrograms(t, scripts)
		if _, err := makeRestorePoint(context.Background(), database{}, "drill-x"); err == nil || !strings.Contains(err.Error(), "failover") {
			t.Errorf("failover %s: got %v", name, err)
		}
	}
}

func TestVerify(t *testing.T) {
	const psql = `case "$(cat)" in
*pg_database_size*) echo 42;;
*datname*) echo postgres;;
good) echo t;;
where) [ "$PGDATABASE" = app ] && echo t;;
*) echo f;;
esac`
	run := func(amcheck string, spec dbjob.VerifySpec) (*dbjob.Result, error) {
		fakePrograms(t, map[string]string{"psql": psql, "pg_amcheck": amcheck})
		return verify(context.Background(), database{}, dbjob.Spec{DefaultDatabase: "postgres", Verify: &spec})
	}
	checks := func(sql string) []v1.RestoreDrillCheck {
		return []v1.RestoreDrillCheck{{Name: "mine", SQL: sql, Database: "app"}}
	}

	result, err := run("exit 0", dbjob.VerifySpec{CheckData: true, Checks: append(checks("good"), checks("where")...)})
	if err != nil {
		t.Fatal(err)
	}
	if result.DatabaseBytes != 42 || result.Message != "no damage in 1 database, 2 checks passed" {
		t.Errorf("got %+v", result)
	}

	for _, test := range []struct {
		amcheck   string
		spec      dbjob.VerifySpec
		message   string
		permanent bool
	}{
		{"exit 0", dbjob.VerifySpec{Checks: checks("bad")}, `check "mine" did not return true but "f"`, true},
		{"echo 'heap table broken'; exit 2", dbjob.VerifySpec{CheckData: true}, "damaged: heap table broken", true},
		// It says nothing about the data, so it is worth another try
		{"echo 'no connection' >&2; exit 1", dbjob.VerifySpec{CheckData: true}, "no connection", false},
	} {
		_, err := run(test.amcheck, test.spec)
		if err == nil || !strings.Contains(err.Error(), test.message) {
			t.Errorf("got %v, want %q", err, test.message)
		}
		if final := new(permanentError); errors.As(err, final) != test.permanent {
			t.Errorf("%v: permanent is not %v", err, test.permanent)
		}
	}
	// Damage is not looked for when that is turned off
	if result, err := run("exit 2", dbjob.VerifySpec{}); err != nil || result.Message != "the database accepts connections" {
		t.Errorf("got %+v %v", result, err)
	}
}
