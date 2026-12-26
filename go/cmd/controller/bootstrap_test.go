package controller

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestTerminationSignalReachesMainProcess(t *testing.T) {
	dir := t.TempDir()
	// pg_rewind must not be stopped halfway, so the signal waits for it
	if err := os.WriteFile(filepath.Join(dir, "pg_rewind"), []byte("#!/bin/sh\ntouch started; sleep 0.5; touch rewound\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	exited, err := startCommand([]string{"/bin/sh", "-c", "trap '[ -e rewound ] && touch stopped; exit 7' TERM; ./pg_rewind & while :; do sleep 0.05; done"}, dir, nil)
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
