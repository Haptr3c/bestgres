package job

import (
	"bestgres/dbjob"
	"bestgres/volumelock"
	"bestgres/extensions"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A version upgrade happens in steps, each in a pod of its own, while the database is stopped. The
// volume shows how far it got, so every step can be repeated after it was interrupted:
//
//	data          the database
//	data-new      made by the link step, shares the table files with data
//	upgrade-linked  exists when data-new is complete. Until the commit step starts, data still works
//	data-old      what the commit step replaced, deleted at the end of it
const (
	newDirectory    = "data-new"
	oldDirectory    = "data-old"
	linkedMarker    = "upgrade-linked"
	copiedServer    = "/old-server"
	serverRoot      = "/usr/lib/postgresql"
	serverShareRoot = "/usr/share/postgresql"
)

// server is an installation of one major version
type server struct {
	bin   string
	major int
}

func installedServer(root string, major int) server {
	return server{bin: filepath.Join(root, serverRoot, strconv.Itoa(major), "bin"), major: major}
}

// libraryPath lets the server find the libraries of extension images, which are mounted below root.
// The path is spelled out, because $libdir would have to survive the shells of pg_ctl and pg_upgrade.
func (s server) libraryPath(root string) []string {
	directories, err := filepath.Glob(filepath.Join(root, "*", "lib"))
	if err != nil || len(directories) == 0 {
		return nil
	}
	return []string{"-c dynamic_library_path=" + strings.Join(append([]string{filepath.Join(filepath.Dir(s.bin), "lib")}, directories...), ":")}
}

func (s server) program(name string) string { return filepath.Join(s.bin, name) }

// serverVersion reports what the image contains
func serverVersion(ctx context.Context) (*dbjob.Result, error) {
	postgres := program("postgres")
	output, err := exec.CommandContext(ctx, postgres, "--version").Output()
	if err != nil {
		return nil, permanent("the image has no working PostgreSQL: %w", err)
	}
	version, major, err := parseVersion(string(output))
	if err != nil {
		return nil, permanentError{err}
	}
	result := &dbjob.Result{Message: "PostgreSQL " + version, Version: version, Major: major}
	for _, share := range []string{filepath.Join(filepath.Dir(filepath.Dir(postgres)), "share"), filepath.Join(serverShareRoot, strconv.Itoa(major))} {
		control, err := os.ReadFile(filepath.Join(share, "extension", "citus.control"))
		if err != nil {
			continue
		}
		if found := regexp.MustCompile(`(?m)^default_version\s*=\s*'([^']+)'`).FindSubmatch(control); found != nil {
			result.CitusVersion = string(found[1])
		}
	}
	return result, nil
}

func parseVersion(output string) (string, int, error) {
	found := regexp.MustCompile(`\(PostgreSQL\) ((\d+)\S*)`).FindStringSubmatch(output)
	if found == nil {
		return "", 0, fmt.Errorf("cannot read the PostgreSQL version from %q", strings.TrimSpace(output))
	}
	major, err := strconv.Atoi(found[2])
	return found[1], major, err
}

// copyServer runs in the old image and copies its PostgreSQL to where the upgrade finds it. So no
// image has to contain two versions.
func copyServer(dataDir string) (*dbjob.Result, error) {
	major, err := dataVersion(dataDir)
	if errors.Is(err, fs.ErrNotExist) {
		return &dbjob.Result{Message: "nothing to copy"}, nil
	} else if err != nil {
		return nil, err
	}
	if _, err := os.Stat(installedServer("", major).program("postgres")); err != nil {
		return &dbjob.Result{Message: "nothing to copy"}, nil // Already upgraded, or a problem that the next step reports
	}
	for _, root := range []string{serverRoot, serverShareRoot} {
		source := filepath.Join(root, strconv.Itoa(major))
		if _, err := os.Stat(source); err != nil {
			continue
		}
		if err := copyTree(source, filepath.Join(copiedServer, source)); err != nil {
			return nil, err
		}
	}
	return &dbjob.Result{Message: fmt.Sprintf("copied PostgreSQL %d", major)}, nil
}

// copyTree copies files, directories and links. It accepts files that exist, for a second attempt.
func copyTree(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			return os.MkdirAll(destination, info.Mode().Perm()|0o700)
		case info.Mode()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Remove(destination); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			return os.Symlink(link, destination)
		case info.Mode().IsRegular():
			return copyFile(path, destination, info.Mode().Perm())
		}
		return nil
	})
}

func copyFile(source, target string, mode fs.FileMode) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode|0o200)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Copy stands in for "cp -R", which pg_upgrade calls and small images do not have
func Copy(args []string) int {
	paths := []string{}
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			paths = append(paths, arg)
		}
	}
	if len(paths) != 2 {
		fmt.Fprintln(os.Stderr, "cp: expected a source and a target")
		return 1
	}
	if info, err := os.Stat(paths[1]); err == nil && info.IsDir() {
		paths[1] = filepath.Join(paths[1], filepath.Base(paths[0]))
	}
	if err := copyTree(paths[0], paths[1]); err != nil {
		fmt.Fprintln(os.Stderr, "cp:", err)
		return 1
	}
	return 0
}

// upgrade works on the volume of a stopped primary
type upgrade struct {
	root    string // the parent of the data directory
	data    string
	scratch string // short-lived files and the socket
	new     server
}

func newUpgrade(ctx context.Context, dataDir string) (*upgrade, error) {
	version, err := serverVersion(ctx)
	if err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp("", "upgrade")
	if err != nil {
		return nil, err
	}
	u := &upgrade{root: filepath.Dir(dataDir), data: dataDir, scratch: scratch,
		new: server{bin: filepath.Dir(program("postgres")), major: version.Major}}
	if err := os.WriteFile(filepath.Join(scratch, "pg_hba.conf"), []byte("local all all trust\n"), 0o600); err != nil {
		return nil, err
	}
	// The commands run in here, because pg_upgrade leaves files in its working directory
	return u, os.Chdir(scratch)
}

func runUpgrade(ctx context.Context, op, position string) (*dbjob.Result, error) {
	// Before anything else, so that all files belong to the right user
	if err := dropRoot(); err != nil {
		return nil, err
	}
	u, err := newUpgrade(ctx, os.Getenv(dbjob.DataDirVariable))
	if err != nil {
		return nil, err
	}
	// The pods of the cluster are gone from Kubernetes, but after a forced delete one can still run
	if err := volumelock.Take(filepath.Dir(u.root), u.scratch); err != nil {
		return nil, err
	}
	switch op {
	case dbjob.OpUpgradeLink:
		if err := u.provideCopy(); err != nil {
			return nil, err
		}
		return u.link(ctx, position)
	case dbjob.OpUpgradeCommit:
		return u.commit(ctx)
	}
	return &dbjob.Result{Message: "rolled back"}, u.rollback()
}

func (u *upgrade) path(name string) string { return filepath.Join(u.root, name) }

func (u *upgrade) exists(name string) bool {
	_, err := os.Stat(u.path(name))
	return err == nil
}

func dataVersion(dir string) (int, error) {
	content, err := os.ReadFile(filepath.Join(dir, "PG_VERSION"))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(content)))
}

// link makes the new data directory. If anything goes wrong, rollback makes the old one work again.
func (u *upgrade) link(ctx context.Context, position string) (*dbjob.Result, error) {
	major, err := dataVersion(u.data)
	if err != nil {
		if u.exists(linkedMarker) || u.exists(oldDirectory) {
			return u.linked(ctx, newDirectory)
		}
		return nil, permanent("the volume has no database: %w", err)
	}
	if major == u.new.major {
		return u.linked(ctx, filepath.Base(u.data))
	}
	if u.exists(linkedMarker) {
		return u.linked(ctx, newDirectory)
	}
	if err := u.rollback(); err != nil {
		return nil, err
	}

	old := installedServer(copiedServer, major)
	if _, err := os.Stat(old.program("postgres")); err != nil {
		old = installedServer("", major) // Some images contain several versions
	}
	if output, err := exec.CommandContext(ctx, old.program("postgres"), "--version").CombinedOutput(); err != nil {
		return nil, permanent("PostgreSQL %d does not run in the new image: %w: %s", major, err, shorten(string(output)))
	}
	for _, signal := range []string{"standby.signal", "recovery.signal"} {
		if _, err := os.Stat(filepath.Join(u.data, signal)); err == nil {
			return nil, permanent("the volume belongs to a replica, not to the primary")
		}
	}
	control, err := u.controlData(ctx, old, u.data)
	if err != nil {
		return nil, err
	}
	switch state := control["Database cluster state"]; state {
	case "shut down", "in production", "shutting down", "in crash recovery":
	default:
		return nil, permanent("the database is not a primary that was stopped, but %q", state)
	}
	stopped := control["Database cluster state"] == "shut down"
	if stopped {
		if err := reaches(control, position); err != nil {
			return nil, err
		}
	}

	if err := u.prepareOld(ctx, old); err != nil {
		return nil, err
	}
	if !stopped {
		// Only the recovery that just ran finds the end of the write-ahead log
		recovered, err := u.controlData(ctx, old, u.data)
		if err != nil {
			return nil, err
		}
		if err := reaches(recovered, position); err != nil {
			return nil, err
		}
	}
	options, err := u.settings(ctx, old)
	if err != nil {
		return nil, err
	}
	if err := u.createNew(ctx, control); err != nil {
		return nil, err
	}
	private := u.privateOptions()
	log.Printf("Upgrading PostgreSQL from %d to %d", major, u.new.major)
	output, err := u.run(ctx, u.new.program("pg_upgrade"),
		"--old-bindir", old.bin, "--new-bindir", u.new.bin,
		"--old-datadir", u.data, "--new-datadir", u.path(newDirectory),
		"--old-options", strings.Join(slices.Concat(private, old.libraryPath(extensions.OldMountDir)), " "),
		"--new-options", strings.Join(slices.Concat(private, options, u.new.libraryPath(extensions.MountDir)), " "),
		"--socketdir", u.scratch, "--username", "postgres", "--link", "--jobs", strconv.Itoa(min(runtime.NumCPU(), 8)))
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, permanentError{errors.New(u.explain(output))}
	}
	if err := u.keepSettings(ctx); err != nil {
		return nil, err
	}
	if err := os.WriteFile(u.path(linkedMarker), nil, 0o600); err != nil {
		return nil, err
	}
	syscall.Sync()
	return u.linked(ctx, newDirectory)
}

// reaches fails if the volume ends before the position in the write-ahead log that the last primary
// recorded, because the other volumes, which are deleted later, could then have writes that this one lacks
func reaches(control map[string]string, position string) error {
	if position == "" {
		return permanent("the last position of the primary is not known")
	}
	wanted, err := strconv.ParseUint(position, 10, 64)
	if err != nil {
		return permanent("cannot read the last position of the primary: %w", err)
	}
	var high, low uint64
	if _, err := fmt.Sscanf(control["Latest checkpoint location"], "%X/%X", &high, &low); err != nil {
		return permanent("cannot read where the database ends from %q: %w", control["Latest checkpoint location"], err)
	}
	if end := high<<32 | low; end < wanted {
		return permanent("the volume ends at %X/%X, but the primary had reached %X/%X", high, low, wanted>>32, wanted&0xffffffff)
	}
	return nil
}

// linked reports the identity of the new database, which Patroni and pgBackRest know the cluster by
func (u *upgrade) linked(ctx context.Context, directory string) (*dbjob.Result, error) {
	control, err := u.controlData(ctx, u.new, u.path(directory))
	if err != nil {
		return nil, err
	}
	return &dbjob.Result{Message: "ready to switch", SystemID: control["Database system identifier"]}, nil
}

// rollback makes the old database work again
func (u *upgrade) rollback() error {
	major, err := dataVersion(u.data)
	if err != nil || major == u.new.major {
		return permanent("the upgrade was already completed and cannot be rolled back")
	}
	// The new server never ran with the table files that both share, so the old one can still use them
	control := filepath.Join(u.data, "global", "pg_control")
	if err := os.Rename(control+".old", control); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Remove(u.path(linkedMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(u.path(newDirectory))
}

// commit replaces the old database with the new one. There is no way back from here.
func (u *upgrade) commit(ctx context.Context) (*dbjob.Result, error) {
	if u.exists(linkedMarker) && u.exists(newDirectory) {
		if _, err := os.Stat(u.data); err == nil {
			if err := os.Rename(u.data, u.path(oldDirectory)); err != nil {
				return nil, err
			}
		}
		if err := os.Rename(u.path(newDirectory), u.data); err != nil {
			return nil, err
		}
	}
	if major, err := dataVersion(u.data); err != nil || major != u.new.major {
		return nil, permanent("the volume has no upgraded database")
	}

	options := u.new.libraryPath(extensions.MountDir)
	if preload, err := os.ReadFile(filepath.Join(u.data, preloadFile)); err == nil {
		options = append(options, "-c shared_preload_libraries="+string(preload))
	}
	err := u.withServer(ctx, u.new, u.data, options, func(db database) error {
		return eachCitusDatabase(ctx, db, func(db database) error {
			// The metadata waits in tables that the old server filled
			waiting, err := db.lines(ctx, "SELECT 1 WHERE to_regclass('public.pg_dist_partition') IS NOT NULL")
			if err != nil || len(waiting) == 0 {
				return err
			}
			_, err = db.query(ctx, "ALTER EXTENSION citus UPDATE; SELECT citus_finish_pg_upgrade()")
			return err
		})
	})
	if err != nil {
		return nil, err
	}
	if err := os.Remove(filepath.Join(u.data, preloadFile)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.Remove(u.path(linkedMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	log.Print("Deleting the old database")
	if err := os.RemoveAll(u.path(oldDirectory)); err != nil {
		return nil, err
	}
	return u.linked(ctx, filepath.Base(u.data))
}

// preloadFile keeps shared_preload_libraries for the commit step. Patroni sets it later.
const preloadFile = "bestgres-preload"

// prepareOld brings the old database into the state that pg_upgrade needs. That includes a clean
// shutdown, which a killed pod did not have.
func (u *upgrade) prepareOld(ctx context.Context, old server) error {
	return u.withServer(ctx, old, u.data, old.libraryPath(extensions.OldMountDir), func(db database) error {
		prepared, err := db.lines(ctx, "SELECT gid FROM pg_prepared_xacts ORDER BY prepared LIMIT 3")
		if err != nil {
			return err
		}
		if len(prepared) > 0 {
			return permanent("there are prepared transactions, such as %q. Commit or roll them back first", prepared[0])
		}
		return eachCitusDatabase(ctx, db, func(db database) error {
			_, err := db.query(ctx, "SELECT citus_prepare_pg_upgrade()")
			return err
		})
	})
}

func eachCitusDatabase(ctx context.Context, db database, do func(db database) error) error {
	names, err := db.lines(ctx, "SELECT datname FROM pg_database WHERE datallowconn ORDER BY 1")
	if err != nil {
		return err
	}
	for _, name := range names {
		found, err := db.in(name).lines(ctx, "SELECT 1 FROM pg_extension WHERE extname = 'citus'")
		if err != nil {
			return err
		}
		if len(found) == 0 {
			continue
		}
		if err := do(db.in(name)); err != nil {
			return fmt.Errorf("database %s: %w", name, err)
		}
	}
	return nil
}

// settings returns the options for the new server that the old database depends on
func (u *upgrade) settings(ctx context.Context, old server) ([]string, error) {
	options := []string{}
	for _, name := range []string{"shared_preload_libraries", "wal_level", "max_connections", "max_locks_per_transaction",
		"max_prepared_transactions", "max_replication_slots", "max_wal_senders", "max_worker_processes"} {
		output, err := u.command(ctx, old.program("postgres"), "-D", u.data, "-C", name).Output()
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}
		value := strings.ReplaceAll(strings.TrimSpace(string(output)), " ", "")
		if value == "" {
			continue
		}
		if !regexp.MustCompile(`^[\w,./$-]+$`).MatchString(value) {
			return nil, permanent("cannot use the setting %s = %q in the upgrade", name, value)
		}
		options = append(options, "-c "+name+"="+value)
		if name == "shared_preload_libraries" {
			// In the scratch directory for now, because initdb needs an empty one
			if err := os.WriteFile(filepath.Join(u.scratch, preloadFile), []byte(value), 0o600); err != nil {
				return nil, err
			}
		}
	}
	return options, nil
}

// createNew makes an empty database with the same layout as the old one
func (u *upgrade) createNew(ctx context.Context, control map[string]string) error {
	segment, err := strconv.Atoi(control["Bytes per WAL segment"])
	if err != nil {
		return fmt.Errorf("reading the size of WAL segments: %w", err)
	}
	args := []string{"--pgdata", u.path(newDirectory), "--username", "postgres", "--auth", "trust",
		"--wal-segsize", strconv.Itoa(segment >> 20)}
	if control["Data page checksum version"] != "0" {
		args = append(args, "--data-checksums")
	} else if u.new.major >= 18 {
		args = append(args, "--no-data-checksums")
	}
	output, err := u.run(ctx, u.new.program("initdb"), args...)
	if err != nil {
		return fmt.Errorf("initdb: %w: %s", err, shorten(output))
	}
	return nil
}

// keepSettings takes over what was set with ALTER SYSTEM, except for settings that no longer exist.
// Patroni writes all other configuration.
func (u *upgrade) keepSettings(ctx context.Context) error {
	if err := copyFile(filepath.Join(u.scratch, preloadFile), filepath.Join(u.path(newDirectory), preloadFile), 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	const name = "postgresql.auto.conf"
	content, err := os.ReadFile(filepath.Join(u.data, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	kept := []string{}
	for _, line := range strings.Split(string(content), "\n") {
		setting, _, found := strings.Cut(line, "=")
		setting = strings.TrimSpace(setting)
		// Settings of extensions have a dot and are accepted by every version
		if found && !strings.HasPrefix(setting, "#") && !strings.Contains(setting, ".") {
			if err := u.command(ctx, u.new.program("postgres"), "-D", u.path(newDirectory), "-C", setting).Run(); err != nil {
				log.Printf("Leaving out the setting %s, which PostgreSQL %d does not have", setting, u.new.major)
				continue
			}
		}
		kept = append(kept, line)
	}
	return os.WriteFile(filepath.Join(u.path(newDirectory), name), []byte(strings.Join(kept, "\n")), 0o600)
}

// privateOptions keep everybody else out while a server runs for the upgrade, and keep it from
// changing anything outside
func (u *upgrade) privateOptions() []string {
	return []string{
		"-c listen_addresses=", "-c ssl=off", "-c archive_mode=off", "-c synchronous_standby_names=",
		// With audit logging, the log would go to a directory that only database pods have
		"-c logging_collector=off", "-c log_destination=stderr",
		"-c hba_file=" + filepath.Join(u.scratch, "pg_hba.conf"),
		// The other members of a sharded cluster are stopped too
		"-c citus.recover_2pc_interval=-1", "-c citus.distributed_deadlock_detection_factor=-1",
	}
}

func (u *upgrade) withServer(ctx context.Context, s server, dataDir string, options []string, do func(db database) error) (err error) {
	options = append(append(u.privateOptions(), "-c unix_socket_directories="+u.scratch, "-c port=5432"), options...)
	logFile := filepath.Join(u.scratch, "server.log")
	if output, err := u.run(ctx, s.program("pg_ctl"), "start", "--wait", "--timeout=86400", "--pgdata", dataDir,
		"--log", logFile, "--options", strings.Join(options, " ")); err != nil {
		content, _ := os.ReadFile(logFile)
		log.Printf("Log of the server:\n%s", content)
		return fmt.Errorf("PostgreSQL %d does not start: %w: %s", s.major, err, lastProblem(string(content), output))
	}
	defer func() {
		// Also when the pod is being stopped
		stopping, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		if output, stopErr := u.run(stopping, s.program("pg_ctl"), "stop", "--wait", "--timeout=600", "--mode=fast", "--pgdata", dataDir); stopErr != nil && err == nil {
			err = fmt.Errorf("PostgreSQL %d does not stop: %w: %s", s.major, stopErr, shorten(output))
		}
	}()
	return do(database{host: u.scratch, name: "postgres"}.with("citus.enable_ddl_propagation=off"))
}

func (u *upgrade) controlData(ctx context.Context, s server, dataDir string) (map[string]string, error) {
	output, err := u.command(ctx, s.program("pg_controldata"), "--pgdata", dataDir).Output()
	if err != nil {
		return nil, fmt.Errorf("pg_controldata: %w", err)
	}
	return parseControlData(string(output)), nil
}

func parseControlData(output string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		if name, value, found := strings.Cut(line, ":"); found {
			values[name] = strings.TrimSpace(value)
		}
	}
	return values
}

// command prepares a server program
func (u *upgrade) command(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = u.scratch
	cmd.Env = append(os.Environ(), "LC_ALL=C", "PATH="+u.scratch+"/bin:"+os.Getenv("PATH"))
	return cmd
}

func (u *upgrade) run(ctx context.Context, path string, args ...string) (string, error) {
	cmd := u.command(ctx, path, args...)
	var output bytes.Buffer
	cmd.Stdout = io.MultiWriter(os.Stdout, &output)
	cmd.Stderr = cmd.Stdout
	// A server that pg_ctl started must not keep us waiting
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return output.String(), err
}

// provideCopy puts our stand-in for cp in the PATH of pg_upgrade
func (u *upgrade) provideCopy() error {
	if _, err := exec.LookPath("cp"); err == nil {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(u.scratch, "bin"), 0o700); err != nil {
		return err
	}
	return os.Symlink(self, filepath.Join(u.scratch, "bin", "cp"))
}

// explain finds the reason in the output of pg_upgrade, and in the files that it points to
func (u *upgrade) explain(output string) string {
	_ = filepath.WalkDir(filepath.Join(u.path(newDirectory), "pg_upgrade_output.d"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil || len(content) == 0 {
			return nil
		}
		if len(content) > 20000 {
			content = content[len(content)-20000:]
		}
		log.Printf("%s:\n%s", entry.Name(), content)
		if filepath.Ext(path) == ".txt" {
			output += "\n" + string(content)
		}
		return nil
	})
	return failureOf(output)
}

// failureOf leaves out the checks that passed, and the names of files that go away with the Job
func failureOf(output string) string {
	kept := []string{}
	for _, line := range strings.Split(strings.ReplaceAll(output, "\r", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasSuffix(line, " ok") || strings.HasPrefix(line, "---") ||
			line == "Failure, exiting" || line == "Performing Consistency Checks" || line == "Performing Upgrade" ||
			strings.HasSuffix(line, " in the file:") || (strings.HasPrefix(line, "/") && strings.HasSuffix(line, ".txt")) {
			continue
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return "pg_upgrade failed. See the log of the Job"
	}
	return "pg_upgrade failed: " + strings.Join(strings.Fields(strings.Join(kept, " ")), " ")
}

func lastProblem(serverLog, output string) string {
	lines := strings.Split(strings.TrimSpace(serverLog), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if _, message, found := strings.Cut(lines[i], "FATAL:"); found {
			return strings.TrimSpace(message)
		}
	}
	return shorten(output)
}

// dropRoot continues as the owner of the database files, if the image starts as root
func dropRoot() error {
	if os.Geteuid() != 0 {
		return nil
	}
	account, err := user.Lookup("postgres")
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(account.Uid)
	gid, _ := strconv.Atoi(account.Gid)
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return err
	}
	if err := syscall.Setgid(gid); err != nil {
		return err
	}
	return syscall.Setuid(uid)
}

// finishUpgrade updates the extensions and collects the statistics that pg_upgrade does not transfer.
// The database is already in use again.
func finishUpgrade(ctx context.Context, db database, spec dbjob.Spec) (*dbjob.Result, error) {
	db = db.with("citus.enable_ddl_propagation=off")
	databases, err := db.lines(ctx, "SELECT datname FROM pg_database WHERE datallowconn ORDER BY 1")
	if err != nil {
		return nil, err
	}
	problems := []string{}
	updated := 0
	for _, name := range databases {
		// Citus first, because it can refuse other statements until its version is right
		statements, err := db.in(name).lines(ctx, `
			SELECT format('ALTER EXTENSION %I UPDATE', name) FROM pg_available_extensions
			WHERE installed_version IS NOT NULL AND installed_version <> default_version
			ORDER BY name <> 'citus', name`)
		if err != nil {
			return nil, err
		}
		for _, statement := range statements {
			log.Printf("%s in database %s", statement, name)
			if _, err := db.in(name).query(ctx, statement); err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				problems = append(problems, fmt.Sprintf("%s in database %s: %v", statement, name, err))
				continue
			}
			updated++
		}
	}
	if spec.Coordinator {
		if err := finishCitus(ctx, db); err != nil {
			return nil, err
		}
	}
	if spec.MajorChanged {
		for _, args := range [][]string{{"--analyze-in-stages", "--missing-stats-only"}, {"--analyze-only"}} {
			cmd := db.with(showShards).command(ctx, "vacuumdb", append([]string{"--all", "--jobs", "4"}, args...)...)
			var stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = os.Stdout, io.MultiWriter(os.Stderr, &stderr)
			if err := cmd.Run(); err != nil {
				return nil, commandError(ctx, "vacuumdb", err, stderr.String())
			}
		}
	}
	message := plural(updated, "extension") + " updated"
	if len(problems) > 0 {
		message += ". Not updated: " + strings.Join(problems, "; ")
	}
	return &dbjob.Result{Message: message}, nil
}
