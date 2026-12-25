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
	bgShardedClusterWorkersAnnotation = "bgshardedcluster.bestgres.io/workers"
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
	
	// first we need to modify the spilo configuration
	hackConfigs(bgCluster)
	// then we run the main container command
	exited := startContainerCommand(bgCluster)
	go func() {
		code := <-exited
		log.Printf("Main process exited with code %d, stopping", code)
		os.Exit(code)
	}()

	// Wait for the database, because the SQL commands below need it. This can take hours when it is
	// restored or copied from the primary, and stopping the container would start that over. But
	// without Patroni nothing happens any more, and Spilo gives up on it after a few crashes.
	for waitForDatabase(5*time.Minute) != nil {
		if _, err := checkPatroniStatus(); err != nil {
			log.Printf("Patroni is not running, stopping: %v", err)
			os.Exit(1)
		}
		log.Println("The database is still not ready")
	}

	// run the appropriate bootstrap commands based on the BGCluster type
	switch {
	case !isPartOfShardedCluster(bgCluster):
		bootstrapStandaloneBGCluster(bgCluster, c)
	case isWorkerNode(bgCluster):
		bootstrapWorkerNode(bgCluster, c)
	case isCoordinatorNode(bgCluster):
		bootstrapCoordinatorNode(bgCluster, c)
	default:
		log.Println("Cannot determine BGCluster type. Exiting.")
		os.Exit(1)
	}

	go runBackupLoop(c, bgCluster.Name)

	// The container lives as long as its main process
	select {}
}
