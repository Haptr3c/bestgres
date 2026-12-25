package controllers

import (
	"context"
	"testing"

	bestgresv1 "bestgres/api/v1"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// Without these ConfigMaps, an instance that still has access to them would create a second database
func TestPatroniConfigMapsOutliveTheStatefulSetAndRole(t *testing.T) {
	cluster := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace, UID: "new"}}
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace, UID: "set"}}
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace, UID: "role"}}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "db-config", Namespace: testNamespace,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "bestgres.io/v1", Kind: "BGCluster", Name: "db", UID: "old", Controller: ptr.To(true)}}}}
	c, scheme := newFakeClient(t, cluster, set, role, state)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if err := r.reconcileConfigMaps(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(state), state); err != nil {
		t.Fatal(err)
	}
	owners := map[types.UID]bool{}
	for _, owner := range state.OwnerReferences {
		owners[owner.UID] = true
	}
	if len(owners) != 3 || !owners["new"] || !owners["set"] || !owners["role"] {
		t.Errorf("unexpected owners: %v", state.OwnerReferences)
	}
}

// Its pods would keep the passwords of the old Secret
func TestStatefulSetOfPredecessorIsNotTakenOver(t *testing.T) {
	cluster := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace, UID: "new"}}
	for name, test := range map[string]struct {
		owners []metav1.OwnerReference
		ready  bool
	}{
		"predecessor": {[]metav1.OwnerReference{{APIVersion: "bestgres.io/v1", Kind: "BGCluster", Name: "db", UID: "old", Controller: ptr.To(true)}}, false},
		"own":         {[]metav1.OwnerReference{{APIVersion: "bestgres.io/v1", Kind: "BGCluster", Name: "db", UID: "new", Controller: ptr.To(true)}}, true},
		"orphan":      {nil, true},
	} {
		set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace, OwnerReferences: test.owners}}
		c, scheme := newFakeClient(t, cluster, set)
		r := &BGClusterReconciler{Client: c, Scheme: scheme}
		if ready, err := r.cleanUpPredecessor(t.Context(), cluster); err != nil || ready != test.ready {
			t.Errorf("%s: ready %v, error %v", name, ready, err)
		}
	}
}
