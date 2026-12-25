package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"
	"bestgres/topology"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// walGate decides which WAL a member of a sharded standby may replay: everything up to its target,
// which is a restore point, and nothing after it. PostgreSQL cannot do that itself. It can stop at a
// restore point, but going on to the next one would take a restart.
//
// The file that has the restore point is handed out with everything after the restore point set to
// zero. To PostgreSQL that is the current end of the WAL, so it waits there and asks for the file
// again. Once the target has moved, it gets the complete file and continues.
type walGate struct {
	dir string
	// fetch gets a file from the source's repository
	fetch func(name, destination string) error
	// dump writes the records between two positions to w, one per line
	dump func(dir string, target *topology.StandbyTarget, w io.Writer) error
}

// errHeld means that the WAL cannot be replayed yet
var errHeld = errors.New("held back until the next restore point")

const (
	gateTargetFile = "target.json"
	gateStopFile   = "stop.json"
)

// gateStop is the exact place of a target in the WAL
type gateStop struct {
	Name string `json:"name"`
	// Start and End of the restore point's record. End is the start of the next record.
	Start topology.LSN `json:"start"`
	End   topology.LSN `json:"end"`
}

var walFileName = regexp.MustCompile(`^[0-9A-F]{24}$`)

func newWALGate() *walGate {
	return &walGate{dir: pgbackrest.StandbyGateDir, fetch: fetchSourceWAL, dump: dumpWAL}
}

// RunStandbyWALGet is the restore_command of the members of a sharded standby. It returns the exit code.
func RunStandbyWALGet(args []string) int {
	if len(args) != 2 {
		log.Printf("Standby: expected a WAL file name and a destination, got %q", args)
		return 1
	}
	err := newWALGate().get(args[0], args[1])
	if err == nil {
		return 0
	}
	// PostgreSQL asks every few seconds, and usually there is nothing new
	var exit *exec.ExitError
	if !errors.Is(err, errHeld) && !errors.As(err, &exit) {
		log.Printf("Standby: %s: %v", args[0], err)
	}
	return 1
}

func (g *walGate) get(name, destination string) error {
	if !walFileName.MatchString(name) {
		return g.fetch(name, destination) // timeline history
	}
	target := &topology.StandbyTarget{}
	if found, err := readJSON(filepath.Join(g.dir, gateTargetFile), target); err != nil {
		return err
	} else if !found {
		return errHeld
	}
	number, err := topology.SegmentNumber(name, target.SegmentSize)
	if err != nil {
		return err
	}
	if number < int64(target.From)/target.SegmentSize {
		return g.fetch(name, destination)
	}
	// Nothing from here on may be handed out before it is clear where to stop
	stop, err := g.locate(target)
	if err != nil {
		return err
	}
	switch last := int64(stop.End) / target.SegmentSize; {
	case number < last:
		return g.fetch(name, destination)
	case number > last:
		return errHeld
	}

	cached := filepath.Join(g.dir, "cut-"+target.Name+"-"+name)
	if _, err := os.Stat(cached); os.IsNotExist(err) {
		if err := g.cut(name, cached, int64(stop.End)%target.SegmentSize); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return copyFile(cached, destination)
}

// cut fetches a WAL file and clears it from an offset on.
func (g *walGate) cut(name, cached string, offset int64) error {
	old, err := filepath.Glob(filepath.Join(g.dir, "cut-*"))
	if err != nil {
		return err
	}
	for _, file := range old {
		if err := os.Remove(file); err != nil {
			return err
		}
	}
	partial := filepath.Join(g.dir, "cut-partial")
	if err := g.fetch(name, partial); err != nil {
		return err
	}
	file, err := os.OpenFile(partial, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	// Growing a file fills it with zeros
	if err := file.Truncate(offset); err != nil {
		return err
	}
	if err := file.Truncate(info.Size()); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(partial, cached)
}

// locate finds the target in the WAL.
func (g *walGate) locate(target *topology.StandbyTarget) (*gateStop, error) {
	stop := &gateStop{}
	path := filepath.Join(g.dir, gateStopFile)
	if found, err := readJSON(path, stop); err != nil {
		return nil, err
	} else if found && stop.Name == target.Name {
		return stop, nil
	}

	dir, err := os.MkdirTemp(g.dir, "locate-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	for n := int64(target.From) / target.SegmentSize; n <= (int64(target.To)-1)/target.SegmentSize; n++ {
		name := topology.SegmentName(target.Timeline, n, target.SegmentSize)
		if err := g.fetch(name, filepath.Join(dir, name)); err != nil {
			return nil, fmt.Errorf("fetching %s to find restore point %s: %w", name, target.Name, err)
		}
	}

	finder := &restorePointFinder{suffix: "desc: RESTORE_POINT " + target.Name}
	reader, writer := io.Pipe()
	dumped := make(chan error, 1)
	go func() {
		err := g.dump(dir, target, writer)
		writer.CloseWithError(err)
		dumped <- err
	}()
	err = finder.read(reader)
	reader.Close() // stops the dump if it still runs
	dumpErr := <-dumped
	if err != nil {
		return nil, fmt.Errorf("restore point %s was not found in the WAL: %w", target.Name, errors.Join(err, dumpErr))
	}
	stop = &gateStop{Name: target.Name, Start: finder.start, End: finder.end}
	return stop, writeJSON(path, stop)
}

// restorePointFinder reads the output of pg_waldump
type restorePointFinder struct {
	suffix     string
	start, end topology.LSN
}

var recordLSN = regexp.MustCompile(`, lsn: ([0-9A-F]+/[0-9A-F]+), `)

func (f *restorePointFinder) read(r io.Reader) error {
	lines := bufio.NewReader(r)
	for {
		line, err := lines.ReadString('\n')
		if match := recordLSN.FindStringSubmatch(line); match != nil {
			lsn, err := topology.ParseLSN(match[1])
			if err != nil {
				return err
			}
			if f.start != 0 {
				f.end = lsn
				return nil
			}
			if strings.HasSuffix(strings.TrimSpace(line), f.suffix) {
				f.start = lsn
			}
		}
		if err != nil {
			return err
		}
	}
}

func dumpWAL(dir string, target *topology.StandbyTarget, w io.Writer) error {
	timeline, err := strconv.ParseUint(target.Timeline, 16, 32)
	if err != nil {
		return err
	}
	cmd := exec.Command("pg_waldump", "-p", dir, "-t", fmt.Sprint(timeline), "-s", target.From.String(), "-e", target.To.String())
	stderr := &strings.Builder{}
	cmd.Stdout, cmd.Stderr = w, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pg_waldump: %w: %s", err, firstLine(stderr.String()))
	}
	return nil
}

func fetchSourceWAL(name, destination string) error {
	cmd := exec.Command("pgbackrest", "--config="+pgbackrest.RestoreConfigPath, "--stanza="+pgbackrest.Stanza, "archive-get", name, destination)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// standbyGateRunner keeps the target of this pod's walGate current. On the coordinator it also looks
// for new restore points. It has to run before the database is up, because a restored backup needs
// WAL to become usable.
type standbyGateRunner struct {
	client.Client
	cluster     types.NamespacedName
	coordinator bool
	dir         string
	written     string // annotation that is in the file
	point       *topology.StandbyPoint
	pointDir    string // WAL directory in which point was found
	nextSearch  time.Time

	// Replaced in tests
	pgbackrest func(args ...string) (string, error)
	publish    func(ctx context.Context, point string) error
}

const (
	standbySearchInterval = 15 * time.Second
	// standbyFirstSearchInterval applies while there is no restore point, because then all WAL
	// directories are searched
	standbyFirstSearchInterval = time.Minute
)

func runStandbyGateLoop(c client.Client, bgCluster *bestgresv1.BGCluster) {
	r := &standbyGateRunner{
		Client:      c,
		cluster:     client.ObjectKeyFromObject(bgCluster),
		coordinator: isCoordinatorNode(bgCluster),
		dir:         pgbackrest.StandbyGateDir,
		pgbackrest:  querySourceRepository,
		publish: func(_ context.Context, point string) error {
			return updateAnnotations(c, podName, namespace, map[string]string{topology.StandbyPointAnnotation: point})
		},
	}
	for {
		done, err := r.step(context.Background())
		if err != nil {
			log.Printf("Standby: %v", err)
		}
		if done {
			return
		}
		time.Sleep(standbyPollInterval)
	}
}

func (r *standbyGateRunner) step(ctx context.Context) (done bool, err error) {
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, r.cluster, bgCluster); err != nil {
		return false, fmt.Errorf("reading the cluster: %w", err)
	}
	if standbyPromoted(bgCluster) {
		return true, nil
	}
	if encoded := bgCluster.Annotations[topology.StandbyTargetAnnotation]; encoded != "" && encoded != r.written {
		target := &topology.StandbyTarget{}
		if err := json.Unmarshal([]byte(encoded), target); err != nil {
			return false, fmt.Errorf("reading the target: %w", err)
		}
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			return false, err
		}
		if err := writeJSON(filepath.Join(r.dir, gateTargetFile), target); err != nil {
			return false, err
		}
		log.Printf("Standby: may replay up to restore point %s", target.Name)
		r.written = encoded
	}
	if !r.coordinator || time.Now().Before(r.nextSearch) {
		return false, nil
	}

	r.nextSearch = time.Now().Add(standbySearchInterval)
	found, err := r.search()
	if err != nil {
		return false, fmt.Errorf("looking for restore points of the source: %w", err)
	}
	if r.point == nil && found == nil {
		r.nextSearch = time.Now().Add(standbyFirstSearchInterval)
	}
	if found == nil {
		return false, nil
	}
	encoded, err := json.Marshal(found)
	if err != nil {
		return false, err
	}
	if err := r.publish(ctx, string(encoded)); err != nil {
		return false, err
	}
	r.point = found
	return false, nil
}

// search returns the newest restore point in the repository if it is a new one.
func (r *standbyGateRunner) search() (*topology.StandbyPoint, error) {
	output, err := r.pgbackrest("--output=json", "info")
	if err != nil {
		return nil, err
	}
	info, err := parseInfo(output)
	if err != nil || len(info.Archive) == 0 {
		return nil, err
	}
	root := "archive/" + pgbackrest.Stanza + "/" + info.Archive[len(info.Archive)-1].ID
	dirs, err := r.list(root, walDirectoryName)
	if err != nil {
		return nil, err
	}
	for i := len(dirs) - 1; i >= 0 && dirs[i] >= r.pointDir; i-- {
		files, err := r.list(root+"/"+dirs[i], standbyPointFile)
		if err != nil {
			return nil, err
		}
		if len(files) == 0 {
			continue
		}
		output, err := r.pgbackrest("repo-get", root+"/"+dirs[i]+"/"+files[len(files)-1])
		if err != nil {
			return nil, err
		}
		point := &topology.StandbyPoint{}
		if err := json.Unmarshal([]byte(output), point); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", files[len(files)-1], err)
		}
		r.pointDir = dirs[i]
		if r.point != nil && r.point.Name == point.Name {
			return nil, nil
		}
		return point, nil
	}
	return nil, nil
}

// list returns the matching names in a directory of the repository, in order.
func (r *standbyGateRunner) list(dir string, name *regexp.Regexp) ([]string, error) {
	output, err := r.pgbackrest("repo-ls", dir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, line := range strings.Fields(output) { // sorted by pgBackRest
		if name.MatchString(line) {
			names = append(names, line)
		}
	}
	return names, nil
}

var (
	walDirectoryName = regexp.MustCompile(`^[0-9A-F]{16}$`)
	// The offset of a real backup label is a multiple of 8
	standbyPointFile = regexp.MustCompile(`^[0-9A-F]{24}\.[0-9A-F]{7}[13579BDF]\.backup$`)
)

// standbyPointFileName makes the description of a restore point look like a backup label. Those are
// the only files that pgBackRest stores next to the WAL without changing them, and it does not matter
// whether a backup is running. The odd offset keeps it apart from real ones. PostgreSQL never reads them.
func standbyPointFileName(point *topology.StandbyPoint, position topology.LSN) string {
	return fmt.Sprintf("%s.%08X.backup",
		topology.SegmentName(point.Members[0].Timeline, int64(position)/point.SegmentSize, point.SegmentSize),
		int64(position)%point.SegmentSize|1)
}

// publishStandbyPoint puts the description of a restore point into the coordinator's backup repository.
func publishStandbyPoint(point *topology.StandbyPoint, position topology.LSN) error {
	dir, err := os.MkdirTemp("", "standby-point-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, standbyPointFileName(point, position))
	if err := writeJSON(path, point); err != nil {
		return err
	}
	_, err = runPgbackrest("--no-archive-async", "archive-push", path)
	return err
}

func standbyPromoted(bgCluster *bestgresv1.BGCluster) bool {
	return bgCluster.Status.Standby != nil && bgCluster.Status.Standby.Phase == bestgresv1.StandbyPromoted
}

// readJSON returns false if the file does not exist.
func readJSON(path string, value any) (bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, value); err != nil {
		return false, fmt.Errorf("reading %s: %w", path, err)
	}
	return true, nil
}

// writeJSON replaces the file in one step, so that a reader never sees half of it.
func writeJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".new", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

func copyFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	destination, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(destination, source); err != nil {
		destination.Close()
		return err
	}
	return destination.Close()
}
