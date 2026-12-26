package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"

	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func standbyCluster() *bestgresv1.BGCluster {
	c := backupCluster(bestgresv1.BackupSchedule{Cron: "0 * * * *", Type: "incremental"})
	source := c.Spec.Backup.Repository
	source.Path = "/ns/source/uid"
	c.Spec.Standby = &bestgresv1.StandbySpec{Repository: source, CredentialsSecret: "source"}
	return c
}

func sourceSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "ns"},
		Data: map[string][]byte{
			"superuser-password": []byte("a"), "replication-password": []byte("b"), "admin-password": []byte("c"),
		},
	}
}

func getMain(t *testing.T, r *BackupReconciler) *bestgresv1.BGCluster {
	t.Helper()
	c := &bestgresv1.BGCluster{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: "main", Namespace: "ns"}, c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStandbyWaitsForPasswords(t *testing.T) {
	r := backupReconciler(t, credentials("id"), standbyCluster())
	if _, err := reconcileBackup(r, backupClusterCreated); err == nil {
		t.Fatal("the missing Secret was not noticed")
	}
	if s := getMain(t, r).Status.Standby; s == nil || s.Phase != bestgresv1.StandbyCreating || !strings.Contains(s.Message, `"source" not found`) {
		t.Errorf("unexpected status %+v", s)
	}
	if err := r.Create(context.Background(), sourceSecret()); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileBackup(r, backupClusterCreated); err != nil {
		t.Fatal(err)
	}
	if s := getMain(t, r).Status.Standby; s.Phase != bestgresv1.StandbyCreating || s.Message != "" {
		t.Errorf("unexpected status %+v", s)
	}
}

func TestStandbySharesTheSourcesPasswords(t *testing.T) {
	for _, promote := range []bool{false, true} {
		cluster := standbyCluster()
		cluster.Spec.Standby.Promote = promote
		b := backupReconciler(t, sourceSecret(), cluster)
		r := &BGClusterReconciler{Client: b.Client, Scheme: b.Scheme}
		if _, err := r.reconcileSecret(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		secret := &corev1.Secret{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: "main", Namespace: "ns"}, secret); err != nil {
			t.Fatal(err)
		}
		if string(secret.Data["superuser-password"]) != "a" || string(secret.Data["replication-password"]) != "b" || string(secret.Data["admin-password"]) != "c" {
			t.Errorf("promote %v: got passwords %q", promote, secret.Data)
		}
		for _, changed := range []*corev1.Secret{secret, sourceSecret()} {
			if requests := r.clustersOfSecret(context.Background(), changed); len(requests) != 1 || requests[0].Name != "main" {
				t.Errorf("a change of Secret %s starts %v", changed.Name, requests)
			}
		}
	}
}

func TestStandbyBacksUpOnlyAfterPromotion(t *testing.T) {
	r := backupReconciler(t, credentials("id"), sourceSecret(), standbyCluster())
	later := backupClusterCreated.Add(5 * time.Hour)
	if _, err := reconcileBackup(r, later); err != nil {
		t.Fatal(err)
	}
	if names := backupNames(t, r); names != "" {
		t.Errorf("a standby got backups: %s", names)
	}
	cluster := getMain(t, r)
	cluster.Spec.Standby.Promote = true
	if err := r.Update(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	if _, err := reconcileBackup(r, later); err != nil {
		t.Fatal(err)
	}
	if names := backupNames(t, r); names != "main-initial" {
		t.Errorf("got backups %q after the promotion", names)
	}
}

func TestStandbyCannotBackUpOverItsSource(t *testing.T) {
	cluster := standbyCluster()
	cluster.Spec.Backup.Repository.Path = cluster.Spec.Standby.Repository.Path
	r := backupReconciler(t, credentials("id"), sourceSecret(), cluster)
	if _, err := reconcileBackup(r, backupClusterCreated); err == nil || !strings.Contains(err.Error(), "same repository path") {
		t.Errorf("got %v", err)
	}
	if s := getMain(t, r).Status.Standby; s == nil || !strings.Contains(s.Message, "same repository path") {
		t.Errorf("unexpected status %+v", s)
	}
}

func TestStandbyConfiguration(t *testing.T) {
	text, err := (&BGClusterReconciler{}).createSpiloConfiguration(standbyCluster(), true)
	if err != nil {
		t.Fatal(err)
	}
	config := struct {
		Bootstrap struct {
			Method string
			Dcs    struct {
				StandbyCluster struct {
					Methods []string `yaml:"create_replica_methods"`
					Restore string   `yaml:"restore_command"`
				} `yaml:"standby_cluster"`
			}
		}
		Postgresql map[string]interface{}
	}{}
	if err := yaml.Unmarshal([]byte(text), &config); err != nil {
		t.Fatal(err)
	}
	standby := config.Bootstrap.Dcs.StandbyCluster
	if standby.Restore != pgbackrest.StandbyArchiveGetCommand(false) || len(standby.Methods) != 2 || config.Bootstrap.Method != "" {
		t.Errorf("unexpected configuration:\n%s", text)
	}
	if config.Postgresql[standby.Methods[0]] == nil {
		t.Errorf("method %s is not defined in:\n%s", standby.Methods[0], text)
	}

	r := backupReconciler(t, credentials("id"), sourceSecret(), standbyCluster())
	if _, err := reconcileBackup(r, backupClusterCreated); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{}
	if err := r.Get(context.Background(), types.NamespacedName{Name: pgbackrest.SecretName("main"), Namespace: "ns"}, secret); err != nil {
		t.Fatal(err)
	}
	own, source := string(secret.Data[pgbackrest.ConfigKey]), string(secret.Data[pgbackrest.RestoreConfigKey])
	if !strings.Contains(source, "repo1-path=/ns/source/uid\n") || !strings.Contains(own, "repo1-path=/ns/main/uid\n") {
		t.Errorf("unexpected repositories in:\n%s\n%s", own, source)
	}
	// Both can have different WAL under the same name after a promotion
	for _, line := range strings.Split(source, "\n") {
		if strings.HasPrefix(line, "spool-path=") && strings.Contains(own, line+"\n") {
			t.Errorf("the source's WAL goes to the cluster's own spool: %s", line)
		}
	}
}

func TestStandbyPoolerPassword(t *testing.T) {
	for _, fromSource := range []string{"", "d"} {
		source := sourceSecret()
		if fromSource != "" {
			source.Data[access.PoolerKey] = []byte(fromSource)
		}
		cluster := standbyCluster()
		b := backupReconciler(t, source, cluster)
		r := &BGClusterReconciler{Client: b.Client, Scheme: b.Scheme}
		if _, err := r.reconcileSecret(context.Background(), cluster); err != nil {
			t.Fatal(err)
		}
		secret := &corev1.Secret{}
		if err := r.Get(context.Background(), types.NamespacedName{Name: "main", Namespace: "ns"}, secret); err != nil {
			t.Fatal(err)
		}
		password := string(secret.Data[access.PoolerKey])
		if password == "" || (fromSource != "" && password != fromSource) {
			t.Errorf("source has %q: got pooler password %q", fromSource, password)
		}
	}
}
