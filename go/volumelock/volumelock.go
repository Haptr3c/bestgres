// Package volumelock keeps two pods from using the same database files
package volumelock

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const (
	// lockRetryInterval is how often a waiting pod checks whether the volume is free
	lockRetryInterval = 200 * time.Millisecond
	// processEndDelay is how long the last processes of the previous container may take to end. The
	// kernel releases the lock when PID 1 ends, and only then kills the others.
	processEndDelay = 2 * time.Second
)

// volumeLock is held until this process ends. It must stay reachable, because Go closes files that
// are not.
var volumeLock *os.File

// Take waits until no other pod uses the volume. When a pod is deleted by force, Kubernetes
// starts its successor while the old one is still shutting down. Two servers on the same files
// destroy the database, and Postgres does not notice, because its own check cannot see processes
// and shared memory of another container.
//
// sockets is the directory of the Unix sockets, which survives a restart of the container if it is on
// a volume of the pod.
//
// It must run in PID 1, so that the lock lasts as long as the container.
func Take(volume, sockets string) error {
	file, err := os.OpenFile(filepath.Join(volume, ".bestgres.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	waited := false
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("cannot lock %s: %w", file.Name(), err)
		}
		if !waited {
			log.Println("Another pod still uses the volume, waiting for it to end")
			waited = true
		}
		time.Sleep(lockRetryInterval)
	}
	if waited {
		time.Sleep(processEndDelay)
		log.Println("The volume is free")
	}
	volumeLock = file

	// Left behind by a server that was killed. The process ID in these files can belong to another
	// process in this container, and then Postgres refuses to start. Patroni works around that for all
	// of them, but only while it finds postmaster.pid, so none may stay.
	for _, file := range []string{
		filepath.Join(volume, "pgroot", "data", "postmaster.pid"),
		filepath.Join(sockets, ".s.PGSQL.5432.lock"),
		filepath.Join(sockets, ".s.PGSQL.5432"),
	} {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
