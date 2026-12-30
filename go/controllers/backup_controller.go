package controllers

import (
	"context"
	"fmt"
	"reflect"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	"github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// missedScheduleLimit is how late a scheduled backup may start, for example after the
// operator was down. It is short so that editing a schedule does not start a backup.
const missedScheduleLimit = time.Hour

// BackupReconciler writes each cluster's pgBackRest configuration and creates its scheduled
// BGBackups. The controller in the primary's pod runs them.
type BackupReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Now    func() time.Time
}

//+kubebuilder:rbac:groups=bestgres.io,resources=bgbackups,verbs=get;list;watch;create;update;patch;delete,namespace="{{ .Release.Namespace }}"
//+kubebuilder:rbac:groups=bestgres.io,resources=bgbackups/status,verbs=get;update;patch,namespace="{{ .Release.Namespace }}"

func (r *BackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	bgCluster := &bestgresv1.BGCluster{}
	if err := r.Get(ctx, req.NamespacedName, bgCluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !usesPgbackrest(bgCluster) || !bgCluster.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	if err := r.reconcileConfigSecret(ctx, bgCluster); err != nil {
		return ctrl.Result{}, r.reportError(ctx, bgCluster, err)
	}
	if err := r.reconcileStandbyStatus(ctx, bgCluster); err != nil {
		return ctrl.Result{}, err
	}
	// A standby has nothing of its own to back up. The first backup starts when it is promoted.
	if bgCluster.Spec.Backup == nil || followsSource(bgCluster) {
		return ctrl.Result{}, nil
	}
	next, err := r.reconcileSchedules(ctx, bgCluster)
	if err != nil {
		return ctrl.Result{}, r.reportError(ctx, bgCluster, err)
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// reportError shows a configuration problem on the cluster and returns it for a retry.
func (r *BackupReconciler) reportError(ctx context.Context, bgCluster *bestgresv1.BGCluster, cause error) error {
	if errors.IsConflict(cause) {
		return cause
	}
	before := bgCluster.DeepCopy()
	if bgCluster.Status.Nodes == nil {
		bgCluster.Status.Nodes = []string{}
	}
	if bgCluster.Spec.Standby != nil && (bgCluster.Status.Standby == nil || bgCluster.Status.Standby.Phase != bestgresv1.StandbyPromoted) {
		if bgCluster.Status.Standby == nil {
			bgCluster.Status.Standby = &bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyCreating}
		}
		bgCluster.Status.Standby.Message = cause.Error()
	} else {
		if bgCluster.Status.Backup == nil {
			bgCluster.Status.Backup = &bestgresv1.ClusterBackupStatus{}
		}
		bgCluster.Status.Backup.Message = cause.Error()
	}
	if err := r.Status().Patch(ctx, bgCluster, client.MergeFrom(before)); err != nil {
		log.FromContext(ctx).Error(err, "Unable to report the backup problem")
	}
	return cause
}

func (r *BackupReconciler) reconcileConfigSecret(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	data := map[string][]byte{}
	backup, restore, standby := bgCluster.Spec.Backup, bgCluster.Spec.Restore, bgCluster.Spec.Standby

	if source := sourceRepository(bgCluster); backup != nil && source != nil && sameRepository(bgCluster, source) {
		return fmt.Errorf("this cluster and its source use the same repository path %s; give this cluster its own backup.repository.path so that it cannot damage the source backups", source.Path)
	}

	if backup != nil {
		creds, err := r.readCredentials(ctx, bgCluster.Namespace, backup.Repository)
		if err != nil {
			return err
		}
		conf, err := pgbackrest.BackupConfig(bgCluster, creds)
		if err != nil {
			return fmt.Errorf("invalid backup settings: %w", err)
		}
		data[pgbackrest.ConfigKey] = []byte(conf)
		if creds.CA != "" {
			data[pgbackrest.CAKey] = []byte(creds.CA)
		}
	}
	if restore != nil {
		creds, err := r.readCredentials(ctx, bgCluster.Namespace, restore.Repository)
		if err != nil {
			return err
		}
		conf, err := pgbackrest.RestoreConfig(restore, creds)
		if err != nil {
			return fmt.Errorf("invalid restore settings: %w", err)
		}
		data[pgbackrest.RestoreConfigKey] = []byte(conf)
		if creds.CA != "" {
			data[pgbackrest.RestoreCAKey] = []byte(creds.CA)
		}
	}

	if standby != nil {
		creds, err := r.readCredentials(ctx, bgCluster.Namespace, standby.Repository)
		if err != nil {
			return err
		}
		conf, err := pgbackrest.StandbyConfig(standby, creds)
		if err != nil {
			return fmt.Errorf("invalid standby settings: %w", err)
		}
		data[pgbackrest.RestoreConfigKey] = []byte(conf)
		if creds.CA != "" {
			data[pgbackrest.RestoreCAKey] = []byte(creds.CA)
		}
	}

	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: pgbackrest.SecretName(bgCluster.Name), Namespace: bgCluster.Namespace}
	err := r.Get(ctx, key, secret)
	if errors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      key.Name,
				Namespace: key.Namespace,
				Labels:    labelsForBGCluster(bgCluster),
			},
			Data: data,
		}
		if err := ctrl.SetControllerReference(bgCluster, secret, r.Scheme); err != nil {
			return err
		}
		return r.Create(ctx, secret)
	}
	if err != nil {
		return err
	}
	if !metav1.IsControlledBy(secret, bgCluster) {
		return fmt.Errorf("secret %s already exists and does not belong to this cluster", secret.Name)
	}
	if reflect.DeepEqual(secret.Data, data) {
		return nil
	}
	secret.Data = data
	return r.Update(ctx, secret)
}

// sourceRepository returns the backups of the cluster that this one was made from, if there is one.
func sourceRepository(bgCluster *bestgresv1.BGCluster) *bestgresv1.BackupRepository {
	switch {
	case bgCluster.Spec.Restore != nil:
		return &bgCluster.Spec.Restore.Repository
	case bgCluster.Spec.Standby != nil:
		return &bgCluster.Spec.Standby.Repository
	}
	return nil
}

func sameRepository(bgCluster *bestgresv1.BGCluster, from *bestgresv1.BackupRepository) bool {
	to := bgCluster.Spec.Backup.Repository
	return to.S3.Endpoint == from.S3.Endpoint && to.S3.Bucket == from.S3.Bucket &&
		pgbackrest.RepositoryPath(bgCluster) == from.Path
}

func (r *BackupReconciler) readCredentials(ctx context.Context, namespace string, repo bestgresv1.BackupRepository) (pgbackrest.Credentials, error) {
	creds := pgbackrest.Credentials{}
	for _, ref := range []struct {
		secret, key string
		value       *string
	}{
		{repo.S3.CredentialsSecret, "access-key-id", &creds.AccessKeyID},
		{repo.S3.CredentialsSecret, "secret-access-key", &creds.SecretAccessKey},
		{repo.S3.CASecret, "ca.crt", &creds.CA},
		{repo.EncryptionSecret, "passphrase", &creds.Passphrase},
	} {
		if ref.secret == "" {
			continue
		}
		secret := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Name: ref.secret, Namespace: namespace}, secret); err != nil {
			return creds, fmt.Errorf("reading backup secret %s: %w", ref.secret, err)
		}
		if len(secret.Data[ref.key]) == 0 {
			return creds, fmt.Errorf("backup secret %s has no key %q", ref.secret, ref.key)
		}
		*ref.value = string(secret.Data[ref.key])
	}
	return creds, nil
}

// reconcileSchedules creates any backup that is due and returns the time until the next one.
func (r *BackupReconciler) reconcileSchedules(ctx context.Context, bgCluster *bestgresv1.BGCluster) (time.Duration, error) {
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now().UTC()
	}

	backups := &bestgresv1.BGBackupList{}
	if err := r.List(ctx, backups, client.InNamespace(bgCluster.Namespace)); err != nil {
		return 0, err
	}
	hasBackup := false
	for i := range backups.Items {
		// A snapshot is no replacement for the first backup in the repository
		hasBackup = hasBackup || backups.Items[i].Spec.Type != bestgresv1.BackupSnapshot && backups.Items[i].BelongsTo(bgCluster)
	}
	if !hasBackup {
		if err := r.createBackup(ctx, bgCluster, bgCluster.Name+"-initial", bestgresv1.BackupFull); err != nil {
			return 0, err
		}
	}

	var wait time.Duration
	for _, s := range bgCluster.Spec.Backup.Schedules {
		schedule, err := cron.ParseStandard(s.Cron)
		if err != nil {
			return 0, fmt.Errorf("invalid backup schedule %q: %w", s.Cron, err)
		}
		if s.Type == bestgresv1.BackupSnapshot && bgCluster.Spec.Backup.Snapshots == nil {
			return 0, fmt.Errorf("the backup schedule %q takes snapshots, which needs backup.snapshots", s.Cron)
		}
		if due := lastDue(schedule, now); hasBackup && due.After(bgCluster.CreationTimestamp.Time) {
			name := fmt.Sprintf("%s-%s-%s", bgCluster.Name, s.Type, due.Format("200601021504"))
			if err := r.createBackup(ctx, bgCluster, name, s.Type); err != nil {
				return 0, err
			}
		}
		if next := schedule.Next(now); !next.IsZero() && (wait == 0 || next.Sub(now) < wait) {
			wait = next.Sub(now)
		}
	}
	return wait, nil
}

// lastDue returns the latest scheduled time that is not after now, or zero if there is none
// within missedScheduleLimit.
func lastDue(schedule cron.Schedule, now time.Time) time.Time {
	var due time.Time
	for t := schedule.Next(now.Add(-missedScheduleLimit)); !t.IsZero() && !t.After(now); t = schedule.Next(t) {
		due = t
	}
	return due
}

func (r *BackupReconciler) createBackup(ctx context.Context, bgCluster *bestgresv1.BGCluster, name string, backupType bestgresv1.BackupType) error {
	backup := &bestgresv1.BGBackup{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: bgCluster.Namespace,
			Labels:    map[string]string{bestgresv1.ScheduledBackupLabel: "true"},
		},
		Spec: bestgresv1.BGBackupSpec{BGCluster: bgCluster.Name, Type: backupType},
	}
	if err := ctrl.SetControllerReference(bgCluster, backup, r.Scheme); err != nil {
		return err
	}
	return client.IgnoreAlreadyExists(r.Create(ctx, backup))
}

// clustersUsingSecret finds the clusters to update when a Secret changes, so that rotated
// credentials take effect without a restart.
func (r *BackupReconciler) clustersUsingSecret(ctx context.Context, secret client.Object) []reconcile.Request {
	clusters := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, clusters, client.InNamespace(secret.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "Unable to list clusters for a changed secret")
		return nil
	}
	var requests []reconcile.Request
	for _, c := range clusters.Items {
		var repos []bestgresv1.BackupRepository
		if c.Spec.Backup != nil {
			repos = append(repos, c.Spec.Backup.Repository)
		}
		if source := sourceRepository(&c); source != nil {
			repos = append(repos, *source)
		}
		if c.Spec.Standby != nil && c.Spec.Standby.CredentialsSecret == secret.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
			continue
		}
		for _, repo := range repos {
			switch secret.GetName() {
			case repo.S3.CredentialsSecret, repo.S3.CASecret, repo.EncryptionSecret, pgbackrest.SecretName(c.Name):
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&c)})
			}
		}
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *BackupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("backup").
		For(&bestgresv1.BGCluster{}).
		Owns(&bestgresv1.BGBackup{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.clustersUsingSecret)).
		Complete(r)
}
