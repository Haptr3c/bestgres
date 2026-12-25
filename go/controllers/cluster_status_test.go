package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func waitingPod(cluster *bestgresv1.BGCluster, name, reason string) corev1.Pod {
	pod := newPod(cluster, name, "", time.Now(), false)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Image: "registry/postgres:18",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "details"}},
	}}
	return *pod
}

func TestClusterStatus(t *testing.T) {
	cluster := func(instances int32, initialized bool) *bestgresv1.BGCluster {
		c := newCluster("db", instances)
		if initialized {
			c.Annotations = map[string]string{initializedAnnotation: "true"}
		}
		return c
	}
	template := newCluster("db", 2)
	primary := *newPod(template, "db-0", primaryRole, time.Now(), true)
	replica := *newPod(template, "db-1", replicaRole, time.Now(), true)
	brokenReplica := *newPod(template, "db-1", replicaRole, time.Now(), false)
	starting := *primary.DeepCopy()
	starting.Annotations = map[string]string{"status": `{"state":"starting","role":"primary"}`}
	extended := cluster(1, true)
	extended.Status.Extensions = []bestgresv1.ExtensionStatus{{Name: "vector", Message: "version 9 does not exist"}}
	upgrading := cluster(2, true)
	upgrading.Status.Upgrade = &bestgresv1.UpgradeStatus{Phase: bestgresv1.UpgradeConverting, MajorVersion: 19}
	oom := waitingPod(template, "db-0", "CrashLoopBackOff")
	oom.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}
	pending := *newPod(template, "db-0", "", time.Now(), false)
	pending.Status.Conditions = append(pending.Status.Conditions, corev1.PodCondition{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/1 nodes are available: pod has unbound immediate PersistentVolumeClaims. preemption: 0/1 nodes are available",
	})
	claim := corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pgdata-db-0"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("fast")},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}

	for name, test := range map[string]struct {
		cluster   *bestgresv1.BGCluster
		state     clusterState
		phase     bestgresv1.ClusterPhase
		available bool
		message   string // part of the message, or empty if there must be none
	}{
		"ready":     {cluster(2, true), clusterState{pods: []corev1.Pod{primary, replica}}, bestgresv1.ClusterReady, true, ""},
		"stopped":   {cluster(0, true), clusterState{}, bestgresv1.ClusterStopped, false, "spec.instances is 0"},
		"stopping":  {cluster(0, true), clusterState{pods: []corev1.Pod{brokenReplica}}, bestgresv1.ClusterStopped, false, "db-1 (replica) is not ready"},
		"no pods":   {cluster(2, false), clusterState{}, bestgresv1.ClusterCreating, false, "2 of 2 pods not created yet"},
		"setup":     {cluster(2, false), clusterState{pods: []corev1.Pod{primary, replica}}, bestgresv1.ClusterCreating, true, "finish their setup"},
		"replica":   {cluster(2, true), clusterState{pods: []corev1.Pod{primary, brokenReplica}}, bestgresv1.ClusterDegraded, true, "db-1 (replica) is not ready"},
		"no leader": {cluster(1, true), clusterState{pods: []corev1.Pod{replica}}, bestgresv1.ClusterUnavailable, false, "no instance is the primary"},
		"updating": {cluster(2, true), clusterState{pods: []corev1.Pod{primary, replica}, rollout: rolloutStep{updating: "0 of 2", message: "0 of 2, restarting db-1"}},
			bestgresv1.ClusterUpdating, true, "0 of 2, restarting db-1"},
		"update stuck": {cluster(2, true), clusterState{pods: []corev1.Pod{primary, brokenReplica}, rollout: rolloutStep{updating: "1 of 2", message: "waiting"}},
			bestgresv1.ClusterUpdating, true, "1 of 2; db-1 (replica) is not ready"},
		"update without primary": {cluster(1, true), clusterState{pods: []corev1.Pod{replica}, rollout: rolloutStep{updating: "0 of 1"}},
			bestgresv1.ClusterUnavailable, false, "no instance is the primary"},
		"volume":    {cluster(2, true), clusterState{pods: []corev1.Pod{primary, replica}, volumeProblem: "cannot grow"}, bestgresv1.ClusterReady, true, "cannot grow"},
		"upgrade":   {upgrading, clusterState{upgrade: "converting the database"}, bestgresv1.ClusterUpgrading, false, "converting the database"},
		"extension": {extended, clusterState{pods: []corev1.Pod{primary}}, bestgresv1.ClusterReady, true, "extension vector: version 9 does not exist"},
		"starting":  {cluster(1, true), clusterState{pods: []corev1.Pod{starting}}, bestgresv1.ClusterUnavailable, false, "is not ready: PostgreSQL is starting"},
		"error":     {cluster(2, true), clusterState{pods: []corev1.Pod{primary, replica}, problem: errors.New("forbidden")}, bestgresv1.ClusterError, true, "forbidden"},
		"image": {cluster(1, false), clusterState{pods: []corev1.Pod{waitingPod(template, "db-0", "ImagePullBackOff")}},
			bestgresv1.ClusterCreating, false, "db-0 cannot pull image registry/postgres:18"},
		"config": {cluster(1, false), clusterState{pods: []corev1.Pod{waitingPod(template, "db-0", "CreateContainerConfigError")}},
			bestgresv1.ClusterCreating, false, "db-0 cannot start: CreateContainerConfigError: details"},
		"memory": {cluster(1, true), clusterState{pods: []corev1.Pod{oom}}, bestgresv1.ClusterUnavailable, false, "db-0 keeps stopping because it runs out of memory"},
		"storage": {cluster(1, false), clusterState{pods: []corev1.Pod{pending}, claims: []corev1.PersistentVolumeClaim{claim}},
			bestgresv1.ClusterCreating, false, `PersistentVolumeClaims. (volume claim pgdata-db-0 waits for storage class "fast")`},
	} {
		t.Run(name, func(t *testing.T) {
			computeClusterStatus(test.cluster, test.state)
			status := test.cluster.Status
			if status.Phase != test.phase {
				t.Errorf("phase is %s, want %s", status.Phase, test.phase)
			}
			if !strings.Contains(status.Message, test.message) || (test.message == "" && status.Message != "") {
				t.Errorf("message is %q, want %q", status.Message, test.message)
			}
			if got := meta.IsStatusConditionTrue(status.Conditions, bestgresv1.ConditionAvailable); got != test.available {
				t.Errorf("available is %v, want %v", got, test.available)
			}
			if got := meta.IsStatusConditionTrue(status.Conditions, bestgresv1.ConditionReady); got != (test.phase == bestgresv1.ClusterReady) {
				t.Errorf("ready is %v in phase %s", got, status.Phase)
			}
		})
	}
}

func TestBootstrapFailureStaysVisible(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.BootstrapSQL = []string{"SELEC 1"}
	cluster.Annotations = map[string]string{initializedAnnotation: "true"}
	pod := newPod(cluster, "db-0", primaryRole, time.Now(), true)
	pod.Annotations = map[string]string{topology.BootstrapErrorAnnotation: "syntax error"}

	computeClusterStatus(cluster, clusterState{pods: []corev1.Pod{*pod}})
	// The next pod did not run the SQL
	pod.Annotations = nil
	computeClusterStatus(cluster, clusterState{pods: []corev1.Pod{*pod}})

	if cluster.Status.Phase != bestgresv1.ClusterReady || cluster.Status.Message != "bootstrapSQL failed: syntax error" {
		t.Errorf("got %s %q", cluster.Status.Phase, cluster.Status.Message)
	}
	if !meta.IsStatusConditionFalse(cluster.Status.Conditions, bestgresv1.ConditionBootstrapped) {
		t.Error("the failure is not in the conditions")
	}
}

func TestInvalidVolumeSizeIsReported(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.VolumeSpec.PersistentVolumeSize = "10 gigabytes"
	c, scheme := newFakeClient(t, cluster)
	recorder := events.NewFakeRecorder(5)
	r := &BGClusterReconciler{Client: c, Scheme: scheme, Recorder: recorder}
	if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
		t.Fatal(err)
	}
	status := get(t, c, "db", &bestgresv1.BGCluster{}).Status
	if status.Phase != bestgresv1.ClusterError || !strings.Contains(status.Message, "10 gigabytes") {
		t.Errorf("got %s %q", status.Phase, status.Message)
	}
	if e := <-recorder.Events; !strings.HasPrefix(e, "Warning Error") {
		t.Errorf("unexpected event %q", e)
	}
	if err := c.Get(context.Background(), request("db").NamespacedName, &appsv1.StatefulSet{}); err == nil {
		t.Error("a StatefulSet was created")
	}
}

func TestStatusKeepsBackupStatus(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Status.Backup = &bestgresv1.ClusterBackupStatus{Archiving: true}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
		t.Fatal(err)
	}
	status := get(t, c, "db", &bestgresv1.BGCluster{}).Status
	if status.Phase != bestgresv1.ClusterCreating || status.Backup == nil || !status.Backup.Archiving {
		t.Errorf("got %s, backup %v", status.Phase, status.Backup)
	}
}

func TestPodUpdatesOfPatroniAreIgnored(t *testing.T) {
	cluster := newCluster("db", 1)
	before := newPod(cluster, "db-0", replicaRole, time.Now(), true)
	after := before.DeepCopy()
	after.Annotations = map[string]string{"status": `{"xlog_location": 1}`}
	if podStateChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Error("an update by Patroni starts a reconciliation")
	}
	after.Labels[roleLabel] = primaryRole
	if !podStateChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Error("a failover does not start a reconciliation")
	}
}

func TestStandbyDoesNotClaimToAcceptWrites(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Annotations = map[string]string{initializedAnnotation: "true"}
	cluster.Spec.Standby = &bestgresv1.StandbySpec{}
	state := clusterState{pods: []corev1.Pod{*newPod(cluster, "db-0", primaryRole, time.Now(), true)}}
	computeClusterStatus(cluster, state)
	if cluster.Status.Phase != bestgresv1.ClusterReady || meta.IsStatusConditionTrue(cluster.Status.Conditions, bestgresv1.ConditionAvailable) {
		t.Errorf("unexpected status %+v", cluster.Status)
	}
	cluster.Status.Standby = &bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyPromoted}
	computeClusterStatus(cluster, state)
	if !meta.IsStatusConditionTrue(cluster.Status.Conditions, bestgresv1.ConditionAvailable) {
		t.Errorf("a promoted cluster accepts writes, but the status is %+v", cluster.Status)
	}
}
