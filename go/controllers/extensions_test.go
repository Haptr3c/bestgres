package controllers

import (
	"context"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"
	"bestgres/topology"
)

func TestExtensionImagesAreMountedReadOnly(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 1)
	before := r.createPodTemplateSpec(cluster, "db").Spec.Containers[0]
	cluster.Spec.Extensions = []bestgresv1.ExtensionSpec{{Name: "pgvector", Image: "pgvector:18", SharedPreloadLibraries: []string{"vector"}}}
	checkMountsHaveVolumes(t, r, cluster)

	pod := r.createPodTemplateSpec(cluster, "db").Spec
	image := pod.Volumes[len(pod.Volumes)-1].Image
	if image == nil || image.Reference != "pgvector:18" {
		t.Fatalf("the image is not mounted: %+v", pod.Volumes)
	}
	mount := pod.Containers[0].VolumeMounts[len(before.VolumeMounts)]
	if mount.MountPath != "/extensions/pgvector" || !mount.ReadOnly {
		t.Errorf("unexpected mount %+v", mount)
	}
	env := pod.Containers[0].Env[len(before.Env)]
	if env.Name != extensions.EnvVar || env.Value != `[{"name":"pgvector","preload":["vector"]}]` {
		t.Errorf("unexpected variable %+v", env)
	}
}

func TestAllShardedMembersGetTheExtensions(t *testing.T) {
	sharded := newShardedCluster(1)
	sharded.Spec.Extensions = []bestgresv1.ExtensionSpec{{Name: "pgvector", Image: "pgvector:18"}}
	c, scheme := newFakeClient(t, sharded)
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme, Namespace: testNamespace}
	if _, err := r.Reconcile(context.Background(), request("sh")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{topology.CoordinatorName("sh"), topology.WorkerName("sh", 0)} {
		if got := get(t, c, name, &bestgresv1.BGCluster{}).Spec.Extensions; len(got) != 1 || got[0].Image != "pgvector:18" {
			t.Errorf("%s has extensions %+v", name, got)
		}
	}
}
