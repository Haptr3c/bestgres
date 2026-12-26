package sso

import (
	"crypto/x509"
	"maps"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
)

var users = []User{
	{Name: "alice", Login: OAuth, Identities: []string{"alice@example.com"}},
	{Name: "carol", Login: Certificate, Identities: []string{`Carol "CJ" Jones`, "all"}},
}

// firstRule returns the rule that PostgreSQL uses for a connection over the network
func firstRule(rules, connection, user string) string {
	for line := range strings.Lines(rules) {
		fields := strings.Fields(line)
		if len(fields) > 4 && (fields[0] == "host" || fields[0] == connection) && strings.HasPrefix(fields[1], "all") && fields[2] == `"`+user+`"` {
			return strings.Join(fields[4:], " ")
		}
	}
	return ""
}

func TestRules(t *testing.T) {
	full := Instance{Issuer: "https://login.example.com", Scope: "openid db", HasCA: true}
	oauth := `oauth issuer="https://login.example.com" scope="openid db" validator=bestgres_oauth delegate_ident_mapping=1`
	coordinator, worker := full, full
	coordinator.Citus, worker.Citus, worker.Worker = true, true, true
	for _, test := range []struct {
		name         string
		instance     Instance
		alice, carol string
	}{
		{"standalone", full, oauth, "cert map=bestgres_certificate"},
		{"coordinator", coordinator, oauth, "cert map=bestgres_certificate"},
		{"worker", worker, "cert map=bestgres_node", "cert map=bestgres_certificate"},
		{"no CA", Instance{Issuer: "https://login.example.com", Scope: "openid db"}, oauth, "reject"},
		{"nothing configured", Instance{}, "reject", "reject"},
	} {
		rules := Rules(users, test.instance)
		if got := firstRule(rules, "hostssl", "alice"); got != test.alice {
			t.Errorf("%s: alice: %s", test.name, got)
		}
		if got := firstRule(rules, "hostssl", "carol"); got != test.carol {
			t.Errorf("%s: carol: %s", test.name, got)
		}
		for _, user := range users {
			if got := firstRule(rules, "hostnossl", user.Name); got != "reject" {
				t.Errorf("%s: %s can log in without TLS: %s", test.name, user.Name, got)
			}
		}
	}
}

func TestIdentities(t *testing.T) {
	instance := Instance{NodeNames: []string{"node"}, PoolerNames: []string{"pooler"}}
	expect := func(expected ...string) {
		t.Helper()
		_, content, _ := strings.Cut(Identities(users, instance), "\n")
		if content != strings.Join(expected, "\n")+"\n" {
			t.Errorf("got\n%s", content)
		}
	}
	carol := []string{`bestgres_certificate "Carol ""CJ"" Jones" "carol"`, `bestgres_certificate "all" "carol"`, `bestgres_certificate "pooler" "carol"`}
	expect(carol...)
	instance.Citus = true
	expect(append(append([]string{`bestgres_node "node" "alice"`, `bestgres_local "postgres" "alice"`}, carol...),
		`bestgres_certificate "node" "carol"`, `bestgres_local "postgres" "carol"`)...)
}

func TestAllows(t *testing.T) {
	for _, test := range []struct {
		role, identity string
		expected       bool
	}{
		{"alice", "alice@example.com", true},
		{"alice", "eve@example.com", false},
		{"alice", "", false},
		{"carol", "all", false}, // not with a token
		{"postgres", "alice@example.com", false},
	} {
		if Allows(users, test.role, test.identity) != test.expected {
			t.Errorf("wrong answer for %v", test)
		}
	}
}

func TestUsers(t *testing.T) {
	got := Users(&bestgresv1.BGClusterSpec{Users: []bestgresv1.UserSpec{
		{Name: "a"}, {Name: "b", Login: "password"}, {Name: "c", Login: "none"}, {Name: "d", Login: "oauth"},
		{Name: "e", Login: "certificate", Identities: []string{"x"}},
	}})
	if len(got) != 2 || got[0].Name != "d" || got[0].Identities[0] != "d" || got[1].Identities[0] != "x" {
		t.Errorf("got %v", got)
	}
}

func TestCertificatesFollowTheCA(t *testing.T) {
	now := time.Now()
	ca, leaf := map[string][]byte{}, map[string][]byte{}
	update := func() (caChanged, leafChanged bool) {
		t.Helper()
		caChanged, err := UpdateCA(ca, now)
		if err != nil {
			t.Fatal(err)
		}
		leafChanged, err = UpdateCertificate(leaf, NodeName(ca[CertificateKey]), ca, now)
		if err != nil {
			t.Fatal(err)
		}
		// Whatever happens, pods with the previous bundle or certificate must work
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(TrustedCAs(ca))
		certificate, err := parseCertificate(leaf[CertificateKey])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := certificate.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Error(err)
		}
		nodes, _ := ReadPodNames(PodNames(ca))
		if !strings.Contains(strings.Join(nodes, " "), certificate.Subject.CommonName) {
			t.Errorf("%s is not in %s", certificate.Subject.CommonName, nodes)
		}
		return caChanged, leafChanged
	}

	if a, b := update(); !a || !b {
		t.Error("expected a CA and a certificate")
	}
	if a, b := update(); a || b {
		t.Error("expected no change")
	}
	now = now.Add(leafLifetime - leafRenewal + time.Hour)
	if a, b := update(); a || !b {
		t.Error("expected only a new certificate")
	}

	now = now.Add(caLifetime - caRenewal)
	old := maps.Clone(ca)
	if a, _ := update(); !a || string(ca[CertificateKey]) != string(old[CertificateKey]) {
		t.Error("expected a new CA that is not used yet")
	}
	if a, _ := update(); a {
		t.Error("the new CA was used too soon")
	}
	now = now.Add(trustDelay)
	if a, b := update(); !a || !b || string(ca[CertificateKey]) == string(old[CertificateKey]) {
		t.Error("expected the new CA to be used")
	}
	if !strings.Contains(string(TrustedCAs(ca)), string(old[CertificateKey])) {
		t.Error("pods do not trust the previous CA any more")
	}
}

func TestDamagedCAIsNotReplaced(t *testing.T) {
	if _, err := UpdateCA(map[string][]byte{CertificateKey: []byte("x")}, time.Now()); err == nil {
		t.Error("expected an error")
	}
}

func TestCleanCAs(t *testing.T) {
	ca := map[string][]byte{}
	if _, err := UpdateCA(ca, time.Now()); err != nil {
		t.Fatal(err)
	}
	certificate := string(ca[CertificateKey])
	got, err := CleanCAs([]byte("comment\n" + certificate + string(ca[KeyKey]) + certificate))
	if err != nil || string(got) != certificate+certificate {
		t.Errorf("got %s, %v", got, err)
	}
	for _, bad := range []string{"", "x", string(ca[KeyKey]), "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"} {
		if _, err := CleanCAs([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
