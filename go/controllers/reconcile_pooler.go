package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"reflect"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// poolerLabel holds the name of the BGCluster on its pooler pods. They must not have
	// bgClusterNameLabel, which marks database instances.
	poolerLabel = "bgcluster.bestgres.io/pooler"
	// poolerConfigAnnotation replaces the pods when their configuration changes
	poolerConfigAnnotation = "bgcluster.bestgres.io/pooler-config"
	// poolerGracePeriodSeconds is how long running transactions get to finish
	poolerGracePeriodSeconds int64 = 60
)

func poolerLabels(bgCluster *bestgresv1.BGCluster) map[string]string {
	return map[string]string{poolerLabel: bgCluster.Name}
}

func (r *BGClusterReconciler) reconcilePooler(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	name := metav1.ObjectMeta{Name: pgbouncer.Name(bgCluster.Name), Namespace: bgCluster.Namespace}
	secret := &corev1.Secret{ObjectMeta: name}
	deployment := &appsv1.Deployment{ObjectMeta: name}
	service := &corev1.Service{ObjectMeta: name}

	if bgCluster.Spec.Pooler == nil {
		return r.deleteOwned(ctx, bgCluster, service, deployment, secret)
	}

	image := bgCluster.Spec.Pooler.Image
	if image == "" {
		var err error
		if image, err = databaseImage(bgCluster); err != nil {
			return err
		}
	}
	credentials := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: credentialsSecretName(bgCluster), Namespace: bgCluster.Namespace}, credentials); err != nil {
		return fmt.Errorf("reading the credentials: %w", err)
	}
	config := pgbouncer.Config(bgCluster.Spec.Pooler, fmt.Sprintf("%s.%s.svc", bgCluster.Name, bgCluster.Namespace), bgCluster.Spec.Authentication != nil)
	users := pgbouncer.Users(string(credentials.Data[poolerPasswordKey]))
	hash := sha256.Sum256([]byte(config + users))

	if err := r.Get(ctx, client.ObjectKeyFromObject(secret), secret); client.IgnoreNotFound(err) != nil {
		return err
	}
	data, err := r.poolerAuthentication(ctx, bgCluster, secret.Data)
	if err != nil {
		return err
	}
	if err := r.apply(ctx, bgCluster, secret, func() {
		secret.Labels = poolerLabels(bgCluster)
		secret.Data = map[string][]byte{pgbouncer.ConfigKey: []byte(config), pgbouncer.UsersKey: []byte(users)}
		maps.Copy(secret.Data, data)
	}); err != nil {
		return err
	}
	if err := r.apply(ctx, bgCluster, service, func() {
		service.Labels = poolerLabels(bgCluster)
		service.Spec.Selector = poolerLabels(bgCluster)
		service.Spec.Ports = []corev1.ServicePort{{Name: "postgres", Port: pgbouncer.Port, TargetPort: intstr.FromInt32(pgbouncer.Port), Protocol: corev1.ProtocolTCP}}
	}); err != nil {
		return err
	}
	return r.apply(ctx, bgCluster, deployment, func() {
		deployment.Labels = poolerLabels(bgCluster)
		deployment.Spec.Replicas = ptr.To(bgCluster.Spec.Pooler.Instances)
		deployment.Spec.Selector = &metav1.LabelSelector{MatchLabels: poolerLabels(bgCluster)}
		// New pods first, so that there is always one to connect to
		deployment.Spec.Strategy = appsv1.DeploymentStrategy{
			Type:          appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxUnavailable: ptr.To(intstr.FromInt32(0)), MaxSurge: ptr.To(intstr.FromInt32(1))},
		}
		deployment.Spec.Template = poolerPodTemplate(bgCluster, image, hex.EncodeToString(hash[:]))
	})
}

// poolerPodTemplate spells out the defaults of the API server too, so that a reconciliation without
// changes does not cause an update.
func poolerPodTemplate(bgCluster *bestgresv1.BGCluster, image, configHash string) corev1.PodTemplateSpec {
	securityContext := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	container := func(name, image, mode string) corev1.Container {
		return corev1.Container{
			Name: name, Image: image, ImagePullPolicy: corev1.PullIfNotPresent, SecurityContext: securityContext,
			Env:                    []corev1.EnvVar{{Name: "MODE", Value: mode}},
			VolumeMounts:           []corev1.VolumeMount{{Name: "controller", MountPath: "/app"}},
			TerminationMessagePath: corev1.TerminationMessagePathDefault, TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		}
	}

	pgbouncerContainer := container("pgbouncer", image, "pooler")
	pgbouncerContainer.Command = []string{"/app/controller"}
	pgbouncerContainer.Env = append(pgbouncerContainer.Env, corev1.EnvVar{Name: pgbouncer.ClusterVariable, Value: bgCluster.Name})
	pgbouncerContainer.Ports = []corev1.ContainerPort{
		{Name: "postgres", ContainerPort: pgbouncer.Port, Protocol: corev1.ProtocolTCP},
		{Name: "metrics", ContainerPort: topology.MetricsPort, Protocol: corev1.ProtocolTCP},
	}
	pgbouncerContainer.VolumeMounts = append(pgbouncerContainer.VolumeMounts,
		corev1.VolumeMount{Name: "config", MountPath: pgbouncer.ConfigDir, ReadOnly: true},
		corev1.VolumeMount{Name: "run", MountPath: pgbouncer.RunDir})
	pgbouncerContainer.ReadinessProbe = &corev1.Probe{
		ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(pgbouncer.Port)}},
		PeriodSeconds: 5, TimeoutSeconds: 1, SuccessThreshold: 1, FailureThreshold: 3,
	}

	// On the same nodes as the database. Spreading is never required, because an update needs a spare node then.
	scheduling := bestgresv1.SchedulingSpec{SpreadOver: corev1.LabelHostname}
	if spec := bgCluster.Spec.Scheduling; spec != nil {
		scheduling.NodeSelector, scheduling.Tolerations = spec.NodeSelector, spec.Tolerations
		if spec.SpreadOver != "" {
			scheduling.SpreadOver = spec.SpreadOver
		}
	}

	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      poolerLabels(bgCluster),
			Annotations: map[string]string{poolerConfigAnnotation: configHash},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:    corev1.RestartPolicyAlways,
			ImagePullSecrets: imagePullSecrets(),
			DNSPolicy:        corev1.DNSClusterFirst,
			SchedulerName:    corev1.DefaultSchedulerName,
			// It never talks to Kubernetes
			AutomountServiceAccountToken:  ptr.To(false),
			TerminationGracePeriodSeconds: ptr.To(poolerGracePeriodSeconds),
			// Not as root with any image, because PgBouncer refuses that
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot:   ptr.To(true),
				RunAsUser:      ptr.To(postgresUID),
				RunAsGroup:     ptr.To(postgresUID),
				FSGroup:        ptr.To(postgresUID),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			NodeSelector: scheduling.NodeSelector,
			Tolerations:  scheduling.Tolerations,
			Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 100,
					PodAffinityTerm: corev1.PodAffinityTerm{
						LabelSelector: &metav1.LabelSelector{MatchLabels: poolerLabels(bgCluster)},
						TopologyKey:   scheduling.SpreadOver,
					},
				}},
			}},
			InitContainers: []corev1.Container{container("init", getOperatorImage(), "init")},
			Containers:     []corev1.Container{pgbouncerContainer},
			Volumes: []corev1.Volume{
				{Name: "controller", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "run", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
				{Name: "config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: pgbouncer.Name(bgCluster.Name), DefaultMode: ptr.To[int32](0440),
				}}},
			},
		},
	}
}

// apply creates an object of the cluster, or updates it if change makes a difference
func (r *BGClusterReconciler) apply(ctx context.Context, bgCluster *bestgresv1.BGCluster, object client.Object, change func()) error {
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, object, func() error {
		if object.GetUID() != "" && !metav1.IsControlledBy(object, bgCluster) {
			return fmt.Errorf("%s already exists and does not belong to this cluster", object.GetName())
		}
		change()
		return ctrl.SetControllerReference(bgCluster, object, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("%s: %w", kindOf(object), err)
	}
	if result != controllerutil.OperationResultNone {
		ctrl.LoggerFrom(ctx).Info("Applied "+kindOf(object), "Name", object.GetName(), "Result", result)
	}
	return nil
}

// deleteOwned deletes the objects that exist and belong to the cluster
func (r *BGClusterReconciler) deleteOwned(ctx context.Context, bgCluster *bestgresv1.BGCluster, objects ...client.Object) error {
	for _, object := range objects {
		if err := r.Get(ctx, client.ObjectKeyFromObject(object), object); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			continue
		}
		if !metav1.IsControlledBy(object, bgCluster) {
			continue
		}
		if err := r.Delete(ctx, object); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func kindOf(object client.Object) string { return reflect.TypeOf(object).Elem().Name() }
