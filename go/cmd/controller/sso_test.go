package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/sso"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type ssoFixture struct {
	*ssoManager
	client   client.Client
	reports  []string
	queries  []string
	rules    string // the answer about the rules
	existing string // how many of the roles exist
	primary  bool
	down     bool
}

func newSSOFixture(t *testing.T, bgCluster *bestgresv1.BGCluster) *ssoFixture {
	scheme := runtime.NewScheme()
	if err := bestgresv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(bgCluster).Build()
	f := &ssoFixture{client: c, rules: "3|"}
	f.ssoManager = &ssoManager{
		client: c, cluster: client.ObjectKeyFromObject(bgCluster),
		secretDir: directory, rulesFile: filepath.Join(directory, "hba"), identitiesFile: filepath.Join(directory, "ident"),
		isPrimary: func() bool { return f.primary },
		report:    func(problem string) error { f.reports = append(f.reports, problem); return nil },
		query: func(_ context.Context, _, sql string) (string, error) {
			if f.down {
				return "", errors.New("no socket")
			}
			f.queries = append(f.queries, sql)
			if strings.Contains(sql, "pg_dist_authinfo") {
				return f.existing + "\n", nil
			}
			return "t\n" + f.rules + "\n\n", nil
		},
	}
	return f
}

func ssoCluster() *bestgresv1.BGCluster {
	return &bestgresv1.BGCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "default"},
		Spec: bestgresv1.BGClusterSpec{
			Authentication: &bestgresv1.AuthenticationSpec{},
			Users:          []bestgresv1.UserSpec{{Name: "carol", Login: "certificate"}},
		},
	}
}

func TestSSOLoadsRulesOnlyAfterChanges(t *testing.T) {
	t.Setenv("SSL_CA_FILE", "x")
	f := newSSOFixture(t, ssoCluster())
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(f.secretDir, sso.CAKey), []byte("ca"), 0o600); err != nil {
		t.Fatal(err)
	}

	f.down = true
	f.step(ctx)
	if len(f.reports) != 0 {
		t.Errorf("reported %q while PostgreSQL was starting", f.reports)
	}
	f.down = false
	f.step(ctx)
	f.step(ctx)
	if len(f.queries) != 1 || len(f.reports) != 1 || f.reports[0] != "" {
		t.Errorf("expected one reload and one report, got %d and %q", len(f.queries), f.reports)
	}
	if rules, _ := os.ReadFile(f.rulesFile); !strings.Contains(string(rules), `hostssl all "carol" all cert`) {
		t.Errorf("got the rules %s", rules)
	}

	// A new certificate, and a new user
	if err := os.WriteFile(filepath.Join(f.secretDir, sso.CertificateKey), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.step(ctx)
	bgCluster := &bestgresv1.BGCluster{}
	if err := f.client.Get(ctx, f.cluster, bgCluster); err != nil {
		t.Fatal(err)
	}
	bgCluster.Spec.Users[0].Identities = []string{"Carol"}
	if err := f.client.Update(ctx, bgCluster); err != nil {
		t.Fatal(err)
	}
	f.step(ctx)
	if len(f.queries) != 3 {
		t.Errorf("expected 3 reloads, got %d", len(f.queries))
	}
}

func TestSSOReportsProblems(t *testing.T) {
	f := newSSOFixture(t, ssoCluster())
	ctx := context.Background()
	f.rules = "0|"
	f.step(ctx)
	f.rules = "2|bad line"
	f.step(ctx)
	f.rules = "2|"
	f.step(ctx)
	if len(f.reports) != 3 || !strings.Contains(f.reports[0], "too old") || !strings.Contains(f.reports[1], "bad line") || f.reports[2] != "" {
		t.Errorf("got %q", f.reports)
	}
}

func TestSSOLeavesOtherClustersAlone(t *testing.T) {
	bgCluster := ssoCluster()
	bgCluster.Spec.Authentication, bgCluster.Spec.Users = nil, nil
	f := newSSOFixture(t, bgCluster)
	f.step(context.Background())
	if len(f.reports) != 0 {
		t.Errorf("reported %q", f.reports)
	}
}

func TestSSONeedsTheConfiguredCAOfTheIssuer(t *testing.T) {
	bgCluster := ssoCluster()
	bgCluster.Spec.Authentication.OAuth = &bestgresv1.OAuthSpec{Issuer: "https://login.example.com", Audience: "db", UsernameClaim: "sub",
		CASecret: &bestgresv1.CASecretRef{Name: "ca"}}
	f := newSSOFixture(t, bgCluster)
	if _, err := f.write(bgCluster); err != nil {
		t.Fatal(err)
	}
	if _, err := f.authorize(context.Background(), "alice", "token"); err == nil || !strings.Contains(err.Error(), "waiting for the CA") {
		t.Errorf("got %v", err)
	}
}

func TestSSOTellsCitusAboutUsersOnceTheyExist(t *testing.T) {
	f := newSSOFixture(t, ssoCluster())
	f.sharded, f.primary, f.existing = true, true, "0"
	count := func() int {
		f.step(context.Background())
		return strings.Count(strings.Join(f.queries, "\n"), "INSERT INTO pg_dist_authinfo")
	}
	if got := count(); got != 1 {
		t.Errorf("got %d", got)
	}
	f.existing = "1"
	if got := count(); got != 2 {
		t.Errorf("did not try again: %d", got)
	}
	if got := count(); got != 2 {
		t.Errorf("did it again without a reason: %d", got)
	}
	f.primary = false
	count()
	f.primary = true
	if got := count(); got != 3 {
		t.Errorf("did not do it again after a promotion: %d", got)
	}
}
