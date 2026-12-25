package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func poolerSpec() *bestgresv1.PoolerSpec {
	return &bestgresv1.PoolerSpec{Instances: 2, Mode: "transaction", PoolSize: 20, MaxClientConnections: 1000}
}

func TestPoolerFollowsTheSpec(t *testing.T) {
	t.Setenv("DATABASE_IMAGE", "registry/postgres:18")
	t.Setenv("IMAGE_PULL_SECRETS", "registry")
	cluster := newCluster("db", 1)
	cluster.Spec.Image.Tag = ""
	cluster.Spec.Pooler = poolerSpec()
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()

	deployment := get(t, c, "db-pooler", &appsv1.Deployment{})
	template := deployment.Spec.Template
	if template.Labels[bgClusterNameLabel] != "" {
		t.Error("the pooler pods count as database instances")
	}
	if template.Spec.Containers[0].Image != "registry/postgres:18" || len(template.Spec.ImagePullSecrets) != 1 || *template.Spec.AutomountServiceAccountToken {
		t.Errorf("unexpected pod: %+v", template.Spec)
	}
	if service := get(t, c, "db-pooler", &corev1.Service{}); service.Spec.Selector[poolerLabel] != "db" {
		t.Errorf("the Service selects %v", service.Spec.Selector)
	}
	password := string(get(t, c, "db", &corev1.Secret{}).Data["pooler-password"])
	if users := string(get(t, c, "db-pooler", &corev1.Secret{}).Data[pgbouncer.UsersKey]); password == "" || users != `"bestgres_pooler" "`+password+"\"\n" {
		t.Errorf("unexpected user list %q", users)
	}

	// Nothing changed, so nothing is written
	reconcile()
	if again := get(t, c, "db-pooler", &appsv1.Deployment{}); again.ResourceVersion != deployment.ResourceVersion {
		t.Error("the Deployment was updated without a reason")
	}

	// PgBouncer only reads its configuration when it starts
	cluster = get(t, c, "db", &bestgresv1.BGCluster{})
	cluster.Spec.Pooler.PoolSize = 50
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcile()
	changed := get(t, c, "db-pooler", &appsv1.Deployment{}).Spec.Template
	if changed.Annotations[poolerConfigAnnotation] == template.Annotations[poolerConfigAnnotation] {
		t.Error("a new configuration does not replace the pods")
	}

	cluster = get(t, c, "db", &bestgresv1.BGCluster{})
	cluster.Spec.Pooler = nil
	if err := c.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcile()
	if err := c.Get(context.Background(), request("db-pooler").NamespacedName, &appsv1.Deployment{}); !errors.IsNotFound(err) {
		t.Errorf("the pooler is still there: %v", err)
	}
}

func TestPoolerDoesNotTakeOverOtherObjects(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Pooler = poolerSpec()
	other := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "db-pooler", Namespace: testNamespace, UID: "other"}}
	c, scheme := newFakeClient(t, cluster, other)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(context.Background(), request("db")); err == nil {
		t.Fatal("the Service of someone else was changed")
	}
	if message := get(t, c, "db", &bestgresv1.BGCluster{}).Status.Message; !strings.Contains(message, "db-pooler already exists") {
		t.Errorf("message is %q", message)
	}
}

func TestMissingPoolersDegradeTheCluster(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Pooler = poolerSpec()
	cluster.Annotations = map[string]string{initializedAnnotation: "true"}
	pooler := waitingPod(cluster, "db-pooler-x", "ImagePullBackOff")
	computeClusterStatus(cluster, clusterState{
		pods:    []corev1.Pod{*newPod(cluster, "db-0", primaryRole, time.Now(), true)},
		poolers: []corev1.Pod{*newPod(cluster, "db-pooler-y", "", time.Now(), true), pooler},
	})
	want := "1 of 2 connection poolers are ready: db-pooler-x cannot pull image registry/postgres:18: ImagePullBackOff"
	if cluster.Status.Phase != bestgresv1.ClusterDegraded || cluster.Status.Message != want || cluster.Status.ReadyPoolers != 1 {
		t.Errorf("got %s %q", cluster.Status.Phase, cluster.Status.Message)
	}
}

func TestPoolersRunOnTheNodesOfTheDatabase(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Pooler = poolerSpec()
	cluster.Spec.Scheduling = &bestgresv1.SchedulingSpec{
		NodeSelector: map[string]string{"pool": "databases"},
		Tolerations:  []corev1.Toleration{{Key: "databases", Operator: corev1.TolerationOpExists}},
		Spread:       bestgresv1.SpreadRequired,
		SpreadOver:   corev1.LabelTopologyZone,
	}
	pod := poolerPodTemplate(cluster, "image", "hash").Spec
	spread := pod.Affinity.PodAntiAffinity
	if pod.NodeSelector["pool"] != "databases" || len(pod.Tolerations) != 1 ||
		spread.PreferredDuringSchedulingIgnoredDuringExecution[0].PodAffinityTerm.TopologyKey != corev1.LabelTopologyZone ||
		len(spread.RequiredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Errorf("unexpected placement: %v %v %+v", pod.NodeSelector, pod.Tolerations, spread)
	}
}
