package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// snapshotPollInterval is how often a snapshot that is being taken is looked at. The operator does not
	// watch VolumeSnapshots, because a Kubernetes cluster can be without them.
	snapshotPollInterval = 3 * time.Second
	// snapshotCopyInterval is the same while the storage provider copies the data, which can take hours
	snapshotCopyInterval = 30 * time.Second

	// snapshotClusterLabel has the UID of the BGCluster that a VolumeSnapshot belongs to
	snapshotClusterLabel = "bgbackup.bestgres.io/cluster-uid"
	// snapshotBackupLabel has the UID of its BGBackup
	snapshotBackupLabel = "bgbackup.bestgres.io/uid"
	// snapshotRestoreAnnotation has what to put in spec.restore. A VolumeSnapshot without it is not
	// complete. It outlives the BGCluster and the BGBackup.
	snapshotRestoreAnnotation = "bgbackup.bestgres.io/restore"
)

var volumeSnapshotKind = schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshot"}

// SnapshotReconciler takes the VolumeSnapshots for BGBackups of the type snapshot, and deletes old ones.
// The controller in the primary's pod puts Postgres in backup mode around it.
type SnapshotReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads from the API server, because a stale cache must not make it delete a snapshot
	APIReader client.Reader
}

//+kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;create;patch;delete,namespace="{{ .Release.Namespace }}"

func (r *SnapshotReconciler) uncached() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *SnapshotReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, req.NamespacedName, bgCluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if bgCluster.Spec.Backup == nil || !bgCluster.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	backups, err := snapshotBackups(ctx, r.Client, bgCluster)
	if err != nil || len(backups) == 0 && bgCluster.Spec.Backup.Snapshots == nil {
		return ctrl.Result{}, err
	}

	var next time.Duration
	for i := range backups {
		backup := &backups[i]
		if backup.Status.Phase != bestgresv1.BackupRunning || backup.Status.Snapshot == nil {
			continue
		}
		before := backup.DeepCopy()
		wait, err := r.advance(ctx, bgCluster, backup)
		if err != nil {
			return ctrl.Result{}, err
		}
		next = soonest(next, wait)
		if equality.Semantic.DeepEqual(before.Status, backup.Status) {
			continue
		}
		// The pod can have given up on this attempt meanwhile. Then this fails and is tried again.
		if err := r.Status().Patch(ctx, backup, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if err := r.cleanUp(ctx, bgCluster); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// snapshotBackups returns the BGBackups of the type snapshot of a cluster
func snapshotBackups(ctx context.Context, reader client.Reader, bgCluster *bestgresv1.BGCluster) ([]bestgresv1.BGBackup, error) {
	list := &bestgresv1.BGBackupList{}
	if err := reader.List(ctx, list, client.InNamespace(bgCluster.Namespace)); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(backup bestgresv1.BGBackup) bool {
		return backup.Spec.Type != bestgresv1.BackupSnapshot || !backup.BelongsTo(bgCluster)
	}), nil
}

// advance does the operator's part of a snapshot, and changes the status of the backup accordingly. It
// returns when to look again.
func (r *SnapshotReconciler) advance(ctx context.Context, bgCluster *bestgresv1.BGCluster, backup *bestgresv1.BGBackup) (time.Duration, error) {
	status := backup.Status.Snapshot
	refuse := func(format string, values ...any) (time.Duration, error) {
		status.Step, status.Message = bestgresv1.SnapshotRefused, fmt.Sprintf(format, values...)
		return 0, nil
	}
	switch status.Step {
	case bestgresv1.SnapshotRequested:
		snapshot, err := r.take(ctx, bgCluster, backup)
		switch {
		case meta.IsNoMatchError(err):
			return refuse("this Kubernetes cluster has no VolumeSnapshots. It needs their CRDs, the snapshot controller and a storage driver that supports them")
		case errors.IsForbidden(err) || errors.IsInvalid(err):
			return refuse("%v", err)
		case err != nil:
			return 0, err
		case snapshot == nil:
			return refuse("%s is not a pod of this cluster, or this backup has a snapshot already", backup.Status.Pod)
		}
		status.Name = snapshot.GetName()
		// Drivers return the time as soon as later writes are not included any more
		if taken := snapshotTime(snapshot); taken != nil {
			status.Step, status.Time, status.Message = bestgresv1.SnapshotTaken, taken, ""
			return 0, nil // the change by the pod comes back here
		}
		// The snapshot controller tries again on its own
		status.Message, _, _ = unstructured.NestedString(snapshot.Object, "status", "error", "message")
		return snapshotPollInterval, nil

	case bestgresv1.SnapshotArchived:
		snapshot := newVolumeSnapshot()
		err := r.uncached().Get(ctx, types.NamespacedName{Name: status.Name, Namespace: backup.Namespace}, snapshot)
		if client.IgnoreNotFound(err) != nil {
			return 0, err
		}
		fail := func(reason string) (time.Duration, error) {
			backup.Status.Phase, backup.Status.Error = bestgresv1.BackupFailed, reason
			backup.Status.CompletionTime = ptr.To(metav1.Now())
			return 0, nil
		}
		if err != nil || snapshot.GetLabels()[snapshotBackupLabel] != string(backup.UID) {
			return fail("the VolumeSnapshot " + status.Name + " was deleted before it was complete")
		}
		if ready, _, _ := unstructured.NestedBool(snapshot.Object, "status", "readyToUse"); !ready {
			status.Message = "the storage provider is still copying the data"
			if message, _, _ := unstructured.NestedString(snapshot.Object, "status", "error", "message"); message != "" {
				status.Message = message
			}
			return snapshotCopyInterval, nil
		}
		restore := &bestgresv1.RestoreSpec{
			Repository: *bgCluster.Spec.Backup.Repository.DeepCopy(),
			ProcessMax: bgCluster.Spec.Backup.ProcessMax,
			Snapshot:   &bestgresv1.SnapshotSource{Name: status.Name, ID: backup.SnapshotID(), LabelFile: status.LabelFile},
		}
		restore.Repository.Path = pgbackrest.RepositoryPath(bgCluster)
		text, err := json.Marshal(restore)
		if err != nil {
			return 0, err
		}
		original := snapshot.DeepCopy()
		annotations := snapshot.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[snapshotRestoreAnnotation] = string(text)
		snapshot.SetAnnotations(annotations)
		if err := r.Patch(ctx, snapshot, client.MergeFrom(original)); err != nil {
			return 0, err
		}
		status.Message = ""
		backup.Status.Phase, backup.Status.Restore = bestgresv1.BackupCompleted, restore
		backup.Status.CompletionTime = ptr.To(metav1.Now())
		if size, err := snapshotSize(snapshot); err == nil {
			backup.Status.DatabaseBytes = size.Value()
		}
		log.FromContext(ctx).Info("Completed snapshot", "BGBackup.Name", backup.Name, "VolumeSnapshot.Name", status.Name)
	}
	return 0, nil
}

// take returns the VolumeSnapshot of the latest attempt, and creates it if it does not exist. It returns
// nil if it refuses to. A pod that was broken into can write anything in the status, so that must not lead
// to snapshots of other volumes, or to so many that they push out the good ones.
func (r *SnapshotReconciler) take(ctx context.Context, bgCluster *bestgresv1.BGCluster, backup *bestgresv1.BGBackup) (*unstructured.Unstructured, error) {
	if podCount(bgCluster, backup.Status.Pod) == 0 {
		return nil, nil
	}
	existing, err := r.snapshots(ctx, bgCluster, client.MatchingLabels{snapshotBackupLabel: string(backup.UID)})
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("%s-%.8s-%d", backup.Name, backup.UID, backup.Status.Attempts)
	for i := range existing {
		if isComplete(&existing[i]) {
			return nil, nil
		}
		if existing[i].GetName() == name {
			return &existing[i], nil
		}
	}

	snapshot := newVolumeSnapshot()
	snapshot.SetName(name)
	snapshot.SetNamespace(backup.Namespace)
	// It has no owner, because it is needed most when the others are gone
	snapshot.SetLabels(map[string]string{
		snapshotClusterLabel: string(bgCluster.UID),
		snapshotBackupLabel:  string(backup.UID),
	})
	spec := map[string]any{"source": map[string]any{"persistentVolumeClaimName": dataVolume + "-" + backup.Status.Pod}}
	if settings := bgCluster.Spec.Backup.Snapshots; settings != nil && settings.ClassName != "" {
		spec["volumeSnapshotClassName"] = settings.ClassName
	}
	snapshot.Object["spec"] = spec
	log.FromContext(ctx).Info("Taking snapshot", "BGBackup.Name", backup.Name, "VolumeSnapshot.Name", name)
	return snapshot, r.Create(ctx, snapshot)
}

// cleanUp deletes snapshots of attempts that failed, and complete ones beyond the number to keep. Like
// backups in the repository, snapshots stay when their BGBackup or BGCluster is deleted.
func (r *SnapshotReconciler) cleanUp(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	snapshots, err := r.snapshots(ctx, bgCluster)
	if meta.IsNoMatchError(err) || err == nil && len(snapshots) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	backups, err := snapshotBackups(ctx, r.uncached(), bgCluster)
	if err != nil {
		return err
	}
	running := map[string]bool{}
	for i := range backups {
		if status := backups[i].Status; status.Phase == bestgresv1.BackupRunning && status.Snapshot != nil {
			running[status.Snapshot.Name] = true
			running[fmt.Sprintf("%s-%.8s-%d", backups[i].Name, backups[i].UID, status.Attempts)] = true
		}
	}

	complete := []*unstructured.Unstructured{}
	for i := range snapshots {
		snapshot := &snapshots[i]
		if isComplete(snapshot) {
			complete = append(complete, snapshot)
		} else if !running[snapshot.GetName()] {
			if err := r.deleteSnapshot(ctx, snapshot, "it is not complete"); err != nil {
				return err
			}
		}
	}
	if settings := bgCluster.Spec.Backup.Snapshots; settings != nil {
		slices.SortStableFunc(complete, func(a, b *unstructured.Unstructured) int {
			return b.GetCreationTimestamp().Compare(a.GetCreationTimestamp().Time)
		})
		for _, snapshot := range complete[min(len(complete), int(max(1, settings.Keep))):] {
			if err := r.deleteSnapshot(ctx, snapshot, "there are enough newer ones"); err != nil {
				return err
			}
			snapshot.SetDeletionTimestamp(ptr.To(metav1.Now()))
		}
	}

	exists := map[string]bool{}
	for _, snapshot := range complete {
		exists[snapshot.GetName()] = snapshot.GetDeletionTimestamp() == nil
	}
	for i := range backups {
		backup := &backups[i]
		if backup.Status.Phase != bestgresv1.BackupCompleted || backup.Status.Snapshot == nil || exists[backup.Status.Snapshot.Name] {
			continue
		}
		original := backup.DeepCopy()
		backup.Status.Phase, backup.Status.Restore = bestgresv1.BackupExpired, nil
		backup.Status.Snapshot.Message = "the VolumeSnapshot was deleted"
		if err := r.Status().Patch(ctx, backup, client.MergeFrom(original)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *SnapshotReconciler) deleteSnapshot(ctx context.Context, snapshot *unstructured.Unstructured, reason string) error {
	if snapshot.GetDeletionTimestamp() != nil {
		return nil
	}
	log.FromContext(ctx).Info("Deleting VolumeSnapshot, because "+reason, "VolumeSnapshot.Name", snapshot.GetName())
	return client.IgnoreNotFound(r.Delete(ctx, snapshot, client.Preconditions{UID: ptr.To(snapshot.GetUID())}))
}

// snapshots returns the VolumeSnapshots of a cluster. Clients do not cache objects of this kind.
func (r *SnapshotReconciler) snapshots(ctx context.Context, bgCluster *bestgresv1.BGCluster, options ...client.ListOption) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(volumeSnapshotKind.GroupVersion().WithKind(volumeSnapshotKind.Kind + "List"))
	err := r.uncached().List(ctx, list, append(options, client.InNamespace(bgCluster.Namespace),
		client.MatchingLabels{snapshotClusterLabel: string(bgCluster.UID)})...)
	return list.Items, err
}

func newVolumeSnapshot() *unstructured.Unstructured {
	snapshot := &unstructured.Unstructured{Object: map[string]any{}}
	snapshot.SetGroupVersionKind(volumeSnapshotKind)
	return snapshot
}

func isComplete(snapshot *unstructured.Unstructured) bool {
	return snapshot.GetAnnotations()[snapshotRestoreAnnotation] != ""
}

// snapshotTime is when the snapshot was taken, or nil as long as it was not
func snapshotTime(snapshot *unstructured.Unstructured) *metav1.Time {
	text, _, _ := unstructured.NestedString(snapshot.Object, "status", "creationTime")
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return nil
	}
	return ptr.To(metav1.NewTime(at))
}

// snapshotSize is the smallest volume that the snapshot fits on
func snapshotSize(snapshot *unstructured.Unstructured) (resource.Quantity, error) {
	text, _, _ := unstructured.NestedString(snapshot.Object, "status", "restoreSize")
	return resource.ParseQuantity(text)
}

// SetupWithManager sets up the controller with the Manager.
func (r *SnapshotReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("snapshot").
		For(&bestgresv1.BGCluster{}).
		Watches(&bestgresv1.BGBackup{}, handler.EnqueueRequestsFromMapFunc(bgClusterOfBackup)).
		Complete(r)
}

// reconcileRestoredVolume makes the volume of the first instance from a snapshot, before the StatefulSet
// would make an empty one. The controller in the pod does the rest. It only does so for a cluster that
// never had a volume, because later the snapshot is outdated.
func (r *BGClusterReconciler) reconcileRestoredVolume(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	if bgCluster.Spec.Restore == nil || bgCluster.Spec.Restore.Snapshot == nil || bgCluster.Annotations[initializedAnnotation] == "true" ||
		wantedInstances(bgCluster) == 0 || !bgCluster.DeletionTimestamp.IsZero() {
		return nil
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := r.uncached().List(ctx, claims, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return err
	}
	for i := range claims.Items {
		if claims.Items[i].Name != dataClaimName(bgCluster, claims.Items[i].Name) {
			continue
		}
		if claims.Items[i].DeletionTimestamp != nil {
			return fmt.Errorf("waiting for the volume %s of a deleted cluster to go away", claims.Items[i].Name)
		}
		return nil
	}
	if err := r.checkExists(ctx, bgCluster); err != nil {
		return err
	}

	name := bgCluster.Spec.Restore.Snapshot.Name
	snapshot := newVolumeSnapshot()
	err := r.uncached().Get(ctx, types.NamespacedName{Name: name, Namespace: bgCluster.Namespace}, snapshot)
	switch {
	case meta.IsNoMatchError(err):
		return fmt.Errorf("this Kubernetes cluster has no VolumeSnapshots")
	case errors.IsNotFound(err):
		return fmt.Errorf("there is no VolumeSnapshot %s in this namespace", name)
	case err != nil:
		return err
	}
	for _, claim := range r.createVolumeClaimTemplates(bgCluster) {
		if claim.Name != dataVolume {
			continue
		}
		wanted := claim.Spec.Resources.Requests[corev1.ResourceStorage]
		if size, err := snapshotSize(snapshot); err == nil && wanted.Cmp(size) < 0 {
			return fmt.Errorf("persistentVolumeSize has to be at least %s, the size of the VolumeSnapshot %s", size.String(), name)
		}
		claim.Name = dataVolume + "-" + bgCluster.Name + "-0"
		claim.Namespace = bgCluster.Namespace
		claim.Labels = labelsForBGCluster(bgCluster) // like the StatefulSet does
		claim.Spec.DataSource = &corev1.TypedLocalObjectReference{
			APIGroup: ptr.To(volumeSnapshotKind.Group), Kind: volumeSnapshotKind.Kind, Name: name,
		}
		ctrl.LoggerFrom(ctx).Info("Creating volume from snapshot", "PersistentVolumeClaim.Name", claim.Name, "VolumeSnapshot.Name", name)
		return client.IgnoreAlreadyExists(r.Create(ctx, &claim))
	}
	return nil
}
