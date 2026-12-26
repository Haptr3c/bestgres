package controllers

import (
	"context"
	"fmt"
	"maps"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"
	"bestgres/sso"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const clientTLSVolume = "client-tls"

// clientCASecretName is the CA for the certificates of pods. The members of a sharded cluster share it.
func clientCASecretName(bgCluster *bestgresv1.BGCluster) string {
	return patroniScope(bgCluster) + "-client-ca"
}

// clientTLSSecretName holds what the database pods need for logins without passwords
func clientTLSSecretName(bgCluster *bestgresv1.BGCluster) string {
	return bgCluster.Name + "-client-tls"
}

// reconcileClientCA creates the CA for the certificates that pods log in to each other with
func reconcileClientCA(ctx context.Context, c client.Client, scheme *runtime.Scheme, owner client.Object, name string) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: owner.GetNamespace()}}
	_, err := controllerutil.CreateOrUpdate(ctx, c, secret, func() error {
		if secret.UID != "" && !metav1.IsControlledBy(secret, owner) {
			return fmt.Errorf("the Secret %s already exists and does not belong to this cluster", name)
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		if _, err := sso.UpdateCA(secret.Data, time.Now()); err != nil {
			return err
		}
		return ctrl.SetControllerReference(owner, secret, scheme)
	})
	return err
}

// reconcileAuthentication writes the Secret that database pods with single sign-on mount
func (r *BGClusterReconciler) reconcileAuthentication(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: clientTLSSecretName(bgCluster), Namespace: bgCluster.Namespace}}
	if bgCluster.Spec.Authentication == nil {
		// Pods that still have the volume could not start again without the Secret
		return nil
	}
	// The BGShardedCluster owns the CA of its members
	if bgCluster.Labels[bgClusterPartOfLabel] == "" {
		if err := reconcileClientCA(ctx, r.Client, r.Scheme, bgCluster, clientCASecretName(bgCluster)); err != nil {
			return err
		}
	}
	ca, err := r.clientCA(ctx, bgCluster)
	if err != nil {
		return err
	}
	trusted := sso.TrustedCAs(ca)
	users, err := r.userCA(ctx, bgCluster)
	if err != nil {
		return err
	}
	var issuer []byte
	if oauth := bgCluster.Spec.Authentication.OAuth; oauth != nil && oauth.CASecret != nil {
		if issuer, err = r.readCA(ctx, bgCluster.Namespace, oauth.CASecret); err != nil {
			return err
		}
	}

	return r.apply(ctx, bgCluster, secret, func() {
		secret.Labels = labelsForBGCluster(bgCluster)
		data := maps.Clone(secret.Data)
		if data == nil {
			data = map[string][]byte{}
		}
		if _, updateErr := sso.UpdateCertificate(data, sso.NodeName(ca[sso.CertificateKey]), ca, time.Now()); updateErr != nil {
			err = updateErr
			return
		}
		data[sso.CAKey] = append(trusted, users...)
		data[sso.NamesKey] = sso.PodNames(ca)
		delete(data, sso.IssuerCAKey)
		if issuer != nil {
			data[sso.IssuerCAKey] = issuer
		}
		secret.Data = data
	})
}

func (r *BGClusterReconciler) clientCA(ctx context.Context, bgCluster *bestgresv1.BGCluster) (map[string][]byte, error) {
	ca := &corev1.Secret{}
	// The cache may not have a CA that was just created
	if err := r.uncached().Get(ctx, client.ObjectKey{Name: clientCASecretName(bgCluster), Namespace: bgCluster.Namespace}, ca); err != nil {
		return nil, fmt.Errorf("reading the CA for pods: %w", err)
	}
	return ca.Data, nil
}

// userCA returns the CA that issues certificates to users, or nothing if there is none
func (r *BGClusterReconciler) userCA(ctx context.Context, bgCluster *bestgresv1.BGCluster) ([]byte, error) {
	authentication := bgCluster.Spec.Authentication
	if authentication == nil || authentication.ClientCertificates == nil {
		return nil, nil
	}
	return r.readCA(ctx, bgCluster.Namespace, &authentication.ClientCertificates.CASecret)
}

func (r *BGClusterReconciler) readCA(ctx context.Context, namespace string, ref *bestgresv1.CASecretRef) ([]byte, error) {
	key := ref.Key
	if key == "" {
		key = "ca.crt"
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, client.ObjectKey{Name: ref.Name, Namespace: namespace}, secret); err != nil {
		return nil, fmt.Errorf("reading the CA: %w", err)
	}
	certificates, err := sso.CleanCAs(secret.Data[key])
	if err != nil {
		return nil, fmt.Errorf("%s in the Secret %s: %w", key, ref.Name, err)
	}
	return certificates, nil
}

// usesCASecret tells whether a Secret is one of the CAs that a cluster names
func usesCASecret(bgCluster *bestgresv1.BGCluster, name string) bool {
	authentication := bgCluster.Spec.Authentication
	if authentication == nil {
		return false
	}
	return name == clientCASecretName(bgCluster) ||
		authentication.ClientCertificates != nil && authentication.ClientCertificates.CASecret.Name == name ||
		authentication.OAuth != nil && authentication.OAuth.CASecret != nil && authentication.OAuth.CASecret.Name == name
}

func authenticationVolumes(bgCluster *bestgresv1.BGCluster) []corev1.Volume {
	if bgCluster.Spec.Authentication == nil {
		return nil
	}
	return []corev1.Volume{{Name: clientTLSVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		// libpq accepts a key that belongs to root and that the group can read
		SecretName: clientTLSSecretName(bgCluster), DefaultMode: ptr.To[int32](0440),
	}}}}
}

func authenticationVolumeMounts(bgCluster *bestgresv1.BGCluster) []corev1.VolumeMount {
	if bgCluster.Spec.Authentication == nil {
		return nil
	}
	return []corev1.VolumeMount{{Name: clientTLSVolume, MountPath: sso.Dir, ReadOnly: true}}
}

func authenticationEnv(bgCluster *bestgresv1.BGCluster) []corev1.EnvVar {
	if bgCluster.Spec.Authentication == nil {
		return nil
	}
	return []corev1.EnvVar{{Name: "SSL_CA_FILE", Value: sso.Dir + "/" + sso.CAKey}}
}

// poolerAuthentication adds to the Secret of the pooler what it needs for users with certificates. The
// pooler reads these files again when they change, so they are not a reason to replace its pods.
func (r *BGClusterReconciler) poolerAuthentication(ctx context.Context, bgCluster *bestgresv1.BGCluster, current map[string][]byte) (map[string][]byte, error) {
	if bgCluster.Spec.Authentication == nil {
		return nil, nil
	}
	ca, err := r.clientCA(ctx, bgCluster)
	if err != nil {
		return nil, err
	}
	users, err := r.userCA(ctx, bgCluster)
	if err != nil {
		return nil, err
	}
	certificate := map[string][]byte{sso.CertificateKey: current[pgbouncer.ClientCertificateKey], sso.KeyKey: current[pgbouncer.ClientKeyKey]}
	if _, err := sso.UpdateCertificate(certificate, sso.PoolerName(ca[sso.CertificateKey]), ca, time.Now()); err != nil {
		return nil, err
	}
	if users == nil {
		// PgBouncer needs some CA. Nobody gets a certificate for users from this one.
		users = ca[sso.CertificateKey]
	}
	rules, identities := pgbouncer.Rules(sso.Users(&bgCluster.Spec), bgCluster.Spec.Authentication.ClientCertificates != nil)
	return map[string][]byte{
		pgbouncer.ClientCertificateKey: certificate[sso.CertificateKey],
		pgbouncer.ClientKeyKey:         certificate[sso.KeyKey],
		pgbouncer.UserCAKey:            users,
		pgbouncer.RulesKey:             []byte(rules),
		pgbouncer.IdentitiesKey:        []byte(identities),
	}, nil
}
