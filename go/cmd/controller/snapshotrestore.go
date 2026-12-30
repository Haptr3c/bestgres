package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	"bestgres/pgbackrest"
)

// A volume made from a snapshot has the whole database of the source. Patroni would adopt it as it is, so
// these names keep it away from Patroni until it is prepared. A rename is atomic, so they also say how far
// a preparation got that was interrupted.
const (
	unpreparedSuffix = ".snapshot"
	preparedSuffix   = ".restoring"
	failedSuffix     = ".failed" // Patroni renames the data to this after a failure that it noticed
)

// snapshotRestore is what a dataDirectory needs to start from a volume snapshot
type snapshotRestore struct {
	source   *bestgresv1.SnapshotSource
	settings [][2]string
	// restored is true for a cluster that was completely started once
	restored bool
}

func newSnapshotRestore(bgCluster *bestgresv1.BGCluster) *snapshotRestore {
	restore := bgCluster.Spec.Restore
	if restore == nil || restore.Snapshot == nil {
		return nil
	}
	return &snapshotRestore{
		source:   restore.Snapshot,
		settings: pgbackrest.RecoverySettings(restore, bgCluster.Labels[topology.GroupLabel] != "" || bgCluster.Labels[bgClusterPartOfLabel] != ""),
		restored: checkAnnotation(bgCluster, bgClusterInitializedAnnotation) == "true",
	}
}

// prepareSnapshot turns the data of a snapshot into what Patroni expects from a restore. It returns false if
// the volume is to be handled like any other. Unlike a restore from the repository it cannot start over,
// because there is only this one copy, so it always goes on where it stopped.
func (d *dataDirectory) prepareSnapshot(ctx context.Context) (bool, error) {
	volume := filepath.Dir(d.marker)
	idFile := filepath.Join(volume, snapshotFile)
	content, err := os.ReadFile(idFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	id := string(content)
	initialized, err := d.initialized(ctx)
	if err != nil {
		return false, err
	}
	if id == d.snapshot.source.ID {
		if !initialized {
			return true, d.prepareCopy(volume, idFile)
		}
		// The database exists already, and has changed since the snapshot. Copy it from the primary.
		log.Println("Removing the data of the snapshot, because the database was already restored")
		if err := d.mark(); err != nil {
			return false, err
		}
		for _, suffix := range []string{"", unpreparedSuffix, preparedSuffix, failedSuffix} {
			if err := os.RemoveAll(d.data + suffix); err != nil {
				return false, err
			}
		}
		return false, removeDurably(idFile)
	}
	if initialized || !d.creator || d.snapshot.restored {
		return false, nil
	}
	interrupted, err := exists(d.marker)
	if err != nil {
		return false, err
	}
	if !interrupted {
		// Without its label, Postgres could start from the data, but the result would be damaged
		return false, fmt.Errorf("this volume was not made from the VolumeSnapshot %s with the ID %s", d.snapshot.source.Name, d.snapshot.source.ID)
	}

	log.Println("The container stopped before its database was complete, continuing the restore")
	prepared, err := exists(d.data + preparedSuffix)
	if err != nil {
		return false, err
	}
	for _, suffix := range []string{"", failedSuffix} {
		if prepared {
			break
		}
		if prepared, err = exists(filepath.Join(d.data+suffix, "global", "pg_control")); err != nil {
			return false, err
		}
		if prepared {
			// No server runs, because this pod holds the lock of the volume
			if err := removeAll(filepath.Join(d.data+suffix, "postmaster.pid")); err != nil {
				return false, err
			}
			if err := os.Rename(d.data+suffix, d.data+preparedSuffix); err != nil {
				return false, err
			}
		}
	}
	if !prepared {
		return false, fmt.Errorf("the data of the snapshot is gone from the volume. Delete the BGCluster and its volumes to start over")
	}
	return true, d.resetPatroni(ctx)
}

// prepareCopy prepares the untouched copy of the source
func (d *dataDirectory) prepareCopy(volume, idFile string) error {
	if !d.creator {
		return errNotCreated
	}
	// From here on, an interruption is noticed
	if err := d.mark(); err != nil {
		return err
	}
	prepared, err := exists(d.data + preparedSuffix)
	if err != nil {
		return err
	}
	if !prepared {
		unprepared, err := exists(d.data + unpreparedSuffix)
		if err != nil {
			return err
		}
		if !unprepared {
			if err := os.Rename(d.data, d.data+unpreparedSuffix); err != nil {
				return err
			}
		}
		log.Printf("Preparing the data of the VolumeSnapshot %s", d.snapshot.source.Name)
		if err := d.removeSourceState(volume); err != nil {
			return err
		}
		if err := d.writeRecoveryFiles(d.data + unpreparedSuffix); err != nil {
			return err
		}
		syscall.Sync()
		if err := os.Rename(d.data+unpreparedSuffix, d.data+preparedSuffix); err != nil {
			return err
		}
		syscall.Sync()
	}
	return removeDurably(idFile)
}

// removeSourceState removes what belongs to the source and not to its database. pgBackRest leaves the
// same out of its backups.
func (d *dataDirectory) removeSourceState(volume string) error {
	data := d.data + unpreparedSuffix
	// The new cluster would take WAL files that the source archived for its own
	paths := []string{filepath.Join(volume, "pgbackrest")}
	// Leftovers of upgrades and failed starts
	siblings, err := os.ReadDir(filepath.Dir(d.data))
	if err != nil {
		return err
	}
	for _, sibling := range siblings {
		if path := filepath.Join(filepath.Dir(d.data), sibling.Name()); path != data {
			paths = append(paths, path)
		}
	}
	for _, name := range []string{"postmaster.pid", "postmaster.opts", "standby.signal", "recovery.signal", "backup_label.old", "tablespace_map"} {
		paths = append(paths, filepath.Join(data, name))
	}
	// Postgres gets the WAL from the repository. The last file here can be cut off.
	for _, name := range []string{"pg_wal", "pg_replslot", "pg_dynshmem", "pg_notify", "pg_serial", "pg_snapshots", "pg_stat_tmp", "pg_subtrans"} {
		entries, err := os.ReadDir(filepath.Join(data, name))
		if err != nil && (name == "pg_wal" || !errors.Is(err, fs.ErrNotExist)) {
			return err
		}
		for _, entry := range entries {
			paths = append(paths, filepath.Join(data, name, entry.Name()))
		}
	}
	if err := removeAll(paths...); err != nil {
		return err
	}
	for _, name := range []string{"archive_status", "summaries"} {
		if err := os.Mkdir(filepath.Join(data, "pg_wal", name), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// writeRecoveryFiles tells Postgres where to start, and what to restore to
func (d *dataDirectory) writeRecoveryFiles(data string) error {
	settings := filepath.Join(data, "postgresql.auto.conf")
	content, err := os.ReadFile(settings)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	lines := slices.DeleteFunc(strings.Split(strings.TrimRight(string(content), "\n"), "\n"), func(line string) bool {
		name, _, _ := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		return strings.HasPrefix(name, "recovery_target") || slices.ContainsFunc(d.snapshot.settings, func(setting [2]string) bool { return setting[0] == name })
	})
	for _, setting := range d.snapshot.settings {
		value := strings.NewReplacer(`\`, `\\`, `'`, `''`).Replace(setting[1])
		lines = append(lines, setting[0]+" = '"+value+"'")
	}
	label := strings.TrimRight(d.snapshot.source.LabelFile, "\n") + "\n"
	for name, content := range map[string]string{
		"postgresql.auto.conf": strings.TrimLeft(strings.Join(lines, "\n"), "\n") + "\n",
		"backup_label":         label,
		"recovery.signal":      "",
	} {
		if err := os.WriteFile(filepath.Join(data, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// RunSnapshotRestore puts the prepared data in place. Patroni runs it instead of initdb. It returns the
// exit code.
func RunSnapshotRestore() int {
	data := filepath.Join(os.Getenv("PGROOT"), "data")
	// Only works if it is empty
	if err := os.Remove(data); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Printf("Failed to restore the snapshot: %v", err)
		return 1
	}
	if err := os.Rename(data+preparedSuffix, data); err != nil {
		log.Printf("Failed to restore the snapshot: %v", err)
		return 1
	}
	return 0
}

func removeAll(paths ...string) error {
	for _, path := range paths {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

// writeDurably writes a file so that it survives a failure of the node
func writeDurably(path, content string) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = file.WriteString(content)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func removeDurably(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
