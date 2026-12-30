// main.go

package main

import (
	"fmt"
	"os"
	"path/filepath"

	controller "bestgres/cmd/controller"
	"bestgres/cmd/job"
	operator "bestgres/cmd/operator"
	"bestgres/cmd/pooler"
	"bestgres/fips"
	"bestgres/pgbackrest"

	ctrl "sigs.k8s.io/controller-runtime"
)

var (
	setupLog = ctrl.Log.WithName("setup")
)

func main() {
	// PostgreSQL runs this in a pod, where MODE is set for the main process
	if len(os.Args) > 1 && os.Args[1] == pgbackrest.StandbyWALGetArgument {
		os.Exit(controller.RunStandbyWALGet(os.Args[2:]))
	}
	// So does Patroni
	if len(os.Args) > 1 && os.Args[1] == pgbackrest.SnapshotRestoreArgument {
		os.Exit(controller.RunSnapshotRestore())
	}
	// pg_upgrade calls us under this name in images without coreutils
	if filepath.Base(os.Args[0]) == "cp" {
		os.Exit(job.Copy(os.Args[1:]))
	}
	mode := os.Getenv("MODE")
	switch mode {
	case "operator":
		operator.RunOperator()
	case "controller":
		controller.RunController()
	case "pooler":
		fips.RequireProvider()
		pooler.RunPooler()
	case "init":
		controller.RunInitController()
	case "job":
		fips.RequireProvider()
		job.Run()
	default:
		setupLog.Error(fmt.Errorf("invalid MODE environment variable: %s", mode), "unable to determine operation mode")
		os.Exit(1)
	}
}

