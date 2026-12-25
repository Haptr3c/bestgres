package controller

import (
	"context"
	"fmt"
	"log"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	extensionPollInterval = 5 * time.Second
	// extensionCheckInterval is how often extensions that were fine are checked again
	extensionCheckInterval = time.Minute
	// extensionBootstrapTimeout is how long the bootstrap SQL waits for the extensions it may use
	extensionBootstrapTimeout = 5 * time.Minute
)

// configureExtensions adds the mounted extension images to the configuration that the main process
// reads from its environment.
func configureExtensions() error {
	mounted := os.Getenv(extensions.EnvVar)
	if mounted == "" {
		return nil
	}
	const variable = "SPILO_CONFIGURATION"
	config, err := extensions.AddConfiguration(os.Getenv(variable), mounted, extensions.MountDir)
	if err != nil {
		return err
	}
	return os.Setenv(variable, config)
}

// extensionRunner creates and updates extensions while this pod is the primary. In a sharded
// cluster that is the primary of the coordinator, and Citus repeats it on the workers.
type extensionRunner struct {
	client.Client
	cluster types.NamespacedName
	// The spec that was last found to be complete, and when to look again
	done      []bestgresv1.ExtensionSpec
	nextCheck time.Time

	// Replaced in tests
	query     func(ctx context.Context, database, sql string) (string, error)
	isPrimary func() bool
	mountDir  string
}

func newExtensionRunner(c client.Client, bgCluster *bestgresv1.BGCluster) *extensionRunner {
	return &extensionRunner{
		Client:    c,
		cluster:   client.ObjectKeyFromObject(bgCluster),
		query:     queryPsql,
		isPrimary: func() bool { return patroniAnswersOK("/primary") },
		mountDir:  extensions.MountDir,
	}
}

func (r *extensionRunner) run() {
	for {
		if _, err := r.step(context.Background()); err != nil {
			log.Printf("Extensions: %v", err)
		}
		time.Sleep(extensionPollInterval)
	}
}

// waitUntilCreated gives the extensions time to be created before SQL that may use them
func (r *extensionRunner) waitUntilCreated(timeout time.Duration) {
	for start := time.Now(); time.Since(start) < timeout; time.Sleep(extensionPollInterval) {
		created, err := r.step(context.Background())
		if err != nil {
			log.Printf("Extensions: %v", err)
		} else if created {
			return
		}
	}
	log.Println("Not all extensions were created in time")
}

// step does what is missing and reports the result in the status of the BGCluster. It returns
// whether all extensions exist, apart from those for databases that do not exist yet. The bootstrap
// SQL may be what creates these, so it must not wait for them.
func (r *extensionRunner) step(ctx context.Context) (created bool, err error) {
	if !r.isPrimary() {
		r.done = nil
		return false, nil
	}
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, r.cluster, bgCluster); err != nil {
		return false, fmt.Errorf("reading the cluster: %w", err)
	}
	specs := bgCluster.Spec.Extensions
	if len(specs) > 0 && reflect.DeepEqual(specs, r.done) && time.Now().Before(r.nextCheck) {
		return true, nil
	}

	statuses := []bestgresv1.ExtensionStatus{}
	created, ready := true, true
	if len(specs) > 0 {
		pods := &corev1.PodList{}
		if err := r.List(ctx, pods, client.InNamespace(r.cluster.Namespace), client.MatchingLabels(podsOfAllMembers(bgCluster))); err != nil {
			return false, fmt.Errorf("listing pods: %w", err)
		}
		sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
		for _, spec := range specs {
			// Creating needs the files on every instance. A replica would otherwise replay commands
			// for a library it does not have, and Citus creates extensions on the workers at once.
			missing, broken := checkPods(pods.Items, spec, specs)
			problem := missing
			if missing == "" {
				failure, absent := r.ensure(ctx, bgCluster, spec)
				created = created && failure == ""
				problem = failure
				if failure == "" && absent != "" {
					problem = "database " + absent + " does not exist yet"
				}
			} else {
				created = false
			}
			if broken != "" {
				problem = broken
			}
			ready = ready && problem == ""
			statuses = append(statuses, bestgresv1.ExtensionStatus{Name: spec.Name, Ready: problem == "", Message: problem})
		}
	}
	if ready {
		r.done, r.nextCheck = specs, time.Now().Add(extensionCheckInterval)
	} else {
		r.done = nil
	}
	return created, r.updateStatus(ctx, bgCluster, statuses)
}

// podsOfAllMembers selects the pods of a cluster, and in a sharded cluster also those of the workers
func podsOfAllMembers(bgCluster *bestgresv1.BGCluster) map[string]string {
	if sharded := bgCluster.Labels[bgClusterPartOfLabel]; sharded != "" {
		return map[string]string{bgClusterPartOfLabel: sharded}
	}
	return map[string]string{bgClusterNameLabel: bgCluster.Name}
}

// checkPods returns which pod does not mount the image yet, and which pod mounts it but cannot start.
// An error that names the image of another extension is left to that one.
func checkPods(pods []corev1.Pod, spec bestgresv1.ExtensionSpec, all []bestgresv1.ExtensionSpec) (missing, broken string) {
	for i := range pods {
		pod := &pods[i]
		if !extensions.HasImage(pod, spec) {
			if missing == "" {
				missing = "waiting for " + pod.Name + " to restart with the image"
			}
			continue
		}
		reason := whyNotStarted(pod)
		blamesOther := !strings.Contains(reason, spec.Image) && slices.ContainsFunc(all, func(other bestgresv1.ExtensionSpec) bool {
			return strings.Contains(reason, other.Image)
		})
		if reason != "" && !blamesOther && broken == "" {
			broken = pod.Name + " cannot start: " + reason
		}
	}
	return missing, broken
}

// whyNotStarted returns the error of a container that is kept from starting. Being created is normal.
func whyNotStarted(pod *corev1.Pod) string {
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			waiting := status.State.Waiting
			if waiting == nil || waiting.Reason == "PodInitializing" || waiting.Reason == "ContainerCreating" {
				continue
			}
			return strings.TrimSuffix(waiting.Reason+": "+waiting.Message, ": ")
		}
	}
	return ""
}

// ensure creates and updates the extensions of one image. It returns what went wrong, and the first
// database that does not exist.
func (r *extensionRunner) ensure(ctx context.Context, bgCluster *bestgresv1.BGCluster, spec bestgresv1.ExtensionSpec) (failure, absent string) {
	if problem := extensions.CheckFiles(r.mountDir, spec.Name, spec.SharedPreloadLibraries); problem != "" {
		return problem, ""
	}
	databases := spec.Databases
	if len(databases) == 0 {
		databases = []string{mainDatabase(bgCluster)}
	}
	for _, database := range databases {
		if len(spec.Create) == 0 {
			break
		}
		exists, err := r.query(ctx, "postgres", "SELECT 1 FROM pg_database WHERE datname = "+quoteLiteral(database))
		if err != nil {
			return err.Error(), absent
		}
		if strings.TrimSpace(exists) == "" {
			if absent == "" {
				absent = database
			}
			continue
		}
		for _, name := range spec.Create {
			if err := r.ensureExtension(ctx, database, name); err != nil {
				return fmt.Sprintf("%s in database %s: %v", name, database, err), absent
			}
		}
	}
	return "", absent
}

func (r *extensionRunner) ensureExtension(ctx context.Context, database, name string) error {
	output, err := r.query(ctx, database,
		"SELECT coalesce(installed_version, ''), default_version FROM pg_available_extensions WHERE name = "+quoteLiteral(name))
	if err != nil {
		return err
	}
	installed, available, found := strings.Cut(strings.TrimSpace(output), "|")
	statement := ""
	switch {
	case !found:
		return fmt.Errorf("the image does not have this extension")
	case installed == "":
		statement = "CREATE EXTENSION IF NOT EXISTS " + quoteIdentifier(name) + " CASCADE"
	case installed != available:
		statement = "ALTER EXTENSION " + quoteIdentifier(name) + " UPDATE"
	default:
		return nil
	}
	log.Printf("Extensions: %s in database %s (installed: %q, available: %q)", statement, database, installed, available)
	_, err = r.query(ctx, database, statement)
	return err
}

func (r *extensionRunner) updateStatus(ctx context.Context, bgCluster *bestgresv1.BGCluster, statuses []bestgresv1.ExtensionStatus) error {
	if equality.Semantic.DeepEqual(statuses, bgCluster.Status.Extensions) {
		return nil
	}
	before := bgCluster.DeepCopy()
	bgCluster.Status.Extensions = statuses
	if bgCluster.Status.Nodes == nil {
		bgCluster.Status.Nodes = []string{}
	}
	if err := r.Status().Patch(ctx, bgCluster, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("updating the status: %w", err)
	}
	return nil
}

// mainDatabase is where the bootstrap SQL runs, and in a sharded cluster also Citus
func mainDatabase(bgCluster *bestgresv1.BGCluster) string {
	if database := bgCluster.Annotations[topology.DatabaseAnnotation]; database != "" {
		return database
	}
	return "postgres"
}

func quoteIdentifier(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
