package controller

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// createClient creates a new Kubernetes client
func createClient() client.Client {
	cfg, err := config.GetConfig()
	if err != nil {
		log.Printf("Error getting config: %v", err)
		os.Exit(1)
	}

	err = bestgresv1.AddToScheme(scheme.Scheme)
	if err != nil {
		log.Printf("Error adding bestgres scheme: %v", err)
		os.Exit(1)
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		log.Printf("Error creating client: %v", err)
		os.Exit(1)
	}

	return c
}

// checkAnnotation checks for annotations and returns the value
func checkAnnotation(bgCluster *bestgresv1.BGCluster, annotation string) string {
	return bgCluster.Annotations[annotation]
}

// updateAnnotations sets annotations of a pod. It patches only these annotations, because Patroni
// keeps changing others on the same pod, and a full update would fail when both happen at once.
func updateAnnotations(c client.Client, podName, namespace string, annotations map[string]string) error {
	log.Printf("Updating annotations: %v", annotations)
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return err
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: namespace}}
	if err := c.Patch(context.TODO(), pod, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("failed to patch pod: %w", err)
	}
	return nil
}

// getResources retrieves the BGCluster resource using the BGCluster name label on the pod
func getResources(podName, namespace string, c client.Client) *bestgresv1.BGCluster {
	// Retrieve the pod
	pod := &corev1.Pod{}
	err := c.Get(context.TODO(), types.NamespacedName{Name: podName, Namespace: namespace}, pod)
	if err != nil {
		log.Printf("Error getting pod: %v", err)
		os.Exit(1)
	}

	// Extract the BGCluster name from the pod
	clusterName, exists := pod.Labels[bgClusterNameLabel]
	if !exists {
		log.Printf("%s label not found on Pod %s", bgClusterNameLabel, podName)
		os.Exit(1)
	}

	// Retrieve the BGCluster resource using the BGCluster name label
	bgCluster := &bestgresv1.BGCluster{}
	err = c.Get(context.TODO(), types.NamespacedName{Name: clusterName, Namespace: namespace}, bgCluster)
	if err != nil {
		log.Printf("Error getting BGCluster: %v", err)
		os.Exit(1)
	}

	return bgCluster
}

// runAllPsqlCommands executes all SQL commands with error handling and retries
func runPsqlCommands(database string, commands []string) error {
	maxRetries := 5
	retryInterval := 5 * time.Second

	for _, command := range commands {
		log.Printf("Executing command: %s", command)
		if err := runPsqlCommand(database, command, maxRetries, retryInterval); err != nil {
			log.Printf("Failed to execute command '%s': %v", command, err)
			return err
		}
	}
	return nil
}

// runPsqlCommand executes a single SQL command with retries
func runPsqlCommand(database, sqlCommand string, maxRetries int, retryInterval time.Duration) error {
	var stdout, stderr bytes.Buffer

	for attempt := 0; attempt < maxRetries; attempt++ {
		// Through stdin, so that secrets in the statement do not show up in the process list
		cmd := exec.Command("psql", "-U", "postgres", "-d", database, "-v", "ON_ERROR_STOP=1", "-f", "-")
		cmd.Stdin = strings.NewReader(sqlCommand)
		stdout.Reset()
		stderr.Reset()
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err := cmd.Run()
		if err == nil {
			// Command succeeded
			return nil
		}

		_, ok := err.(*exec.ExitError)
		if !ok {
			// This is not an ExitError, so it's likely a more severe issue
			return fmt.Errorf("failed to execute psql command: %v", err)
		}

		// Log the error, including stdout and stderr
		// log.Printf("Command failed (attempt %d/%d): %s\nStdout: %s\nStderr: %s\n",
			// attempt+1, maxRetries, err, stdout.String(), stderr.String())

		// Check if the error is retryable
		if isRetryableError(stderr.String()) {
			log.Printf("Retryable error detected. Retrying in %v...", retryInterval)
			time.Sleep(retryInterval)
			continue
		}

		// If it's not a retryable error, return immediately
		return fmt.Errorf("SQL error: %s", errorLine(stderr.String()))
	}

	return fmt.Errorf("failed to execute psql command after %d attempts: %s", maxRetries, errorLine(stderr.String()))
}

// isRetryableError checks if the error message indicates a retryable error
func isRetryableError(errMsg string) bool {
	retryableErrors := []string{
		"connection refused",
		"connection marked as essential",
		"connection timed out",
		"temporary failure",
		"No function matches the given name and argument types",
	}

	for _, retryableErr := range retryableErrors {
		if strings.Contains(strings.ToLower(errMsg), strings.ToLower(retryableErr)) {
			return true
		}
	}
	return false
}

// waitForWorkers waits until every worker is registered in Citus
func waitForWorkers(bgCluster *bestgresv1.BGCluster, c client.Client, timeout time.Duration) {
	database := bgCluster.Annotations[topology.DatabaseAnnotation]
	for start := time.Now(); time.Since(start) < timeout; time.Sleep(5 * time.Second) {
		sharded := &bestgresv1.BGShardedCluster{}
		key := types.NamespacedName{Name: bgCluster.Labels[bgClusterPartOfLabel], Namespace: namespace}
		if err := c.Get(context.TODO(), key, sharded); err != nil {
			log.Printf("Error getting BGShardedCluster: %v", err)
			continue
		}
		output, err := queryPsql(context.TODO(), database,
			"SELECT count(*) FROM pg_dist_node WHERE groupid > 0 AND noderole = 'primary' AND isactive")
		if count, parseErr := strconv.Atoi(strings.TrimSpace(output)); err == nil && parseErr == nil && count >= int(sharded.Spec.Shards) {
			return
		}
		log.Println("Waiting for the workers to join Citus")
	}
	log.Println("Not all workers joined Citus in time")
}

// waitForDatabase waits until the database can be used and tells whether this pod is the primary.
// Postgres already runs while Patroni is still creating the cluster, so running is not enough.
func waitForDatabase(timeout time.Duration) (primary bool, err error) {
	for start := time.Now(); time.Since(start) < timeout; time.Sleep(2 * time.Second) {
		if patroniAnswersOK("/primary") {
			return true, nil
		}
		if patroniAnswersOK("/replica") || patroniAnswersOK("/standby-leader") {
			output, err := queryPsql(context.TODO(), "postgres", "SELECT pg_is_in_recovery()")
			if err == nil && strings.TrimSpace(output) == "t" {
				return false, nil
			}
		}
		log.Println("Waiting for database to be ready...")
	}
	return false, fmt.Errorf("timeout waiting for database to be ready")
}

// patroniAnswersOK calls a health check of the local Patroni. /primary only succeeds while this
// pod holds the leader lock.
func patroniAnswersOK(path string) bool {
	httpClient := http.Client{Timeout: 5 * time.Second}
	resp, err := httpClient.Get("http://localhost:8008" + path)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
