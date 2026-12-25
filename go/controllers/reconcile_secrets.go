package controllers

import (
	"context"
	"slices"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const poolerPasswordKey = "pooler-password"

// sharedCredentialKeys are the passwords that a standby must have from its source
var sharedCredentialKeys = []string{"superuser-password", "replication-password", "admin-password"}

var credentialKeys = append(slices.Clone(sharedCredentialKeys), poolerPasswordKey)

func (r *BGClusterReconciler) reconcileSecret(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	// Members of a sharded cluster use the Secret owned by the BGShardedCluster
	if bgCluster.Labels[bgClusterPartOfLabel] != "" {
		return nil
	}
	newPassword := randomPassword
	if bgCluster.Spec.Standby != nil {
		newPassword = func(key string) ([]byte, error) {
			return standbyPassword(ctx, r.Client, bgCluster.Namespace, bgCluster.Spec.Standby.CredentialsSecret, key)
		}
	}
	return ensureCredentialsSecret(ctx, r.Client, r.Scheme, bgCluster, credentialsSecretName(bgCluster), labelsForBGCluster(bgCluster), newPassword)
}

func (r *BGShardedClusterReconciler) reconcileSecret(ctx context.Context, bgShardedCluster *bestgresv1.BGShardedCluster) error {
	labels := map[string]string{bgClusterPartOfLabel: bgShardedCluster.Name}
	newPassword := randomPassword
	if standby := bgShardedCluster.Spec.Standby; standby != nil {
		newPassword = func(key string) ([]byte, error) {
			return standbyPassword(ctx, r.Client, bgShardedCluster.Namespace, standby.CredentialsSecret, key)
		}
	}
	return ensureCredentialsSecret(ctx, r.Client, r.Scheme, bgShardedCluster, shardedCredentialsSecretName(bgShardedCluster.Name), labels, newPassword)
}

func randomPassword(string) ([]byte, error) {
	password, err := generateRandomPassword(16)
	return []byte(password), err
}

// ensureCredentialsSecret creates the Secret if needed and fills in missing passwords.
// Existing passwords are never changed.
func ensureCredentialsSecret(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, name string, labels map[string]string, newPassword func(key string) ([]byte, error)) error {
	secret := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Name: name, Namespace: owner.GetNamespace()}, secret)
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	exists := !errors.IsNotFound(err)

	if !exists {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: owner.GetNamespace(), Labels: labels},
			Type:       corev1.SecretTypeOpaque,
		}
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}

	changed := false
	for _, key := range credentialKeys {
		if _, found := secret.Data[key]; found {
			continue
		}
		password, err := newPassword(key)
		if err != nil {
			return err
		}
		secret.Data[key] = password
		changed = true
	}
	if !metav1.IsControlledBy(secret, owner) {
		if err := ctrl.SetControllerReference(owner, secret, scheme); err != nil {
			return err
		}
		changed = true
	}

	if !exists {
		ctrl.LoggerFrom(ctx).Info("Creating credentials Secret", "Secret.Name", name)
		return c.Create(ctx, secret)
	}
	if changed {
		return c.Update(ctx, secret)
	}
	return nil
}
