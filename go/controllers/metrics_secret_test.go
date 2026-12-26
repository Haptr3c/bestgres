package controllers

import (
	"bytes"
	"testing"
	"time"

	"bestgres/monitoring"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestMetricsCredentials(t *testing.T) {
	c, _ := newFakeClient(t)
	m := &MetricsCredentials{Client: c, APIReader: c, Namespace: testNamespace}
	if _, err := m.Read(); err == nil {
		t.Error("credentials before there are any")
	}
	ensure := func() *corev1.Secret {
		t.Helper()
		if err := m.ensure(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		return get(t, c, monitoring.SecretName, &corev1.Secret{})
	}
	first := ensure()
	if again := ensure(); again.ResourceVersion != first.ResourceVersion {
		t.Error("the Secret was written without a reason")
	}

	// Whoever deletes the password gets a new one, and other keys stay
	first.Data[monitoring.PasswordKey], first.Data["note"] = nil, []byte("mine")
	if err := c.Update(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	changed := ensure()
	if len(changed.Data[monitoring.PasswordKey]) == 0 || string(changed.Data["note"]) != "mine" {
		t.Error("no new password, or a key was lost")
	}
	current, err := m.Read()
	if err != nil || !bytes.Equal(current.Password, changed.Data[monitoring.PasswordKey]) {
		t.Errorf("the operator itself has another password: %v", err)
	}
	if err := c.Delete(t.Context(), changed); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	ensure()
}
