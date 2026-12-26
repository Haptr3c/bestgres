package controllers

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func signRequest(ca certs.Pair, request *x509.CertificateRequest) ([]byte, error) {
	parent, err := tls.X509KeyPair(ca.Certificate, ca.Key)
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: request.Subject, DNSNames: request.DNSNames,
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(72 * time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, parent.Leaf, request.PublicKey, parent.PrivateKey)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), err
}

// fakeVault answers like Vault. Only test/e2e/vault.sh shows that a real one does the same.
type fakeVault struct {
	*httptest.Server
	secrets map[string]map[string]any
	written map[string]map[string]any
	logins  int
	down    bool
	// revoked makes it refuse the tokens from before
	revoked int
	ca      certs.Pair
	signed  int
}

func newFakeVault(t *testing.T) *fakeVault {
	f := &fakeVault{secrets: map[string]map[string]any{}, written: map[string]map[string]any{}}
	var err error
	if f.ca, err = certs.NewCA("vault", time.Now()); err != nil {
		t.Fatal(err)
	}
	answer := func(w http.ResponseWriter, status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		switch {
		case f.down:
			answer(w, 503, map[string]any{"errors": []string{"Vault is sealed"}})
		case path == "auth/kubernetes/login":
			f.logins++
			answer(w, 200, map[string]any{"auth": map[string]any{"client_token": "token", "lease_duration": 3600}})
		case r.Header.Get("X-Vault-Token") == "" || f.logins <= f.revoked:
			answer(w, 403, map[string]any{"errors": []string{"permission denied"}})
		case f.secrets[path] != nil:
			answer(w, 200, map[string]any{"data": map[string]any{"data": f.secrets[path]}})
		case strings.Contains(path, "/config/"):
			f.written[path] = body
			w.WriteHeader(204)
		case strings.Contains(path, "/sign/"):
			f.signed++
			block, _ := pem.Decode([]byte(body["csr"].(string)))
			request, err := x509.ParseCertificateRequest(block.Bytes)
			if err != nil {
				t.Error(err)
			}
			certificate, err := signRequest(f.ca, request)
			if err != nil {
				t.Error(err)
			}
			answer(w, 200, map[string]any{"data": map[string]any{"certificate": string(certificate), "issuing_ca": string(f.ca.Certificate)}})
		default:
			answer(w, 404, map[string]any{"errors": []string{}})
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeVault) spec() *bestgresv1.VaultSpec {
	return &bestgresv1.VaultSpec{Address: f.URL, Role: "db", CAConfigMap: bestgresv1.VaultCA{Name: "vault-ca"}}
}

func (f *fakeVault) caConfigMap() *corev1.ConfigMap {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.Certificate().Raw})
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "vault-ca", Namespace: testNamespace}, Data: map[string]string{"ca.crt": string(ca)}}
}

// session returns the access of the cluster "db", without waiting between requests
func (f *fakeVault) session(t *testing.T, c client.Client) *vaultSession {
	t.Helper()
	for _, object := range []client.Object{f.caConfigMap(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "db.vault", Namespace: testNamespace}}} {
		if err := c.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
	v := NewVault(c)
	v.synchronous = true
	return newVaultSession(context.Background(), c, v, f.spec(), testNamespace, "db")
}

// later lets the answers get older
func (s *vaultSession) later(by time.Duration) {
	for _, task := range s.vault.tasks {
		task.answeredAt, task.triedAt = task.answeredAt.Add(-by), task.triedAt.Add(-by)
	}
}

func TestPasswordOfAUserFromVault(t *testing.T) {
	server := newFakeVault(t)
	server.secrets["secret/data/app"] = map[string]any{"password": "one", "number": 7}
	f := newUserFixture(t, false, bestgresv1.UserSpec{Name: "app", Vault: &bestgresv1.VaultPassword{VaultSecret: bestgresv1.VaultSecret{Path: "app"}}})
	f.vault = server.session(t, f.Client)

	password := func() string { return f.roles()[0].Password }
	if status := f.settle(); !status.Ready || password() != "one" {
		t.Fatalf("got %+v with %q", status, password())
	}

	server.secrets["secret/data/app"]["password"] = "two"
	if f.step(); password() != "one" {
		t.Error("asked Vault again at once")
	}
	f.vault.later(vaultPollInterval)
	if status := f.settle(); !status.Ready || password() != "two" {
		t.Errorf("did not notice the new password: %+v", status)
	}

	// A short outage is nobody's business, a long one is. The password stays in both cases.
	server.down = true
	f.vault.later(vaultPollInterval)
	if status := f.settle(); !status.Ready || password() != "two" {
		t.Errorf("a short outage matters: %+v", status)
	}
	f.vault.later(vaultOutageTolerance + vaultPollInterval)
	if status := f.settle(); status.Ready || !strings.Contains(status.Message, "Vault is sealed") || password() != "two" {
		t.Errorf("a long outage: %+v", status)
	}
	server.down = false

	delete(server.secrets, "secret/data/app")
	f.vault.later(time.Hour)
	if status := f.settle(); status.Ready || !strings.Contains(status.Message, "Vault has no secret app") || password() != "two" {
		t.Errorf("a deleted secret: %+v", status)
	}
	server.secrets["secret/data/app"] = map[string]any{"password": 5}
	f.vault.later(time.Hour)
	if status := f.settle(); status.Ready || !strings.Contains(status.Message, `no text in "password"`) || password() != "two" {
		t.Errorf("a password that is not text: %+v", status)
	}
}

func TestVaultTokenIsReplacedWhenItIsRevoked(t *testing.T) {
	server := newFakeVault(t)
	server.secrets["secret/data/app"] = map[string]any{"password": "one"}
	f := newUserFixture(t, false)
	session := server.session(t, f.Client)
	reference := &bestgresv1.VaultPassword{VaultSecret: bestgresv1.VaultSecret{Path: "app"}}
	for range 3 {
		if _, _, err := session.readPassword(reference); err != nil {
			t.Fatal(err)
		}
		session.later(vaultPollInterval)
	}
	if server.logins != 1 {
		t.Errorf("logged in %d times", server.logins)
	}
	server.revoked = 1
	if _, _, err := session.readPassword(reference); err != nil || server.logins != 2 {
		t.Errorf("got %v after %d logins", err, server.logins)
	}
	server.revoked = 100
	session.later(vaultPollInterval)
	if _, wait, err := session.readPassword(reference); err == nil || !strings.Contains(err.Error(), "permission denied") || wait < vaultAnswerWait {
		t.Errorf("got %v", err)
	}
}

func TestReconcilersDoNotWaitForVault(t *testing.T) {
	server := newFakeVault(t)
	server.secrets["secret/data/app"] = map[string]any{"password": "one"}
	f := newUserFixture(t, false)
	session := server.session(t, f.Client)
	session.vault.synchronous = false
	reference := &bestgresv1.VaultPassword{VaultSecret: bestgresv1.VaultSecret{Path: "app"}}
	if _, wait, err := session.readPassword(reference); err != errVaultPending || wait != vaultAnswerWait {
		t.Fatalf("got %v, wait %s", err, wait)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if password, _, err := session.readPassword(reference); err == nil && password == "one" {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("no answer: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBuiltInPasswordsFromVault(t *testing.T) {
	server := newFakeVault(t)
	cluster := &bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: testNamespace, UID: "db"}}
	f := newUserFixture(t, false)
	session := server.session(t, f.Client)
	plan := planCredentials(&bestgresv1.CredentialsSpec{Vault: &bestgresv1.VaultSecret{Path: "builtin"}})
	plan.name, plan.session = "db", session
	reconcile := func() (credentialsState, error) {
		return reconcileCredentials(context.Background(), f.Client, f.scheme, cluster, plan, time.Now())
	}
	secret := func() *corev1.Secret {
		secret := &corev1.Secret{}
		_ = f.Get(context.Background(), client.ObjectKey{Name: "db", Namespace: testNamespace}, secret)
		return secret
	}

	if _, err := reconcile(); err == nil || secret().Data != nil {
		t.Fatalf("a new cluster must wait for its passwords, got %v", err)
	}
	server.secrets["secret/data/builtin"] = map[string]any{access.SuperuserKey: "one"}
	session.later(time.Hour)
	if _, err := reconcile(); err != nil {
		t.Fatal(err)
	}
	first := secret()
	if string(first.Data[access.SuperuserKey]) != "one" || len(first.Data[access.AdminKey]) == 0 {
		t.Fatalf("got %d keys", len(first.Data))
	}

	// A rotation while Vault is down must not replace a password that is from there
	server.down = true
	session.later(time.Hour)
	first.Annotations = map[string]string{rotateAnnotation: "true"}
	if err := f.Update(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	state, err := reconcile()
	if err != nil || !strings.Contains(state.problem, "Vault is sealed") || state.next == 0 {
		t.Errorf("got %+v, %v", state, err)
	}
	if string(secret().Data[access.SuperuserKey]) != "one" {
		t.Error("the password from Vault was replaced")
	}
}

func TestVaultGetsTheLoginOfItsUser(t *testing.T) {
	server := newFakeVault(t)
	f := newUserFixture(t, false,
		bestgresv1.UserSpec{Name: "app", Login: bestgresv1.LoginNone},
		bestgresv1.UserSpec{Name: "vault", CreateRole: true, AdminOf: []string{"app"},
			VaultConnection: &bestgresv1.VaultConnection{Name: "db", AllowedRoles: []string{"app"}}})
	f.vault = server.session(t, f.Client)
	written := func() map[string]any { return server.written["database/config/db"] }

	f.step()
	if written() != nil {
		t.Error("Vault got a login before the database had it")
	}
	f.settle()
	if written()["username"] != "vault_1" || written()["password"] == "" || written()["password_authentication"] != "scram-sha-256" {
		t.Fatalf("got %v", written())
	}
	if f.roles()[1].AdminOf[0] != "app" {
		t.Error("adminOf is missing")
	}
}

func TestCertificateFromVault(t *testing.T) {
	server := newFakeVault(t)
	cluster := newCluster("db", 1)
	cluster.Spec.Vault = server.spec()
	cluster.Spec.TLS = &bestgresv1.TLSSpec{Vault: &bestgresv1.VaultIssuer{Role: "db"}}
	c, scheme := newFakeClient(t, cluster, server.caConfigMap())
	r := &BGClusterReconciler{Client: c, Scheme: scheme, Vault: NewVault(c)}
	r.Vault.synchronous = true

	result := reconcileOnce(t, r, cluster.Name)
	served := servedOf(t, r.Client, cluster.Name)
	if err := served.Check(server.ca.Certificate, []string{serviceHost(cluster.Name, cluster.Namespace)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Error("nobody looks when the certificate has to be renewed")
	}
	reconcileOnce(t, r, cluster.Name)
	if server.signed != 1 {
		t.Errorf("Vault signed %d certificates", server.signed)
	}

	// After two thirds of its lifetime there is a new one
	secret := &corev1.Secret{}
	key := client.ObjectKey{Name: vaultSecretName(cluster.Name), Namespace: cluster.Namespace}
	if err := r.Get(context.Background(), key, secret); err != nil {
		t.Fatal(err)
	}
	pair := certs.Pair{Certificate: secret.Data[certs.CertificateKey], Key: secret.Data[certs.PrivateKeyKey]}
	names := []string{serviceHost(cluster.Name, cluster.Namespace)}
	if renewal := time.Until(pair.RenewalTime(names, time.Now())); renewal < time.Hour {
		t.Errorf("renews in %s", renewal)
	}

	// Another source removes what is left
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Spec.TLS = nil
	if err := r.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, cluster.Name)
	if err := r.Get(context.Background(), key, secret); err == nil {
		t.Error("the certificate from Vault is still there")
	}
}
