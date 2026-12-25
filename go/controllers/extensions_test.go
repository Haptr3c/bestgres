package controllers

import (
	"context"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/extensions"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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

func TestOnlyOutdatedPodsThatNeverStartedAreReplaced(t *testing.T) {
	cluster := newCluster("db", 1)
	pod := func(name, revision string, phase corev1.PodPhase, status corev1.ContainerStatus) *corev1.Pod {
		pod := newPod(cluster, name, "", time.Now(), false)
		pod.Labels[appsv1.ControllerRevisionHashLabelKey] = revision
		pod.Status.Phase = phase
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
		return pod
	}
	waiting := corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}
	crashed := waiting
	crashed.RestartCount = 1
	pods := []*corev1.Pod{
		pod("stuck", "old", corev1.PodPending, waiting),
		pod("current", "new", corev1.PodPending, waiting),
		pod("crashed", "old", corev1.PodPending, crashed),
		pod("running", "old", corev1.PodRunning, corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}),
	}
	c, scheme := newFakeClient(t, pods[0], pods[1], pods[2], pods[3])
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	list := &corev1.PodList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}

	sts := &appsv1.StatefulSet{}
	sts.Generation = 2
	sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: 1, UpdateRevision: "new"}
	replace := func() {
		if err := r.replaceStuckPods(context.Background(), sts, list.Items); err != nil {
			t.Fatal(err)
		}
	}
	replace()
	if !exists(t, c, "stuck", &corev1.Pod{}) {
		t.Error("the pod was deleted before the new revision is known")
	}
	sts.Status.ObservedGeneration = 2
	replace()
	for _, pod := range pods {
		if got, want := exists(t, c, pod.Name, &corev1.Pod{}), pod.Name != "stuck"; got != want {
			t.Errorf("pod %s exists: %v, want %v", pod.Name, got, want)
		}
	}
}
