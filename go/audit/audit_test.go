package audit

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"

	"gopkg.in/yaml.v2"
)

func parametersFor(t *testing.T, config string, spec *bestgresv1.AuditSpec) map[string]string {
	t.Helper()
	parsedSpec, err := Parse(Env(spec))
	if err != nil {
		t.Fatal(err)
	}
	result, err := AddConfiguration(config, parsedSpec, "/log")
	if err != nil {
		t.Fatal(err)
	}
	parsed := struct {
		Postgresql struct{ Parameters map[string]string }
	}{}
	if err := yaml.Unmarshal([]byte(result), &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed.Postgresql.Parameters
}

func expect(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if actual, set := got[name]; !set || actual != value {
			t.Errorf("%s is %q, want %q", name, actual, value)
		}
	}
}

func TestAddConfiguration(t *testing.T) {
	got := parametersFor(t, "", &bestgresv1.AuditSpec{Classes: []string{"read", "ddl"}, Role: "auditor"})
	expect(t, got, map[string]string{
		"shared_preload_libraries": "pgaudit", "pgaudit.log": "read,ddl", "pgaudit.role": "auditor", "pgaudit.log_catalog": "off",
		"pgaudit.log_parameter": "off", "pgaudit.log_relation": "on", "logging_collector": "on", "log_directory": "/log",
	})
	got = parametersFor(t, "", &bestgresv1.AuditSpec{Classes: []string{}, Parameters: true, Catalog: true})
	expect(t, got, map[string]string{"pgaudit.log": "none", "pgaudit.log_catalog": "on", "pgaudit.log_parameter": "on"})
}

func TestSettingsOfTheUserCannotTurnItOff(t *testing.T) {
	got := parametersFor(t, `postgresql: {parameters: {shared_preload_libraries: pg_cron, log_destination: stderr, logging_collector: "off",
  log_min_messages: panic, log_connections: "off", pgaudit.log_relation: "off", work_mem: 8MB}}`, &bestgresv1.AuditSpec{Classes: []string{"all"}})
	expect(t, got, map[string]string{
		"shared_preload_libraries": "pg_cron,pgaudit", "log_destination": "jsonlog", "logging_collector": "on",
		"log_connections": "off", "pgaudit.log_relation": "off", "work_mem": "8MB",
	})
	if level, set := got["log_min_messages"]; set {
		t.Errorf("log_min_messages is %q, which hides audit entries", level)
	}
}

func TestConvertEntry(t *testing.T) {
	message := "AUDIT: SESSION,3,1,READ,SELECT,TABLE,public.t,\"select \"\"a\"\", 'x<y'\n  from t\",<not logged>"
	line, _ := json.Marshal(map[string]any{"user": "app", "pid": 12, "message": message})
	converted := convertEntry(line)
	if bytes.Contains(converted, []byte("\n")) {
		t.Errorf("more than one line: %s", converted)
	}
	entry := struct {
		User    string
		PID     int
		Message *string
		Audit   Entry
	}{}
	if err := json.Unmarshal(converted, &entry); err != nil {
		t.Fatal(err)
	}
	want := Entry{Type: "SESSION", StatementID: "3", SubstatementID: "1", Class: "READ", Command: "SELECT", ObjectType: "TABLE",
		ObjectName: "public.t", Statement: "select \"a\", 'x<y'\n  from t", Parameters: "<not logged>"}
	if entry.User != "app" || entry.PID != 12 || entry.Message != nil || entry.Audit != want {
		t.Errorf("got %s", converted)
	}

	for _, unchanged := range []string{
		`{"message":"checkpoint starting"}`,
		`{"message":"syntax error at AUDIT: SESSION,1,1,READ,SELECT,,,x,y"}`,
		`{"message":"AUDIT: SESSION,1,1,READ"}`,
		`{"message":"AUDIT: SESSION,1,1,READ,SELECT,,,\"cut off`,
		`not JSON with AUDIT: in it`,
	} {
		if got := string(convertEntry([]byte(unchanged))); got != unchanged {
			t.Errorf("%s became %s", unchanged, got)
		}
	}
}

func TestPasswordHashesAreRemoved(t *testing.T) {
	const scram = "SCRAM-SHA-256$4096:Lh4Mj4meR5bzaA9QyVSkQg==$abgXxxqYkwsaMeHYd3PiOv8K/y8WMM25lV179buCyhE=:y6TuRqZ6LEOwI1wiuTvBKmwwJTkPUrkNDlU6WNot2DM="
	const md5 = "md5a3556571e93b0d20722ba62be61e8c2d"
	for _, message := range []string{
		`AUDIT: SESSION,2,1,READ,SELECT,,,"SELECT worker_create_or_alter_role('a', 'ALTER ROLE a PASSWORD ''` + scram + `''', '` + md5 + `')",<not logged>`,
		"role with password " + scram + " and " + md5,
	} {
		line, _ := json.Marshal(map[string]string{"message": message})
		got := string(convertEntry(line))
		if strings.Contains(got, "4096") || strings.Contains(got, "a3556571") || strings.Count(got, "REDACTED") != 2 {
			t.Errorf("got %s", got)
		}
	}
}

func TestLogPassesEverythingOn(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "log")
	output := &bytes.Buffer{}
	// The second time, the pipes of the first are still there
	for range 2 {
		output.Reset()
		l, err := OpenLog(directory, output)
		if err != nil {
			t.Fatal(err)
		}
		// More than a pipe holds, and the last line has no end
		long := `{"message":"` + strings.Repeat("x", 300_000) + `"}`
		for name, content := range map[string]string{"postgresql.json": long + "\n{\"message\":\"last\"}", "postgresql": "from a command\n"} {
			file, err := os.OpenFile(filepath.Join(directory, name), os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.WriteString(content); err != nil {
				t.Fatal(err)
			}
			file.Close()
		}
		l.Close()
		for _, line := range []string{long, `{"message":"last"}`, "from a command"} {
			if !strings.Contains("\n"+output.String(), "\n"+line+"\n") {
				t.Errorf("a line of %d characters is missing", len(line))
			}
		}
	}
}
