package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/extensions"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	dataDirectory = "/home/postgres/pgdata/pgroot/data"

	// upgradeJobRetries covers interruptions, such as a node that goes away. Every step can be repeated.
	upgradeJobRetries = 3
	// upgradeJobsKept is how long the logs of an upgrade stay
	upgradeJobsKept = 24 * time.Hour

	// notRequested is the reason why a new default image with another major version is not used
	notRequested = "spec.image.tag is not set"
)

// runningImage is the image of the pods. It follows spec.image only when the new image was checked,
// and after the database was converted if it has another major version.
func runningImage(bgCluster *bestgresv1.BGCluster) (string, error) {
	if bgCluster.Status.Image != "" {
		return bgCluster.Status.Image, nil
	}
	return databaseImage(bgCluster)
}

// wantedInstances is the number of pods, which goes down to none and up again during an upgrade
func wantedInstances(bgCluster *bestgresv1.BGCluster) int32 {
	if upgrade := bgCluster.Status.Upgrade; upgrade != nil {
		switch upgrade.Phase {
		case bestgresv1.UpgradeStopping, bestgresv1.UpgradeConverting, bestgresv1.UpgradeConverted,
			bestgresv1.UpgradeSwitching, bestgresv1.UpgradeRollingBack:
			return 0
		case bestgresv1.UpgradeStarting:
			return min(1, bgCluster.Spec.Instances)
		}
	}
	return bgCluster.Spec.Instances
}

// upgradeRunning tells whether other operations have to wait
func upgradeRunning(bgCluster *bestgresv1.BGCluster) bool {
	upgrade := bgCluster.Status.Upgrade
	return upgrade != nil && upgrade.Phase != bestgresv1.UpgradeCompleted && upgrade.Phase != bestgresv1.UpgradeFailed
}

// majorUpgradeRunning is false while the images are only being compared
func majorUpgradeRunning(bgCluster *bestgresv1.BGCluster) bool {
	return upgradeRunning(bgCluster) && bgCluster.Status.Upgrade.MajorVersion != 0
}

// reconcileUpgrade checks a new image before the pods get it. If it has a newer major version of
// PostgreSQL, it converts the database with pg_upgrade:
//
//	Checking     a Job compares the versions in both images
//	Preparing    the first instance becomes the primary, because its volume is the one that is converted
//	Stopping     all pods stop, one after the other, the primary last. Until here, the image can be set back,
//	             and the upgrade ends if another instance becomes the primary
//	Converting   a Job makes a converted copy that shares the table files. Until here, RollingBack is possible
//	Switching    a Job replaces the old database with the converted one
//	Starting     the first instance starts with the new image
//	Finishing    replicas are copied again, and a Job updates extensions and statistics
//
// The members of a sharded cluster do this together, see upgradeTogether.
//
// It changes and stores the status, and returns what it is doing.
func (r *BGClusterReconciler) reconcileUpgrade(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	before := bgCluster.Status.DeepCopy()
	message, err := r.nextUpgradeStep(ctx, bgCluster)
	if err != nil {
		return "", err
	}
	if upgrade := bgCluster.Status.Upgrade; upgrade != nil {
		upgrade.Message = message
	}
	if equality.Semantic.DeepEqual(before.Image, bgCluster.Status.Image) && equality.Semantic.DeepEqual(before.Upgrade, bgCluster.Status.Upgrade) {
		return message, nil
	}
	if upgrade := bgCluster.Status.Upgrade; upgrade != nil {
		ctrl.LoggerFrom(ctx).Info("Upgrade", "Phase", upgrade.Phase, "Message", upgrade.Message)
	}
	original := bgCluster.DeepCopy()
	original.Status = *before
	// The lock keeps a stale cache from repeating a step
	return message, r.Status().Patch(ctx, bgCluster, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

func (r *BGClusterReconciler) nextUpgradeStep(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	status := &bgCluster.Status
	wanted, err := databaseImage(bgCluster)
	if err != nil {
		return "", err
	}
	// Before the first start there is nothing to convert. Images that start as root, like Spilo, contain
	// several versions and decide themselves which one to run.
	if bgCluster.Annotations[initializedAnnotation] != "true" || bgCluster.Spec.Image.RunAsRoot {
		status.Image, status.Upgrade = wanted, nil
		return "", nil
	}
	if status.Image == "" {
		status.Image = wanted
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); client.IgnoreNotFound(err) != nil {
			return "", err
		} else if err == nil {
			status.Image = sts.Spec.Template.Spec.Containers[0].Image
		}
	}

	running, err := r.extensionsOfPods(ctx, bgCluster)
	if err != nil {
		return "", err
	}
	if message, waiting, err := r.upgradeTogether(ctx, bgCluster); err != nil || waiting {
		return message, err
	}
	upgrade := status.Upgrade
	if beforeConversion(bgCluster) && wanted != upgrade.Image {
		return endUpgrade(bgCluster, "the image was changed"), nil
	}
	if !upgradeRunning(bgCluster) || upgrade.Phase == bestgresv1.UpgradeChecking || upgrade.Phase == bestgresv1.UpgradeChecked {
		failed := upgrade != nil && upgrade.Phase == bestgresv1.UpgradeFailed
		switch {
		case wanted == status.Image:
			if failed || upgradeRunning(bgCluster) {
				status.Upgrade = nil // The change was taken back
				return "", nil
			}
			if upgrade != nil {
				return upgrade.Message, nil
			}
			return "", nil
		case failed && upgrade.Image == wanted && (upgrade.Failure != notRequested || bgCluster.Spec.Image.Tag == "") && equality.Semantic.DeepEqual(upgrade.Extensions, bgCluster.Spec.Extensions):
			return upgrade.Message, nil
		case upgrade == nil || upgrade.Image != wanted || !upgradeRunning(bgCluster) || !equality.Semantic.DeepEqual(upgrade.Extensions, bgCluster.Spec.Extensions):
			now := metav1.Now()
			upgrade = &bestgresv1.UpgradeStatus{Phase: bestgresv1.UpgradeChecking, Image: wanted, StartedAt: &now,
				Extensions: bgCluster.Spec.Extensions, RunningExtensions: running}
			status.Upgrade = upgrade
		}
	}

	switch upgrade.Phase {
	case bestgresv1.UpgradeChecking:
		return r.checkImage(ctx, bgCluster)
	case bestgresv1.UpgradeChecked:
		upgrade.Phase = bestgresv1.UpgradePreparing
		return "preparing the upgrade to PostgreSQL " + upgrade.ToVersion, nil
	case bestgresv1.UpgradePreparing:
		return r.prepareUpgrade(ctx, bgCluster)
	case bestgresv1.UpgradeQuiescing:
		return r.quiesce(ctx, bgCluster)
	case bestgresv1.UpgradeStopping:
		// The order matters: once all have stopped, the primary cannot change anymore
		waiting, err := r.waitForStop(ctx, bgCluster)
		if err != nil {
			return "", err
		}
		problem, position, err := r.leaderChanged(ctx, bgCluster)
		if err != nil {
			return "", err
		}
		if problem != "" {
			return endUpgrade(bgCluster, problem), nil
		}
		if waiting != "" {
			return waiting, nil
		}
		upgrade.LastPosition = position
		upgrade.Phase = bestgresv1.UpgradeConverting
		return "converting the database", nil
	case bestgresv1.UpgradeConverting:
		job, err := r.runUpgradeJob(ctx, bgCluster, dbjob.OpUpgradeLink)
		if err != nil || job.running {
			return "converting the database" + job.problem, err
		}
		if job.failed {
			upgrade.Phase = bestgresv1.UpgradeRollingBack
			upgrade.Failure = job.result.Message
			return "rolling back: " + upgrade.Failure, nil
		}
		config := &corev1.ConfigMap{}
		if err := r.Get(ctx, patroniConfigKey(bgCluster), config); client.IgnoreNotFound(err) != nil {
			return "", err
		}
		upgrade.FromSystemID = config.Annotations["initialize"]
		upgrade.SystemID = job.result.SystemID
		upgrade.Phase = nextPhase(bgCluster, bestgresv1.UpgradeConverted, bestgresv1.UpgradeSwitching)
		return "the database is converted", nil
	case bestgresv1.UpgradeConverted:
		upgrade.Phase = bestgresv1.UpgradeSwitching
		return "switching to the converted database", nil
	case bestgresv1.UpgradeRollingBack:
		job, err := r.runUpgradeJob(ctx, bgCluster, dbjob.OpUpgradeRollback)
		if err != nil || job.running {
			return "rolling back: " + upgrade.Failure + job.problem, err
		}
		if job.failed {
			return job.stuck("rolling back failed"), nil
		}
		upgrade.Phase = bestgresv1.UpgradeFailed
		return fmt.Sprintf("PostgreSQL %s keeps running, because the upgrade to %s failed: %s. To try again, set the image to %s and back",
			upgrade.FromVersion, upgrade.ToVersion, upgrade.Failure, status.Image), nil
	case bestgresv1.UpgradeSwitching:
		job, err := r.runUpgradeJob(ctx, bgCluster, dbjob.OpUpgradeCommit)
		if err != nil || job.running {
			return "switching to the converted database" + job.problem, err
		}
		if job.failed {
			return job.stuck("switching to the converted database failed"), nil
		}
		if err := r.introduceToPatroni(ctx, bgCluster, upgrade.SystemID); err != nil {
			return "", err
		}
		status.Image, upgrade.RunningExtensions = upgrade.Image, upgrade.Extensions
		upgrade.Phase = bestgresv1.UpgradeStarting
		return "starting PostgreSQL " + upgrade.ToVersion, nil
	case bestgresv1.UpgradeStarting:
		return r.startUpgraded(ctx, bgCluster)
	case bestgresv1.UpgradeStarted:
		upgrade.Phase = bestgresv1.UpgradeFinishing
		return "updating extensions and statistics", nil
	case bestgresv1.UpgradeFinishing:
		return r.finishUpgrade(ctx, bgCluster)
	}
	return "", nil
}

// extensionsOfPods returns the extension images that the instances have. spec.extensions can already
// name others, for the new image.
func (r *BGClusterReconciler) extensionsOfPods(ctx context.Context, bgCluster *bestgresv1.BGCluster) ([]bestgresv1.ExtensionSpec, error) {
	if bgCluster.Status.Image == wantedImage(bgCluster.Spec.Image) || bgCluster.Status.Upgrade != nil {
		return runningExtensions(bgCluster), nil
	}
	sts := &appsv1.StatefulSet{}
	if err := r.uncached().Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return extensions.InTemplate(&sts.Spec.Template), nil
}

// checkImage compares the versions in the running and the wanted image. An image that cannot start is
// found out here too, before it reaches any instance.
func (r *BGClusterReconciler) checkImage(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	status := &bgCluster.Status
	upgrade := status.Upgrade
	job, err := r.runUpgradeJob(ctx, bgCluster, dbjob.OpVersion)
	if err != nil || job.running {
		return "checking the image " + upgrade.Image + job.problem, err
	}
	if job.failed || job.before == nil {
		upgrade.Phase = bestgresv1.UpgradeFailed
		return fmt.Sprintf("the image %s does not work: %s", upgrade.Image, job.result.Message), nil
	}
	from, to := job.before, job.result
	upgrade.FromVersion, upgrade.ToVersion = from.Version, to.Version
	upgrade.MajorVersion = int32(to.Major)
	switch {
	case to.Major == from.Major:
		status.Image, upgrade.RunningExtensions = upgrade.Image, upgrade.Extensions
		// A standby gets the updated extensions from its source
		if to.CitusVersion == from.CitusVersion || followsSource(bgCluster) {
			status.Upgrade = nil
			return "", nil
		}
		// The extension has to match its library
		upgrade.MajorVersion = 0
		upgrade.Phase = bestgresv1.UpgradeFinishing
		return "updating extensions", nil
	case to.Major < from.Major:
		upgrade.Phase = bestgresv1.UpgradeFailed
		return fmt.Sprintf("PostgreSQL cannot go back from version %s to %s. Restore a backup into a new cluster instead", from.Version, to.Version), nil
	}
	if followsSource(bgCluster) {
		upgrade.Phase = bestgresv1.UpgradeFailed
		return fmt.Sprintf("PostgreSQL %s keeps running, because a standby needs the version of its source. Upgrade the source and create a new standby. After a promotion, set the image to %s and back to upgrade",
			from.Version, status.Image), nil
	}
	if bgCluster.Spec.Image.Tag == "" {
		// An update of the operator must not take databases down, and there is no way back
		upgrade.Phase, upgrade.Failure = bestgresv1.UpgradeFailed, notRequested
		return fmt.Sprintf("PostgreSQL %s keeps running. The operator now has %s as the default, set spec.image.tag to %s to upgrade",
			from.Version, to.Version, upgrade.Image), nil
	}
	if problem := extensionProblem(upgrade.RunningExtensions, upgrade.Extensions, to.Major); problem != "" {
		upgrade.Phase = bestgresv1.UpgradeFailed
		return "not upgraded: " + problem, nil
	}
	upgrade.Phase = nextPhase(bgCluster, bestgresv1.UpgradeChecked, bestgresv1.UpgradePreparing)
	return "preparing the upgrade to PostgreSQL " + to.Version, nil
}

// beforeConversion tells whether an upgrade to another major version has begun, but not changed a volume yet
func beforeConversion(bgCluster *bestgresv1.BGCluster) bool {
	if !majorUpgradeRunning(bgCluster) {
		return false
	}
	switch bgCluster.Status.Upgrade.Phase {
	case bestgresv1.UpgradePreparing, bestgresv1.UpgradePrepared, bestgresv1.UpgradeQuiescing, bestgresv1.UpgradeStopping:
		return true
	}
	return false
}

// endUpgrade starts all instances again with the old image. It is only for the phases before the
// conversion. After that, a Job has to roll back first.
func endUpgrade(bgCluster *bestgresv1.BGCluster, problem string) string {
	upgrade := bgCluster.Status.Upgrade
	upgrade.Phase, upgrade.Failure = bestgresv1.UpgradeFailed, problem
	return fmt.Sprintf("PostgreSQL %s keeps running, because the upgrade to %s was ended: %s. To try again, set the image to %s and back",
		upgrade.FromVersion, upgrade.ToVersion, problem, bgCluster.Status.Image)
}

// leaderTerm changes whenever another instance becomes the primary: Patroni counts that in the
// annotation, and starts again only with a new object
func leaderTerm(leader *corev1.ConfigMap) string {
	return string(leader.UID) + "/" + leader.Annotations["transitions"]
}

// leaderChanged tells whether any instance but the first one has been the primary since the upgrade was
// prepared. The volume of the first one can lack confirmed writes then, and the volumes of the others are
// deleted later. Otherwise it returns the last position in the write-ahead log that the primary recorded.
func (r *BGClusterReconciler) leaderChanged(ctx context.Context, bgCluster *bestgresv1.BGCluster) (problem, position string, err error) {
	leader, err := r.patroniObject(ctx, bgCluster, "-leader")
	if err != nil {
		return "", "", err
	}
	// Patroni removes the name when the primary stops
	name := leader.Annotations["leader"]
	if leaderTerm(leader) != bgCluster.Status.Upgrade.LeaderTerm || name != "" && name != bgCluster.Name+"-0" {
		return "the primary changed meanwhile", "", nil
	}
	return "", leader.Annotations["optime"], nil
}

// waitForStop returns what still runs, or nothing if there are no pods and none can come back. It must
// not trust the cache: a pod that the cache does not have yet could become the primary.
func (r *BGClusterReconciler) waitForStop(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	sts := &appsv1.StatefulSet{}
	if err := r.uncached().Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); client.IgnoreNotFound(err) != nil {
		return "", err
	} else if err != nil || ptr.Deref(sts.Spec.Replicas, 1) != 0 || sts.Status.ObservedGeneration < sts.Generation {
		return "waiting for the instances to stop", nil
	}
	pods := &corev1.PodList{}
	if err := r.uncached().List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return "", err
	}
	if len(pods.Items) > 0 {
		return fmt.Sprintf("waiting for %d instances to stop", len(pods.Items)), nil
	}
	return "", nil
}

// prepareUpgrade makes the first instance the primary
func (r *BGClusterReconciler) prepareUpgrade(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	if bgCluster.Spec.Instances == 0 {
		// Nobody can tell which volume has the latest writes
		return "waiting for spec.instances to be at least 1", nil
	}
	pods, err := r.podsOf(ctx, bgCluster)
	if err != nil {
		return "", err
	}
	if len(pods) != int(bgCluster.Spec.Instances) {
		return fmt.Sprintf("waiting for %d instances", bgCluster.Spec.Instances), nil
	}
	first := bgCluster.Name + "-0"
	primary := ""
	for i := range pods {
		if !isPodReady(&pods[i]) {
			return "waiting for " + pods[i].Name + " to be ready", nil
		}
		if pods[i].Labels[roleLabel] == primaryRole {
			primary = pods[i].Name
		}
	}
	switch {
	case primary == first:
		leader, err := r.patroniObject(ctx, bgCluster, "-leader")
		if err != nil {
			return "", err
		}
		if leader.Annotations["leader"] != first {
			return "waiting for " + first + " to be the primary", nil
		}
		bgCluster.Status.Upgrade.LeaderTerm = leaderTerm(leader)
		bgCluster.Status.Upgrade.Phase = nextPhase(bgCluster, bestgresv1.UpgradePrepared, bestgresv1.UpgradeStopping)
		return "ready to stop", nil
	case primary == "":
		return "waiting for a primary", nil
	}
	if behind, err := r.memberNotInSync(ctx, bgCluster, primary); err != nil {
		return "", err
	} else if behind != "" {
		return "waiting for " + behind + " to be in sync", nil
	}
	// Patroni elects any replica that has all confirmed writes. This repeats until it is the first one.
	return "switching over until " + first + " is the primary", r.requestSwitchover(ctx, bgCluster, primary)
}

func patroniConfigKey(bgCluster *bestgresv1.BGCluster) types.NamespacedName {
	return types.NamespacedName{Name: patroniObjectPrefix(bgCluster) + "-config", Namespace: bgCluster.Namespace}
}

// introduceToPatroni makes Patroni accept the converted database, which has another identity
func (r *BGClusterReconciler) introduceToPatroni(ctx context.Context, bgCluster *bestgresv1.BGCluster, systemID string) error {
	config := &corev1.ConfigMap{}
	if err := r.Get(ctx, patroniConfigKey(bgCluster), config); err != nil {
		return client.IgnoreNotFound(err)
	}
	original := config.DeepCopy()
	if config.Annotations == nil {
		config.Annotations = map[string]string{}
	}
	config.Annotations["initialize"] = systemID
	delete(config.Annotations, "history")
	if err := r.Patch(ctx, config, client.MergeFrom(original)); err != nil {
		return err
	}
	// These hold positions in the old write-ahead log
	for _, suffix := range []string{"-leader", "-sync", "-failover"} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: patroniObjectPrefix(bgCluster) + suffix, Namespace: bgCluster.Namespace}}
		if err := r.Delete(ctx, cm); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// startUpgraded waits for the primary. Only then are the volumes of the replicas deleted, which hold
// the old database until here.
func (r *BGClusterReconciler) startUpgraded(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	upgrade := bgCluster.Status.Upgrade
	if bgCluster.Spec.Instances > 0 {
		pod := &corev1.Pod{}
		err := r.Get(ctx, types.NamespacedName{Name: bgCluster.Name + "-0", Namespace: bgCluster.Namespace}, pod)
		if client.IgnoreNotFound(err) != nil {
			return "", err
		}
		if err != nil || !isPodReady(pod) || pod.Labels[roleLabel] != primaryRole || pod.Spec.Containers[0].Image != bgCluster.Status.Image {
			return "starting PostgreSQL " + upgrade.ToVersion, nil
		}
	}

	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, claims, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return "", err
	}
	old := 0
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.Name != dataClaimName(bgCluster, claim.Name) || claim.Name == dataClaimName(bgCluster, dataVolume+"-"+bgCluster.Name+"-0") {
			continue
		}
		old++
		if claim.DeletionTimestamp == nil {
			ctrl.LoggerFrom(ctx).Info("Deleting the volume of a replica, which will be copied again", "PersistentVolumeClaim.Name", claim.Name)
			if err := r.Delete(ctx, claim, client.Preconditions{UID: &claim.UID}); client.IgnoreNotFound(err) != nil {
				return "", err
			}
		}
	}
	if old > 0 {
		return "deleting the old volumes of the replicas", nil
	}
	upgrade.Phase = nextPhase(bgCluster, bestgresv1.UpgradeStarted, bestgresv1.UpgradeFinishing)
	return "updating extensions and statistics", nil
}

func (r *BGClusterReconciler) finishUpgrade(ctx context.Context, bgCluster *bestgresv1.BGCluster) (string, error) {
	upgrade := bgCluster.Status.Upgrade
	pods, err := r.podsOf(ctx, bgCluster)
	if err != nil {
		return "", err
	}
	if upgrade.MajorVersion == 0 {
		// The new image reaches the primary last
		for i := range pods {
			if !isPodReady(&pods[i]) || pods[i].Spec.Containers[0].Image != bgCluster.Status.Image {
				return "waiting for the new image", nil
			}
		}
	}
	message := "updated the image"
	if upgrade.MajorVersion != 0 {
		message = fmt.Sprintf("upgraded PostgreSQL from %s to %s", upgrade.FromVersion, upgrade.ToVersion)
		if bgCluster.Spec.Backup != nil {
			// Backups of the old version cannot be continued
			name := fmt.Sprintf("%s-postgres-%d-%d", bgCluster.Name, upgrade.MajorVersion, upgrade.StartedAt.Unix())
			backups := &BackupReconciler{Client: r.Client, Scheme: r.Scheme}
			if err := backups.createBackup(ctx, bgCluster, name, bestgresv1.BackupFull); err != nil {
				return "", err
			}
		}
	}
	if bgCluster.Spec.Instances > 0 {
		job, err := r.runUpgradeJob(ctx, bgCluster, dbjob.OpUpgradeFinish)
		if err != nil || job.running {
			return "updating extensions and statistics" + job.problem, err
		}
		if job.failed {
			message += ". Updating extensions and statistics failed: " + job.result.Message
		} else {
			message += ". " + job.result.Message
		}
	}
	now := metav1.Now()
	upgrade.FinishedAt = &now
	upgrade.Phase = bestgresv1.UpgradeCompleted
	return message, nil
}

func (r *BGClusterReconciler) podsOf(ctx context.Context, bgCluster *bestgresv1.BGCluster) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	err := r.List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster)))
	return pods.Items, err
}

// upgradeJob is the state of the Job for one step
type upgradeJob struct {
	name    string
	running bool
	problem string // why it does not start
	failed  bool
	result  *dbjob.Result
	before  *dbjob.Result // what the running image contains
}

func (j upgradeJob) stuck(what string) string {
	return fmt.Sprintf("%s: %s. Delete the Job %s to try again", what, j.result.Message, j.name)
}

// runUpgradeJob starts the Job for a step or follows it
func (r *BGClusterReconciler) runUpgradeJob(ctx context.Context, bgCluster *bestgresv1.BGCluster, op string) (upgradeJob, error) {
	upgrade := bgCluster.Status.Upgrade
	attempt := fnv.New32a()
	fmt.Fprint(attempt, upgrade.Image, upgrade.Extensions, upgrade.StartedAt.Unix(), bgCluster.UID)
	state := upgradeJob{name: fmt.Sprintf("%.36s-%s-%08x", bgCluster.Name, op, attempt.Sum32()), running: true}

	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: state.name, Namespace: bgCluster.Namespace}, job)
	if errors.IsNotFound(err) {
		job, err := createUpgradeJob(state.name, bgCluster, op)
		if err != nil {
			return state, err
		}
		if err := ctrl.SetControllerReference(bgCluster, job, r.Scheme); err != nil {
			return state, err
		}
		ctrl.LoggerFrom(ctx).Info("Creating Job", "Job.Name", state.name)
		return state, client.IgnoreAlreadyExists(r.Create(ctx, job))
	} else if err != nil {
		return state, err
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.JobNameLabel: job.Name}); err != nil {
		return state, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		// Nothing else may use the volume until this pod is gone, also when the Job has given up
		for _, container := range append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...) {
			if waiting := container.State.Waiting; waiting != nil && isStartFailure(waiting.Reason) {
				state.problem = fmt.Sprintf(": %s for the image %s", waiting.Reason, container.Image)
			}
		}
		return state, nil
	}

	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue || (condition.Type != batchv1.JobComplete && condition.Type != batchv1.JobFailed) {
			continue
		}
		state.running = false
		state.failed = condition.Type == batchv1.JobFailed
		state.result = &dbjob.Result{Message: condition.Message}
	}
	if state.running {
		return state, nil
	}
	message, err := terminationMessage(ctx, r.Client, job)
	if err != nil {
		return state, err
	}
	if message != "" && json.Unmarshal([]byte(message), state.result) != nil {
		state.result.Message = message
	}
	for i := range pods.Items {
		for _, container := range pods.Items[i].Status.InitContainerStatuses {
			if container.Name == runningImageContainer && container.State.Terminated != nil {
				found := &dbjob.Result{}
				if json.Unmarshal([]byte(container.State.Terminated.Message), found) == nil && found.Major != 0 {
					state.before = found
				}
			}
		}
	}
	return state, nil
}

// runningImageContainer is the init container with the image that the database runs with
const runningImageContainer = "running-image"

func createUpgradeJob(name string, bgCluster *bestgresv1.BGCluster, op string) (*batchv1.Job, error) {
	upgrade := bgCluster.Status.Upgrade
	environment := func(spec dbjob.Spec) ([]corev1.EnvVar, error) {
		encoded, err := json.Marshal(spec)
		return []corev1.EnvVar{
			{Name: "MODE", Value: "job"},
			{Name: dbjob.SpecVariable, Value: string(encoded)},
			{Name: dbjob.DataDirVariable, Value: dataDirectory},
			{Name: "PGUSER", Value: "postgres"},
		}, err
	}
	group, sharded := citusGroup(bgCluster)
	env, err := environment(dbjob.Spec{Op: op, MajorChanged: upgrade.MajorVersion != 0,
		Sharded: sharded, Coordinator: sharded && group == topology.CoordinatorGroup, LastPosition: upgrade.LastPosition})
	if err != nil {
		return nil, err
	}
	switch op {
	case dbjob.OpUpgradeFinish:
		env = append(env, corev1.EnvVar{Name: dbjob.HostVariable, Value: bgCluster.Name},
			corev1.EnvVar{Name: "PGPASSWORD", ValueFrom: superuserPassword(bgCluster)})
	case dbjob.OpQuiesce:
		// The headless Service has the addresses of all pods, also while clients are kept out
		env = append(env, corev1.EnvVar{Name: dbjob.HostVariable, Value: bgCluster.Name + "-config"},
			corev1.EnvVar{Name: "PGTARGETSESSIONATTRS", Value: "read-write"},
			corev1.EnvVar{Name: "PGPASSWORD", ValueFrom: superuserPassword(bgCluster)})
	}

	job, err := createDatabaseImageJob(name, bgCluster, upgradeJobRetries, env)
	if err != nil {
		return nil, err
	}
	job.Spec.TTLSecondsAfterFinished = ptr.To(int32(upgradeJobsKept.Seconds()))
	// Two pods must never work on the same volume
	job.Spec.PodReplacementPolicy = ptr.To(batchv1.Failed)
	pod := &job.Spec.Template.Spec
	if scheduling := bgCluster.Spec.Scheduling; scheduling != nil {
		// The volume can be tied to a node that only takes pods with these tolerations
		pod.NodeSelector, pod.Tolerations = scheduling.NodeSelector, scheduling.Tolerations
	}
	database := &pod.Containers[0]
	running := *database.DeepCopy()
	running.Name = runningImageContainer
	if op != dbjob.OpQuiesce {
		database.Image = upgrade.Image
	}

	mount := func(name, path string, source corev1.VolumeSource, containers ...*corev1.Container) {
		pod.Volumes = append(pod.Volumes, corev1.Volume{Name: name, VolumeSource: source})
		for _, container := range containers {
			container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: path})
		}
	}
	emptyDir := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	data := corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: dataVolume + "-" + bgCluster.Name + "-0"}}

	mountExtensions := func(specs []bestgresv1.ExtensionSpec, root string) {
		volumes, mounts := extensions.Mounts(specs, root)
		pod.Volumes = append(pod.Volumes, volumes...)
		database.VolumeMounts = append(database.VolumeMounts, mounts...)
	}
	switch op {
	case dbjob.OpVersion, dbjob.OpUpgradeLink, dbjob.OpUpgradeCommit:
		mountExtensions(upgrade.Extensions, extensions.MountDir)
	}
	switch op {
	case dbjob.OpVersion:
		pod.InitContainers = append(pod.InitContainers, running)
	case dbjob.OpUpgradeLink:
		if running.Env, err = environment(dbjob.Spec{Op: dbjob.OpCopyServer}); err != nil {
			return nil, err
		}
		mountExtensions(upgrade.RunningExtensions, extensions.OldMountDir)
		mount("old-server", "/old-server", emptyDir, &running, database)
		mount(dataVolume, "/home/postgres/pgdata", data, &running, database)
		pod.InitContainers = append(pod.InitContainers, running)
	case dbjob.OpUpgradeCommit, dbjob.OpUpgradeRollback:
		mount(dataVolume, "/home/postgres/pgdata", data, database)
	}
	return job, nil
}
