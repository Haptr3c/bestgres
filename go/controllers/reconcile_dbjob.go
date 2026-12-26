package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/topology"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// reconcileDbJob runs an operation in a Job and follows it. The Job belongs to the BGDbOps, so that
// deleting that stops the operation.
func (r *BGDbOpsReconciler) reconcileDbJob(ctx context.Context, bgDbOps *bestgresv1.BGDbOps, bgCluster *bestgresv1.BGCluster) (ctrl.Result, error) {
	if problem := dbJobProblem(bgDbOps, bgCluster); problem != "" {
		return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsFailed, problem)
	}

	job := &batchv1.Job{}
	name := uniqueName(bgDbOps)
	err := r.getCurrent(ctx, types.NamespacedName{Name: name, Namespace: bgDbOps.Namespace}, job)
	if errors.IsNotFound(err) {
		if bgDbOps.Status.Job != "" {
			return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsFailed, "the Job was deleted")
		}
		job, err := createDbJob(name, bgDbOps, bgCluster)
		if err != nil {
			return ctrl.Result{}, err
		}
		secret := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Name: servedSecretName(bgCluster.Name), Namespace: bgCluster.Namespace}, secret); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		if len(readServed(secret).Trust) > 0 {
			verifyServer(&job.Spec.Template.Spec, bgCluster)
		}
		if err := ctrl.SetControllerReference(bgDbOps, job, r.Scheme); err != nil {
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Info("Creating Job", "Job.Name", name)
		return ctrl.Result{RequeueAfter: restartPollInterval}, client.IgnoreAlreadyExists(r.Create(ctx, job))
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	result, err := r.dbJobResult(ctx, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	bgDbOps.Status.Job = name
	bgDbOps.Status.Retries = min(job.Status.Failed, bgDbOps.Spec.MaxRetries)
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			if result == nil {
				result = &dbjob.Result{Message: "done"}
			}
			bgDbOps.Status.Benchmark = result.Benchmark
			return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsCompleted, result.Message)
		case batchv1.JobFailed:
			// A permanent error must not count as a retry
			bgDbOps.Status.Retries = max(0, min(job.Status.Failed-1, bgDbOps.Spec.MaxRetries))
			message := condition.Message
			if result != nil {
				message = result.Message
			}
			return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsFailed, message)
		}
	}
	message := bgDbOps.Spec.Op + " is running"
	if job.Status.Failed > 0 && result != nil {
		message = "trying again after: " + result.Message
	}
	return ctrl.Result{}, r.setStatus(ctx, bgDbOps, dbOpsInProgress, message)
}

// dbJobProblem finds settings that cannot work
func dbJobProblem(bgDbOps *bestgresv1.BGDbOps, bgCluster *bestgresv1.BGCluster) string {
	if bgDbOps.Spec.Op != bestgresv1.OpBenchmark {
		return ""
	}
	benchmark := benchmarkSettings(bgDbOps.Spec.Benchmark)
	if volume, err := resource.ParseQuantity(bgCluster.Spec.VolumeSpec.PersistentVolumeSize); err == nil &&
		benchmark.DatabaseSize.Value() > volume.Value()/2 {
		return fmt.Sprintf("databaseSize %s is more than half of the volume, which has %s. A full volume would stop the cluster",
			benchmark.DatabaseSize.String(), volume.String())
	}
	if benchmark.Target == "replicas" {
		switch {
		case benchmark.Workload != "select-only":
			return "replicas can only run the select-only workload"
		case bgCluster.Spec.Instances < 2:
			return "the cluster has no replicas"
		}
	}
	return ""
}

// benchmarkSettings fills in the defaults, which the API server only does inside a benchmark section
func benchmarkSettings(given *bestgresv1.BenchmarkSpec) *bestgresv1.BenchmarkSpec {
	settings := &bestgresv1.BenchmarkSpec{}
	if given != nil {
		settings = given.DeepCopy()
	}
	if settings.DatabaseSize.IsZero() {
		settings.DatabaseSize = resource.MustParse("100Mi")
	}
	if settings.Duration.Duration <= 0 {
		settings.Duration = metav1.Duration{Duration: 60e9}
	}
	settings.Clients = max(settings.Clients, 1)
	settings.Threads = max(settings.Threads, 1)
	if given == nil {
		settings.Clients, settings.Threads = 10, 2
	}
	if settings.Workload == "" {
		settings.Workload = "tpcb-like"
	}
	if settings.Target == "" {
		settings.Target = "primary"
	}
	return settings
}

// uniqueName returns a name for something that belongs to the operation, short enough for a label
func uniqueName(owner client.Object) string {
	return fmt.Sprintf("%.50s-%.8s", owner.GetName(), owner.GetUID())
}

func createDbJob(name string, bgDbOps *bestgresv1.BGDbOps, bgCluster *bestgresv1.BGCluster) (*batchv1.Job, error) {
	spec := dbjob.Spec{
		Op:              bgDbOps.Spec.Op,
		DefaultDatabase: "postgres",
		Repack:          bgDbOps.Spec.Repack,
		Vacuum:          bgDbOps.Spec.Vacuum,
	}
	if spec.Op == bestgresv1.OpBenchmark {
		spec.Benchmark = benchmarkSettings(bgDbOps.Spec.Benchmark)
	}
	if group, sharded := citusGroup(bgCluster); sharded {
		spec.Sharded = true
		spec.Coordinator = group == topology.CoordinatorGroup
		spec.DefaultDatabase = bgCluster.Annotations[topology.DatabaseAnnotation]
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	job, err := createDatabaseImageJob(name, bgCluster, bgDbOps.Spec.MaxRetries, []corev1.EnvVar{
		{Name: "MODE", Value: "job"},
		{Name: dbjob.SpecVariable, Value: string(encoded)},
		{Name: dbjob.HostVariable, Value: serviceHost(bgCluster.Name, bgCluster.Namespace)},
		{Name: dbjob.ReplicaHostVariable, Value: serviceHost(bgCluster.Name+"-repl", bgCluster.Namespace)},
		{Name: "PGUSER", Value: "postgres"},
	})
	if err == nil {
		mountSuperuserPassword(job, bgCluster)
	}
	return job, err
}

// mountSuperuserPassword lets the main container of a Job log in to the database
func mountSuperuserPassword(job *batchv1.Job, bgCluster *bestgresv1.BGCluster) {
	pod := &job.Spec.Template.Spec
	pod.Volumes = append(pod.Volumes, credentialsVolume(bgCluster, access.SuperuserKey))
	pod.Containers[0].VolumeMounts = append(pod.Containers[0].VolumeMounts, credentialsMount)
}

// verifyServer lets a Job only connect to servers with a certificate of the cluster
func verifyServer(pod *corev1.PodSpec, bgCluster *bestgresv1.BGCluster) {
	pod.Volumes = append(pod.Volumes, corev1.Volume{Name: tlsVolume, VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: trustConfigMapName(bgCluster)},
	}}})
	container := &pod.Containers[0]
	container.VolumeMounts = append(container.VolumeMounts, certificateVolumeMount)
	container.Env = append(container.Env, verifyEnv()...)
}

func jobLabels(bgCluster *bestgresv1.BGCluster) map[string]string {
	return map[string]string{"app.kubernetes.io/managed-by": "bestgres-operator", "app.kubernetes.io/instance": bgCluster.Name}
}

// createDatabaseImageJob returns a Job that runs our own binary in the database image, which has the
// PostgreSQL programs.
func createDatabaseImageJob(name string, bgCluster *bestgresv1.BGCluster, retries int32, env []corev1.EnvVar) (*batchv1.Job, error) {
	image, err := runningImage(bgCluster)
	if err != nil {
		return nil, err
	}
	r := &BGClusterReconciler{}
	mounts := []corev1.VolumeMount{{Name: "controller", MountPath: "/app"}}
	volumes := []corev1.Volume{{Name: "controller", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	if !bgCluster.Spec.Image.RunAsRoot {
		mounts = append(mounts, corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"})
		volumes = append(volumes, corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	initContainer := r.createInitContainer(bgCluster)
	initContainer.Name = "init"
	// These must not look like pods of the cluster, which Services and Patroni select by label
	labels := jobLabels(bgCluster)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bgCluster.Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit: ptr.To(retries),
			PodFailurePolicy: &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{
				Action: batchv1.PodFailurePolicyActionFailJob,
				OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
					Operator: batchv1.PodFailurePolicyOnExitCodesOpIn, Values: []int32{dbjob.ExitPermanent},
				},
			}}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: ptr.To(false),
					EnableServiceLinks:           ptr.To(false),
					SecurityContext:              createPodSecurityContext(bgCluster),
					ImagePullSecrets:             imagePullSecrets(),
					InitContainers:               []corev1.Container{initContainer},
					Containers: []corev1.Container{{
						Name:            "database",
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"/app/controller"},
						Env:             env,
						VolumeMounts:    mounts,
						SecurityContext: createContainerSecurityContext(bgCluster),
					}},
					Volumes: volumes,
				},
			},
		},
	}, nil
}

// dbJobResult reads the result of the newest pod that has ended
func (r *BGDbOpsReconciler) dbJobResult(ctx context.Context, job *batchv1.Job) (*dbjob.Result, error) {
	message, err := terminationMessage(ctx, r.Client, job)
	if err != nil || message == "" {
		return nil, err
	}
	result := &dbjob.Result{}
	if json.Unmarshal([]byte(message), result) != nil {
		result.Message = message
	}
	return result, nil
}

func terminationMessage(ctx context.Context, c client.Client, job *batchv1.Job) (string, error) {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return "", err
	}
	sort.Slice(pods.Items, func(i, j int) bool {
		return pods.Items[j].CreationTimestamp.Before(&pods.Items[i].CreationTimestamp)
	})
	for _, pod := range pods.Items {
		for _, container := range pod.Status.ContainerStatuses {
			if container.State.Terminated != nil && container.State.Terminated.Message != "" {
				return container.State.Terminated.Message, nil
			}
		}
	}
	return "", nil
}
