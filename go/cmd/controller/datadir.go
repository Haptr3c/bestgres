package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	volumePath = "/home/postgres/pgdata"
	// startMarker is on the volume from before the data directory is made until the database works
	startMarker = ".bestgres-first-start"
	// initializeAnnotation is where Patroni keeps the ID of the database. It is empty while the
	// first pod creates or restores the database.
	initializeAnnotation = "initialize"
)

var errNotCreated = errors.New("waiting for the first instance to create the database")

// dataDirectory notices when the container was stopped while its database was being created, restored
// or copied. Patroni does not: it adopts what is there. A restore would then end silently wherever it
// had got to, with the passwords of the source.
type dataDirectory struct {
	client.Client
	marker string
	data   string
	config types.NamespacedName // Patroni's ConfigMap
	// creator is true for the only pod that can create the database. All pods start at once, so the
	// others have to wait until it did.
	creator bool
	// snapshot is only set for a cluster that is restored from a volume snapshot
	snapshot *snapshotRestore
}

func newDataDirectory(c client.Client, bgCluster *bestgresv1.BGCluster) *dataDirectory {
	config := os.Getenv("SCOPE")
	if group := bgCluster.Labels[topology.GroupLabel]; group != "" {
		config += "-" + group
	}
	return &dataDirectory{
		Client:  c,
		marker:  filepath.Join(volumePath, startMarker),
		data:    filepath.Join(os.Getenv("PGROOT"), "data"),
		config:  types.NamespacedName{Name: config + "-config", Namespace: namespace},
		creator: strings.HasSuffix(podName, "-0"),
		snapshot: newSnapshotRestore(bgCluster),
	}
}

// prepare must be called before Patroni starts. It fails while this pod has to wait for the database.
func (d *dataDirectory) prepare(ctx context.Context) error {
	if d.snapshot != nil {
		if prepared, err := d.prepareSnapshot(ctx); err != nil || prepared {
			return err
		}
	}
	interrupted, err := exists(d.marker)
	if err != nil {
		return err
	}
	if !interrupted {
		entries, err := os.ReadDir(d.data)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if len(entries) > 0 {
			return nil
		}
		if err := d.waitForCreator(ctx); err != nil {
			return err
		}
		return d.mark()
	}

	initialized, err := d.initialized(ctx)
	if err != nil {
		return err
	}
	// A copy of the primary gets this file last
	usable, err := exists(filepath.Join(d.data, "global", "pg_control"))
	if err != nil {
		return err
	}
	if initialized && usable {
		return nil
	}
	if !initialized && !d.creator {
		return errNotCreated
	}
	log.Println("The container stopped before its database was complete, starting over")
	// Patroni renames the directory to the second one after a failure that it noticed
	for _, path := range []string{d.data, d.data + failedSuffix} {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if initialized {
		return nil
	}
	return d.resetPatroni(ctx)
}

// resetPatroni makes Patroni create the database again. Otherwise it waits for whoever was doing that.
func (d *dataDirectory) resetPatroni(ctx context.Context) error {
	config := &corev1.ConfigMap{}
	config.Name, config.Namespace = d.config.Name, d.config.Namespace
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+initializeAnnotation+`":null}}}`))
	if err := d.Patch(ctx, config, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("resetting the state of Patroni: %w", err)
	}
	return nil
}

// waitForCreator keeps an instance without data from creating a second database. The first instance
// may have one already, but starts a moment later.
func (d *dataDirectory) waitForCreator(ctx context.Context) error {
	if d.creator {
		return nil
	}
	initialized, err := d.initialized(ctx)
	if err == nil && !initialized {
		return errNotCreated
	}
	return err
}

// complete must be called when the database works.
func (d *dataDirectory) complete(ctx context.Context) error {
	marked, err := exists(d.marker)
	if err != nil || !marked {
		return err
	}
	initialized, err := d.initialized(ctx)
	if err != nil {
		return err
	}
	if !initialized {
		return fmt.Errorf("Patroni has not finished creating the database")
	}
	return os.Remove(d.marker)
}

func (d *dataDirectory) initialized(ctx context.Context) (bool, error) {
	config := &corev1.ConfigMap{}
	if err := d.Get(ctx, d.config, config); client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("reading the state of Patroni: %w", err)
	}
	return config.Annotations[initializeAnnotation] != "", nil
}

// mark writes the marker to disk before anything else happens, so that it survives a node failure.
func (d *dataDirectory) mark() error {
	return writeDurably(d.marker, "")
}

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
