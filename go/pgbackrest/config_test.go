package pgbackrest

import (
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func repository() bestgresv1.BackupRepository {
	return bestgresv1.BackupRepository{S3: bestgresv1.S3Repository{
		Bucket: "b", Region: "r", Endpoint: "s3.example.com:9000", PathStyle: true, KMSKeyID: "alias/backups",
		CredentialsSecret: "creds", CASecret: "ca",
	}, EncryptionSecret: "key"}
}

func cluster(backup bestgresv1.BackupSpec) *bestgresv1.BGCluster {
	return &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "main", Namespace: "ns", UID: "uid"},
		Spec:       bestgresv1.BGClusterSpec{Backup: &backup},
	}
}

func TestBackupConfig(t *testing.T) {
	days := int32(14)
	creds := Credentials{AccessKeyID: "id", SecretAccessKey: "secret", Passphrase: "pass", CA: "pem"}
	conf, err := BackupConfig(cluster(bestgresv1.BackupSpec{
		Repository: repository(), Retention: bestgresv1.BackupRetention{Days: &days},
	}), creds)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"repo1-path=/ns/main/uid", "repo1-s3-endpoint=s3.example.com", "repo1-storage-port=9000",
		"repo1-s3-uri-style=path", "repo1-s3-key=id", "repo1-s3-key-secret=secret",
		"repo1-cipher-pass=pass", "repo1-storage-ca-file=/etc/pgbackrest/ca.crt",
		"repo1-s3-kms-key-id=alias/backups", "repo1-retention-full-type=time", "repo1-retention-full=14",
	} {
		if !strings.Contains(conf, line+"\n") {
			t.Errorf("missing %q in:\n%s", line, conf)
		}
	}
	if id, secret := S3Keys(conf); id != "id" || secret != "secret" {
		t.Errorf("read back the keys %q and %q", id, secret)
	}
}

func TestInstanceRoleNeedsNoCredentials(t *testing.T) {
	repo := bestgresv1.BackupRepository{S3: bestgresv1.S3Repository{Bucket: "b", Region: "r", Endpoint: "e"}}
	conf, err := BackupConfig(cluster(bestgresv1.BackupSpec{Repository: repo}), Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(conf, "repo1-s3-key-type=auto\n") || strings.Contains(conf, "repo1-s3-key=") {
		t.Errorf("unexpected credentials settings in:\n%s", conf)
	}
	if !strings.Contains(conf, "repo1-retention-full=2\n") {
		t.Errorf("default retention missing in:\n%s", conf)
	}
}

func TestSecretsCannotAddOptions(t *testing.T) {
	for _, value := range []string{"id\nrepo1-path=/other", "id\n", " id", ""} {
		_, err := RestoreConfig(&bestgresv1.RestoreSpec{Repository: repository()},
			Credentials{AccessKeyID: value, SecretAccessKey: "s", Passphrase: "p"})
		if err == nil {
			t.Errorf("%q was accepted", value)
		}
	}
}

func TestRestoreCommand(t *testing.T) {
	const prefix = "pgbackrest --config=/etc/pgbackrest/restore.conf --stanza=db "
	at := metav1.NewTime(time.Date(2026, 1, 2, 5, 4, 5, 0, time.FixedZone("", 2*3600)))
	for want, spec := range map[string]bestgresv1.RestoreSpec{
		"restore": {},
		`--type=time "--target=2026-01-02 03:04:05+00" --target-action=promote restore`: {TargetTime: &at},
		"--set=L --type=name --target=n --target-action=promote --target-timeline=2 restore": {
			TargetName: "n", BackupLabel: "L", TargetTimeline: 2},
		`--repo=1 "--repo-target-time=2026-01-02 03:04:05+00" restore`: {RepositoryTime: &at},
		"--type=lsn --target=0/1 --target-action=promote restore":      {TargetLSN: "0/1"},
	} {
		if got := RestoreCommand(&spec, false, false); got != prefix+want {
			t.Errorf("got %q, want %q", got, prefix+want)
		}
	}
}

func TestDrillsDoNotActForTheirSource(t *testing.T) {
	got := RestoreCommand(&bestgresv1.RestoreSpec{TargetName: "n"}, true, true)
	for _, want := range []string{"--archive-mode=off ", "=max_logical_replication_workers=0 ", "=cron.launch_active_jobs=off ", "=citus.node_connection_timeout=1000 "} {
		if !strings.Contains(got, want) {
			t.Errorf("%s is missing in %s", want, got)
		}
	}
}

func TestSnapshotRecoversLikeABackup(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 2, 5, 4, 5, 0, time.FixedZone("", 2*3600)))
	snapshot := &bestgresv1.SnapshotSource{Name: "s"}
	const get = `restore_command=pgbackrest --config=/etc/pgbackrest/restore.conf --stanza=db archive-get %f "%p"`
	for want, spec := range map[string]bestgresv1.RestoreSpec{
		get + "|recovery_target_timeline=latest": {},
		get + "|recovery_target_time=2026-01-02 03:04:05+00|recovery_target_action=promote|recovery_target_timeline=latest": {TargetTime: &at},
		get + "|recovery_target_name=n|recovery_target_action=promote|recovery_target_timeline=2":                           {TargetName: "n", TargetTimeline: 2},
		get + "|recovery_target_lsn=0/1|recovery_target_action=promote|recovery_target_timeline=latest":                     {TargetLSN: "0/1"},
		strings.Replace(get, " --stanza", ` --repo=1 "--repo-target-time=2026-01-02 03:04:05+00" --stanza`, 1) + "|recovery_target_timeline=latest": {
			RepositoryTime: &at},
	} {
		spec.Snapshot = snapshot
		settings := []string{}
		for _, setting := range RecoverySettings(&spec, false) {
			settings = append(settings, setting[0]+"="+setting[1])
		}
		if got := strings.Join(settings, "|"); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
		if command := RestoreCommand(&spec, false, false); command != "/app/controller restore-snapshot" {
			t.Errorf("command: %s", command)
		}
	}

	// Members of a sharded cluster must not talk to the nodes of their source, however they are restored
	fence := map[string]string{}
	for _, setting := range RecoverySettings(&bestgresv1.RestoreSpec{Snapshot: snapshot}, true) {
		fence[setting[0]] = setting[1]
	}
	command := RestoreCommand(&bestgresv1.RestoreSpec{}, true, false)
	if fence["citus.node_conninfo"] == "" || !strings.Contains(command, "--recovery-option=citus.node_conninfo="+fence["citus.node_conninfo"]) {
		t.Errorf("settings %v, command %s", fence, command)
	}
}
