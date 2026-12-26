package controllers

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"sync/atomic"
	"time"

	"bestgres/monitoring"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const metricsSecretInterval = time.Minute

// MetricsCredentials keeps the Secrets for the metrics complete, and has the content for the operator's own
type MetricsCredentials struct {
	Client    client.Client
	APIReader client.Reader
	Namespace string

	current atomic.Pointer[monitoring.Credentials]
}

// Start looks after the Secrets until the operator stops
func (m *MetricsCredentials) Start(ctx context.Context) error {
	ticker := time.NewTicker(metricsSecretInterval)
	defer ticker.Stop()
	for {
		if err := m.ensure(ctx, time.Now()); err != nil && ctx.Err() == nil {
			ctrl.LoggerFrom(ctx).Error(err, "Failed to update the credentials for the metrics, trying again")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Read returns what the metrics server of the operator needs
func (m *MetricsCredentials) Read() (monitoring.Credentials, error) {
	if current := m.current.Load(); current != nil {
		return *current, nil
	}
	return monitoring.Credentials{}, fmt.Errorf("the Secret %s is not there yet", monitoring.SecretName)
}

func (m *MetricsCredentials) ensure(ctx context.Context, now time.Time) error {
	ca, served := &corev1.Secret{}, &corev1.Secret{}
	for name, secret := range map[string]*corev1.Secret{monitoring.CASecretName: ca, monitoring.SecretName: served} {
		// Not from the cache: with an old copy, the CA would be replaced again
		if err := m.APIReader.Get(ctx, client.ObjectKey{Name: name, Namespace: m.Namespace}, secret); client.IgnoreNotFound(err) != nil {
			return err
		}
		secret.Name, secret.Namespace = name, m.Namespace
	}
	caData, servedData, err := monitoring.Renew(ca.Data, served.Data, now)
	if err != nil {
		return err
	}
	// The CA first, so that no certificate is from one that got lost
	if err := m.write(ctx, ca, caData); err != nil {
		return err
	}
	if err := m.write(ctx, served, servedData); err != nil {
		return err
	}
	m.current.Store(ptr.To(monitoring.FromSecret(served.Data)))
	return nil
}

// write keeps other keys, and fails if somebody else changed the Secret in the meantime
func (m *MetricsCredentials) write(ctx context.Context, secret *corev1.Secret, data map[string][]byte) error {
	wanted := maps.Clone(secret.Data)
	if wanted == nil {
		wanted = map[string][]byte{}
	}
	maps.Copy(wanted, data)
	if reflect.DeepEqual(wanted, secret.Data) {
		return nil
	}
	secret.Data = wanted
	if secret.ResourceVersion != "" {
		return m.Client.Update(ctx, secret)
	}
	secret.ObjectMeta = metav1.ObjectMeta{Name: secret.Name, Namespace: secret.Namespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "bestgres-operator"}}
	if err := m.Client.Create(ctx, secret); errors.IsAlreadyExists(err) {
		return fmt.Errorf("the Secret %s was created at the same moment", secret.Name)
	} else {
		return err
	}
}

// metricsVolume is optional, so that a missing Secret cannot keep a database from starting
func metricsVolume() corev1.Volume {
	return corev1.Volume{Name: "metrics", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName: monitoring.SecretName, DefaultMode: ptr.To[int32](0440), Optional: ptr.To(true),
	}}}
}

var metricsVolumeMount = corev1.VolumeMount{Name: "metrics", MountPath: monitoring.Dir, ReadOnly: true}
