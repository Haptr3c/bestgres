package controller

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestTakeVolumeWaitsForTheOtherPod(t *testing.T) {
	volume := t.TempDir()
	data := filepath.Join(volume, "pgroot", "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	sockets := t.TempDir()
	stale := []string{
		filepath.Join(data, "postmaster.pid"),
		filepath.Join(sockets, ".s.PGSQL.5432"),
		filepath.Join(sockets, ".s.PGSQL.5432.lock"),
	}
	for _, file := range stale {
		if err := os.WriteFile(file, []byte("1\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// A lock belongs to the open file, so another one in the same process counts as another pod
	other, err := os.OpenFile(filepath.Join(volume, ".bestgres.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	taken := make(chan error, 1)
	go func() { taken <- takeVolume(volume, sockets) }()

	select {
	case err := <-taken:
		t.Fatalf("did not wait for the other pod: %v", err)
	case <-time.After(3 * lockRetryInterval):
	}
	for _, file := range stale {
		if _, err := os.Stat(file); err != nil {
			t.Errorf("changed the files of a server that still runs: %v", err)
		}
	}

	other.Close()
	select {
	case err := <-taken:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(processEndDelay + 5*time.Second):
		t.Fatal("still waits after the other pod ended")
	}
	for _, file := range stale {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("the stale %s is still there: %v", file, err)
		}
	}
}

func TestTakeVolumeWhenEmpty(t *testing.T) {
	start := time.Now()
	if err := takeVolume(t.TempDir(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v although nobody else uses the volume", took)
	}
}
