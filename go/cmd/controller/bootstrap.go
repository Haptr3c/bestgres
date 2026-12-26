package controller

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// startContainerCommand starts the main container command. The returned channel receives its
// exit code. Termination signals are passed on, so that Patroni can shut Postgres down cleanly. In a restore
// drill, the reason of a failure is left for the operator.
func startContainerCommand(bgCluster *bestgresv1.BGCluster) <-chan int {
	command := bgCluster.Spec.Image.Command
	if len(command) == 0 {
		log.Println("No command specified in BGCluster")
		os.Exit(1)
	}
	var watchers []io.Writer
	reason := &failureReason{}
	drill := bgCluster.Labels[bestgresv1.RestoreDrillLabel] != ""
	if drill {
		watchers = append(watchers, reason)
	}
	exited, err := startCommand(command, bgCluster.Spec.Image.WorkingDir, watchers...)
	if err != nil {
		log.Printf("Error starting command: %v", err)
		os.Exit(1)
	}
	log.Printf("Started command: %s", strings.Join(command, " "))
	if !drill {
		return exited
	}
	reported := make(chan int, 1)
	go func() {
		code := <-exited
		if message := reason.String(); message != "" {
			if err := os.WriteFile(terminationLog, []byte(message), 0o644); err != nil {
				log.Printf("Failed to report why the restore failed: %v", err)
			}
		}
		reported <- code
	}()
	return reported
}

// startCommand starts a command. Watchers get a copy of its output.
func startCommand(command []string, workingDir string, watchers ...io.Writer) (<-chan int, error) {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = workingDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if len(watchers) > 0 {
		cmd.Stdout = io.MultiWriter(append([]io.Writer{os.Stdout}, watchers...)...)
		cmd.Stderr = io.MultiWriter(append([]io.Writer{os.Stderr}, watchers...)...)
		// Processes that it leaves behind can keep the output open
		cmd.WaitDelay = time.Second
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)

	if err := cmd.Start(); err != nil {
		signal.Stop(signals)
		return nil, err
	}

	go func() {
		for s := range signals {
			waitForRewind("/proc", rewindTimeout)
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

// rewindTimeout leaves Patroni enough of the pod's termination grace period of 5 minutes to stop Postgres
const rewindTimeout = 3 * time.Minute

// waitForRewind waits until pg_rewind has ended. Patroni runs it when a former primary comes back, so often
// just when the pod is replaced or removed. Stopped halfway, it leaves files that are cut off, and
// Postgres can neither start with them nor rewind again.
func waitForRewind(proc string, timeout time.Duration) {
	for end := time.Now().Add(timeout); isRunning(proc, "pg_rewind") && time.Now().Before(end); {
		time.Sleep(100 * time.Millisecond)
	}
}

// isRunning tells whether a program with this name runs in the container
func isRunning(proc, name string) bool {
	files, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "comm"))
	for _, file := range files {
		if comm, err := os.ReadFile(file); err == nil && strings.TrimSpace(string(comm)) == name {
			return true
		}
	}
	return false
}

// bootstrapBGCluster runs the user's bootstrap SQL once, when the BGCluster is new. Patroni sets up
// Citus itself. Replicas get everything through replication.
func bootstrapBGCluster(bgCluster *bestgresv1.BGCluster, c client.Client, primary bool) {
	annotations := map[string]string{bgClusterInitializedAnnotation: "true"}

	// If this bgcluster has already been initialized, we assume this pod is coming back up
	// after a restart. In that case, we don't need to run the bootstrap commands again.
	if checkAnnotation(bgCluster, bgClusterInitializedAnnotation) == "true" {
		log.Println("BGCluster already initialized")
	} else if len(bgCluster.Spec.BootstrapSQL) > 0 && primary {
		log.Println("Running bootstrap SQL")
		if isCoordinatorNode(bgCluster) {
			// The SQL may create distributed tables
			waitForWorkers(bgCluster, c, 5*time.Minute)
		}
		if len(bgCluster.Spec.Extensions) > 0 && (isCoordinatorNode(bgCluster) || !isPartOfShardedCluster(bgCluster)) {
			newExtensionRunner(c, bgCluster).waitUntilCreated(extensionBootstrapTimeout)
		}
		if err := runPsqlCommands(mainDatabase(bgCluster), bgCluster.Spec.BootstrapSQL); err != nil {
			log.Printf("Failed to run bootstrap SQL commands: %v", err)
			// The operator shows this in the status of the BGCluster
			annotations[topology.BootstrapErrorAnnotation] = err.Error()
		}
	}

	// Also after a restart, because the annotation is lost with the old pod. The cluster never
	// becomes ready without it, so keep trying.
	for {
		err := updateAnnotations(c, podName, namespace, annotations)
		if err == nil {
			return
		}
		log.Printf("Failed to report that the pod is initialized, trying again: %v", err)
		time.Sleep(5 * time.Second)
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
