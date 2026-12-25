// controller.go

package controller

import (
	"context"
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

	go serveMetrics(newPgCollector(bgCluster.Name))

	// Wait for the database, because the SQL commands below need it. This can take hours when it is
	// restored or copied from the primary, and stopping the container would start that over. But
	// without Patroni nothing happens any more, and Spilo gives up on it after a few crashes.
	primary, err := waitForDatabase(5 * time.Minute)
	for err != nil {
		if !patroniAnswersOK("/patroni") {
			log.Println("Patroni is not running, stopping")
			os.Exit(1)
		}
		log.Println("The database is still not ready")
		primary, err = waitForDatabase(5 * time.Minute)
	}

	if isPartOfShardedCluster(bgCluster) && bgCluster.Spec.Restore != nil {
		for err := liftCitusFence(context.Background(), queryPsql); err != nil; err = liftCitusFence(context.Background(), queryPsql) {
			log.Printf("Failed to connect the restored member to the others: %v", err)
			time.Sleep(5 * time.Second)
		}
	}

	// The coordinator adds and removes workers. This must not wait for the bootstrap SQL, which
	// can depend on the workers.
	if isPartOfShardedCluster(bgCluster) && isCoordinatorNode(bgCluster) {
		go newCitusManager(bgCluster, c).run()
		go runRestorePointLoop(c, bgCluster)
	}
	// Before the cluster is reported as initialized, so that the pooler works from then on
	access := &poolerAccess{client: c, cluster: bgCluster.Name}
	access.update(context.Background())
	go access.run()

	bootstrapBGCluster(bgCluster, c, primary)

	go runBackupLoop(c, bgCluster.Name)

	// The container lives as long as its main process
	select {}
}
