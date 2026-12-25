package controller

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPreloadCitus(t *testing.T) {
	got := preloadCitus("    shared_preload_libraries: 'bg_mon,pg_stat_statements'\n    pg_hba:\n    - host all all all md5\n")
	want := "    shared_preload_libraries: 'citus,bg_mon,pg_stat_statements'\n    pg_hba:\n    - host all all all md5\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestNodeCredentialsSQLEscapesQuotes(t *testing.T) {
	if got := nodeCredentialsSQL("a'b"); !strings.Contains(got, "'password=a''b'") {
		t.Errorf("password is not escaped: %s", got)
	}
}

func TestTerminationSignalReachesMainProcess(t *testing.T) {
	dir := t.TempDir()
	exited, err := startCommand([]string{"/bin/sh", "-c", "trap 'touch stopped; exit 7' TERM; touch started; while :; do sleep 0.05; done"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("main process did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exited:
		if code != 7 {
			t.Errorf("exit code %d, want 7", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("main process did not stop")
	}
	if _, err := os.Stat(filepath.Join(dir, "stopped")); err != nil {
		t.Error("main process did not run its shutdown handler")
	}
}
