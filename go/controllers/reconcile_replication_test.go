package controllers

import (
	"context"
	"encoding/json"
	"testing"

	bestgresv1 "bestgres/api/v1"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestNewClusterStartsWithItsReplicationMode(t *testing.T) {
	tests := []struct {
		mode   string
		sync   interface{}
		strict bool
	}{
		{"", "quorum", false}, // the default must not lose confirmed writes in a failover
		{bestgresv1.ReplicationSynchronous, "quorum", false},
		{bestgresv1.ReplicationStrict, "quorum", true},
		{bestgresv1.ReplicationAsynchronous, false, false},
	}
	for _, test := range tests {
		cluster := newCluster("db", 2)
		cluster.Spec.ReplicationMode = test.mode
		text, err := (&BGClusterReconciler{}).createSpiloConfiguration(cluster, true)
		if err != nil {
			t.Fatal(err)
		}
		config := struct {
			Bootstrap struct {
				DCS map[string]interface{} `yaml:"dcs"`
			}
		}{}
		if err := yaml.Unmarshal([]byte(text), &config); err != nil {
			t.Fatal(err)
		}
		dcs := config.Bootstrap.DCS
		if dcs["synchronous_mode"] != test.sync || dcs["synchronous_mode_strict"] != test.strict {
			t.Errorf("mode %q: wrong Patroni settings %v", test.mode, dcs)
		}
	}
}

// After a pg_rewind that failed halfway, for example on a full disk, an instance would never come back
func TestFailedRewindTakesANewCopy(t *testing.T) {
	text, err := (&BGClusterReconciler{}).createSpiloConfiguration(newCluster("db", 2), true)
	if err != nil {
		t.Fatal(err)
	}
	config := struct {
		Postgresql map[string]interface{} `yaml:"postgresql"`
	}{}
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		t.Fatal(err)
	}
	if config.Postgresql["remove_data_directory_on_rewind_failure"] != true || config.Postgresql["pg_hba"] == nil {
		t.Errorf("wrong Patroni settings: %v", config.Postgresql)
	}
}

func TestReplicationModeOfRunningCluster(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 2)
	before := `{"ttl":30,"synchronous_mode":false,"postgresql":{"parameters":{"wal_level":"logical"}}}`
	c, scheme := newFakeClient(t, cluster, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "db-config", Namespace: testNamespace, Annotations: map[string]string{"config": before, "initialize": "1"},
	}})
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	apply := func(mode string) (map[string]interface{}, *corev1.ConfigMap) {
		t.Helper()
		cluster.Spec.ReplicationMode = mode
		if err := r.reconcileReplicationMode(ctx, cluster); err != nil {
			t.Fatal(err)
		}
		cm := get(t, c, "db-config", &corev1.ConfigMap{})
		config := map[string]interface{}{}
		if err := json.Unmarshal([]byte(cm.Annotations["config"]), &config); err != nil {
			t.Fatal(err)
		}
		return config, cm
	}

	config, first := apply(bestgresv1.ReplicationStrict)
	if config["synchronous_mode"] != "quorum" || config["synchronous_mode_strict"] != true {
		t.Errorf("the mode was not changed: %v", config)
	}
	if config["ttl"] != 30.0 || config["postgresql"] == nil || first.Annotations["initialize"] != "1" {
		t.Errorf("other settings were changed: %v", first.Annotations)
	}
	if _, second := apply(bestgresv1.ReplicationStrict); second.ResourceVersion != first.ResourceVersion {
		t.Error("the ConfigMap was written again without a change")
	}
	if config, _ = apply(bestgresv1.ReplicationAsynchronous); config["synchronous_mode"] != false || config["synchronous_mode_strict"] != false {
		t.Errorf("the mode was not changed back: %v", config)
	}
}
