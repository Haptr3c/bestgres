// Command failure breaks a running Bestgres cluster in many ways while clients write to it, and then
// checks from the recorded history that nothing confirmed was lost and that there never were two
// primaries. See README.md.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

var (
	kindName  = flag.String("kind", "kind", "name of the kind cluster")
	cluster   = flag.String("cluster", "", "BGCluster to break")
	sharded   = flag.String("sharded", "", "BGShardedCluster that -cluster belongs to, to write to all of it")
	image     = flag.String("image", "bestgres/failure:e2e", "image with this program, for the client pod")
	only      = flag.String("faults", "", "faults to inject, separated by commas (default: all that hit one cluster and need nothing special)")
	rounds    = flag.Int("rounds", 1, "how often to inject every fault")
	duration  = flag.Duration("duration", 0, "inject the faults in random order for this long, instead of -rounds")
	newCA     = flag.Duration("new-ca-every", 0, "with -duration, also replace the CA of the operator this often")
	user      = flag.String("user", "", "entry of spec.users that the clients log in as (default: the superuser). No login may fail then")
	pooler    = flag.Bool("pooler", false, "some clients use the pooler. Needs -user")
	outDir    = flag.String("out", "", "directory for histories and results")
	expect    = flag.String("expect", "safe", "safe fails on any violation, report only reports them")
	maxOutage = flag.Duration("max-outage", 0, "longest time without a confirmed write that is accepted (default: any)")
	workers   = flag.Int("workers", 4, "workers for each target")
	pause     = flag.Duration("pause", 40*time.Millisecond, "average pause of a worker between two operations")
	recovery  = flag.Duration("recovery", 7*time.Minute, "how long the cluster may take to recover. Kubernetes waits up to 5 minutes before it restarts a container that failed often")
	container = flag.String("container", "", "main container of the pods (default: name of the cluster)")
)

func main() {
	// Commands inside the client pod come first, the test itself is the default
	flag.Parse()
	var err error
	switch args := flag.Args(); {
	case len(args) == 0:
		err = test()
	case args[0] == "setup":
		err = setup(args[1], *sharded != "")
	case args[0] == "load":
		err = load(strings.Split(args[1], ","), *workers, *pause, *sharded != "")
	case args[0] == "ping":
		err = ping(args[1])
	case args[0] == "sleep":
		time.Sleep(24 * time.Hour)
	case args[0] == "clear":
		err = clearFiles()
	case args[0] == "shutdown":
		err = shutdown(args[1:])
	case args[0] == "stop":
		err = os.WriteFile(stopFile, nil, 0o600)
	case args[0] == "history":
		err = printHistory()
	case args[0] == "dump":
		err = dump(args[1], *sharded != "", false)
	case args[0] == "dump-primary":
		err = dump(args[1], *sharded != "", true)
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "FAILED:", err)
		os.Exit(1)
	}
}
