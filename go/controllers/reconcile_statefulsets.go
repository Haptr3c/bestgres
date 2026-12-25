package controllers

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// terminationGracePeriodSeconds gives Postgres time for a clean shutdown and handover
const terminationGracePeriodSeconds int64 = 300

// postgresUID is the user and group of the postgres account in the Bestgres image
const postgresUID int64 = 999

func (r *BGClusterReconciler) reconcileStatefulSet(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	log := ctrl.LoggerFrom(ctx)
	image, err := runningImage(bgCluster)
	if err != nil {
		return err
	}
	sts := r.createStatefulSetObject(bgCluster, image)

	if err := ctrl.SetControllerReference(bgCluster, sts, r.Scheme); err != nil {
		return err
	}

	foundSts := &appsv1.StatefulSet{}
	err = r.Get(ctx, types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, foundSts)
	if err != nil {
		if errors.IsNotFound(err) {
			return r.createStatefulSet(ctx, sts)
		}
		log.Error(err, "Failed to get StatefulSet")
		return err
	}

	if foundSts.DeletionTimestamp != nil {
		// reconcileVolumes replaces it, or somebody deleted it. An update would remove the finalizer with
		// which Kubernetes first detaches the pods, and Kubernetes would then delete them instead.
		return nil
	}

	if err := r.updateStatefulSet(ctx, sts, foundSts); err != nil {
		return err
	}

	// Check if all pods are initialized and update BGCluster annotation
	return r.reconcileBGClusterInitialization(ctx, bgCluster, foundSts)
}

// reconcileBGClusterInitialization reconciles the initialization state of a BGCluster
func (r *BGClusterReconciler) reconcileBGClusterInitialization(ctx context.Context, bgCluster *bestgresv1.BGCluster, sts *appsv1.StatefulSet) error {
	log := ctrl.LoggerFrom(ctx)

	// List all pods belonging to this StatefulSet
	podList := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(sts.Namespace),
		client.MatchingLabels(sts.Spec.Selector.MatchLabels),
	}
	if err := r.List(ctx, podList, listOpts...); err != nil {
		log.Error(err, "Failed to list pods", "StatefulSet.Namespace", sts.Namespace, "StatefulSet.Labels", sts.Spec.Selector.MatchLabels)
		return fmt.Errorf("failed to list pods: %w", err)
	}

	desiredReplicas := int(*sts.Spec.Replicas)
	initializedPods := 0

	for _, pod := range podList.Items {
		if pod.Annotations[initializedAnnotation] == "true" {
			initializedPods++
		}
	}

	allInitialized := initializedPods == desiredReplicas && initializedPods == len(podList.Items)

	// Update BGCluster annotation if all pods are initialized and the count matches desired replicas
	if allInitialized {
		if bgCluster.Annotations == nil {
			bgCluster.Annotations = make(map[string]string)
		}
		if bgCluster.Annotations[initializedAnnotation] != "true" {
			bgCluster.Annotations[initializedAnnotation] = "true"
			if err := r.Update(ctx, bgCluster); err != nil {
				log.Error(err, "Failed to update BGCluster annotation", "BGCluster.Name", bgCluster.Name)
				return fmt.Errorf("failed to update BGCluster annotation: %w", err)
			}
			log.Info("Updated BGCluster with all-pods-initialized annotation", "BGCluster.Name", bgCluster.Name)
		}
	// if not all pods are initalized, no-op
	}

	return nil
}

func (r *BGClusterReconciler) createStatefulSetObject(bgCluster *bestgresv1.BGCluster, image string) *appsv1.StatefulSet {
	labels := r.getLabelsAndAnnotations(bgCluster)
	replicas := wantedInstances(bgCluster)
	template := r.createPodTemplateSpec(bgCluster, image)
	annotations := maps.Clone(labels)
	// Tells a StatefulSet that already follows the current spec from one that is still to be updated
	annotations[topology.ClusterGenerationAnnotation] = strconv.FormatInt(bgCluster.Generation, 10)
	if restartedAt := bgCluster.Annotations[restartedAtAnnotation]; restartedAt != "" {
		annotations[restartedAtAnnotation] = restartedAt
		template.Annotations[restartedAtAnnotation] = restartedAt
	}

	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        bgCluster.Name,
			Namespace:   bgCluster.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: appsv1.StatefulSetSpec{
			MinReadySeconds: 10,
			// See reconcileRollout
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{Type: appsv1.OnDeleteStatefulSetStrategyType},
			Replicas:    &replicas,
			ServiceName: bgCluster.Name,
			Selector: &metav1.LabelSelector{
				MatchLabels: labelsForBGCluster(bgCluster),
			},
			Template:             template,
			VolumeClaimTemplates: r.createVolumeClaimTemplates(bgCluster),
		},
	}
}

func (r *BGClusterReconciler) createPodTemplateSpec(bgCluster *bestgresv1.BGCluster, image string) corev1.PodTemplateSpec {
	labels := r.getLabelsAndAnnotations(bgCluster)
	annotations := maps.Clone(labels)
	if hash := parametersHash(bgCluster); hash != "" {
		annotations[parametersHashAnnotation] = hash
	}

	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			ServiceAccountName:            bgCluster.Name,
			ImagePullSecrets:              imagePullSecrets(),
			TerminationGracePeriodSeconds: ptr.To(terminationGracePeriodSeconds),
			SecurityContext:               createPodSecurityContext(bgCluster),
			Containers:                    []corev1.Container{r.createMainContainer(bgCluster, image)},
			InitContainers:                []corev1.Container{r.createInitContainer(bgCluster)},
			Volumes:                       slices.Concat(createScratchVolumes(bgCluster), backupVolumes(bgCluster), extensionVolumes(bgCluster)),
		},
	}
	addScheduling(&template.Spec, bgCluster)
	return template
}

func (r *BGClusterReconciler) createMainContainer(bgCluster *bestgresv1.BGCluster, image string) corev1.Container {
	return corev1.Container{
		Name:            bgCluster.Name,
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Ports:           r.createContainerPorts(),
		Command:         []string{"/app/controller"},
		VolumeMounts:    slices.Concat(r.createVolumeMounts(bgCluster), backupVolumeMounts(bgCluster), extensionVolumeMounts(bgCluster)),
		Env:             append(r.createEnvironmentVariables(bgCluster), extensionEnv(bgCluster)...),
		// Patroni reports ready for a running primary and for a replica that is streaming
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/readiness", Port: intstr.FromInt32(8008)},
			},
			PeriodSeconds:    5,
			TimeoutSeconds:   3,
			FailureThreshold: 3,
		},
		Resources:       podResources(bgCluster),
		SecurityContext: createContainerSecurityContext(bgCluster),
	}
}

// createPodSecurityContext runs the pod as the postgres user of the Bestgres image, unless the
// image has to start as root. Such an image keeps its own user: with runAsUser on the pod, Kubernetes
// would make the service account token unreadable for processes that drop root later, like Patroni in Spilo.
func createPodSecurityContext(bgCluster *bestgresv1.BGCluster) *corev1.PodSecurityContext {
	if bgCluster.Spec.Image.RunAsRoot {
		return nil
	}
	return &corev1.PodSecurityContext{
		RunAsNonRoot:        ptr.To(true),
		RunAsUser:           ptr.To(postgresUID),
		RunAsGroup:          ptr.To(postgresUID),
		FSGroup:             ptr.To(postgresUID),
		FSGroupChangePolicy: ptr.To(corev1.FSGroupChangeOnRootMismatch),
		SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func createContainerSecurityContext(bgCluster *bestgresv1.BGCluster) *corev1.SecurityContext {
	if bgCluster.Spec.Image.RunAsRoot {
		return nil
	}
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// createScratchVolumes returns the writable directories that Postgres needs next to its data.
func createScratchVolumes(bgCluster *bestgresv1.BGCluster) []corev1.Volume {
	memory := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}
	// Parallel queries need more shared memory than the 64 MiB a container gets by default.
	volumes := []corev1.Volume{{Name: "dshm", VolumeSource: memory}}
	if !bgCluster.Spec.Image.RunAsRoot {
		volumes = append(volumes,
			corev1.Volume{Name: "run", VolumeSource: memory},
			corev1.Volume{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		)
	}
	return volumes
}

func (r *BGClusterReconciler) createInitContainer(bgCluster *bestgresv1.BGCluster) corev1.Container {
	securityContext := createContainerSecurityContext(bgCluster)
	if bgCluster.Spec.Image.RunAsRoot {
		// The operator image is unprivileged, but has to write to a volume that belongs to root
		securityContext = &corev1.SecurityContext{RunAsUser: ptr.To[int64](0)}
	}
	return corev1.Container{
		Name:            bgCluster.Name + "-init",
		Image:           getOperatorImage(),
		ImagePullPolicy: corev1.PullIfNotPresent,
		// Ports:           []corev1.ContainerPort{{ContainerPort: 8008, Protocol: corev1.ProtocolTCP}},
		VolumeMounts:    []corev1.VolumeMount{{Name: "controller", MountPath: "/app"}},
		Env:             []corev1.EnvVar{{Name: "MODE", Value: "init"}},
		// The same as for the main container, or the pod could not get the Guaranteed class
		Resources:       podResources(bgCluster),
		SecurityContext: securityContext,
	}
}

func (r *BGClusterReconciler) createContainerPorts() []corev1.ContainerPort {
	return []corev1.ContainerPort{
		{Name: "patroni", ContainerPort: 8008, Protocol: corev1.ProtocolTCP},
		{Name: "postgres", ContainerPort: 5432, Protocol: corev1.ProtocolTCP},
		{Name: "metrics", ContainerPort: topology.MetricsPort, Protocol: corev1.ProtocolTCP},
	}
}

func (r *BGClusterReconciler) createVolumeMounts(bgCluster *bestgresv1.BGCluster) []corev1.VolumeMount {
	mounts := []corev1.VolumeMount{
		{Name: dataVolume, MountPath: "/home/postgres/pgdata"},
		{Name: "controller", MountPath: "/app"},
		{Name: "dshm", MountPath: "/dev/shm"},
	}
	if !bgCluster.Spec.Image.RunAsRoot {
		mounts = append(mounts,
			corev1.VolumeMount{Name: "run", MountPath: "/run/postgresql"},
			corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"},
		)
	}
	return mounts
}

func (r *BGClusterReconciler) createEnvironmentVariables(bgCluster *bestgresv1.BGCluster) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "MODE", Value: "controller"},
		{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		{Name: "POD_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.podIP"}}},
		{Name: "POD_NAMESPACE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
		{Name: "SCOPE", Value: patroniScope(bgCluster)},
		{Name: "DCS_ENABLE_KUBERNETES_API", Value: "true"},
		// TODO see if this works or remove
		// {Name: "PATRONI_KUBERNETES_LABELS", Value: "{application: bestgres, cluster-name: " + bgCluster.Name + "}"},
		// {Name: "KUBERNETES_LABELS", Value: "{application: bestgres, cluster-name: " + bgCluster.Name + "}"},
		{Name: "PATRONI_KUBERNETES_USE_ENDPOINTS", Value: "false"},
		{Name: "PATRONI_LOG_LEVEL", Value: bgCluster.Spec.PatroniLogLevel},
		// TODO Test and then set this
		// {Name: "PATRONI_KUBERNETES_BYPASS_API_SERVICE", Value: "false"},
		{Name: "BGMON_LISTEN_IP", Value: "*"},
		{Name: "KUBERNETES_USE_CONFIGMAPS", Value: "true"},
		{Name: "KUBERNETES_SCOPE_LABEL", Value: "cluster-name"},
		{Name: "KUBERNETES_ROLE_LABEL", Value: roleLabel},
		{Name: "KUBERNETES_LEADER_LABEL_VALUE", Value: primaryRole},
		{Name: "KUBERNETES_STANDBY_LEADER_LABEL_VALUE", Value: primaryRole},
		{Name: "PGUSER_ADMIN", Value: "admin"},
		{Name: "PGPASSWORD_SUPERUSER", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: credentialsSecretName(bgCluster)}, Key: "superuser-password"}}},
		{Name: "PGPASSWORD_STANDBY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: credentialsSecretName(bgCluster)}, Key: "replication-password"}}},
		{Name: "PGPASSWORD_ADMIN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: credentialsSecretName(bgCluster)}, Key: "admin-password"}}},
		{Name: "PGPASSWORD_POOLER", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: credentialsSecretName(bgCluster)}, Key: poolerPasswordKey}}},
		{Name: "PGROOT", Value: "/home/postgres/pgdata/pgroot"},
		{Name: "SPILO_CONFIGURATION", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: bgCluster.Name + "-postgres-config"}, Key: "postgres.yaml"}}},
	}
}

func (r *BGClusterReconciler) createVolumeClaimTemplates(bgCluster *bestgresv1.BGCluster) []corev1.PersistentVolumeClaim {
	// An empty name would turn dynamic provisioning off, no name selects the default class
	var storageClass *string
	if name := bgCluster.Spec.VolumeSpec.StorageClass; name != "" {
		storageClass = &name
	}
	return []corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{Name: dataVolume},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse(bgCluster.Spec.VolumeSpec.PersistentVolumeSize),
					},
				},
				StorageClassName: storageClass,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "controller"},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("100Mi"),
					},
				},
				StorageClassName: storageClass,
			},
		},
	}
}

func (r *BGClusterReconciler) getLabelsAndAnnotations(bgCluster *bestgresv1.BGCluster) map[string]string {
	labels := map[string]string{
		"application":  "spilo",
		"cluster-name": patroniScope(bgCluster),
	}
	if group, sharded := citusGroup(bgCluster); sharded {
		labels[topology.GroupLabel] = strconv.Itoa(group)
	}
	for key, value := range labelsForBGCluster(bgCluster) {
		labels[key] = value
	}

	if bgCluster.Labels["bgcluster.bestgres.io/part-of"] != "" {
		labels["bgcluster.bestgres.io/part-of"] = bgCluster.Labels["bgcluster.bestgres.io/part-of"]
	}

	if bgCluster.Labels["bgcluster.bestgres.io/role"] != "" {
		labels["bgcluster.bestgres.io/role"] = bgCluster.Labels["bgcluster.bestgres.io/role"]
	}

	return labels
}

func (r *BGClusterReconciler) createStatefulSet(ctx context.Context, sts *appsv1.StatefulSet) error {
	log := ctrl.LoggerFrom(ctx)
	log.Info("Creating a new StatefulSet", "StatefulSet.Namespace", sts.Namespace, "StatefulSet.Name", sts.Name)
	return r.Create(ctx, sts)
}

func (r *BGClusterReconciler) updateStatefulSet(ctx context.Context, sts, foundSts *appsv1.StatefulSet) error {
	// log := ctrl.LoggerFrom(ctx)
	// log.Info("Updating existing StatefulSet", "StatefulSet.Namespace", foundSts.Namespace, "StatefulSet.Name", foundSts.Name)
	sts.ResourceVersion = foundSts.ResourceVersion
	// The selector is immutable, so StatefulSets created by older versions keep theirs
	sts.Spec.Selector = foundSts.Spec.Selector
	// Also immutable, see reconcileVolumes
	sts.Spec.VolumeClaimTemplates = foundSts.Spec.VolumeClaimTemplates
	return r.Update(ctx, sts)
}