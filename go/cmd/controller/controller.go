// controller.go

package controller

import (
	"bestgres/certs"
	"bestgres/fips"
	"bestgres/volumelock"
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
		if err := volumelock.Take(volumePath, "/run/postgresql"); err != nil {
			log.Printf("Error taking the volume: %v", err)
			os.Exit(1)
		}
		superviseSelf()
	}
	fips.RequireProvider()

	useMountedCredentials()
	c := createClient()
	bgCluster := getResources(podName, namespace, c)
	
	if err := configureExtensions(); err != nil {
		log.Printf("Failed to configure the extensions: %v", err)
		os.Exit(1)
	}

	reason := newFailureReason(bgCluster)
	auditing, err := configureAudit(c, reason)
	if err != nil {
		log.Printf("Failed to configure audit logging: %v", err)
		os.Exit(1)
	}

	// Must happen before Patroni starts
	data := newDataDirectory(c, bgCluster)
	retry("check the data directory", data.prepare)

	newSSOManager(c, bgCluster).start(bgCluster)
	if err := configurePatroniAPI(); err != nil {
		log.Printf("Failed to configure the API of Patroni: %v", err)
		os.Exit(1)
	}

	// then we run the main container command
	exited := startContainerCommand(bgCluster, reason)
	go func() {
		code := <-exited
		auditing.closeLog()
		reason.report(terminationLog)
		log.Printf("Main process exited with code %d, stopping", code)
		os.Exit(code)
	}()

	if bgCluster.Spec.Standby != nil && isPartOfShardedCluster(bgCluster) {
		go runStandbyGateLoop(c, bgCluster)
	}
	go serveMetrics(newPgCollector(bgCluster.Name))
	go runFence()
	if file := os.Getenv("SSL_CERTIFICATE_FILE"); file != "" {
		// PostgreSQL reads the CAs for its own connections each time
		go certs.Watch(context.Background(), []string{file, os.Getenv("SSL_PRIVATE_KEY_FILE")}, func() error {
			log.Println("Reloading PostgreSQL, because its certificate changed")
			_, err := queryPsql(context.Background(), "postgres", "SELECT pg_reload_conf()")
			return err
		})
		go certs.Watch(context.Background(), []string{file, os.Getenv("SSL_PRIVATE_KEY_FILE"), certs.MembersFile}, reloadPatroniAPI)
		go serveHealth()
	}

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

	// Before the cluster is reported as initialized, so that logins work from then on
	newAccessManager(c, bgCluster).start(primary)
	retry("record that the database is complete", data.complete)
	if isPartOfShardedCluster(bgCluster) && bgCluster.Spec.Restore != nil {
		retry("connect the restored member to the others", func(ctx context.Context) error {
			return liftCitusFence(ctx, queryPsql)
		})
	}

	// The coordinator adds and removes workers. This must not wait for the bootstrap SQL, which
	// can depend on the workers.
	if isPartOfShardedCluster(bgCluster) && isCoordinatorNode(bgCluster) {
		go newCitusManager(bgCluster, c).run()
		go runRestorePointLoop(c, bgCluster)
	}
	// Before the bootstrap SQL, so that its entries are complete
	auditing.step(context.Background())
	go auditing.run()

	bootstrapBGCluster(bgCluster, c, primary)

	if bgCluster.Spec.Standby != nil || bgCluster.Status.Standby != nil {
		go runStandbyLoop(c, bgCluster)
	}
	// The workers of a sharded cluster get their extensions from the coordinator, through Citus
	if !isPartOfShardedCluster(bgCluster) || isCoordinatorNode(bgCluster) {
		go newExtensionRunner(c, bgCluster).run()
	}

	go runBackupLoop(c, bgCluster.Name)
	go runSnapshotLoop(c, bgCluster.Name)

	// The container lives as long as its main process
	select {}
}

// retry repeats something that has to succeed before the start can go on
func retry(description string, action func(ctx context.Context) error) {
	for err := action(context.Background()); err != nil; err = action(context.Background()) {
		log.Printf("Failed to %s, trying again: %v", description, err)
		time.Sleep(5 * time.Second)
	}
}
