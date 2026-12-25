package controllers

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The cache can show the ConfigMaps of a running cluster before it shows the StatefulSet
func TestStaleCacheDoesNotDeletePatroniState(t *testing.T) {
	cluster := newCluster("db", 2)
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: testNamespace, Labels: map[string]string{"cluster-name": "db"}}}
	cached, scheme := newFakeClient(t, cluster, state)
	current, _ := newFakeClient(t, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace}})
	r := &BGClusterReconciler{Client: cached, Scheme: scheme, APIReader: current}
	if ready, err := r.cleanUpPredecessor(context.Background(), cluster); err != nil || !ready {
		t.Fatalf("ready %v, error %v", ready, err)
	}
	if !exists(t, cached, "db-config", &corev1.ConfigMap{}) {
		t.Error("the state of a running cluster was deleted")
	}
}
