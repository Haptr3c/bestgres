package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"
	"bestgres/sso"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func caSecret(t *testing.T, name string) *corev1.Secret {
	data := map[string][]byte{}
	if _, err := sso.UpdateCA(data, time.Now()); err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}, Data: map[string][]byte{"ca.crt": data[sso.CertificateKey]}}
}

func TestAuthenticationIsMounted(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Pooler = poolerSpec()
	users, issuer := caSecret(t, "user-ca"), caSecret(t, "issuer-ca")
	c, scheme := newFakeClient(t, cluster, users, issuer)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(context.Background(), request("db")); err != nil {
			t.Fatal(err)
		}
	}
	change := func(apply func(spec *bestgresv1.BGClusterSpec)) {
		t.Helper()
		current := get(t, c, "db", &bestgresv1.BGCluster{})
		apply(&current.Spec)
		if err := c.Update(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		reconcile()
	}

	// Without it, nothing changes for the pods
	reconcile()
	for _, variable := range get(t, c, "db", &appsv1.StatefulSet{}).Spec.Template.Spec.Containers[0].Env {
		if variable.Name == "SSL_CA_FILE" {
			t.Error("clients are asked for certificates without a reason")
		}
	}

	change(func(spec *bestgresv1.BGClusterSpec) {
		spec.Authentication = &bestgresv1.AuthenticationSpec{
			ClientCertificates: &bestgresv1.ClientCertificatesSpec{CASecret: bestgresv1.CASecretRef{Name: "user-ca"}},
			OAuth:              &bestgresv1.OAuthSpec{Issuer: "https://login.example.com", Audience: "db", CASecret: &bestgresv1.CASecretRef{Name: "issuer-ca"}},
		}
	})
	secret := get(t, c, "db-client-tls", &corev1.Secret{})
	ca := get(t, c, "db-client-ca", &corev1.Secret{})
	if string(secret.Data[sso.CAKey]) != string(ca.Data[sso.CertificateKey])+string(users.Data["ca.crt"]) {
		t.Error("the pods do not trust the CA for pods and the one for users")
	}
	if string(secret.Data[sso.IssuerCAKey]) != string(issuer.Data["ca.crt"]) || strings.Contains(string(secret.Data[sso.CAKey]), string(issuer.Data["ca.crt"])) {
		t.Error("the CA of the issuer must only be used for the issuer")
	}
	template := get(t, c, "db", &appsv1.StatefulSet{}).Spec.Template.Spec
	mounted := false
	for _, mount := range template.Containers[0].VolumeMounts {
		mounted = mounted || mount.MountPath == sso.Dir && mount.ReadOnly
	}
	if !mounted {
		t.Error("the Secret is not mounted")
	}

	// The pooler only trusts the CA for users, and new users do not replace its pods
	pooler := get(t, c, "db-pooler", &corev1.Secret{})
	if string(pooler.Data[pgbouncer.UserCAKey]) != string(users.Data["ca.crt"]) {
		t.Error("the pooler trusts the wrong CA")
	}
	deployment := get(t, c, "db-pooler", &appsv1.Deployment{})
	sts := get(t, c, "db", &appsv1.StatefulSet{})
	change(func(spec *bestgresv1.BGClusterSpec) {
		spec.Users = []bestgresv1.UserSpec{{Name: "carol", Login: "certificate"}}
	})
	changed := get(t, c, "db-pooler", &corev1.Secret{})
	if !strings.Contains(string(changed.Data[pgbouncer.RulesKey]), `"carol"`) {
		t.Error("the pooler does not know the new user")
	}
	if string(changed.Data[pgbouncer.ClientCertificateKey]) != string(pooler.Data[pgbouncer.ClientCertificateKey]) {
		t.Error("the certificate of the pooler changed without a reason")
	}
	if get(t, c, "db-pooler", &appsv1.Deployment{}).ResourceVersion != deployment.ResourceVersion {
		t.Error("a new user replaces the pooler pods")
	}
	if !equality.Semantic.DeepEqual(get(t, c, "db", &appsv1.StatefulSet{}).Spec.Template, sts.Spec.Template) {
		t.Error("a new user replaces the database pods")
	}

	// A CA that somebody replaces is used without a change of the cluster
	if requests := r.clustersOfSecret(context.Background(), users); len(requests) != 1 {
		t.Errorf("got %v", requests)
	}
}

func TestMissingCAIsReported(t *testing.T) {
	cluster := newCluster("db", 1)
	cluster.Spec.Authentication = &bestgresv1.AuthenticationSpec{ClientCertificates: &bestgresv1.ClientCertificatesSpec{CASecret: bestgresv1.CASecretRef{Name: "user-ca"}}}
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	if _, err := r.Reconcile(context.Background(), request("db")); err == nil {
		t.Error("expected an error, so that it is tried again")
	}
	if status := get(t, c, "db", &bestgresv1.BGCluster{}).Status; status.Phase != bestgresv1.ClusterError || !strings.Contains(status.Message, "user-ca") {
		t.Errorf("got %s: %s", status.Phase, status.Message)
	}
}

func TestLoginErrorsAreInTheStatus(t *testing.T) {
	cluster := newCluster("db", 1)
	before := newPod(cluster, "db-0", primaryRole, time.Now(), true)
	after := before.DeepCopy()
	after.Annotations = map[string]string{topology.LoginErrorAnnotation: "no keys from the issuer"}
	if !podStateChanged.Update(event.UpdateEvent{ObjectOld: before, ObjectNew: after}) {
		t.Error("the operator does not notice the annotation")
	}
	cluster.Annotations = map[string]string{initializedAnnotation: "true"}
	computeClusterStatus(cluster, clusterState{pods: []corev1.Pod{*after}})
	if status := cluster.Status; status.Phase != bestgresv1.ClusterReady || status.Message != "single sign-on on db-0: no keys from the issuer" {
		t.Errorf("got %s: %s", status.Phase, status.Message)
	}
}

func TestAllShardedMembersShareOneCA(t *testing.T) {
	sharded := newShardedCluster(1)
	sharded.Spec.Authentication = &bestgresv1.AuthenticationSpec{}
	sharded.Spec.Users = []bestgresv1.UserSpec{{Name: "carol"}}
	c, scheme := newFakeClient(t, sharded)
	if _, err := (&BGShardedClusterReconciler{Client: c, Scheme: scheme, Namespace: testNamespace}).Reconcile(context.Background(), request("sh")); err != nil {
		t.Fatal(err)
	}
	ca := get(t, c, "sh-citus-client-ca", &corev1.Secret{})
	for _, name := range []string{topology.CoordinatorName("sh"), topology.WorkerName("sh", 0)} {
		if got := get(t, c, name, &bestgresv1.BGCluster{}).Spec; got.Authentication == nil || len(got.Users) != 1 {
			t.Errorf("%s has %+v and %+v", name, got.Authentication, got.Users)
		}
		if _, err := (&BGClusterReconciler{Client: c, Scheme: scheme}).Reconcile(context.Background(), request(name)); err != nil {
			t.Fatal(err)
		}
		if got := get(t, c, name+"-client-tls", &corev1.Secret{}); string(got.Data[sso.CAKey]) != string(ca.Data[sso.CertificateKey]) {
			t.Errorf("%s does not trust the shared CA", name)
		}
	}
}
