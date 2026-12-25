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

	ctrl "sigs.k8s.io/controller-runtime"
)

var (
	setupLog = ctrl.Log.WithName("setup")
)

func main() {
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
		pooler.RunPooler()
	case "init":
		controller.RunInitController()
	case "job":
		job.Run()
	default:
		setupLog.Error(fmt.Errorf("invalid MODE environment variable: %s", mode), "unable to determine operation mode")
		os.Exit(1)
	}
}

