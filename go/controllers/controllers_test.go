package controllers

import (
	"context"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testNamespace = "test"

func newFakeClient(t *testing.T, objects ...client.Object) (client.Client, *runtime.Scheme) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&bestgresv1.BGCluster{}, &bestgresv1.BGDbOps{}, &bestgresv1.BGShardedCluster{}, &bestgresv1.BGShardedDbOps{}).
		Build()
	return c, scheme
}

func newCluster(name string, instances int32) *bestgresv1.BGCluster {
	return &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: "uid-" + "cluster"},
		Spec: bestgresv1.BGClusterSpec{
			Instances:  instances,
			VolumeSpec: bestgresv1.VolumeSpec{PersistentVolumeSize: "1Gi", StorageClass: "standard"},
			Image:      bestgresv1.ImageSpec{Tag: "spilo"},
		},
	}
}

func newPod(cluster *bestgresv1.BGCluster, name, role string, created time.Time, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	podLabels := (&BGClusterReconciler{}).getLabelsAndAnnotations(cluster)
	podLabels[roleLabel] = role
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: podLabels, CreationTimestamp: metav1.NewTime(created)},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}},
	}
}

func request(name string) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKey{Name: name, Namespace: testNamespace}}
}

func get[T client.Object](t *testing.T, c client.Client, name string, object T) T {
	t.Helper()
	if err := c.Get(context.Background(), client.ObjectKey{Name: name, Namespace: testNamespace}, object); err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return object
}

func TestServicesRouteByRole(t *testing.T) {
	cluster := newCluster("db", 2)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme, Namespace: testNamespace}
	if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
		t.Fatal(err)
	}

	// Pods carry the labels of the StatefulSet template plus the role set by Patroni
	template := get(t, c, "db", &appsv1.StatefulSet{}).Spec.Template.Labels
	podLabels := func(role string) labels.Set {
		set := labels.Set{roleLabel: role}
		for key, value := range template {
			set[key] = value
		}
		return set
	}

	for service, want := range map[string]struct{ primary, replica bool }{
		"db":        {primary: true},
		"db-repl":   {replica: true},
		"db-config": {primary: true, replica: true},
	} {
		selector := labels.SelectorFromSet(get(t, c, service, &corev1.Service{}).Spec.Selector)
		if got := selector.Matches(podLabels("master")); got != want.primary {
			t.Errorf("service %s selects the primary: got %v, want %v", service, got, want.primary)
		}
		if got := selector.Matches(podLabels("replica")); got != want.replica {
			t.Errorf("service %s selects replicas: got %v, want %v", service, got, want.replica)
		}
	}
}

func TestStatefulSetUpdateKeepsSelector(t *testing.T) {
	cluster := newCluster("db", 1)
	oldSelector := map[string]string{"application": "spilo", "cluster-name": "db"}
	existing := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To[int32](1), Selector: &metav1.LabelSelector{MatchLabels: oldSelector}},
	}
	c, scheme := newFakeClient(t, cluster, existing)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if err := r.reconcileStatefulSet(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	sts := get(t, c, "db", &appsv1.StatefulSet{})
	if len(sts.Spec.Selector.MatchLabels) != 2 || sts.Spec.Selector.MatchLabels["cluster-name"] != "db" {
		t.Errorf("selector changed to %v", sts.Spec.Selector.MatchLabels)
	}
	if !labels.SelectorFromSet(oldSelector).Matches(labels.Set(sts.Spec.Template.Labels)) {
		t.Error("the pod template no longer matches the existing selector")
	}
}

func TestCredentialsStayStable(t *testing.T) {
	cluster := newCluster("db", 1)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if err := r.reconcileSecret(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	first := get(t, c, "db", &corev1.Secret{})
	if len(first.Data) != len(credentialKeys) || !metav1.IsControlledBy(first, cluster) {
		t.Fatalf("unexpected secret: %d keys, owners %v", len(first.Data), first.OwnerReferences)
	}
	if err := r.reconcileSecret(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	// An unneeded write would trigger the reconciler again, forever
	if second := get(t, c, "db", &corev1.Secret{}); second.ResourceVersion != first.ResourceVersion {
		t.Error("the secret was written although nothing changed")
	}
}

func TestShardedClusterSharesCredentialsAndReportsReadiness(t *testing.T) {
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace, UID: "uid-sharded"},
		Spec:       bestgresv1.BGShardedClusterSpec{Shards: 1, Coordinator: newCluster("", 1).Spec, Workers: newCluster("", 1).Spec},
	}
	c, scheme := newFakeClient(t, sharded)
	ctx := context.Background()
	r := &BGShardedClusterReconciler{Client: c, Scheme: scheme}
	members := &BGClusterReconciler{Client: c, Scheme: scheme}

	status := func() string {
		t.Helper()
		if _, err := r.Reconcile(ctx, request("sh")); err != nil {
			t.Fatal(err)
		}
		return get(t, c, "sh", &bestgresv1.BGShardedCluster{}).Status.Status
	}
	if got := status(); got != shardedClusterProgressing {
		t.Errorf("status before any member runs: got %q", got)
	}

	get(t, c, "sh-credentials", &corev1.Secret{})
	for _, name := range []string{"sh-coordinator", "sh-worker-0"} {
		if _, err := members.Reconcile(ctx, request(name)); err != nil {
			t.Fatal(err)
		}
		for _, env := range get(t, c, name, &appsv1.StatefulSet{}).Spec.Template.Spec.Containers[0].Env {
			if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil && env.ValueFrom.SecretKeyRef.Name != "sh-credentials" {
				t.Errorf("%s reads %s from secret %s", name, env.Name, env.ValueFrom.SecretKeyRef.Name)
			}
		}

		member := get(t, c, name, &bestgresv1.BGCluster{})
		if member.Annotations == nil {
			member.Annotations = map[string]string{}
		}
		member.Annotations[initializedAnnotation] = "true"
		if err := c.Update(ctx, member); err != nil {
			t.Fatal(err)
		}
		member.Status.ReadyInstances = 1
		if err := c.Status().Update(ctx, member); err != nil {
			t.Fatal(err)
		}
	}
	if got := status(); got != shardedClusterProgressing {
		t.Errorf("status before the workers are known to be in Citus: got %q", got)
	}
	setReport(t, c, "sh", &topology.Report{Generation: 1, Groups: []topology.Group{{Group: 1, AcceptsShards: true}}})
	if got := status(); got != shardedClusterReady {
		t.Errorf("status with all members ready: got %q", got)
	}
}

func TestNextPodToRestart(t *testing.T) {
	start := time.Now().Truncate(time.Second)
	before, after := start.Add(-time.Hour), start.Add(time.Minute)
	cluster := newCluster("db", 2)
	terminating := newPod(cluster, "db-1", "replica", before, true)
	terminating.DeletionTimestamp = &metav1.Time{Time: after}

	tests := []struct {
		name          string
		pods          []*corev1.Pod
		wantNext      string
		wantRestarted int
		wantWaiting   bool
	}{
		{"replica goes first", []*corev1.Pod{newPod(cluster, "db-0", "master", before, true), newPod(cluster, "db-1", "replica", before, true)}, "db-1", 0, false},
		{"waits for shutdown", []*corev1.Pod{newPod(cluster, "db-0", "master", before, true), terminating}, "", 0, true},
		{"waits for the replacement", []*corev1.Pod{newPod(cluster, "db-0", "master", before, true), newPod(cluster, "db-1", "replica", after, false)}, "", 0, true},
		{"then the primary", []*corev1.Pod{newPod(cluster, "db-0", "master", before, true), newPod(cluster, "db-1", "replica", after, true)}, "db-0", 1, false},
		{"all done", []*corev1.Pod{newPod(cluster, "db-0", "replica", after, true), newPod(cluster, "db-1", "master", after, true)}, "", 2, false},
		{"unready old pod can be restarted", []*corev1.Pod{newPod(cluster, "db-0", "master", before, false)}, "db-0", 0, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pods := make([]corev1.Pod, len(test.pods))
			for i := range test.pods {
				pods[i] = *test.pods[i]
			}
			next, restarted, waiting := nextPodToRestart(pods, start)
			name := ""
			if next != nil {
				name = next.Name
			}
			if name != test.wantNext || restarted != test.wantRestarted || waiting != test.wantWaiting {
				t.Errorf("got (%q, %d, %v), want (%q, %d, %v)", name, restarted, waiting, test.wantNext, test.wantRestarted, test.wantWaiting)
			}
		})
	}
}

func TestRestartRunsOnePodAtATime(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 2)
	old := time.Now().Add(-time.Hour)
	ops := &bestgresv1.BGDbOps{
		ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: testNamespace},
		Spec:       bestgresv1.BGDbOpsSpec{BGCluster: "db", Op: "restart"},
	}
	c, scheme := newFakeClient(t, cluster, ops, newPod(cluster, "db-0", "master", old, true), newPod(cluster, "db-1", "replica", old, true))
	r := &BGDbOpsReconciler{Client: c, Scheme: scheme}

	podNames := func() []string {
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods); err != nil {
			t.Fatal(err)
		}
		return getPodNames(pods.Items)
	}
	reconcile := func() string {
		t.Helper()
		if _, err := r.Reconcile(ctx, request("op")); err != nil {
			t.Fatal(err)
		}
		return get(t, c, "op", &bestgresv1.BGDbOps{}).Status.Status
	}
	replace := func(name, role string) {
		t.Helper()
		if err := c.Create(ctx, newPod(cluster, name, role, time.Now().Add(time.Minute), true)); err != nil {
			t.Fatal(err)
		}
	}

	reconcile() // records the start
	reconcile() // restarts the replica
	reconcile() // must not touch the primary while the replica is missing
	if got := podNames(); len(got) != 1 || got[0] != "db-0" {
		t.Fatalf("pods after restarting the replica: %v", got)
	}
	replace("db-1", "replica")
	reconcile() // restarts the primary
	if got := podNames(); len(got) != 1 || got[0] != "db-1" {
		t.Fatalf("pods after restarting the primary: %v", got)
	}
	replace("db-0", "replica")
	if got := reconcile(); got != dbOpsCompleted {
		t.Errorf("final status: %q", got)
	}
}

// Taking both instances down could promote a replica that misses the last commits
func TestStaleCacheDoesNotRestartTwoPods(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 2)
	start := time.Now()
	ops := &bestgresv1.BGDbOps{
		ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: testNamespace},
		Spec:       bestgresv1.BGDbOpsSpec{BGCluster: "db", Op: "restart"},
		Status:     bestgresv1.BGDbOpsStatus{Status: dbOpsInProgress, StartedAt: &metav1.Time{Time: start}},
	}
	primary := newPod(cluster, "db-0", "master", start.Add(-time.Hour), true)
	replaced := newPod(cluster, "db-1", "replica", start.Add(time.Minute), true)
	down := newPod(cluster, "db-1", "replica", start.Add(time.Minute), false)
	cached, scheme := newFakeClient(t, cluster, ops, primary, replaced)
	current, _ := newFakeClient(t, primary, down)

	r := &BGDbOpsReconciler{Client: cached, Scheme: scheme, APIReader: current}
	if _, err := r.Reconcile(ctx, request("op")); err != nil {
		t.Fatal(err)
	}
	if !exists(t, cached, "db-0", &corev1.Pod{}) {
		t.Error("the primary was stopped while the replica was down")
	}
}

func TestShardedOperationCombinesChildren(t *testing.T) {
	ctx := context.Background()
	sharded := &bestgresv1.BGShardedCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "sh", Namespace: testNamespace},
		Status:     bestgresv1.BGShardedClusterStatus{CoordinatorCluster: "sh-coordinator", WorkerClusters: []string{"sh-worker-0"}},
	}

	for _, final := range []string{dbOpsCompleted, dbOpsFailed} {
		ops := &bestgresv1.BGShardedDbOps{
			ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: testNamespace, UID: "uid-op"},
			Spec:       bestgresv1.BGShardedDbOpsSpec{BGShardedCluster: "sh", BGDbOpsClusterSpec: bestgresv1.BGDbOpsClusterSpec{Op: "restart"}},
		}
		c, scheme := newFakeClient(t, sharded.DeepCopy(), ops)
		r := &BGShardedDbOpsReconciler{Client: c, Scheme: scheme}
		status := func() string {
			t.Helper()
			if _, err := r.Reconcile(ctx, request("op")); err != nil {
				t.Fatal(err)
			}
			return get(t, c, "op", &bestgresv1.BGShardedDbOps{}).Status.Status
		}
		finish := func(name, result string) {
			t.Helper()
			child := get(t, c, name, &bestgresv1.BGDbOps{})
			if len(child.OwnerReferences) != 1 {
				t.Errorf("%s has no owner", name)
			}
			child.Status.Status = result
			if err := c.Status().Update(ctx, child); err != nil {
				t.Fatal(err)
			}
		}

		if got := status(); got != dbOpsInProgress {
			t.Errorf("initial status: %q", got)
		}
		finish("op-sh-coordinator", dbOpsCompleted)
		if got := status(); got != dbOpsInProgress {
			t.Errorf("status with one of two done: %q", got)
		}
		finish("op-sh-worker-0", final)
		if got := status(); got != final {
			t.Errorf("final status: got %q, want %q", got, final)
		}
	}
}

func TestNewClusterIgnoresStateOfItsPredecessor(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	oldPod := newPod(cluster, "db-0", "master", time.Now(), true)
	oldPod.Finalizers = []string{"test/still-stopping"}
	configMap := func(name, scope string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Labels: map[string]string{"cluster-name": scope}}}
	}
	c, scheme := newFakeClient(t, cluster, oldPod, configMap("db-leader", "db"), configMap("db-config", "something-else"))
	if err := c.Delete(ctx, oldPod); err != nil {
		t.Fatal(err)
	}
	r := &BGClusterReconciler{Client: c, Scheme: scheme}

	if result, err := r.Reconcile(ctx, request("db")); err != nil || result.RequeueAfter == 0 {
		t.Errorf("did not wait for the old pod: %+v, %v", result, err)
	}
	if exists(t, c, "db", &appsv1.StatefulSet{}) {
		t.Fatal("started next to the old pod")
	}

	stopping := get(t, c, "db-0", &corev1.Pod{})
	stopping.Finalizers = nil
	if err := c.Update(ctx, stopping); err != nil {
		t.Fatal(err)
	}
	if ready, err := r.cleanUpPredecessor(ctx, cluster); err != nil || !ready {
		t.Fatalf("got %v, %v", ready, err)
	}
	if exists(t, c, "db-leader", &corev1.ConfigMap{}) {
		t.Error("the old leader is still recorded")
	}
	if !exists(t, c, "db-config", &corev1.ConfigMap{}) {
		t.Error("deleted a ConfigMap that is not from Patroni")
	}
}

func TestPodsRunUnprivilegedUnlessImageNeedsRoot(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 1)

	pod := r.createPodTemplateSpec(cluster, "db").Spec
	if !*pod.SecurityContext.RunAsNonRoot || *pod.SecurityContext.RunAsUser != postgresUID {
		t.Errorf("pod may run as root: %+v", pod.SecurityContext)
	}
	for _, container := range append(pod.InitContainers, pod.Containers...) {
		if sc := container.SecurityContext; sc == nil || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation {
			t.Errorf("container %s is not restricted: %+v", container.Name, sc)
		}
	}
	checkMountsHaveVolumes(t, r, cluster)

	cluster.Spec.Image.RunAsRoot = true
	pod = r.createPodTemplateSpec(cluster, "db").Spec
	if pod.SecurityContext != nil || pod.Containers[0].SecurityContext != nil {
		t.Error("runAsRoot must leave the user to the image")
	}
	if *pod.InitContainers[0].SecurityContext.RunAsUser != 0 {
		t.Error("the init container cannot write to a volume that belongs to root")
	}
	checkMountsHaveVolumes(t, r, cluster)
}

func checkMountsHaveVolumes(t *testing.T, r *BGClusterReconciler, cluster *bestgresv1.BGCluster) {
	t.Helper()
	pod := r.createPodTemplateSpec(cluster, "db").Spec
	volumes := map[string]bool{}
	for _, volume := range pod.Volumes {
		volumes[volume.Name] = true
	}
	for _, claim := range r.createVolumeClaimTemplates(cluster) {
		volumes[claim.Name] = true
	}
	for _, mount := range pod.Containers[0].VolumeMounts {
		if !volumes[mount.Name] {
			t.Errorf("mount %s has no volume", mount.Name)
		}
	}
}

func TestDatabaseImageDefaultsToTheOneOfTheOperator(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Image.Tag = ""
	t.Setenv("DATABASE_IMAGE", "")
	if _, err := databaseImage(cluster); err == nil {
		t.Error("expected an error without any image")
	}
	t.Setenv("DATABASE_IMAGE", "registry/postgres:18")
	if image, err := databaseImage(cluster); err != nil || image != "registry/postgres:18" {
		t.Errorf("got %q, %v", image, err)
	}
	cluster.Spec.Image.Tag = "own/postgres:18"
	if image, err := databaseImage(cluster); err != nil || image != "own/postgres:18" {
		t.Errorf("got %q, %v", image, err)
	}
}

func TestStorageClassIsOptional(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 1)
	for _, claim := range r.createVolumeClaimTemplates(cluster) {
		if class := claim.Spec.StorageClassName; class == nil || *class != "standard" {
			t.Errorf("%s has storage class %v", claim.Name, class)
		}
	}
	cluster.Spec.VolumeSpec.StorageClass = ""
	for _, claim := range r.createVolumeClaimTemplates(cluster) {
		if claim.Spec.StorageClassName != nil {
			t.Errorf("%s does not use the default storage class", claim.Name)
		}
	}
}

func TestPodsGetPullSecrets(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 1)
	if secrets := r.createPodTemplateSpec(cluster, "db").Spec.ImagePullSecrets; len(secrets) != 0 {
		t.Errorf("unexpected pull secrets %v", secrets)
	}
	t.Setenv("IMAGE_PULL_SECRETS", "one,two")
	secrets := r.createPodTemplateSpec(cluster, "db").Spec.ImagePullSecrets
	if len(secrets) != 2 || secrets[0].Name != "one" || secrets[1].Name != "two" {
		t.Errorf("got pull secrets %v", secrets)
	}
}

func TestJobsUseTheDefaultImageAndPullSecrets(t *testing.T) {
	t.Setenv("DATABASE_IMAGE", "registry/postgres:18")
	t.Setenv("IMAGE_PULL_SECRETS", "one")
	cluster := newCluster("db", 1)
	cluster.Spec.Image.Tag = ""
	job, err := createDatabaseImageJob("job", cluster, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if image := pod.Containers[0].Image; image != "registry/postgres:18" {
		t.Errorf("got image %q", image)
	}
	if len(pod.ImagePullSecrets) != 1 {
		t.Errorf("got pull secrets %v", pod.ImagePullSecrets)
	}
}
