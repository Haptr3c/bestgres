package controllers

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/audit"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// maxStatusMessage keeps messages of other components, which can be very long, readable
const maxStatusMessage = 512

// clusterState is everything the status of a BGCluster is computed from
type clusterState struct {
	pods []corev1.Pod
	// poolers are the PgBouncer pods
	poolers []corev1.Pod
	// claims are the volume claims of the cluster. Only needed when a pod cannot be scheduled.
	claims []corev1.PersistentVolumeClaim
	// problem is why the operator cannot apply the specification
	problem error
	// volumeProblem is why the volumes cannot get the size in the specification
	volumeProblem string
	rollout       rolloutStep
	tls           tlsState
	// credentialsProblem is why passwords from outside do not arrive
	credentialsProblem string
	// budgetHeld means that no instance may be evicted, and that this can change without an event
	budgetHeld bool
	// upgrade is what a change of the database image is doing
	upgrade string
	// users is the state of spec.users
	users []bestgresv1.UserStatus
	// next is when a password has to change, or when to look again at something the pods do
	next time.Duration
}

// updateStatus adds the pods to the state of the cluster, and reports it
func (r *BGClusterReconciler) updateStatus(ctx context.Context, bgCluster *bestgresv1.BGCluster, state clusterState) error {
	pods := &corev1.PodList{}
	selector := []client.ListOption{client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))}
	if err := r.List(ctx, pods, selector...); err != nil {
		return fmt.Errorf("listing the pods: %w", err)
	}
	// The order of a list from the cache is random, and would change the status for no reason
	sort.Slice(pods.Items, func(i, j int) bool { return pods.Items[i].Name < pods.Items[j].Name })
	state.pods = pods.Items
	for i := range pods.Items {
		if unschedulableReason(&pods.Items[i]) == "" {
			continue
		}
		claims := &corev1.PersistentVolumeClaimList{}
		if err := r.List(ctx, claims, selector...); err != nil {
			return fmt.Errorf("listing the volume claims: %w", err)
		}
		state.claims = claims.Items
		break
	}

	if bgCluster.Spec.Pooler != nil {
		poolers := &corev1.PodList{}
		if err := r.List(ctx, poolers, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(poolerLabels(bgCluster))); err != nil {
			return fmt.Errorf("listing the pooler pods: %w", err)
		}
		state.poolers = poolers.Items
	}

	before := bgCluster.DeepCopy()
	computeClusterStatus(bgCluster, state)
	if reflect.DeepEqual(before.Status, bgCluster.Status) {
		return nil
	}
	// A patch, because others write the state of backups and extensions
	if err := r.Status().Patch(ctx, bgCluster, client.MergeFrom(before)); err != nil {
		return client.IgnoreNotFound(err)
	}
	r.recordChanges(bgCluster, &before.Status)
	return nil
}

// computeClusterStatus fills in the status of the BGCluster, except for the backup and the extensions
func computeClusterStatus(bgCluster *bestgresv1.BGCluster, state clusterState) {
	status := &bgCluster.Status
	wanted := int(wantedInstances(bgCluster))
	initialized := bgCluster.Annotations[initializedAnnotation] == "true"

	ready, bootstrapError, loginError := 0, "", ""
	audited, auditProblem := 0, ""
	status.Primary = ""
	problems := []string{}
	for i := range state.pods {
		pod := &state.pods[i]
		if message := pod.Annotations[topology.BootstrapErrorAnnotation]; message != "" {
			bootstrapError = message
		}
		if message := pod.Annotations[topology.LoginErrorAnnotation]; message != "" && loginError == "" {
			loginError = "single sign-on on " + pod.Name + ": " + message
		}
		switch state := pod.Annotations[topology.AuditAnnotation]; state {
		case audit.Active:
			audited++
		case "":
		default:
			auditProblem = pod.Name + ": " + state
		}
		if !isPodReady(pod) {
			problems = append(problems, podProblem(pod, state.claims))
			continue
		}
		ready++
		if pod.Labels[roleLabel] == primaryRole {
			status.Primary = pod.Name
		}
	}
	if missing := wanted - len(state.pods); missing > 0 {
		problems = append(problems, fmt.Sprintf("%d of %d pods not created yet", missing, wanted))
	}

	readyPoolers, poolerProblem := 0, ""
	for i := range state.poolers {
		if isPodReady(&state.poolers[i]) {
			readyPoolers++
		} else if state.poolers[i].DeletionTimestamp == nil {
			poolerProblem = ": " + podProblem(&state.poolers[i], nil)
		}
	}
	// A rolling update can have more pods than wanted
	poolersMissing := bgCluster.Spec.Pooler != nil && readyPoolers < int(bgCluster.Spec.Pooler.Instances)
	if poolersMissing {
		problems = append(problems, fmt.Sprintf("%d of %d connection poolers are ready%s", readyPoolers, bgCluster.Spec.Pooler.Instances, poolerProblem))
	}

	message := strings.Join(problems, "; ")
	switch {
	case state.problem != nil:
		status.Phase = bestgresv1.ClusterError
		message = state.problem.Error()
	case majorUpgradeRunning(bgCluster):
		status.Phase = bestgresv1.ClusterUpgrading
		if message == "" || wanted == 0 {
			message = state.upgrade
		} else {
			message = state.upgrade + "; " + message
		}
	case wanted == 0:
		status.Phase = bestgresv1.ClusterStopped
		if message == "" {
			message = "spec.instances is 0"
		}
	case status.Primary != "" && initialized && state.rollout.updating != "":
		status.Phase = bestgresv1.ClusterUpdating
		if message == "" {
			message = state.rollout.message
		} else {
			message = state.rollout.updating + "; " + message
		}
	case status.Primary != "" && initialized && ready >= wanted && !poolersMissing:
		status.Phase = bestgresv1.ClusterReady
	case !initialized:
		status.Phase = bestgresv1.ClusterCreating
		if message == "" {
			message = "waiting for the instances to finish their setup"
		}
		if bgCluster.Spec.Restore != nil {
			message = "restoring from a backup: " + message
		}
	case status.Primary != "":
		status.Phase = bestgresv1.ClusterDegraded
	default:
		status.Phase = bestgresv1.ClusterUnavailable
		if message == "" {
			message = "no instance is the primary"
		}
	}

	if upgrade := status.Upgrade; message == "" {
		message = state.upgrade
	} else if upgrade != nil && upgrade.Phase == bestgresv1.UpgradeFailed && state.upgrade != "" {
		message += "; " + state.upgrade
	}
	if state.volumeProblem != "" && (message == "" || status.Phase == bestgresv1.ClusterUpdating) {
		message = state.volumeProblem
	}

	if message == "" {
		message = state.credentialsProblem
	}
	if state.tls.problem != "" && state.problem == nil {
		// The pods are not there yet because of it, or keep their old certificate until it expires
		if message == "" || state.tls.missing {
			message = state.tls.problem
		} else {
			message += "; " + state.tls.problem
		}
	}

	status.Nodes = getPodNames(state.pods)
	status.ReadyInstances = int32(ready)
	status.ReadyPoolers = int32(readyPoolers)
	status.ObservedGeneration = bgCluster.Generation

	setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionReady,
		status.Phase == bestgresv1.ClusterReady, string(status.Phase), message)
	if bgCluster.Spec.Standby != nil && (status.Standby == nil || status.Standby.Phase != bestgresv1.StandbyPromoted) {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionAvailable, false, "Standby", "a standby is read-only until it is promoted")
	} else if status.Primary != "" {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionAvailable, true, "PrimaryReady", status.Primary+" accepts writes")
	} else {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionAvailable, false, "NoPrimary", "no instance accepts writes")
	}

	// The pod that ran the SQL may be gone, so a failure that was seen before stays
	bootstrapped := meta.FindStatusCondition(status.Conditions, bestgresv1.ConditionBootstrapped)
	if bootstrapError != "" {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionBootstrapped, false, "SQLFailed", bootstrapError)
	} else if bootstrapped == nil && initialized && len(bgCluster.Spec.BootstrapSQL) > 0 {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionBootstrapped, true, "SQLSucceeded", "")
	}
	bootstrapped = meta.FindStatusCondition(status.Conditions, bestgresv1.ConditionBootstrapped)
	if message == "" && bootstrapped != nil && bootstrapped.Status == metav1.ConditionFalse {
		message = "bootstrapSQL failed: " + bootstrapped.Message
	}
	if bgCluster.Spec.Audit == nil {
		meta.RemoveStatusCondition(&status.Conditions, bestgresv1.ConditionAudited)
	} else if auditProblem != "" {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionAudited, false, "NotRecording", auditProblem)
		if message == "" {
			message = "audit logging does not work on " + auditProblem
		}
	} else if audited < max(len(state.pods), wanted) || state.rollout.updating != "" {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionAudited, false, "Starting", "not all instances record yet")
	} else {
		setCondition(&status.Conditions, bgCluster.Generation, bestgresv1.ConditionAudited, true, "Recording", "")
	}
	for _, extension := range status.Extensions {
		if !extension.Ready && message == "" {
			message = "extension " + extension.Name + ": " + extension.Message
		}
	}
	if message == "" {
		message = loginError
	}
	if state.problem == nil {
		status.Users = state.users
	}
	if message == "" && initialized {
		message = userProblem(status.Users)
	}
	status.Message = shorten(message)
}

// userProblem returns why a user cannot log in yet
func userProblem(users []bestgresv1.UserStatus) string {
	for _, user := range users {
		if !user.Ready {
			return "user " + user.Name + ": " + user.Message
		}
	}
	return ""
}

func setCondition(conditions *[]metav1.Condition, generation int64, conditionType string, value bool, reason, message string) {
	status := metav1.ConditionFalse
	if value {
		status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type: conditionType, Status: status, Reason: reason, Message: shorten(message), ObservedGeneration: generation,
	})
}

func shorten(message string) string {
	message = strings.TrimSpace(message)
	if runes := []rune(message); len(runes) > maxStatusMessage {
		return string(runes[:maxStatusMessage-3]) + "..."
	}
	return message
}

// podProblem explains why a pod is not ready
func podProblem(pod *corev1.Pod, claims []corev1.PersistentVolumeClaim) string {
	if pod.DeletionTimestamp != nil {
		return pod.Name + " is stopping"
	}
	if reason := unschedulableReason(pod); reason != "" {
		for _, claim := range claims {
			// The claims of a StatefulSet end in the name of their pod
			if claim.Status.Phase == corev1.ClaimPending && strings.HasSuffix(claim.Name, "-"+pod.Name) && claim.Spec.StorageClassName != nil {
				reason += fmt.Sprintf(" (volume claim %s waits for storage class %q)", claim.Name, *claim.Spec.StorageClassName)
				break
			}
		}
		return fmt.Sprintf("%s cannot be scheduled: %s", pod.Name, reason)
	}
	for _, container := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
		waiting := container.State.Waiting
		if waiting == nil {
			continue
		}
		switch waiting.Reason {
		case "", "ContainerCreating", "PodInitializing":
		case "CrashLoopBackOff":
			return fmt.Sprintf("%s keeps stopping%s, see its log", pod.Name, exitReason(container.LastTerminationState.Terminated))
		case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "ErrImageNeverPull":
			return fmt.Sprintf("%s cannot pull image %s: %s", pod.Name, container.Image, waiting.Reason)
		default:
			return fmt.Sprintf("%s cannot start: %s: %s", pod.Name, waiting.Reason, waiting.Message)
		}
	}
	if pod.Labels[roleLabel] == "" {
		return pod.Name + " is starting"
	}
	if state := postgresState(pod); state != "" && state != "running" {
		return fmt.Sprintf("%s (%s) is not ready: PostgreSQL is %s", pod.Name, pod.Labels[roleLabel], state)
	}
	return fmt.Sprintf("%s (%s) is not ready", pod.Name, pod.Labels[roleLabel])
}

func exitReason(terminated *corev1.ContainerStateTerminated) string {
	if terminated == nil {
		return ""
	}
	if terminated.Reason == "OOMKilled" {
		return " because it runs out of memory"
	}
	return fmt.Sprintf(" with exit code %d", terminated.ExitCode)
}

func unschedulableReason(pod *corev1.Pod) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			// What follows is about preempting other pods
			message, _, _ := strings.Cut(condition.Message, " preemption:")
			if message = strings.TrimSpace(message); message == "" {
				return condition.Reason
			}
			return message
		}
	}
	return ""
}

// recordChanges writes Kubernetes events, which "kubectl describe" shows
func (r *BGClusterReconciler) recordChanges(bgCluster *bestgresv1.BGCluster, before *bestgresv1.BGClusterStatus) {
	now := &bgCluster.Status
	if now.Phase != before.Phase {
		recordPhase(r.Recorder, bgCluster, string(now.Phase), now.Message, now.Phase == bestgresv1.ClusterReady && now.Message == "" ||
			now.Phase == bestgresv1.ClusterCreating || now.Phase == bestgresv1.ClusterUpdating || now.Phase == bestgresv1.ClusterUpgrading || now.Phase == bestgresv1.ClusterStopped)
	}
	if r.Recorder != nil && now.Primary != "" && now.Primary != before.Primary {
		r.Recorder.Eventf(bgCluster, nil, corev1.EventTypeNormal, "PrimaryChanged", "Report", "%s is the primary", now.Primary)
	}
}

// recordPhase writes an event about a new phase. There is no recorder in tests.
func recordPhase(recorder events.EventRecorder, object client.Object, phase, message string, normal bool) {
	if recorder == nil {
		return
	}
	eventType := corev1.EventTypeWarning
	if normal {
		eventType = corev1.EventTypeNormal
	}
	if message == "" {
		message = "the cluster is " + strings.ToLower(phase)
	}
	recorder.Eventf(object, nil, eventType, phase, "Report", "%s", message)
}

// specProblem finds mistakes that the API server cannot
func specProblem(bgCluster *bestgresv1.BGCluster) error {
	size := bgCluster.Spec.VolumeSpec.PersistentVolumeSize
	if quantity, err := resource.ParseQuantity(size); err != nil || quantity.Sign() <= 0 {
		return fmt.Errorf("volumeSpec.persistentVolumeSize %q is not a valid size, use for example 10Gi", size)
	}
	if tls := bgCluster.Spec.TLS; tls != nil && (tls.IssuerRef != nil || tls.SecretName != "" || tls.Vault != nil) && !managesCertificates(bgCluster) {
		return fmt.Errorf("tls.issuerRef, tls.vault and tls.secretName do not work with an image that runs as root")
	}
	return nil
}

// isTransient recognizes errors that a retry solves, and that would only be noise in a status
func isTransient(err error) bool {
	return errors.IsConflict(err) || errors.IsAlreadyExists(err) || errors.IsServerTimeout(err) || errors.IsTooManyRequests(err)
}

// podStateChanged lets through the pod updates that matter for the status. Patroni updates other
// annotations of every pod all the time.
var podStateChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(*corev1.Pod)
		after, ok2 := e.ObjectNew.(*corev1.Pod)
		if !ok || !ok2 {
			return true
		}
		return before.Labels[roleLabel] != after.Labels[roleLabel] ||
			before.Annotations[initializedAnnotation] != after.Annotations[initializedAnnotation] ||
			before.Annotations[topology.AuditAnnotation] != after.Annotations[topology.AuditAnnotation] ||
			before.Annotations[topology.BootstrapErrorAnnotation] != after.Annotations[topology.BootstrapErrorAnnotation] ||
			before.Annotations[topology.LoginErrorAnnotation] != after.Annotations[topology.LoginErrorAnnotation] ||
			isPodReady(before) != isPodReady(after) ||
			podStarted(before) != podStarted(after) ||
			podProblem(before, nil) != podProblem(after, nil)
	},
}
