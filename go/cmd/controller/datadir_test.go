package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestInterruptedFirstStartIsStartedOver(t *testing.T) {
	const absent = "absent"
	for name, test := range map[string]struct {
		initialize string // value of the annotation
		marked     bool
		pgControl  bool
		creator    bool
		wantData   bool
		wantValue  string
		wantMarker bool
	}{
		"interrupted restore":              {"", true, true, true, false, absent, true},
		"interrupted after Patroni failed": {absent, true, true, true, false, absent, true},
		"finished, but not noted yet":      {"123", true, true, true, true, "123", true},
		"interrupted copy of the primary":  {"123", true, false, false, false, "123", true},
		"not the creator":                  {"", true, true, false, true, "", true},
		"normal restart":                   {"123", false, true, true, true, "123", false},
		// For example a cluster from before there were markers
		"no marker and no state": {absent, false, true, true, true, absent, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			volume := t.TempDir()
			config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: "ns", Annotations: map[string]string{"config": "{}"}}}
			if test.initialize != absent {
				config.Annotations[initializeAnnotation] = test.initialize
			}
			d := &dataDirectory{
				Client: fake.NewClientBuilder().WithObjects(config).Build(),
				marker: filepath.Join(volume, startMarker), data: filepath.Join(volume, "data"),
				config: types.NamespacedName{Name: "db-config", Namespace: "ns"}, creator: test.creator,
			}
			if err := os.MkdirAll(filepath.Join(d.data, "global"), 0o700); err != nil {
				t.Fatal(err)
			}
			if test.pgControl {
				if err := os.WriteFile(filepath.Join(d.data, "global", "pg_control"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.marked {
				if err := d.mark(); err != nil {
					t.Fatal(err)
				}
			}

			wait := !test.creator && test.wantValue == ""
			if err := d.prepare(ctx); wait != errors.Is(err, errNotCreated) || !wait && err != nil {
				t.Fatal(err)
			}
			if got, _ := exists(d.data); got != test.wantData {
				t.Errorf("data kept: %v", got)
			}
			if got, _ := exists(d.marker); got != test.wantMarker {
				t.Errorf("marker: %v", got)
			}
			if err := d.Get(ctx, d.config, config); err != nil {
				t.Fatal(err)
			}
			value, found := config.Annotations[initializeAnnotation]
			if !found {
				value = absent
			}
			if value != test.wantValue || config.Annotations["config"] != "{}" {
				t.Errorf("annotations: %v", config.Annotations)
			}
		})
	}
}

func TestMarkerStaysUntilTheDatabaseIsInitialized(t *testing.T) {
	ctx := context.Background()
	volume := t.TempDir()
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: "ns", Annotations: map[string]string{initializeAnnotation: ""}}}
	d := &dataDirectory{
		Client: fake.NewClientBuilder().WithObjects(config).Build(),
		marker: filepath.Join(volume, startMarker), data: filepath.Join(volume, "data"),
		config: types.NamespacedName{Name: "db-config", Namespace: "ns"}, creator: true,
	}
	if err := d.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if marked, _ := exists(d.marker); !marked {
		t.Fatal("a new volume got no marker")
	}
	if err := d.complete(ctx); err == nil {
		t.Error("completed too early")
	}
	config.Annotations[initializeAnnotation] = "123"
	if err := d.Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := d.complete(ctx); err != nil {
		t.Error(err)
	}
	if marked, _ := exists(d.marker); marked {
		t.Error("the marker is still there")
	}
}

func TestOnlyTheFirstInstanceCreatesTheDatabase(t *testing.T) {
	ctx := context.Background()
	volume := t.TempDir()
	c := fake.NewClientBuilder().Build()
	d := &dataDirectory{
		Client: c, marker: filepath.Join(volume, startMarker), data: filepath.Join(volume, "data"),
		config: types.NamespacedName{Name: "db-config", Namespace: "ns"},
	}
	if err := d.prepare(ctx); !errors.Is(err, errNotCreated) {
		t.Fatalf("without a database: %v", err)
	}
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: "ns", Annotations: map[string]string{initializeAnnotation: ""}}}
	if err := c.Create(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := d.prepare(ctx); !errors.Is(err, errNotCreated) {
		t.Fatalf("while it is created: %v", err)
	}
	config.Annotations[initializeAnnotation] = "123"
	if err := c.Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	if err := d.prepare(ctx); err != nil {
		t.Fatalf("when it is there: %v", err)
	}
	if marked, _ := exists(d.marker); !marked {
		t.Error("no marker")
	}
}
