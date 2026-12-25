// controller.go

package controller

import (
	"log"
	"os"
	"time"
)

const (
	bgClusterRoleLabel        		  = "bgcluster.bestgres.io/role"
	bgClusterNameLabel                = "bgcluster.bestgres.io/name"
	bgClusterPartOfLabel   		      = "bgcluster.bestgres.io/part-of"
	bgClusterInitializedAnnotation 	  = "bgcluster.bestgres.io/initialized"
)

var podName = os.Getenv("POD_NAME")
var namespace = os.Getenv("POD_NAMESPACE")

func init() {
	log.SetOutput(os.Stdout)
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds | log.Lshortfile)
}

// RunController is the main entry point for the controller
func RunController() {
	if os.Getpid() == 1 {
		superviseSelf()
	}

	c := createClient()
	bgCluster := getResources(podName, namespace, c)
	
	// first we run the main container command
	exited := startContainerCommand(bgCluster)
	go func() {
		code := <-exited
		log.Printf("Main process exited with code %d, stopping", code)
		os.Exit(code)
	}()

	// wait for the database to be ready
	// otherwise we can't run any SQL commands
	primary, err := waitForDatabase(5 * time.Minute)
	if err != nil {
		log.Printf("Error waiting for database: %v", err)
		os.Exit(1)
	}

	// The coordinator adds and removes workers. This must not wait for the bootstrap SQL, which
	// can depend on the workers.
	if isPartOfShardedCluster(bgCluster) && isCoordinatorNode(bgCluster) {
		go newCitusManager(bgCluster, c).run()
	}
	bootstrapBGCluster(bgCluster, c, primary)

	// The container lives as long as its main process
	select {}
}
