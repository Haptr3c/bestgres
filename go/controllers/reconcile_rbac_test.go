package controllers

import (
	"context"
	"slices"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// allows does what the authorizer of the API server does
func allows(role *rbacv1.Role, verb, resource, name string) bool {
	return slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
		return slices.Contains(rule.Verbs, verb) && slices.Contains(rule.Resources, resource) &&
			(len(rule.ResourceNames) == 0 || slices.Contains(rule.ResourceNames, name))
	})
}

func TestPodsOnlyChangeTheirOwnCluster(t *testing.T) {
	ctx := context.Background()
	backup := func(name, cluster string) *bestgresv1.BGBackup {
		return &bestgresv1.BGBackup{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}, Spec: bestgresv1.BGBackupSpec{BGCluster: cluster}}
	}
	point := func(name, sharded string) *bestgresv1.BGRestorePoint {
		return &bestgresv1.BGRestorePoint{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}, Spec: bestgresv1.BGRestorePointSpec{BGShardedCluster: sharded}}
	}
	db, other := newCluster("db", 2), newCluster("other", 1)
	for _, cluster := range []*bestgresv1.BGCluster{db, other} {
		cluster.Spec.Backup = &bestgresv1.BackupSpec{}
	}
	coordinator := newCluster("sh-coordinator", 1)
	coordinator.Labels = map[string]string{bgClusterPartOfLabel: "sh", bgClusterRoleLabel: coordinatorRole, topology.GroupLabel: "0"}
	c, scheme := newFakeClient(t, db, other, coordinator, backup("mine", "db"), point("ours", "sh"), point("theirs", "sh2"),
		// Still stopping after the cluster was made smaller
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "db-3", Namespace: testNamespace, Labels: labelsForBGCluster(db)}})
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	role := func(cluster *bestgresv1.BGCluster) *rbacv1.Role {
		t.Helper()
		if err := r.reconcileRole(ctx, cluster); err != nil {
			t.Fatal(err)
		}
		return get(t, c, cluster.Name, &rbacv1.Role{})
	}
	check := func(role *rbacv1.Role, expected bool, verb, resource string, names ...string) {
		t.Helper()
		for _, name := range names {
			if allows(role, verb, resource, name) != expected {
				t.Errorf("%s: %s %s %s should be %v", role.Name, verb, resource, name, expected)
			}
		}
	}

	pods := role(db)
	check(pods, true, "patch", "pods", "db-0", "db-1", "db-3")
	check(pods, false, "patch", "pods", "other-0", "db-9")
	check(pods, false, "delete", "pods", "db-0", "other-0")
	check(pods, true, "patch", "configmaps", "db-config", "db-leader", "db-sync", "db-failover")
	check(pods, false, "patch", "configmaps", "other-leader", "db-postgres-config")
	check(pods, true, "patch", "bgbackups/status", "mine")
	check(pods, true, "delete", "bgbackups", "mine")
	check(pods, false, "get", "bgclusters", "other")
	check(pods, false, "list", "bgrestorepoints", "")

	// Without any backup, a rule with an empty list of names would cover all of them
	check(role(other), false, "delete", "bgbackups", "mine", "")
	check(role(other), false, "patch", "bgbackups/status", "mine", "")
	if err := c.Create(ctx, backup("new", "other")); err != nil {
		t.Fatal(err)
	}
	check(role(other), true, "patch", "bgbackups/status", "new")
	check(role(other), false, "patch", "bgbackups/status", "mine")

	pods = role(coordinator)
	check(pods, true, "patch", "configmaps", "sh-citus-0-leader")
	check(pods, false, "patch", "configmaps", "sh-citus-1-leader")
	check(pods, true, "patch", "bgrestorepoints/status", "ours")
	check(pods, false, "patch", "bgrestorepoints/status", "theirs")
	check(pods, true, "get", "bgshardedclusters", "sh")
	check(pods, false, "get", "bgshardedclusters", "sh2")
	check(pods, true, "get", "statefulsets", "sh-worker-0")
}

func TestPatroniConfigMapsAreReserved(t *testing.T) {
	cluster := newCluster("db", 1)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	for range 2 {
		if err := r.reconcileConfigMaps(context.Background(), cluster, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"db-sync", "db-failover"} {
		cm := get(t, c, name, &corev1.ConfigMap{})
		if len(cm.Annotations) != 0 || cm.Labels["cluster-name"] != "db" || !metav1.IsControlledBy(cm, cluster) {
			t.Errorf("unexpected ConfigMap: %+v", cm.ObjectMeta)
		}
	}
}
