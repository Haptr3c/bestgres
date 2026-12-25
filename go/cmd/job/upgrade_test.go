package job

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseVersion(t *testing.T) {
	for output, want := range map[string]struct {
		version string
		major   int
	}{
		"postgres (PostgreSQL) 18.7\n":                      {"18.7", 18},
		"postgres (PostgreSQL) 17.2 (Debian 17.2-1.pgdg12)": {"17.2", 17},
		"postgres (PostgreSQL) 19beta1":                     {"19beta1", 19},
	} {
		if version, major, err := parseVersion(output); err != nil || version != want.version || major != want.major {
			t.Errorf("%q: %s, %d, %v", output, version, major, err)
		}
	}
	if _, _, err := parseVersion("something else"); err == nil {
		t.Error("no error for output without a version")
	}
}

func TestCopy(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "source/a/b"), "content")
	if err := os.Symlink("b", filepath.Join(dir, "source/a/link")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-Rf", dir + "/source", dir + "/target"},
		{"-Rf", dir + "/source", dir + "/target"}, // now the target exists
	} {
		if code := Copy(args); code != 0 {
			t.Fatalf("exit code %d", code)
		}
	}
	for _, path := range []string{"target/a/b", "target/a/link", "target/source/a/b"} {
		if content, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(content) != "content" {
			t.Errorf("%s: %q, %v", path, content, err)
		}
	}
	if Copy([]string{"-Rf", dir + "/missing", dir + "/x"}) == 0 {
		t.Error("no error for a missing source")
	}
}

func TestRollback(t *testing.T) {
	root := t.TempDir()
	u := &upgrade{root: root, data: filepath.Join(root, "data"), new: server{major: 19}}
	write(t, u.data+"/PG_VERSION", "18\n")
	write(t, u.data+"/global/pg_control.old", "old")
	write(t, u.path(newDirectory)+"/PG_VERSION", "19\n")
	write(t, u.path(linkedMarker), "")
	for range 2 {
		if err := u.rollback(); err != nil {
			t.Fatal(err)
		}
		if content, err := os.ReadFile(u.data + "/global/pg_control"); err != nil || string(content) != "old" {
			t.Errorf("pg_control: %q, %v", content, err)
		}
		if u.exists(newDirectory) || u.exists(linkedMarker) {
			t.Error("the new database is still there")
		}
	}

	write(t, u.data+"/PG_VERSION", "19\n")
	if err := u.rollback(); err == nil {
		t.Error("rolled back a completed upgrade")
	}
}

func TestFailureOf(t *testing.T) {
	output := `Performing Consistency Checks
-----------------------------
Checking cluster versions                                     ok
Checking for presence of required libraries                   fatal

Your installation references loadable libraries that are missing
Failure, exiting
could not load library "$libdir/postgis-3": ERROR
`
	message := failureOf(output)
	if strings.Contains(message, "cluster versions") || !strings.Contains(message, "postgis-3") || !strings.Contains(message, "required libraries") || strings.Contains(message, "in the file") || strings.Contains(message, ".txt") {
		t.Errorf("message = %q", message)
	}
}

func TestVolumeMustReachTheLastPosition(t *testing.T) {
	control := map[string]string{"Latest checkpoint location": "1/A0000028"}
	for position, want := range map[string]bool{"6979321896": true, "6979321895": true, "6979321897": false, "": false, "x": false} {
		if err := reaches(control, position); (err == nil) != want {
			t.Errorf("position %q: %v", position, err)
		}
	}
}
