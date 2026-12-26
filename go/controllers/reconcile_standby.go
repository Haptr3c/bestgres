package controllers

import (
	"context"
	"errors"
	"fmt"
	"slices"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// followsSource tells whether a cluster is a standby that nobody asked to promote
func followsSource(bgCluster *bestgresv1.BGCluster) bool {
	return bgCluster.Spec.Standby != nil && !bgCluster.Spec.Standby.Promote
}

var errNoSuchKey = errors.New("has no key")

// sourcePassword reads a password that a standby shares with its source, because its roles are a
// copy of the source's.
func sourcePassword(ctx context.Context, c client.Client, namespace, name, key string) ([]byte, error) {
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, secret); err != nil {
		return nil, fmt.Errorf("reading the source's passwords from standby.credentialsSecret: %w", err)
	}
	if len(secret.Data[key]) == 0 {
		return nil, fmt.Errorf("standby.credentialsSecret %s %w %q", name, errNoSuchKey, key)
	}
	return secret.Data[key], nil
}

// reconcileStandbyStatus shows that a standby is being created, or why it cannot be. Once it runs,
// the pod of its leader reports instead.
func (r *BackupReconciler) reconcileStandbyStatus(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	standby := bgCluster.Status.Standby
	if bgCluster.Spec.Standby == nil || (standby != nil && standby.Phase != bestgresv1.StandbyCreating) {
		return nil
	}
	for _, key := range sharedCredentialKeys {
		if _, err := sourcePassword(ctx, r.Client, bgCluster.Namespace, bgCluster.Spec.Standby.CredentialsSecret, key); err != nil {
			return r.reportError(ctx, bgCluster, err)
		}
	}
	if standby != nil && standby.Message == "" {
		return nil
	}
	return patchStandbyStatus(ctx, r.Client, bgCluster, bestgresv1.StandbyStatus{Phase: bestgresv1.StandbyCreating})
}

func patchStandbyStatus(ctx context.Context, c client.Client, bgCluster *bestgresv1.BGCluster, status bestgresv1.StandbyStatus) error {
	before := bgCluster.DeepCopy()
	bgCluster.Status.Standby = &status
	if bgCluster.Status.Nodes == nil {
		bgCluster.Status.Nodes = []string{}
	}
	return c.Status().Patch(ctx, bgCluster, client.MergeFrom(before))
}

func ownerOf(object client.Object, kind string) []ctrl.Request {
	owner := metav1.GetControllerOf(object)
	if owner == nil || owner.Kind != kind {
		return nil
	}
	return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: owner.Name, Namespace: object.GetNamespace()}}}
}

// clustersOfSecret finds the owner of a Secret, and the clusters that take passwords, a CA or a certificate from it
func (r *BGClusterReconciler) clustersOfSecret(ctx context.Context, secret client.Object) []ctrl.Request {
	requests := ownerOf(secret, "BGCluster")
	clusters := &bestgresv1.BGClusterList{}
	if err := r.List(ctx, clusters, client.InNamespace(secret.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Unable to list clusters for a changed secret")
		return requests
	}
	for i := range clusters.Items {
		spec := &clusters.Items[i].Spec
		// The pooler of a sharded cluster belongs to a member, which does not own the Secret
		if usesSecret(spec.Standby != nil && spec.Standby.CredentialsSecret == secret.GetName(), spec.Credentials, spec.Users, secret.GetName()) ||
			usesCASecret(&clusters.Items[i], secret.GetName()) ||
			spec.Pooler != nil && len(requests) == 0 && credentialsSecretName(&clusters.Items[i]) == secret.GetName() {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&clusters.Items[i])})
		}
	}
	return append(requests, clustersInTLSGroup(secret, clusters)...)
}

// usesSecret tells whether a cluster takes passwords from a Secret
func usesSecret(byStandby bool, credentials *bestgresv1.CredentialsSpec, users []bestgresv1.UserSpec, secret string) bool {
	return byStandby || credentials != nil && credentials.Secret == secret ||
		slices.ContainsFunc(users, func(user bestgresv1.UserSpec) bool {
			return user.PasswordSecret != nil && user.PasswordSecret.Name == secret
		})
}
