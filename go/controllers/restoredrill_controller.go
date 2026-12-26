package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/dbjob"
	"bestgres/pgbackrest"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	drillPollInterval = 10 * time.Second
	// drillFinalizer keeps a BGRestoreDrill until its temporary cluster is gone
	drillFinalizer = "bgrestoredrill.bestgres.io/cleanup"
	// drillMaxRestarts is how often a temporary pod may stop. Patroni stops when a restore fails, and would
	// try the same again forever.
	drillMaxRestarts = 3
	// drillJobRetries covers a failover of the source
	drillJobRetries = 3
)

// RestoreDrillReconciler carries out BGRestoreDrills. The source marks a moment in its WAL, as it does
// for the restore of a sharded cluster. A temporary cluster is restored to exactly that moment, which
// fails if a part of the backup or the WAL is missing. Then a Job checks the data of every member, and
// everything temporary is deleted.
//
// The temporary cluster has no backup section, so it never has the settings to write to a repository.
// Its name comes from the UID of the drill, so nothing else can have that name, and everything with the
// label RestoreDrillLabel and that name can be deleted.
type RestoreDrillReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	// APIReader reads from the API server, for the few decisions that a stale cache must not make
	APIReader client.Reader
	Now       func() time.Time
}

func (r *RestoreDrillReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *RestoreDrillReconciler) now() metav1.Time {
	if r.Now != nil {
		return metav1.NewTime(r.Now())
	}
	return metav1.Now()
}

//+kubebuilder:rbac:groups=bestgres.io,resources=bgrestoredrills,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgrestoredrills/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgrestoredrills/finalizers,verbs=update,namespace="{{ .Release.Namespace }}"

func (r *RestoreDrillReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	drill := &bestgresv1.BGRestoreDrill{}
	if err := r.Get(ctx, req.NamespacedName, drill); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !drill.DeletionTimestamp.IsZero() || drill.IsOver() {
		if !controllerutil.ContainsFinalizer(drill, drillFinalizer) {
			return ctrl.Result{}, nil
		}
		clean, err := r.cleanUp(ctx, drill)
		if err != nil || !clean {
			return ctrl.Result{RequeueAfter: drillPollInterval}, err
		}
		patch := client.MergeFromWithOptions(drill.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.RemoveFinalizer(drill, drillFinalizer)
		return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, drill, patch))
	}
	if !controllerutil.ContainsFinalizer(drill, drillFinalizer) {
		// An update would write the spec too, where a quantity can look different. The API server refuses that.
		patch := client.MergeFromWithOptions(drill.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.AddFinalizer(drill, drillFinalizer)
		if err := r.Patch(ctx, drill, patch); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	before := drill.DeepCopy()
	if err := r.advance(ctx, drill); err != nil {
		if isTransient(err) {
			return ctrl.Result{}, err
		}
		log.FromContext(ctx).Error(err, "Failed to go on with the restore drill")
		drill.Status.Message = err.Error()
	}
	now := r.now()
	if start := drill.Status.StartTime; start != nil && !drill.IsOver() && now.Sub(start.Time) > drill.Spec.GetTimeout() {
		failDrill(drill, "not finished after %s: %s", drill.Spec.GetTimeout(), drill.Status.Message)
	}
	if drill.IsOver() {
		drill.Status.CompletionTime = &now
	}
	drill.Status.Message = shorten(drill.Status.Message)
	if !equality.Semantic.DeepEqual(before.Status, drill.Status) {
		// Fails if the cache was out of date, because the choice of the backup must not change any more
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
		if err := r.Status().Patch(ctx, drill, patch); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if drill.Status.Phase != before.Status.Phase {
			recordPhase(r.Recorder, drill, string(drill.Status.Phase), drill.Status.Message, drill.Status.Phase != bestgresv1.RestoreDrillFailed)
		}
	}
	return ctrl.Result{RequeueAfter: drillPollInterval}, nil
}

func failDrill(drill *bestgresv1.BGRestoreDrill, format string, args ...any) {
	drill.Status.Phase = bestgresv1.RestoreDrillFailed
	drill.Status.Message = fmt.Sprintf(format, args...)
}

// advance does what is possible now, and changes the status accordingly
func (r *RestoreDrillReconciler) advance(ctx context.Context, drill *bestgresv1.BGRestoreDrill) error {
	switch drill.Status.Phase {
	case bestgresv1.RestoreDrillRestoring:
		return r.followRestore(ctx, drill)
	case bestgresv1.RestoreDrillVerifying:
		return r.followVerification(ctx, drill)
	}
	drill.Status.Phase = bestgresv1.RestoreDrillPending
	if drill.Status.StartTime == nil {
		if other, err := r.earlierDrill(ctx, drill); err != nil {
			return err
		} else if other != "" {
			drill.Status.Message = "waiting for the end of drill " + other
			return nil
		}
		now := r.now()
		drill.Status.StartTime = &now
		drill.Status.Cluster = drillClusterName(drill)
	}

	var copied client.Object
	var err error
	if drill.Spec.BGShardedCluster != "" {
		copied, err = r.prepareSharded(ctx, drill)
	} else {
		copied, err = r.prepare(ctx, drill)
	}
	if err != nil || copied == nil {
		return err
	}
	if err := ctrl.SetControllerReference(drill, copied, r.Scheme); err != nil {
		return err
	}
	log.FromContext(ctx).Info("Creating a temporary cluster", "Name", copied.GetName())
	if err := r.Create(ctx, copied); client.IgnoreAlreadyExists(err) != nil {
		return err
	}
	now := r.now()
	drill.Status.RestoreStartTime = &now
	drill.Status.Phase = bestgresv1.RestoreDrillRestoring
	drill.Status.Message = "creating the temporary cluster " + copied.GetName()
	return nil
}

// drillClusterName is short, because the names of its pods and Services are limited to 63 characters
func drillClusterName(drill *bestgresv1.BGRestoreDrill) string {
	return fmt.Sprintf("drill-%.13s", drill.UID)
}

// isRestoreDrill recognizes a temporary cluster and its members
func isRestoreDrill(object client.Object) bool {
	return object.GetLabels()[bestgresv1.RestoreDrillLabel] != ""
}

// earlierDrill returns another drill of the same source that has to end first, so that their temporary
// volumes do not add up
func (r *RestoreDrillReconciler) earlierDrill(ctx context.Context, drill *bestgresv1.BGRestoreDrill) (string, error) {
	drills := &bestgresv1.BGRestoreDrillList{}
	if err := r.List(ctx, drills, client.InNamespace(drill.Namespace)); err != nil {
		return "", err
	}
	for i := range drills.Items {
		other := &drills.Items[i]
		if other.UID == drill.UID || other.Spec.BGCluster != drill.Spec.BGCluster || other.Spec.BGShardedCluster != drill.Spec.BGShardedCluster {
			continue
		}
		if other.IsOver() && !controllerutil.ContainsFinalizer(other, drillFinalizer) {
			continue
		}
		age := other.CreationTimestamp.Compare(drill.CreationTimestamp.Time)
		if other.Status.StartTime != nil || age < 0 || age == 0 && other.Name < drill.Name {
			return other.Name, nil
		}
	}
	return "", nil
}

// prepare marks a moment in the source, and returns the temporary cluster to restore it into. It returns
// nil while it has to wait and when the drill has failed.
func (r *RestoreDrillReconciler) prepare(ctx context.Context, drill *bestgresv1.BGRestoreDrill) (client.Object, error) {
	source := &bestgresv1.BGCluster{}
	err := r.uncached().Get(ctx, types.NamespacedName{Name: drill.Spec.BGCluster, Namespace: drill.Namespace}, source)
	if errors.IsNotFound(err) {
		failDrill(drill, "there is no BGCluster %s", drill.Spec.BGCluster)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case isRestoreDrill(source):
		failDrill(drill, "%s is the temporary cluster of another drill", source.Name)
		return nil, nil
	case source.Labels[bgClusterPartOfLabel] != "":
		failDrill(drill, "%s is a member of a sharded cluster. Set bgShardedCluster to %s", source.Name, source.Labels[bgClusterPartOfLabel])
		return nil, nil
	case source.Spec.Backup == nil:
		failDrill(drill, "backups are not turned on for %s", source.Name)
		return nil, nil
	case followsSource(source):
		failDrill(drill, "%s is a standby, which makes no backups until it is promoted", source.Name)
		return nil, nil
	case upgradeRunning(source):
		drill.Status.Message = "waiting for the upgrade of " + source.Name
		return nil, nil
	}

	if drill.Status.Restore == nil {
		backup := source.Status.Backup
		if backup == nil || backup.LastBackup == "" {
			drill.Status.Message = "waiting for the first backup of " + source.Name
			return nil, nil
		}
		// The backup must be older than the restore point. So the status has to have it before the Job starts.
		restore := &bestgresv1.RestoreSpec{Repository: *source.Spec.Backup.Repository.DeepCopy(), BackupLabel: backup.LastBackup, ProcessMax: source.Spec.Backup.ProcessMax}
		restore.Repository.Path = pgbackrest.RepositoryPath(source)
		drill.Status.Restore = restore
		drill.Status.Message = "making a restore point in " + source.Name
		return nil, nil
	}

	result, err := r.runJob(ctx, drill, source, drill.Status.Cluster+"-mark", dbjob.Spec{Op: dbjob.OpRestorePoint, RestorePoint: drill.Status.Cluster})
	if err != nil {
		return nil, err
	}
	switch {
	case result.failed:
		failDrill(drill, "cannot make a restore point in %s: %s", source.Name, result.Message)
		return nil, nil
	case !result.done:
		drill.Status.Message = "making a restore point in " + source.Name
		if result.Message != "" {
			drill.Status.Message += ", trying again after: " + result.Message
		}
		return nil, nil
	case result.RestorePoint == nil:
		failDrill(drill, "the result of Job %s-mark is missing", drill.Status.Cluster)
		return nil, nil
	}
	drill.Status.Restore.TargetName = result.RestorePoint.Name
	drill.Status.Restore.TargetTimeline = result.RestorePoint.Timeline
	drill.Status.RestoredTo = ptr.To(metav1.NewTime(result.RestorePoint.Time))

	spec := drillMemberSpec(source, &drill.Spec.RestoreDrillSettings)
	spec.Extensions, spec.Audit = runningExtensions(source), source.Spec.Audit.DeepCopy()
	spec.Restore = drill.Status.Restore.DeepCopy()
	return &bestgresv1.BGCluster{ObjectMeta: drillClusterMeta(drill), Spec: spec}, nil
}

// prepareSharded is prepare for a sharded cluster. The coordinator makes the restore point.
func (r *RestoreDrillReconciler) prepareSharded(ctx context.Context, drill *bestgresv1.BGRestoreDrill) (client.Object, error) {
	source := &bestgresv1.BGShardedCluster{}
	err := r.uncached().Get(ctx, types.NamespacedName{Name: drill.Spec.BGShardedCluster, Namespace: drill.Namespace}, source)
	if errors.IsNotFound(err) {
		failDrill(drill, "there is no BGShardedCluster %s", drill.Spec.BGShardedCluster)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch {
	case isRestoreDrill(source):
		failDrill(drill, "%s is the temporary cluster of another drill", source.Name)
		return nil, nil
	case source.Spec.Coordinator.Backup == nil || source.Spec.Workers.Backup == nil:
		failDrill(drill, "backups are not turned on for the coordinator and the workers of %s", source.Name)
		return nil, nil
	case followsShardedSource(source):
		failDrill(drill, "%s is a standby, which makes no backups until it is promoted", source.Name)
		return nil, nil
	}
	members := []*bestgresv1.BGCluster{}
	for _, name := range shardedMemberNames(source.Name, int(source.Spec.Shards)) {
		member := &bestgresv1.BGCluster{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: drill.Namespace}, member); errors.IsNotFound(err) {
			drill.Status.Message = "waiting for " + name
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		if upgradeRunning(member) {
			drill.Status.Message = "waiting for the upgrade of " + name
			return nil, nil
		}
		members = append(members, member)
	}

	point := &bestgresv1.BGRestorePoint{}
	err = r.Get(ctx, types.NamespacedName{Name: drill.Status.Cluster, Namespace: drill.Namespace}, point)
	if errors.IsNotFound(err) {
		drill.Status.RestorePoint = drill.Status.Cluster
		drill.Status.Message = "making a restore point in " + source.Name
		point = &bestgresv1.BGRestorePoint{
			ObjectMeta: metav1.ObjectMeta{Name: drill.Status.Cluster, Namespace: drill.Namespace},
			Spec:       bestgresv1.BGRestorePointSpec{BGShardedCluster: source.Name},
		}
		if err := ctrl.SetControllerReference(drill, point, r.Scheme); err != nil {
			return nil, err
		}
		return nil, client.IgnoreAlreadyExists(r.Create(ctx, point))
	}
	if err != nil {
		return nil, err
	}
	if point.Status.Phase != bestgresv1.RestorePointCompleted || point.Status.Restore == nil {
		drill.Status.Message = "making a restore point in " + source.Name
		if point.Status.Message != "" {
			drill.Status.Message += ": " + point.Status.Message
		}
		return nil, nil
	}
	drill.Status.RestoredTo = point.Status.Time

	return &bestgresv1.BGShardedCluster{
		ObjectMeta: drillClusterMeta(drill),
		Spec: bestgresv1.BGShardedClusterSpec{
			Shards:      int32(len(point.Status.Restore.Workers)),
			Database:    source.Spec.GetDatabase(),
			Rebalance:   &bestgresv1.ShardRebalanceSpec{Auto: ptr.To(false)},
			Coordinator: drillMemberSpec(members[0], &drill.Spec.RestoreDrillSettings),
			Workers:     drillMemberSpec(members[1], &drill.Spec.RestoreDrillSettings),
			Extensions:  runningExtensions(members[0]),
			Audit:       source.Spec.Audit.DeepCopy(),
			Restore:     point.Status.Restore.DeepCopy(),
		},
	}, nil
}

func shardedMemberNames(sharded string, shards int) []string {
	names := []string{topology.CoordinatorName(sharded)}
	for index := range shards {
		names = append(names, topology.WorkerName(sharded, index))
	}
	return names
}

func drillClusterMeta(drill *bestgresv1.BGRestoreDrill) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name: drill.Status.Cluster, Namespace: drill.Namespace,
		Labels: map[string]string{bestgresv1.RestoreDrillLabel: drill.Status.Cluster},
	}
}

// drillMemberSpec describes a temporary copy with one instance. It only takes over what the data needs. A
// new field of BGClusterSpec that Postgres cannot start without has to be added here. The fields for
// backups, pooling, standbys and bootstrap SQL must never be. Extensions and audit logging are left to the
// caller, because a sharded cluster has them in its own spec.
func drillMemberSpec(source *bestgresv1.BGCluster, settings *bestgresv1.RestoreDrillSettings) bestgresv1.BGClusterSpec {
	given := source.Spec.DeepCopy()
	spec := bestgresv1.BGClusterSpec{
		Instances:       1,
		ReplicationMode: "asynchronous",
		VolumeSpec:      given.VolumeSpec,
		Image:           given.Image,
		PatroniLogLevel: given.PatroniLogLevel,
		Resources:       given.Resources,
		Postgresql:      given.Postgresql,
		Scheduling:      given.Scheduling,
		// The copy holds the same data
		NetworkPolicy: given.NetworkPolicy,
	}
	// The one that the source runs, also when a newer one was refused
	if source.Status.Image != "" {
		spec.Image.Tag = source.Status.Image
	}
	if settings.StorageClass != "" {
		spec.VolumeSpec.StorageClass = settings.StorageClass
	}
	if settings.Resources != nil {
		spec.Resources = settings.Resources.DeepCopy()
	}
	if settings.Scheduling != nil {
		spec.Scheduling = settings.Scheduling.DeepCopy()
	}
	return spec
}

// followRestore waits until the temporary cluster accepts writes
func (r *RestoreDrillReconciler) followRestore(ctx context.Context, drill *bestgresv1.BGRestoreDrill) error {
	ready, message := false, ""
	key := types.NamespacedName{Name: drill.Status.Cluster, Namespace: drill.Namespace}
	var err error
	if drill.Spec.BGShardedCluster != "" {
		copied := &bestgresv1.BGShardedCluster{}
		if err = r.uncached().Get(ctx, key, copied); err == nil {
			ready, message = copied.Status.Status == shardedClusterReady, copied.Status.Message
			if copied.Status.Status == shardedClusterUnsupported {
				failDrill(drill, "cannot restore: %s", message)
				return nil
			}
		}
	} else {
		copied := &bestgresv1.BGCluster{}
		if err = r.uncached().Get(ctx, key, copied); err == nil {
			ready, message = copied.Status.Phase == bestgresv1.ClusterReady, copied.Status.Message
		}
	}
	if errors.IsNotFound(err) {
		failDrill(drill, "the temporary cluster %s was deleted", drill.Status.Cluster)
		return nil
	}
	if err != nil {
		return err
	}
	if ready {
		drill.Status.RestoreSeconds = int64(r.now().Sub(drill.Status.RestoreStartTime.Time).Seconds())
		drill.Status.Phase = bestgresv1.RestoreDrillVerifying
		drill.Status.Message = "checking the restored data"
		return nil
	}

	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(drill.Namespace), client.MatchingLabels{bestgresv1.RestoreDrillLabel: drill.Status.Cluster}); err != nil {
		return err
	}
	for _, pod := range pods.Items {
		for _, container := range pod.Status.ContainerStatuses {
			if container.RestartCount < drillMaxRestarts {
				continue
			}
			reason := exitReason(container.LastTerminationState.Terminated)
			if last := container.LastTerminationState.Terminated; last != nil && last.Message != "" {
				lines := strings.Split(strings.TrimSpace(last.Message), "\n")
				reason = ": " + lines[len(lines)-1]
			}
			failDrill(drill, "the restore failed %d times in %s%s", container.RestartCount, pod.Name, reason)
			return nil
		}
	}
	drill.Status.Message = message
	return nil
}

// followVerification runs a Job for every member of the temporary cluster
func (r *RestoreDrillReconciler) followVerification(ctx context.Context, drill *bestgresv1.BGRestoreDrill) error {
	names := []string{drill.Status.Cluster}
	if drill.Spec.BGShardedCluster != "" {
		copied := &bestgresv1.BGShardedCluster{}
		if err := r.uncached().Get(ctx, types.NamespacedName{Name: drill.Status.Cluster, Namespace: drill.Namespace}, copied); errors.IsNotFound(err) {
			failDrill(drill, "the temporary cluster %s was deleted", drill.Status.Cluster)
			return nil
		} else if err != nil {
			return err
		}
		names = shardedMemberNames(copied.Name, int(copied.Spec.Shards))
	}

	running, retried, checked, size := []string{}, "", "", int64(0)
	for index, name := range names {
		member := &bestgresv1.BGCluster{}
		if err := r.uncached().Get(ctx, types.NamespacedName{Name: name, Namespace: drill.Namespace}, member); errors.IsNotFound(err) {
			failDrill(drill, "the temporary cluster %s was deleted", name)
			return nil
		} else if err != nil {
			return err
		}
		verify := &dbjob.VerifySpec{CheckData: drill.Spec.ChecksData()}
		if index == 0 {
			verify.Checks = drill.Spec.Checks
		}
		result, err := r.runJob(ctx, drill, member, name+"-verify", dbjob.Spec{Op: dbjob.OpVerify, Verify: verify})
		if err != nil {
			return err
		}
		switch {
		case result.failed:
			failDrill(drill, "%s: %s", name, result.Message)
			return nil
		case !result.done:
			running = append(running, name)
			if result.Message != "" {
				retried = ", trying again after: " + result.Message
			}
			continue
		}
		size += result.DatabaseBytes
		if index == 0 {
			checked = result.Message
		}
	}
	if len(running) > 0 {
		drill.Status.Message = "checking the restored data of " + strings.Join(running, ", ") + retried
		return nil
	}
	if len(names) > 1 {
		checked = fmt.Sprintf("all %d members were restored and checked, on the coordinator: %s", len(names), checked)
	}
	drill.Status.DatabaseBytes = size
	drill.Status.Phase = bestgresv1.RestoreDrillSucceeded
	drill.Status.Message = checked
	return nil
}

type drillJobResult struct {
	dbjob.Result
	done, failed bool
}

// runJob starts a Job of the drill, or tells how it is doing
func (r *RestoreDrillReconciler) runJob(ctx context.Context, drill *bestgresv1.BGRestoreDrill, target *bestgresv1.BGCluster, name string, spec dbjob.Spec) (*drillJobResult, error) {
	result := &drillJobResult{}
	job := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: drill.Namespace}, job)
	if errors.IsNotFound(err) {
		spec.DefaultDatabase = "postgres"
		if database := target.Annotations[topology.DatabaseAnnotation]; database != "" {
			spec.DefaultDatabase = database
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			return nil, err
		}
		job, err := createDatabaseImageJob(name, target, drillJobRetries, []corev1.EnvVar{
			{Name: "MODE", Value: "job"},
			{Name: dbjob.SpecVariable, Value: string(encoded)},
			{Name: dbjob.HostVariable, Value: target.Name},
			{Name: "PGUSER", Value: "postgres"},
			{Name: "PGPASSWORD", ValueFrom: superuserPassword(target)},
		})
		if err != nil {
			return nil, err
		}
		if err := ctrl.SetControllerReference(drill, job, r.Scheme); err != nil {
			return nil, err
		}
		return result, client.IgnoreAlreadyExists(r.Create(ctx, job))
	}
	if err != nil {
		return nil, err
	}

	message, err := terminationMessage(ctx, r.Client, job)
	if err != nil {
		return nil, err
	}
	if message != "" && json.Unmarshal([]byte(message), &result.Result) != nil {
		result.Message = message
	}
	for _, condition := range job.Status.Conditions {
		if condition.Status != corev1.ConditionTrue {
			continue
		}
		switch condition.Type {
		case batchv1.JobComplete:
			result.done = true
		case batchv1.JobFailed:
			result.failed = true
			if result.Message == "" {
				result.Message = condition.Message
			}
		}
	}
	return result, nil
}

// cleanUp deletes everything temporary and tells whether it is gone. It asks the API server, because
// what the cache does not show yet would stay forever.
func (r *RestoreDrillReconciler) cleanUp(ctx context.Context, drill *bestgresv1.BGRestoreDrill) (bool, error) {
	name := drill.Status.Cluster
	if name == "" {
		return true, nil
	}
	inNamespace := client.InNamespace(drill.Namespace)
	temporary := client.MatchingLabels{bestgresv1.RestoreDrillLabel: name}

	jobs := &batchv1.JobList{}
	if err := r.uncached().List(ctx, jobs, inNamespace); err != nil {
		return false, err
	}
	for i := range jobs.Items {
		// Those that have ended stay for their logs, as long as the drill does
		if job := &jobs.Items[i]; metav1.IsControlledBy(job, drill) && !jobIsOver(job) {
			if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return false, err
			}
		}
	}
	point := &bestgresv1.BGRestorePoint{}
	if err := r.uncached().Get(ctx, types.NamespacedName{Name: name, Namespace: drill.Namespace}, point); client.IgnoreNotFound(err) != nil {
		return false, err
	} else if err == nil && metav1.IsControlledBy(point, drill) && point.Status.Phase != bestgresv1.RestorePointCompleted {
		if err := r.Delete(ctx, point); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}

	// The garbage collector deletes what belongs to the cluster
	for _, copied := range []client.Object{&bestgresv1.BGShardedCluster{}, &bestgresv1.BGCluster{}} {
		err := r.uncached().Get(ctx, types.NamespacedName{Name: name, Namespace: drill.Namespace}, copied)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !metav1.IsControlledBy(copied, drill) {
			continue
		}
		if copied.GetDeletionTimestamp() == nil {
			log.FromContext(ctx).Info("Deleting the temporary cluster", "Name", name)
		}
		return false, client.IgnoreNotFound(r.Delete(ctx, copied, client.Preconditions{UID: ptr.To(copied.GetUID())}))
	}
	for _, list := range []client.ObjectList{&bestgresv1.BGClusterList{}, &appsv1.StatefulSetList{}, &corev1.PodList{}} {
		if err := r.uncached().List(ctx, list, inNamespace, temporary); err != nil {
			return false, err
		}
		if remaining, err := countItems(list); err != nil || remaining > 0 {
			return false, err
		}
	}

	// Volumes outlive their cluster, and Patroni creates its ConfigMaps again while it stops
	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.uncached().List(ctx, claims, inNamespace, temporary); err != nil {
		return false, err
	}
	for i := range claims.Items {
		if err := r.Delete(ctx, &claims.Items[i]); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	for _, scope := range []string{name, topology.Scope(name)} {
		configMaps := &corev1.ConfigMapList{}
		if err := r.uncached().List(ctx, configMaps, inNamespace, client.MatchingLabels{"cluster-name": scope}); err != nil {
			return false, err
		}
		for i := range configMaps.Items {
			if err := r.Delete(ctx, &configMaps.Items[i]); client.IgnoreNotFound(err) != nil {
				return false, err
			}
		}
	}
	return len(claims.Items) == 0, nil
}

func jobIsOver(job *batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if condition.Status == corev1.ConditionTrue && (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) {
			return true
		}
	}
	return false
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreDrillReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&bestgresv1.BGRestoreDrill{}).
		Owns(&bestgresv1.BGCluster{}).
		Owns(&bestgresv1.BGShardedCluster{}).
		Owns(&bestgresv1.BGRestorePoint{}).
		Owns(&batchv1.Job{}).
		Complete(r)
}

func countItems(list client.ObjectList) (int, error) {
	items, err := meta.ExtractList(list)
	return len(items), err
}
