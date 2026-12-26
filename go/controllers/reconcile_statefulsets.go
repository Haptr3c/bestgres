package controllers

import (
	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
	"bestgres/topology"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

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
	if err := r.restartForPasswords(ctx, bgCluster, sts); err != nil {
		return err
	}

	if err := ctrl.SetControllerReference(bgCluster, sts, r.Scheme); err != nil {
		return err
	}

	foundSts := &appsv1.StatefulSet{}
	err = r.Get(ctx, types.NamespacedName{Name: sts.Name, Namespace: sts.Namespace}, foundSts)
	if err != nil {
		if errors.IsNotFound(err) {
			if sts.Spec.Replicas, err = r.nextReplicas(ctx, bgCluster, nil); err != nil {
				return err
			}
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

	if sts.Spec.Replicas, err = r.nextReplicas(ctx, bgCluster, foundSts); err != nil {
		return err
	}
	if *sts.Spec.Replicas < ptr.Deref(foundSts.Spec.Replicas, 1) {
		if _, err := r.holdDisruptionBudget(ctx, bgCluster); err != nil {
			return err
		}
	}
	if err := r.updateStatefulSet(ctx, sts, foundSts); err != nil {
		return err
	}

	// Check if all pods are initialized and update BGCluster annotation
	return r.reconcileBGClusterInitialization(ctx, bgCluster, foundSts)
}

// restartForPasswords replaces the pods after a rotation if they cannot change the passwords of a running
// Patroni. Our image can, but others like Spilo read them only when they start.
func (r *BGClusterReconciler) restartForPasswords(ctx context.Context, bgCluster *bestgresv1.BGCluster, sts *appsv1.StatefulSet) error {
	if !bgCluster.Spec.Image.RunAsRoot {
		return nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: credentialsSecretName(bgCluster), Namespace: bgCluster.Namespace}, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if rotatedAt := secret.Annotations[access.RotatedAtAnnotation]; rotatedAt != "" {
		sts.Spec.Template.Annotations[access.RotatedAtAnnotation] = rotatedAt
	}
	return nil
}

// nextReplicas is the number of pods on the way to the wanted one. The StatefulSet itself starts and stops
// all pods at once, because after all have stopped, the first one can depend on another one: only an
// instance with all confirmed writes may become the primary. Two things still need an order:
//
//   - Pods stop one after the other, the last one first. Otherwise the remaining ones could lack writes
//     that only the stopped ones have.
//   - The primary is not removed while others stay. One of those takes over first. After all have stopped,
//     that means to start more pods than wanted, up to the last primary. Another
//     instance that is not wanted can be elected, and hands over in its turn.
func (r *BGClusterReconciler) nextReplicas(ctx context.Context, bgCluster *bestgresv1.BGCluster, sts *appsv1.StatefulSet) (*int32, error) {
	pods := &corev1.PodList{}
	if err := r.uncached().List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return nil, err
	}
	existing, firstReady := int32(0), false // existing is one more than the highest number of a pod
	for i := range pods.Items {
		count := podCount(bgCluster, pods.Items[i].Name)
		existing = max(existing, count)
		firstReady = firstReady || count == 1 && isPodReady(&pods.Items[i])
	}
	wanted, current := wantedInstances(bgCluster), int32(0)
	if sts != nil {
		current = ptr.Deref(sts.Spec.Replicas, 1)
	}
	if wanted == 0 {
		if sts == nil {
			current = existing // It was replaced and left its pods
		}
		if existing > current {
			return ptr.To(current), nil
		}
		return ptr.To(max(0, current-1)), nil
	}

	primary, err := r.lastPrimary(ctx, bgCluster)
	if err != nil {
		return nil, err
	}
	needed := max(wanted, podCount(bgCluster, primary))
	if sts == nil {
		return ptr.To(max(needed, existing)), nil
	}
	switch {
	case current <= needed && needed > wanted:
		// The highest pod is the primary, or was it when all stopped
		behind, err := r.memberNotInSync(ctx, bgCluster, primary)
		if err != nil {
			return nil, err
		}
		leader, err := r.patroniObject(ctx, bgCluster, "-leader")
		if err != nil {
			return nil, err
		}
		if firstReady && behind == "" && leader.Annotations["leader"] == primary {
			ctrl.LoggerFrom(ctx).Info("Switching over before the primary is removed", "Leader", primary)
			if err := r.requestSwitchover(ctx, bgCluster, primary); err != nil {
				return nil, err
			}
		}
		return ptr.To(needed), nil
	case current <= needed:
		return ptr.To(needed), nil
	case existing > current:
		return ptr.To(current), nil // The last one is still stopping
	}
	return ptr.To(current - 1), nil
}

// podCount is how many pods the StatefulSet needs to have the one with this name, or 0 for other names
func podCount(bgCluster *bestgresv1.BGCluster, name string) int32 {
	number, err := strconv.ParseInt(strings.TrimPrefix(name, bgCluster.Name+"-"), 10, 32)
	if err != nil || number < 0 || !strings.HasPrefix(name, bgCluster.Name+"-") {
		return 0
	}
	return int32(number) + 1
}

// lastPrimary is the instance that surely has all confirmed writes. Patroni keeps it in the state of the
// synchronous replication, also after all instances have stopped. Without that it is the current primary.
func (r *BGClusterReconciler) lastPrimary(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	for _, suffix := range []string{"-sync", "-leader"} {
		state, err := r.patroniObject(ctx, bgCluster, suffix)
		if err != nil {
			return "", err
		}
		if name := state.Annotations["leader"]; name != "" {
			return name, nil
		}
	}
	return "", nil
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

	desiredReplicas := int(wantedInstances(bgCluster))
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
	template := r.createPodTemplateSpec(bgCluster, image)
	annotations := maps.Clone(labels)
	// Tells a StatefulSet that already follows the current spec from one that is still to be updated
	annotations[topology.ClusterGenerationAnnotation] = strconv.FormatInt(bgCluster.Generation, 10)
	if restartedAt := bgCluster.Annotations[restartedAtAnnotation]; restartedAt != "" {
		annotations[restartedAtAnnotation] = restartedAt
		template.Annotations[restartedAtAnnotation] = restartedAt
	}

	claims := r.createVolumeClaimTemplates(bgCluster)
	if isRestoreDrill(bgCluster) {
		for i := range claims {
			claims[i].Labels = map[string]string{bestgresv1.RestoreDrillLabel: bgCluster.Labels[bestgresv1.RestoreDrillLabel]}
		}
		for i := range template.Spec.Containers {
			// The drill reports why a restore failed. The controller in the pod writes that down if it knows it
			template.Spec.Containers[i].TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
		}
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
			// Start all pods at once. When they were all stopped, only the last primary may be allowed to take
			// the lead, and the pods before it do not become ready until it does.
			PodManagementPolicy: appsv1.ParallelPodManagement,
			// nextReplicas sets the number of replicas
			ServiceName:         bgCluster.Name,
			Selector: &metav1.LabelSelector{
				MatchLabels: labelsForBGCluster(bgCluster),
			},
			Template:             template,
			VolumeClaimTemplates: claims,
		},
	}
}

func (r *BGClusterReconciler) createPodTemplateSpec(bgCluster *bestgresv1.BGCluster, image string) corev1.PodTemplateSpec {
	labels := r.getLabelsAndAnnotations(bgCluster)
	annotations := maps.Clone(labels)
	if hash := parametersHash(bgCluster); hash != "" {
		annotations[parametersHashAnnotation] = hash
	}
	if bgCluster.Spec.TLS.PlaintextAllowed() {
		annotations[plaintextAnnotation] = "allowed"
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
			Volumes:                       slices.Concat(createScratchVolumes(bgCluster), []corev1.Volume{credentialsVolume(bgCluster)}, backupVolumes(bgCluster), extensionVolumes(bgCluster), authenticationVolumes(bgCluster)),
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
		VolumeMounts:    slices.Concat(r.createVolumeMounts(bgCluster), backupVolumeMounts(bgCluster), extensionVolumeMounts(bgCluster), authenticationVolumeMounts(bgCluster)),
		Env:             slices.Concat(r.createEnvironmentVariables(bgCluster), extensionEnv(bgCluster), auditEnv(bgCluster), authenticationEnv(bgCluster)),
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

// credentialsMount and credentialsVolume give a pod the passwords as files. Environment variables would show
// up wherever the environment of a process does, and could not change while the pod runs.
var credentialsMount = corev1.VolumeMount{Name: "credentials", MountPath: access.CredentialsDir, ReadOnly: true}

func credentialsVolume(bgCluster *bestgresv1.BGCluster, keys ...string) corev1.Volume {
	source := &corev1.SecretVolumeSource{SecretName: credentialsSecretName(bgCluster), DefaultMode: ptr.To[int32](0440)}
	for _, key := range keys {
		source.Items = append(source.Items, corev1.KeyToPath{Key: key, Path: key})
	}
	return corev1.Volume{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: source}}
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
	volumes = append(volumes, metricsVolume())
	if managesCertificates(bgCluster) {
		volumes = append(volumes, certificateVolume(bgCluster.Name))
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
		credentialsMount,
	}
	if !bgCluster.Spec.Image.RunAsRoot {
		mounts = append(mounts,
			corev1.VolumeMount{Name: "run", MountPath: "/run/postgresql"},
			corev1.VolumeMount{Name: "tmp", MountPath: "/tmp"},
		)
	}
	mounts = append(mounts, metricsVolumeMount)
	if managesCertificates(bgCluster) {
		mounts = append(mounts, certificateVolumeMount)
	}
	return mounts
}

func (r *BGClusterReconciler) createEnvironmentVariables(bgCluster *bestgresv1.BGCluster) []corev1.EnvVar {
	env := []corev1.EnvVar{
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
		{Name: access.CredentialsVariable, Value: credentialsSecretName(bgCluster)},
		{Name: access.RolesVariable, Value: rolesSecretName(credentialsSecretName(bgCluster))},
		{Name: "PGROOT", Value: "/home/postgres/pgdata/pgroot"},
		{Name: "SPILO_CONFIGURATION", ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: bgCluster.Name + "-postgres-config"}, Key: "postgres.yaml"}}},
	}
	if managesCertificates(bgCluster) {
		// Not in the ConfigMap, because pods from before an operator upgrade read that too, without the volume
		env = append(env,
			corev1.EnvVar{Name: "SSL_CERTIFICATE_FILE", Value: certs.CertificateFile},
			corev1.EnvVar{Name: "SSL_PRIVATE_KEY_FILE", Value: certs.PrivateKeyFile})
	}
	return env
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
	if isRestoreDrill(bgCluster) {
		labels[bestgresv1.RestoreDrillLabel] = bgCluster.Labels[bestgresv1.RestoreDrillLabel]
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
	sts.Spec.PodManagementPolicy = foundSts.Spec.PodManagementPolicy
	return r.Update(ctx, sts)
}