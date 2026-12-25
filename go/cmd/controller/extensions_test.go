package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeDatabase answers the queries of the extensionRunner
type fakeDatabase struct {
	databases map[string]bool
	versions  map[string]string // installed|available
	ran       []string
	fail      string
}

func (d *fakeDatabase) query(_ context.Context, database, sql string) (string, error) {
	if _, name, found := strings.Cut(sql, "datname = "); found {
		if d.databases[strings.Trim(name, "'")] {
			return "1\n", nil
		}
		return "", nil
	}
	if _, name, found := strings.Cut(sql, "WHERE name = "); found {
		return d.versions[strings.Trim(name, "'")] + "\n", nil
	}
	d.ran = append(d.ran, database+": "+sql)
	if d.fail != "" {
		return "", fmt.Errorf("%s", d.fail)
	}
	return "", nil
}

func extensionPod(name, image string, waiting *corev1.ContainerStateWaiting) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test", Labels: map[string]string{bgClusterNameLabel: "db"}}}
	if image != "" {
		pod.Spec.Volumes = []corev1.Volume{{Name: extensions.VolumeName(extensions.MountDir, "pgvector"),
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: image}}}}
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: waiting}}}
	return pod
}

func TestExtensionRunner(t *testing.T) {
	const image = "pgvector:2"
	pullError := &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}
	tests := []struct {
		name      string
		databases []string
		versions  string
		fail      string
		pods      []*corev1.Pod
		ran       []string
		message   string
		created   bool
	}{
		{name: "new", versions: "|1.0", ran: []string{`postgres: CREATE EXTENSION IF NOT EXISTS "vector" CASCADE`}, created: true},
		{name: "up to date", versions: "1.0|1.0", created: true},
		{name: "newer image", versions: "0.8|1.0", ran: []string{`postgres: ALTER EXTENSION "vector" UPDATE`}, created: true},
		{name: "not in the image", message: "vector in database postgres: the image does not have this extension"},
		{name: "SQL error", versions: "|1.0", fail: "boom", ran: []string{`postgres: CREATE EXTENSION IF NOT EXISTS "vector" CASCADE`}, message: "vector in database postgres: boom"},
		{name: "own databases", databases: []string{"later", "app"}, versions: "|1.0",
			ran: []string{`app: CREATE EXTENSION IF NOT EXISTS "vector" CASCADE`}, message: "database later does not exist yet", created: true},
		{name: "an instance has no image yet", versions: "|1.0", pods: []*corev1.Pod{extensionPod("db-1", "", nil)},
			message: "waiting for db-1 to restart with the image"},
		{name: "an instance has another image", versions: "0.8|1.0", pods: []*corev1.Pod{extensionPod("db-1", "pgvector:1", nil)},
			message: "waiting for db-1 to restart with the image"},
		{name: "the reason of a stuck update", versions: "0.8|1.0",
			pods:    []*corev1.Pod{extensionPod("db-1", "pgvector:1", nil), extensionPod("db-2", image, pullError)},
			message: "db-2 cannot start: ImagePullBackOff: not found"},
		{name: "a broken replica does not hold up the primary", versions: "|1.0", pods: []*corev1.Pod{extensionPod("db-1", image, pullError)},
			ran: []string{`postgres: CREATE EXTENSION IF NOT EXISTS "vector" CASCADE`}, message: "db-1 cannot start: ImagePullBackOff: not found", created: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			clientgoscheme.AddToScheme(scheme)
			bestgresv1.AddToScheme(scheme)
			cluster := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "test"}}
			cluster.Spec.Extensions = []bestgresv1.ExtensionSpec{{Name: "pgvector", Image: image, Create: []string{"vector"}, Databases: test.databases}}
			objects := []client.Object{cluster, extensionPod("db-0", image, nil)}
			for _, pod := range test.pods {
				objects = append(objects, pod)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(cluster).Build()

			database := &fakeDatabase{databases: map[string]bool{"postgres": true, "app": true}, versions: map[string]string{"vector": test.versions}, fail: test.fail}
			if test.versions == "" {
				database.versions = nil
			}
			mountDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(mountDir, "pgvector", "lib"), 0755); err != nil {
				t.Fatal(err)
			}
			r := newExtensionRunner(c, cluster)
			r.query, r.isPrimary, r.mountDir = database.query, func() bool { return true }, mountDir

			created, err := r.step(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if created != test.created {
				t.Errorf("created is %v", created)
			}
			if !reflect.DeepEqual(database.ran, test.ran) {
				t.Errorf("ran %q, want %q", database.ran, test.ran)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster); err != nil {
				t.Fatal(err)
			}
			want := []bestgresv1.ExtensionStatus{{Name: "pgvector", Ready: test.message == "", Message: test.message}}
			if !reflect.DeepEqual(cluster.Status.Extensions, want) {
				t.Errorf("status %+v, want %+v", cluster.Status.Extensions, want)
			}

			// Removing the entry leaves the extension in the database, but not in the status
			cluster.Spec.Extensions = nil
			if err := c.Update(context.Background(), cluster); err != nil {
				t.Fatal(err)
			}
			if _, err := r.step(context.Background()); err != nil {
				t.Fatal(err)
			}
			c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster)
			if len(cluster.Status.Extensions) > 0 || len(database.ran) != len(test.ran) {
				t.Errorf("after removal: status %+v, ran %q", cluster.Status.Extensions, database.ran)
			}
		})
	}
}

func TestPullErrorBelongsToOneExtension(t *testing.T) {
	specs := []bestgresv1.ExtensionSpec{{Name: "pgvector", Image: "pgvector:2"}, {Name: "postgis", Image: "typo:1"}}
	pod := extensionPod("db-0", "pgvector:2", &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: `failed to pull "typo:1"`})
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: extensions.VolumeName(extensions.MountDir, "postgis"),
		VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "typo:1"}}})
	if _, broken := checkPods([]corev1.Pod{*pod}, specs[0], specs); broken != "" {
		t.Errorf("pgvector is blamed: %s", broken)
	}
	if _, broken := checkPods([]corev1.Pod{*pod}, specs[1], specs); broken == "" {
		t.Error("postgis is not blamed")
	}
}
