package controllers

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
	"bestgres/pgbouncer"
	"bestgres/topology"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// tlsPod is a pod of the cluster, with or without the volume for the certificate
func tlsPod(cluster *bestgresv1.BGCluster, name string, mounted bool) *corev1.Pod {
	pod := newPod(cluster, name, primaryRole, time.Now(), true)
	if mounted {
		pod.Spec.Volumes = []corev1.Volume{certificateVolume(cluster.Name)}
	}
	return pod
}

func reconcileOnce(t *testing.T, r *BGClusterReconciler, name string) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), request(name))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func servedOf(t *testing.T, c client.Client, server string) certs.Served {
	t.Helper()
	return readServed(get(t, c, servedSecretName(server), &corev1.Secret{}))
}

type tlsPatroniConfig struct {
	Postgresql struct {
		Rules          []string                     `yaml:"pg_hba"`
		Identities     []string                     `yaml:"pg_ident"`
		SocketRepl     bool                         `yaml:"use_unix_socket_repl"`
		Authentication map[string]map[string]string `yaml:"authentication"`
		Parameters     map[string]string            `yaml:"parameters"`
	}
}

func writtenConfig(t *testing.T, c client.Client, cluster string) tlsPatroniConfig {
	t.Helper()
	config := tlsPatroniConfig{}
	if err := yaml.Unmarshal([]byte(get(t, c, cluster+"-postgres-config", &corev1.ConfigMap{}).Data["postgres.yaml"]), &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestNewClusterEncryptsAndVerifies(t *testing.T) {
	cluster := newCluster("db", 2)
	cluster.Spec.Pooler = poolerSpec()
	cluster.Spec.TLS = &bestgresv1.TLSSpec{Mode: "required", DNSNames: []string{"db.example.com"}}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcileOnce(t, r, "db")

	trust := []byte(get(t, c, "db-ca", &corev1.ConfigMap{}).Data[certs.TrustKey])
	for server, names := range map[string][]string{
		"db":        {"db", "db.test.svc", "db-repl.test.svc.cluster.local", "db.example.com"},
		"db-pooler": {"db-pooler.test", "db.example.com"},
	} {
		served := servedOf(t, c, server)
		if err := served.Check(trust, names, time.Now()); err != nil {
			t.Errorf("%s: %v", server, err)
		}
		if len(served.Trust) == 0 || !served.Members {
			t.Errorf("%s cannot verify others", server)
		}
	}
	config := writtenConfig(t, c, "db").Postgresql
	for _, rule := range config.Rules {
		if !strings.HasPrefix(rule, "local ") && !strings.HasPrefix(rule, "hostssl ") {
			t.Errorf("this rule accepts plaintext: %s", rule)
		}
	}
	if !config.SocketRepl || !slices.Contains(config.Rules, "local replication standby peer map=bestgres_local") ||
		!slices.Contains(config.Identities, "bestgres_local postgres standby") {
		t.Errorf("Patroni needs a password to ask its own instance how far it is: %+v", config)
	}
	for _, user := range []string{"superuser", "replication"} {
		if login := config.Authentication[user]; login["sslmode"] != "verify-ca" || login["sslrootcert"] != certs.TrustFile {
			t.Errorf("%s logs in with %v", user, login)
		}
	}
	pgbouncerConfig := string(get(t, c, "db-pooler", &corev1.Secret{}).Data[pgbouncer.ConfigKey])
	for _, line := range []string{"client_tls_sslmode = require\n", "server_tls_sslmode = verify-full\n", "* = host=db.test.svc "} {
		if !strings.Contains(pgbouncerConfig, line) {
			t.Errorf("the pooler has no line %q", line)
		}
	}
	collector := &ClusterCollector{Client: c, Namespace: testNamespace}
	if count := testutil.CollectAndCount(collector, "bestgres_cluster_certificate_end_time_seconds"); count != 2 {
		t.Errorf("%d certificates have a metric", count)
	}

	// Nothing changes any more
	before := servedOf(t, c, "db")
	reconcileOnce(t, r, "db")
	if after := servedOf(t, c, "db"); !bytes.Equal(before.Certificate, after.Certificate) || !after.Changed.Equal(before.Changed) {
		t.Error("the certificate was replaced without a reason")
	}

	// Without the pooler, its key goes too
	cluster = get(t, c, "db", &bestgresv1.BGCluster{})
	cluster.Spec.Pooler = nil
	if err := c.Update(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "db")
	if err := c.Get(t.Context(), client.ObjectKey{Name: servedSecretName("db-pooler"), Namespace: testNamespace}, &corev1.Secret{}); !errors.IsNotFound(err) {
		t.Errorf("the certificate of the pooler remains: %v", err)
	}
}

func TestPlaintextOnlyIfAllowed(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Pooler = poolerSpec()
	required := (&BGClusterReconciler{}).createPodTemplateSpec(cluster, "image")
	cluster.Spec.TLS = &bestgresv1.TLSSpec{Mode: "optional"}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcileOnce(t, r, "db")
	rules := writtenConfig(t, c, "db").Postgresql.Rules
	if !slices.Contains(rules, "host all all all scram-sha-256") || !slices.Contains(rules, "hostssl replication all all scram-sha-256") {
		t.Errorf("unexpected rules: %v", rules)
	}
	if config := string(get(t, c, "db-pooler", &corev1.Secret{}).Data[pgbouncer.ConfigKey]); !strings.Contains(config, "client_tls_sslmode = prefer\n") {
		t.Error("the pooler refuses plaintext")
	}
	// Patroni reads the rules when it starts
	if required.Annotations[plaintextAnnotation] == get(t, c, "db", &appsv1.StatefulSet{}).Spec.Template.Annotations[plaintextAnnotation] {
		t.Error("changing the mode does not restart the pods")
	}
}

// Instances of an older version have a certificate that nobody can verify
func TestUpgradeVerifiesOnlyWhenAllPodsHaveCertificates(t *testing.T) {
	cluster := newCluster("db", 2)
	cluster.Spec.Pooler = poolerSpec()
	c, scheme := newFakeClient(t, cluster, tlsPod(cluster, "db-0", false), tlsPod(cluster, "db-1", true))
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	mode := func() string { return writtenConfig(t, c, "db").Postgresql.Authentication["replication"]["sslmode"] }
	pooler := func() string { return string(get(t, c, "db-pooler", &corev1.Secret{}).Data[pgbouncer.ConfigKey]) }

	if result := reconcileOnce(t, r, "db"); result.RequeueAfter == 0 {
		t.Error("nothing looks at the pods again")
	}
	if len(servedOf(t, c, "db").Trust) > 0 || mode() != "require" || !strings.Contains(pooler(), "server_tls_sslmode = require\n") {
		t.Error("connections to the old instance would fail")
	}
	if get(t, c, "db-ca", &corev1.ConfigMap{}).Data[certs.TrustKey] == "" {
		t.Error("clients do not get the CA")
	}

	if err := c.Delete(t.Context(), tlsPod(cluster, "db-0", false)); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(t.Context(), tlsPod(cluster, "db-0", true)); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "db")
	if len(servedOf(t, c, "db").Trust) == 0 || mode() != "verify-ca" || !strings.Contains(pooler(), "server_tls_sslmode = verify-full\n") {
		t.Error("connections are not verified after the upgrade")
	}

	// The CAs need time to get into the pods. Until then, no Patroni may start with TLS.
	if servedOf(t, c, "db").Members {
		t.Error("other members do not have the CA yet")
	}
	again := func() time.Duration {
		state, err := r.reconcileTLS(t.Context(), get(t, c, "db", &bestgresv1.BGCluster{}))
		if err != nil {
			t.Fatal(err)
		}
		return state.wait
	}
	if wait := again(); wait == 0 || wait > time.Minute {
		t.Errorf("looks again after %v", wait)
	}
	for _, server := range []string{"db", "db-pooler"} {
		secret := get(t, c, servedSecretName(server), &corev1.Secret{})
		secret.Annotations[trustAddedAnnotation] = time.Now().Add(-certs.SpreadTime).UTC().Format(time.RFC3339)
		if err := c.Update(t.Context(), secret); err != nil {
			t.Fatal(err)
		}
	}
	again()
	if wait := again(); !servedOf(t, c, "db").Members || wait != 0 {
		t.Errorf("Patroni never gets TLS, or the operator does not rest: %v", wait)
	}
}

func shardedMember(name, role, group string) *bestgresv1.BGCluster {
	member := newCluster(name, 1)
	member.UID = types.UID(name)
	member.Labels = map[string]string{bgClusterPartOfLabel: "sh", bgClusterRoleLabel: role, topology.GroupLabel: group}
	member.Annotations = map[string]string{topology.DatabaseAnnotation: "postgres"}
	controller := true
	member.OwnerReferences = []metav1.OwnerReference{{APIVersion: "bestgres.io/v1", Kind: "BGShardedCluster", Name: "sh", UID: "sharded", Controller: &controller}}
	return member
}

func TestMembersOfAShardedClusterVerifyEachOther(t *testing.T) {
	coordinator, worker := shardedMember("sh-coordinator", coordinatorRole, "0"), shardedMember("sh-worker-0", workerRole, "1")
	worker.Spec.Postgresql = &bestgresv1.PostgresqlSpec{Parameters: map[string]bestgresv1.ParameterValue{"citus.node_conninfo": "sslmode=disable keepalives=1"}}
	oldPod := tlsPod(worker, "sh-worker-0-0", false)
	c, scheme := newFakeClient(t, coordinator, worker, oldPod)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcileOnce(t, r, "sh-coordinator")
	reconcileOnce(t, r, "sh-worker-0")
	if len(servedOf(t, c, "sh-coordinator").Trust) > 0 {
		t.Error("the coordinator would refuse the worker, which has no certificate yet")
	}
	if servedOf(t, c, "sh-worker-0").Members {
		t.Error("the coordinator could not call the Patroni of the worker")
	}
	if err := c.Delete(t.Context(), oldPod); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "sh-coordinator")
	reconcileOnce(t, r, "sh-worker-0")
	if err := servedOf(t, c, "sh-worker-0").Check(servedOf(t, c, "sh-coordinator").Trust, nil, time.Now()); err != nil {
		t.Error(err)
	}
	if owner := metav1.GetControllerOf(get(t, c, "sh-citus-bestgres-ca", &corev1.Secret{})); owner == nil || owner.Name != "sh" {
		t.Errorf("the CA belongs to %v", owner)
	}
	want := "sslmode=disable keepalives=1 sslmode=verify-ca sslrootcert=" + certs.TrustFile
	if got := writtenConfig(t, c, "sh-worker-0").Postgresql.Parameters["citus.node_conninfo"]; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if requests := r.clustersOfSecret(t.Context(), get(t, c, "sh-citus-bestgres-ca", &corev1.Secret{})); len(requests) != 2 {
		t.Errorf("a new CA is noticed by %v", requests)
	}
}

// A restore drill owns its temporary cluster, and deletes only that when it is done
func TestCAOfATemporaryClusterGoesWithIt(t *testing.T) {
	cluster := newCluster("copy", 1)
	drill := &bestgresv1.BGRestoreDrill{ObjectMeta: metav1.ObjectMeta{Name: "drill", Namespace: cluster.Namespace, UID: "drill"}}
	c, scheme := newFakeClient(t)
	if err := ctrl.SetControllerReference(drill, cluster, scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, &BGClusterReconciler{Client: c, Scheme: scheme}, "copy")
	if ca := get(t, c, "copy-bestgres-ca", &corev1.Secret{}); !metav1.IsControlledBy(ca, cluster) {
		t.Errorf("the CA belongs to %+v", ca.OwnerReferences)
	}
}

func TestDeletedCAIsReplacedInSteps(t *testing.T) {
	cluster := newCluster("db", 1)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcileOnce(t, r, "db")
	before := servedOf(t, c, "db")
	if err := c.Delete(t.Context(), get(t, c, "db-bestgres-ca", &corev1.Secret{})); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "db")
	added := servedOf(t, c, "db")
	if !bytes.Equal(added.Certificate, before.Certificate) || !certs.Contains(added.Trust, before.Trust) || len(added.Trust) <= len(before.Trust) {
		t.Fatal("the first step must only add the new CA")
	}
	earlier := func(age time.Duration) {
		secret := get(t, c, servedSecretName("db"), &corev1.Secret{})
		at := time.Now().Add(-age).UTC().Format(time.RFC3339)
		secret.Annotations[trustAddedAnnotation], secret.Annotations[tlsChangedAnnotation] = at, at
		if err := c.Update(t.Context(), secret); err != nil {
			t.Fatal(err)
		}
	}
	earlier(certs.SpreadTime + time.Minute)
	reconcileOnce(t, r, "db")
	if switched := servedOf(t, c, "db"); bytes.Equal(switched.Certificate, before.Certificate) || !bytes.Equal(switched.Trust, added.Trust) {
		t.Fatal("the second step must only change the certificate")
	}
	earlier(2 * time.Hour)
	reconcileOnce(t, r, "db")
	if last := servedOf(t, c, "db"); certs.Contains(last.Trust, before.Trust) || last.Check(last.Trust, nil, time.Now()) != nil {
		t.Error("the old CA is still trusted")
	}
}

func certificateSecret(t *testing.T, name string, names ...string) *corev1.Secret {
	t.Helper()
	ca, err := certs.NewCA("company", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pair, err := ca.Issue(names, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Data:       map[string][]byte{certs.CertificateKey: pair.Certificate, certs.PrivateKeyKey: pair.Key, certs.TrustKey: ca.Certificate},
	}
}

func TestOwnCertificate(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.TLS = &bestgresv1.TLSSpec{SecretName: "mine"}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	status := func() string {
		s := get(t, c, "db", &bestgresv1.BGCluster{}).Status
		return string(s.Phase) + " " + s.Message
	}
	reconcileOnce(t, r, "db")
	if got := status(); got != "Creating waiting for the certificate in Secret mine: it does not exist" {
		t.Errorf("status is %q", got)
	}
	if err := c.Get(t.Context(), request("db").NamespacedName, &appsv1.StatefulSet{}); !errors.IsNotFound(err) {
		t.Errorf("pods start without a certificate: %v", err)
	}

	mine := certificateSecret(t, "mine", "*.test.svc")
	if err := c.Create(t.Context(), mine); err != nil {
		t.Fatal(err)
	}
	if requests := r.clustersOfSecret(t.Context(), mine); len(requests) != 1 {
		t.Errorf("a change is noticed by %v", requests)
	}
	reconcileOnce(t, r, "db")
	get(t, c, "db", &appsv1.StatefulSet{})
	served := servedOf(t, c, "db")
	if !bytes.Equal(served.Certificate, mine.Data[certs.CertificateKey]) {
		t.Error("another certificate is used")
	}

	// A mistake must not reach the running cluster
	mine = get(t, c, "mine", &corev1.Secret{})
	mine.Data = certificateSecret(t, "mine", "db.elsewhere.svc").Data
	if err := c.Update(t.Context(), mine); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "db")
	if after := servedOf(t, c, "db"); !bytes.Equal(after.Certificate, served.Certificate) || !bytes.Equal(after.Trust, served.Trust) {
		t.Error("a certificate for other names replaced the good one")
	}
	if !strings.Contains(status(), "not valid for db.test.svc, db-repl.test.svc") {
		t.Errorf("status is %q", status())
	}
}

func TestCertManager(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.TLS = &bestgresv1.TLSSpec{IssuerRef: &bestgresv1.IssuerReference{Name: "company"}}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcileOnce(t, r, "db")
	certificate := newCertificate("db", testNamespace)
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(certificate), certificate); err != nil {
		t.Fatal(err)
	}
	kind, _, _ := unstructured.NestedString(certificate.Object, "spec", "issuerRef", "kind")
	names, _, _ := unstructured.NestedStringSlice(certificate.Object, "spec", "dnsNames")
	labels, _, _ := unstructured.NestedStringMap(certificate.Object, "spec", "secretTemplate", "labels")
	if kind != "Issuer" || !slices.Contains(names, "db-repl.test.svc") || !metav1.IsControlledBy(certificate, cluster) {
		t.Errorf("unexpected Certificate: %v", certificate.Object)
	}

	issued := certificateSecret(t, issuedSecretName("db"), names...)
	issued.Labels = labels
	if err := c.Create(t.Context(), issued); err != nil {
		t.Fatal(err)
	}
	if requests := r.clustersOfSecret(t.Context(), issued); len(requests) != 1 {
		t.Errorf("a new certificate is noticed by %v", requests)
	}
	reconcileOnce(t, r, "db")
	if !bytes.Equal(servedOf(t, c, "db").Certificate, issued.Data[certs.CertificateKey]) {
		t.Error("the certificate is not used")
	}

	cluster = get(t, c, "db", &bestgresv1.BGCluster{})
	cluster.Spec.TLS = nil
	if err := c.Update(t.Context(), cluster); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r, "db")
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(certificate), certificate); !errors.IsNotFound(err) {
		t.Errorf("the Certificate remains: %v", err)
	}
	if served := servedOf(t, c, "db"); !certs.Contains(served.Trust, issued.Data[certs.TrustKey]) {
		t.Error("the CA that is still in use is not trusted any more")
	}
}

func TestSpiloKeepsItsOwnCertificate(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Image.RunAsRoot = true
	template := (&BGClusterReconciler{}).createPodTemplateSpec(cluster, "spilo")
	if slices.ContainsFunc(template.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == tlsVolume }) {
		t.Error("Spilo cannot read the key")
	}
	cluster.Spec.TLS = &bestgresv1.TLSSpec{SecretName: "mine"}
	if specProblem(cluster) == nil {
		t.Error("a certificate that is not used is accepted")
	}
}

func TestJobsVerifyTheServer(t *testing.T) {
	cluster := newCluster("db", 1)
	job, err := createDbJob("job", newOperation("op", "db", "vacuum", time.Now()), cluster)
	if err != nil {
		t.Fatal(err)
	}
	pod := &job.Spec.Template.Spec
	verifyServer(pod, cluster)
	env := map[string]string{}
	for _, variable := range pod.Containers[0].Env {
		env[variable.Name] = variable.Value
	}
	if env["PGSSLMODE"] != "verify-full" || env["PGHOST"] != "db.test.svc" {
		t.Errorf("unexpected environment: %v", env)
	}
}
