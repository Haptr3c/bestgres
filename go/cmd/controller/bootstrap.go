package controller

import (
	bestgresv1 "bestgres/api/v1"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const spiloConfigScript = "/scripts/configure_spilo.py"

// hackConfigs adds Citus to the Spilo configuration of sharded clusters.
// Images that configure Patroni themselves do not have the Spilo script and are left alone.
func hackConfigs(bgCluster *bestgresv1.BGCluster) {
	if _, exists := bgCluster.Labels[bgClusterPartOfLabel]; !exists {
		log.Println("BGCluster is not part of a sharded cluster. No modifications needed.")
		return
	}
	input, err := os.ReadFile(spiloConfigScript)
	if os.IsNotExist(err) {
		log.Printf("%s not found, assuming the image configures Citus itself", spiloConfigScript)
		return
	}
	if err != nil {
		log.Printf("Error reading file %s: %v", spiloConfigScript, err)
		os.Exit(1)
	}

	content := preloadCitus(string(input))
	if content == string(input) {
		log.Println("No changes were made to the file.")
		return
	}
	if err := os.WriteFile(spiloConfigScript, []byte(content), 0755); err != nil {
		log.Printf("Error writing file %s: %v", spiloConfigScript, err)
		os.Exit(1)
	}
	log.Println("File updated successfully.")
}

var preloadPattern = regexp.MustCompile(`(?i)shared_preload_libraries:\s*.bg_mon`)

func preloadCitus(config string) string {
	return preloadPattern.ReplaceAllString(config, "shared_preload_libraries: 'citus,bg_mon")
}

// startContainerCommand starts the main container command. The returned channel receives its
// exit code. Termination signals are passed on, so that Patroni can shut Postgres down cleanly.
func startContainerCommand(bgCluster *bestgresv1.BGCluster) <-chan int {
	command := bgCluster.Spec.Image.Command
	if len(command) == 0 {
		log.Println("No command specified in BGCluster")
		os.Exit(1)
	}
	exited, err := startCommand(command, bgCluster.Spec.Image.WorkingDir)
	if err != nil {
		log.Printf("Error starting command: %v", err)
		os.Exit(1)
	}
	log.Printf("Started command: %s", strings.Join(command, " "))
	return exited
}

func startCommand(command []string, workingDir string) (<-chan int, error) {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = workingDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)

	if err := cmd.Start(); err != nil {
		signal.Stop(signals)
		return nil, err
	}

	go func() {
		for s := range signals {
			log.Printf("Forwarding signal %v to the main process", s)
			if err := cmd.Process.Signal(s); err != nil {
				log.Printf("Failed to forward signal: %v", err)
			}
		}
	}()

	exited := make(chan int, 1)
	go func() {
		if err := cmd.Wait(); err != nil {
			log.Printf("Main process ended: %v", err)
		}
		exited <- cmd.ProcessState.ExitCode()
	}()
	return exited, nil
}

// storeNodeCredentials lets this Citus node log in to the other nodes, which all share the same
// superuser password. Node 0 stands for every node without an entry of its own.
func storeNodeCredentials() error {
	password := os.Getenv("PGPASSWORD_SUPERUSER")
	if password == "" {
		return fmt.Errorf("PGPASSWORD_SUPERUSER is not set")
	}
	return runPsqlCommand(nodeCredentialsSQL(password), 5, 5*time.Second)
}

func nodeCredentialsSQL(password string) string {
	authinfo := strings.ReplaceAll("password="+password, "'", "''")
	return fmt.Sprintf("INSERT INTO pg_dist_authinfo (nodeid, rolename, authinfo) VALUES (0, 'postgres', '%s') "+
		"ON CONFLICT (nodeid, rolename) DO UPDATE SET authinfo = EXCLUDED.authinfo;", authinfo)
}

func bootstrapStandaloneBGCluster(bgCluster *bestgresv1.BGCluster, c client.Client) {
	// If this bgcluster has already been initialized, we assume this pod is coming back up
	// after a restart. In that case, we don't need to run the bootstrap commands again.
	if checkAnnotation(bgCluster, bgClusterInitializedAnnotation) == "true" {
		log.Println("BGCluster already initialized")
	} else {
		userBootstrap := bgCluster.Spec.BootstrapSQL
		time.Sleep(5 * time.Second)
		// TODO remove the sleep after fixing db readiness check
		// wait for postgres to actually be ready
		log.Println("Running BGCluster bootstrap")
		if err := runPsqlCommands(userBootstrap); err != nil {
			log.Printf("Failed to run bootstrap SQL commands: %v", err)
			// may want to exit here if the bootstrap commands are critical
			// os.Exit(1)
		}

		if err := updateAnnotation(c, podName, namespace, bgClusterInitializedAnnotation, "true"); err != nil {
			log.Printf("Bootstrapping complete but annotation not updated for Pod: %v", err)
		}
	}
}

func bootstrapWorkerNode(bgCluster *bestgresv1.BGCluster, c client.Client) {
	// If this bgcluster has already been initialized, we assume this pod is coming back up
	// after a restart. In that case, we don't need to run the bootstrap commands again.
	if checkAnnotation(bgCluster, bgClusterInitializedAnnotation) == "true" {
		log.Println("Worker node already initialized")
	} else {
		var systemCommands []string
		userCommands := bgCluster.Spec.BootstrapSQL
		
		time.Sleep(5 * time.Second)
		// TODO remove the sleep after fixing db readiness check
		// wait for postgres to actually be ready
		log.Println("Running worker node bootstrap")

		// Add the Citus extension
		systemCommands = append(systemCommands, "CREATE EXTENSION IF NOT EXISTS citus;")
		// Add any user-defined commands

		// Run the SQL system commands
		if err := runPsqlCommands(systemCommands); err != nil {
			log.Printf("Failed to run system bootstrap SQL commands: %v", err)
			os.Exit(1)
		}
		if err := storeNodeCredentials(); err != nil {
			log.Printf("Failed to store Citus node credentials: %v", err)
			os.Exit(1)
		}
		// Run the SQL user commands
		if err := runPsqlCommands(userCommands); err != nil {
			log.Printf("Failed to run user bootstrap SQL commands: %v", err)
		}

		if err := updateAnnotation(c, podName, namespace, bgClusterInitializedAnnotation, "true"); err != nil {
			log.Printf("Bootstrapping complete but annotation not updated for Pod: %v", err)
		}
	}
}

func bootstrapCoordinatorNode(bgCluster *bestgresv1.BGCluster, c client.Client) {
	// If this bgcluster has already been initialized, we assume this pod is coming back up
	// after a restart. In that case, we don't need to run the bootstrap commands again.
	if checkAnnotation(bgCluster, bgClusterInitializedAnnotation) == "true" {
		log.Println("Coordinator node already initialized")
	} else {
		var systemCommands []string
		userCommands := bgCluster.Spec.BootstrapSQL
		// TODO remove the sleep after fixing db readiness check
		// wait for postgres to actually be ready (patroni readiness check apparently is not good enough)
		time.Sleep(5 * time.Second)
		log.Println("Running coordinator node bootstrap")

		// Add the Citus extension
		systemCommands = append(systemCommands, "CREATE EXTENSION IF NOT EXISTS citus;")
		// Set the coordinator host
		coordinatorHost := bgCluster.Name
		systemCommands = append(systemCommands, fmt.Sprintf("SELECT citus_set_coordinator_host('%s', 5432);", coordinatorHost))
		
		// Run the SQL system commands
		if err := runPsqlCommands(systemCommands); err != nil {
			log.Printf("Failed to run system bootstrap SQL commands: %v", err)
			os.Exit(1)
		}
		if err := storeNodeCredentials(); err != nil {
			log.Printf("Failed to store Citus node credentials: %v", err)
			os.Exit(1)
		}
		
		// TODO fix the logic here, right now it waits for workers in sequence
		// it should loop over the workers and add them as they become ready
		// Wait for workers to init and add them to the coordinator
		workerListJSON, exists := bgCluster.Annotations[bgShardedClusterWorkersAnnotation]
		if !exists {
			log.Printf("annotation %s does not exist", bgShardedClusterWorkersAnnotation)
		}
		// Unmarshal the JSON array into a slice of strings
		var workerList []string
		if err := json.Unmarshal([]byte(workerListJSON), &workerList); err != nil {
			log.Printf("failed to unmarshal worker list from annotation: %v", err)
		}

		for _, worker := range workerList {
			log.Printf("List of workers:\n%s", bgCluster.Annotations[bgShardedClusterWorkersAnnotation])
			log.Printf("Adding worker node %s to coordinator", worker)
		
			// calculate the correct annotation to wait for
			annotation := fmt.Sprintf("bgshardedcluster.bestgres.io/%s-initialized", worker)
			// wait for that annotation to bet set to true
			waitForInitilizatedAnnotation(bgCluster, c, 2 * time.Minute, annotation)
			// calculate the sql command to add the worker to the coordinator
			command := fmt.Sprintf("SELECT * FROM citus_add_node('%s', 5432);", worker)
			// run the command
			if err := runPsqlCommand(command, 5, 5 * time.Second); err != nil {
				log.Printf("Failed to add worker node %s to coordinator: %v", worker, err)
			}
		}
		
		// Run the SQL user commands
		if err := runPsqlCommands(userCommands); err != nil {
			log.Printf("Failed to run user bootstrap SQL commands: %v", err)
		}
		if err := updateAnnotation(c, podName, namespace, bgClusterInitializedAnnotation, "true"); err != nil {
			log.Printf("Bootstrapping complete but annotation not updated for Pod: %v", err)
		}
	}
}

func isPartOfShardedCluster(bgCluster *bestgresv1.BGCluster) bool {
	_, exists := bgCluster.Labels[bgClusterPartOfLabel]
	log.Printf("isPartOfShardedCluster: %v", exists)
	return exists
}

func isCoordinatorNode(bgCluster *bestgresv1.BGCluster) bool {
	log.Printf("isCoordinatorNode: %v", bgCluster.Labels[bgClusterRoleLabel] == "coordinator")
	return bgCluster.Labels[bgClusterRoleLabel] == "coordinator"
}

func isWorkerNode(bgCluster *bestgresv1.BGCluster) bool {
	log.Printf("isWorkerNode: %v", bgCluster.Labels[bgClusterRoleLabel] == "worker")
	return bgCluster.Labels[bgClusterRoleLabel] == "worker"
}