package controllers

import (
	"context"
	"encoding/json"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type patroniConfig struct {
	Bootstrap struct {
		DCS struct {
			Postgresql struct{ Parameters map[string]interface{} }
		} `yaml:"dcs"`
	}
	Postgresql struct{ Parameters map[string]interface{} }
}

func readConfiguration(t *testing.T, cluster *bestgresv1.BGCluster) patroniConfig {
	t.Helper()
	text, err := (&BGClusterReconciler{}).createSpiloConfiguration(cluster, true)
	if err != nil {
		t.Fatal(err)
	}
	config := patroniConfig{}
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func memory(quantity string) *corev1.ResourceRequirements {
	return &corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(quantity)}}
}

func TestParametersFollowMemoryUnlessSet(t *testing.T) {
	cluster := newCluster("db", 1)
	if parametersHash(cluster) != "" || len(readConfiguration(t, cluster).Postgresql.Parameters) != 0 {
		t.Error("a cluster without settings must keep the defaults")
	}

	cluster.Spec.Resources = memory("64Gi")
	parameters := readConfiguration(t, cluster).Postgresql.Parameters
	if parameters["shared_buffers"] != "16384MB" || parameters["effective_cache_size"] != "49152MB" {
		t.Errorf("wrong memory parameters: %v", parameters)
	}

	cluster.Spec.Postgresql = &bestgresv1.PostgresqlSpec{Parameters: map[string]bestgresv1.ParameterValue{"shared_buffers": "1GB"}}
	if got := readConfiguration(t, cluster).Postgresql.Parameters["shared_buffers"]; got != "1GB" {
		t.Errorf("the user's shared_buffers was replaced by %v", got)
	}
}

func TestSharedParametersGoWherePatroniReadsThem(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Backup = &bestgresv1.BackupSpec{}
	cluster.Spec.Postgresql = &bestgresv1.PostgresqlSpec{Parameters: map[string]bestgresv1.ParameterValue{
		"max_connections": "300", "work_mem": "64MB", "archive_timeout": "5min",
	}}
	config := readConfiguration(t, cluster)
	if got := config.Bootstrap.DCS.Postgresql.Parameters["max_connections"]; got != 300 {
		t.Errorf("max_connections must be a number in the shared configuration, got %#v", got)
	}
	local := config.Postgresql.Parameters
	if _, ok := local["max_connections"]; ok || local["work_mem"] != "64MB" || local["archive_timeout"] != "5min" || local["archive_mode"] != "on" {
		t.Errorf("wrong local parameters: %v", local)
	}
}

func TestSharedParametersOfRunningCluster(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	cluster.Spec.Postgresql = &bestgresv1.PostgresqlSpec{Parameters: map[string]bestgresv1.ParameterValue{"max_connections": "300"}}
	before := `{"ttl":30,"postgresql":{"use_slots":true,"parameters":{"wal_level":"logical","max_wal_senders":20}}}`
	c, scheme := newFakeClient(t, cluster, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: "db-config", Namespace: testNamespace, Annotations: map[string]string{"config": before, "initialize": "1"},
	}})
	r := &BGClusterReconciler{Client: c, Scheme: scheme}

	for range 2 { // the second time nothing changes
		if err := r.reconcileSharedParameters(ctx, cluster); err != nil {
			t.Fatal(err)
		}
	}
	cm := get(t, c, "db-config", &corev1.ConfigMap{})
	config := struct {
		TTL        int
		Postgresql struct {
			UseSlots   bool `json:"use_slots"`
			Parameters map[string]interface{}
		}
	}{}
	if err := json.Unmarshal([]byte(cm.Annotations["config"]), &config); err != nil {
		t.Fatal(err)
	}
	parameters := config.Postgresql.Parameters
	if parameters["max_connections"] != 300.0 || parameters["wal_level"] != "logical" {
		t.Errorf("wrong parameters: %v", parameters)
	}
	if _, ok := parameters["max_wal_senders"]; ok {
		t.Error("a parameter that was removed from the spec stayed")
	}
	if config.TTL != 30 || !config.Postgresql.UseSlots || cm.Annotations["initialize"] != "1" {
		t.Errorf("other Patroni settings were changed: %v", cm.Annotations)
	}
}

func TestChangedParametersRestartPods(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 1)
	hash := func() string {
		return r.createPodTemplateSpec(cluster, "postgres").Annotations[parametersHashAnnotation]
	}

	cluster.Spec.Postgresql = &bestgresv1.PostgresqlSpec{Parameters: map[string]bestgresv1.ParameterValue{"work_mem": "4MB", "jit": "off"}}
	first := hash()
	if first == "" || first != hash() {
		t.Errorf("the hash must be stable, got %q and %q", first, hash())
	}
	cluster.Spec.Postgresql.Parameters["work_mem"] = "8MB"
	if hash() == first {
		t.Error("a changed parameter does not restart the pods")
	}
	if _, ok := r.createPodTemplateSpec(cluster, "postgres").Labels[parametersHashAnnotation]; ok {
		t.Error("the hash must not be a label")
	}
}

func TestInstancesAreKeptApart(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 2)
	cluster.Spec.Resources = memory("1Gi")

	pod := r.createPodTemplateSpec(cluster, "postgres").Spec
	apart := pod.Affinity.PodAntiAffinity
	if len(apart.PreferredDuringSchedulingIgnoredDuringExecution) != 1 || len(apart.RequiredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Errorf("instances should prefer separate nodes: %+v", apart)
	}
	for _, container := range append(pod.InitContainers, pod.Containers...) {
		if container.Resources.Requests.Memory().String() != "1Gi" {
			t.Errorf("container %s has no memory request", container.Name)
		}
	}

	cluster.Labels = map[string]string{bgClusterPartOfLabel: "shop"}
	cluster.Spec.Scheduling = &bestgresv1.SchedulingSpec{
		Spread: bestgresv1.SpreadRequired, SpreadOver: corev1.LabelTopologyZone, NodeSelector: map[string]string{"disk": "nvme"},
	}
	pod = r.createPodTemplateSpec(cluster, "postgres").Spec
	apart = pod.Affinity.PodAntiAffinity
	required := apart.RequiredDuringSchedulingIgnoredDuringExecution
	if len(required) != 1 || required[0].TopologyKey != corev1.LabelTopologyZone || pod.NodeSelector["disk"] != "nvme" {
		t.Errorf("scheduling settings were not applied: %+v", pod)
	}
	if preferred := apart.PreferredDuringSchedulingIgnoredDuringExecution; len(preferred) != 1 ||
		preferred[0].PodAffinityTerm.LabelSelector.MatchLabels[bgClusterPartOfLabel] != "shop" {
		t.Errorf("members of a sharded cluster should prefer separate nodes: %+v", preferred)
	}
}

func TestUpgradeJobsRunOnTheNodesOfTheCluster(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Scheduling = &bestgresv1.SchedulingSpec{
		NodeSelector: map[string]string{"disk": "nvme"}, Tolerations: []corev1.Toleration{{Key: "database", Operator: corev1.TolerationOpExists}},
	}
	cluster.Status.Upgrade = &bestgresv1.UpgradeStatus{Image: "postgres:19"}
	job, err := createUpgradeJob("commit", cluster, dbjob.OpUpgradeCommit)
	if err != nil {
		t.Fatal(err)
	}
	if pod := job.Spec.Template.Spec; pod.NodeSelector["disk"] != "nvme" || len(pod.Tolerations) != 1 {
		t.Errorf("the pod cannot reach the volume: %v %v", pod.NodeSelector, pod.Tolerations)
	}
}
