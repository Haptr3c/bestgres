package controllers

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Kubernetes detaches the pods of a StatefulSet as long as this finalizer is there. Without it, it
// deletes them, and growing the volumes would stop the database.
func TestDeletedStatefulSetKeepsItsFinalizer(t *testing.T) {
	cluster := newCluster("db", 3)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if err := r.reconcileStatefulSet(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	sts := get(t, c, "db", &appsv1.StatefulSet{})
	sts.Finalizers = []string{metav1.FinalizerOrphanDependents}
	if err := c.Update(t.Context(), sts); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(t.Context(), sts); err != nil {
		t.Fatal(err)
	}

	if err := r.reconcileStatefulSet(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	if sts = get(t, c, "db", &appsv1.StatefulSet{}); !slices.Contains(sts.Finalizers, metav1.FinalizerOrphanDependents) {
		t.Errorf("finalizers = %v", sts.Finalizers)
	}
}
