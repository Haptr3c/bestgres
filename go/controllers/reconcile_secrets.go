package controllers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// rotateAnnotation on a Secret with generated passwords asks for new ones. The operator removes it.
	rotateAnnotation = "bestgres.io/rotate"
	// rotateRevoke ends the previous password of a user at once, instead of after the grace period
	rotateRevoke = "revoke"

	// applyDelay is how long the pods of a sharded cluster have to notice new passwords, before all of them
	// change them at the same moment. They look every 10 seconds.
	applyDelay = 30 * time.Second
	// accessPollInterval is how soon the operator looks again while the pods apply something
	accessPollInterval = 5 * time.Second
)

// sharedCredentialKeys are the passwords that a standby must have from its source
var sharedCredentialKeys = []string{access.SuperuserKey, access.ReplicationKey, access.AdminKey}

var credentialKeys = append(slices.Clone(sharedCredentialKeys), access.PoolerKey)

// credentialsPlan says where the passwords of the built-in users come from
type credentialsPlan struct {
	name   string
	labels map[string]string
	// source is a Secret to copy passwords from, and field is where the user set it
	source, field string
	// vault has the passwords, and session is the way there
	vault   *bestgresv1.VaultSecret
	session *vaultSession
	// follow is set for a standby. Its roles are a copy of the source's, so no password can be its own.
	standby, follow bool
	rotateEvery     time.Duration
	sharded         bool
}

func (r *BGClusterReconciler) reconcileSecret(ctx context.Context, bgCluster *bestgresv1.BGCluster) (credentialsState, error) {
	// Members of a sharded cluster use the Secret owned by the BGShardedCluster
	if bgCluster.Labels[bgClusterPartOfLabel] != "" {
		return credentialsState{}, nil
	}
	plan := planCredentials(bgCluster.Spec.Credentials)
	plan.session = r.vaultSession(ctx, bgCluster)
	plan.name, plan.labels = credentialsSecretName(bgCluster), labelsForBGCluster(bgCluster)
	if standby := bgCluster.Spec.Standby; standby != nil {
		plan.followStandby(standby.CredentialsSecret, followsSource(bgCluster))
	}
	return reconcileCredentials(ctx, r.Client, r.Scheme, bgCluster, plan, time.Now())
}

func (r *BGShardedClusterReconciler) reconcileSecret(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster) (credentialsState, error) {
	plan := planCredentials(bgShardedCluster.Spec.Credentials)
	plan.session = r.vaultSession(ctx, bgShardedCluster)
	plan.name, plan.sharded = shardedCredentialsSecretName(bgShardedCluster.Name), true
	plan.labels = map[string]string{bgClusterPartOfLabel: bgShardedCluster.Name}
	if standby := bgShardedCluster.Spec.Standby; standby != nil {
		plan.followStandby(standby.CredentialsSecret, followsShardedSource(bgShardedCluster))
	}
	return reconcileCredentials(ctx, r.Client, r.Scheme, bgShardedCluster, plan, time.Now())
}

func planCredentials(spec *bestgresv1.CredentialsSpec) credentialsPlan {
	plan := credentialsPlan{field: "credentials.secret", rotateEvery: spec.GetRotateEvery()}
	if spec != nil {
		plan.source, plan.vault = spec.Secret, spec.Vault
	}
	return plan
}

// followStandby takes the passwords of the source cluster. After the promotion they only matter for
// a Secret that has to be created again, unless spec.credentials names another one.
func (p *credentialsPlan) followStandby(secret string, following bool) {
	if following || p.source == "" && p.vault == nil {
		p.vault = nil
		p.source, p.field, p.standby, p.follow = secret, "standby.credentialsSecret", true, following
	}
}

// credentialsState is the result of reconcileCredentials
type credentialsState struct {
	// next is when to look again
	next time.Duration
	// problem is why the cluster keeps the passwords it has
	problem string
}

// reconcileCredentials creates the Secret with the passwords of the built-in users, copies the ones that
// come from another Secret, and replaces the generated ones when it is time. The pods read the Secret and
// change the passwords in the database.
func reconcileCredentials(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, plan credentialsPlan, now time.Time) (state credentialsState, err error) {
	secret := &corev1.Secret{}
	err = c.Get(ctx, client.ObjectKey{Name: plan.name, Namespace: owner.GetNamespace()}, secret)
	if client.IgnoreNotFound(err) != nil {
		return state, err
	}
	exists := err == nil
	if !exists {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: plan.name, Namespace: owner.GetNamespace(), Labels: plan.labels},
			Type:       corev1.SecretTypeOpaque,
		}
	}
	before := secret.DeepCopy()
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}

	unknown := false
	given, poll, err := givenPasswords(ctx, c, owner.GetNamespace(), plan)
	if err != nil {
		complete := !slices.ContainsFunc(sharedCredentialKeys, func(key string) bool { return len(secret.Data[key]) == 0 })
		if !complete {
			return state, err
		}
		if plan.vault == nil && !apierrors.IsNotFound(err) && !errors.Is(err, errNoSuchKey) {
			return state, err
		}
		if !errors.Is(err, errVaultPending) {
			state.problem = "the passwords of the built-in users are not updated: " + err.Error()
		}
		// The cluster keeps the passwords it has
		ctrl.LoggerFrom(ctx).Info("Not updating the passwords", "Reason", err.Error())
		given, unknown = nil, true
	}
	if !plan.standby || plan.follow || !exists {
		maps.Copy(secret.Data, given)
	}

	generated := func(key string) bool {
		// While the given ones cannot be read, nobody knows which ones they are
		return !plan.follow && (plan.standby || len(given[key]) == 0 && (!unknown || key == access.PoolerKey))
	}
	lastRotation := access.RotatedAt(secret.Annotations)
	if lastRotation.IsZero() {
		lastRotation = secret.CreationTimestamp.Time
	}
	_, requested := secret.Annotations[rotateAnnotation]
	due := plan.rotateEvery > 0 && !now.Before(lastRotation.Add(plan.rotateEvery))
	rotate := exists && !plan.follow && (requested || due)
	for _, key := range credentialKeys {
		if len(secret.Data[key]) > 0 && !(rotate && generated(key)) {
			continue
		}
		if key == access.PoolerKey && rotate {
			if now.Before(access.RotatedAt(secret.Annotations).Add(access.PoolerGracePeriod)) {
				continue // The poolers may still use the previous user, which would get the new password
			}
			secret.Data[access.PoolerUsernameKey] = []byte(pgbouncer.OtherUser(poolerUser(secret)))
		}
		if secret.Data[key], err = randomPassword(); err != nil {
			return state, err
		}
	}
	if rotate {
		delete(secret.Annotations, rotateAnnotation)
	}

	if exists && !reflect.DeepEqual(before.Data, secret.Data) {
		if secret.Annotations == nil {
			secret.Annotations = map[string]string{}
		}
		for _, key := range sharedCredentialKeys {
			if !plan.sharded || plan.follow || string(before.Data[key]) == string(secret.Data[key]) {
				continue
			}
			secret.Annotations[access.ApplyAtAnnotation] = now.Add(applyDelay).UTC().Format(time.RFC3339)
		}
		// Not for a password that was only missing, like the one of the pooler in clusters from before it
		if slices.ContainsFunc(credentialKeys, func(key string) bool {
			return len(before.Data[key]) > 0 && string(before.Data[key]) != string(secret.Data[key])
		}) {
			secret.Annotations[access.RotatedAtAnnotation] = now.UTC().Format(time.RFC3339)
			lastRotation = now
			ctrl.LoggerFrom(ctx).Info("Changing the passwords of the built-in users", "Secret.Name", plan.name)
		}
	}
	if !metav1.IsControlledBy(secret, owner) {
		if err := ctrl.SetControllerReference(owner, secret, scheme); err != nil {
			return state, err
		}
	}

	state.next = poll
	if plan.rotateEvery > 0 && !plan.follow {
		if !exists {
			lastRotation = now
		}
		state.next = soonest(poll, max(lastRotation.Add(plan.rotateEvery).Sub(now), time.Second))
	}
	if !exists {
		ctrl.LoggerFrom(ctx).Info("Creating credentials Secret", "Secret.Name", plan.name)
		return state, c.Create(ctx, secret)
	}
	if reflect.DeepEqual(before, secret) {
		return state, nil
	}
	return state, c.Update(ctx, secret)
}

// givenPasswords reads the passwords that come from another Secret. A standby needs all of them, except for
// the one of the pooler, which its source lacks if it is from before Bestgres had a pooler. The duration is when to look
// again.
func givenPasswords(ctx context.Context, c client.Client, namespace string, plan credentialsPlan) (map[string][]byte, time.Duration, error) {
	if plan.vault != nil {
		return plan.session.readCredentials(*plan.vault)
	}
	if plan.source == "" {
		return nil, 0, nil
	}
	source := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Name: plan.source, Namespace: namespace}, source); err != nil {
		return nil, 0, fmt.Errorf("reading the passwords from %s: %w", plan.field, err)
	}
	given := map[string][]byte{}
	for _, key := range sharedCredentialKeys {
		if len(source.Data[key]) > 0 {
			given[key] = source.Data[key]
		} else if plan.standby {
			return nil, 0, fmt.Errorf("%s %s %w %q", plan.field, plan.source, errNoSuchKey, key)
		}
	}
	if len(given) == 0 {
		return nil, 0, fmt.Errorf("%s %s %w %q, %q or %q", plan.field, plan.source, errNoSuchKey,
			access.SuperuserKey, access.ReplicationKey, access.AdminKey)
	}
	if plan.standby && len(source.Data[access.PoolerKey]) > 0 {
		given[access.PoolerKey] = source.Data[access.PoolerKey]
		given[access.PoolerUsernameKey] = []byte(poolerUser(source))
	}
	return given, 0, nil
}

// poolerUser is the role that PgBouncer logs in with. Secrets from before rotations do not name it.
func poolerUser(secret *corev1.Secret) string {
	return cmp.Or(string(secret.Data[access.PoolerUsernameKey]), pgbouncer.User)
}

func randomPassword() ([]byte, error) {
	password, err := generateRandomPassword(24)
	return []byte(password), err
}

// appliedByPrimaries returns what the primaries of these clusters did with the Secrets, or false if one of
// them has no primary now
func appliedByPrimaries(ctx context.Context, c client.Client, namespace string, clusters []string) ([]access.Applied, bool, error) {
	reports := []access.Applied{}
	for _, name := range clusters {
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{bgClusterNameLabel: name, roleLabel: primaryRole}); err != nil {
			return nil, false, err
		}
		found := false
		for i := range pods.Items {
			if pods.Items[i].DeletionTimestamp == nil {
				reports, found = append(reports, access.ReadApplied(pods.Items[i].Annotations)), true
			}
		}
		if !found {
			return nil, false, nil
		}
	}
	return reports, true, nil
}

// soonest returns the shortest of the durations that are set
func soonest(durations ...time.Duration) time.Duration {
	result := time.Duration(0)
	for _, duration := range durations {
		if duration > 0 && (result == 0 || duration < result) {
			result = duration
		}
	}
	return result
}
