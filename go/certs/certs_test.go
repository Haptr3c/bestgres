package certs

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

func newCA(t *testing.T) Pair {
	t.Helper()
	ca, err := NewCA("db", start)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func issue(t *testing.T, ca Pair, names ...string) Pair {
	t.Helper()
	pair, err := ca.Issue(names, start)
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

func TestCheckExplainsWhatIsWrong(t *testing.T) {
	ca, other := newCA(t), newCA(t)
	pair := issue(t, ca, "db.prod.svc")
	public, private, _ := ed25519.GenerateKey(rand.Reader)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotAfter: start.Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := x509.MarshalPKCS8PrivateKey(private)
	ed := Pair{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})}

	for name, test := range map[string]struct {
		pair  Pair
		trust []byte
		names []string
		now   time.Time
		want  string // part of the error, or empty if there is none
	}{
		"valid":           {pair, ca.Certificate, []string{"db.prod.svc"}, start, ""},
		"valid, two CAs":  {pair, Bundle(other.Certificate, ca.Certificate), nil, start, ""},
		"other name":      {pair, ca.Certificate, []string{"db.prod.svc", "db-repl.prod.svc"}, start, "not valid for db-repl.prod.svc"},
		"other CA":        {pair, other.Certificate, nil, start, "unknown authority"},
		"no CA":           {pair, nil, nil, start, "no CA certificate"},
		"expired":         {pair, ca.Certificate, nil, start.Add(serverLifetime + time.Hour), "expired"},
		"key of another":  {Pair{pair.Certificate, other.Key}, ca.Certificate, nil, start, "does not match"},
		"empty":           {Pair{}, ca.Certificate, nil, start, "failed to find"},
		"Ed25519":         {ed, ed.Certificate, nil, start, "Ed25519"},
		"wildcard":        {issue(t, ca, "*.prod.svc"), ca.Certificate, []string{"db.prod.svc"}, start, ""},
		"wildcard, wrong": {issue(t, ca, "*.prod.svc"), ca.Certificate, []string{"db.test.svc"}, start, "not valid for db.test.svc"},
	} {
		err := test.pair.Check(test.trust, test.names, test.now)
		if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want %q", name, err, test.want)
		}
	}
}

func TestRenewal(t *testing.T) {
	ca := newCA(t)
	pair := issue(t, ca, "a", "b")
	for name, test := range map[string]struct {
		names []string
		after time.Duration
		want  bool
	}{
		"new":         {[]string{"a", "b"}, 0, false},
		"ends soon":   {[]string{"a", "b"}, serverLifetime - serverRenewal + time.Hour, true},
		"other names": {[]string{"a", "c"}, 0, true},
	} {
		if got := pair.NeedsRenewal(test.names, start.Add(test.after)); got != test.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
	if !CAUsable(ca, start) || CAUsable(ca, start.Add(caLifetime-caRenewal+time.Hour)) || CAUsable(Pair{}, start) || CAUsable(pair, start) {
		t.Error("wrong CAUsable")
	}
}

// Two servers get certificates from a new CA. At every moment, each one must trust what the other one
// shows, even if a changed Secret takes almost SpreadTime to arrive.
func TestNewCAWithoutInterruption(t *testing.T) {
	oldCA, newerCA := newCA(t), newCA(t)
	names := []string{"db"}
	const delay = SpreadTime - time.Second
	type server struct {
		served  Served
		history []Served
		wanted  Pair
		begins  time.Duration // when it notices the new CA
	}
	servers := []*server{{wanted: issue(t, newerCA, names...)}, {wanted: issue(t, newerCA, names...), begins: 20 * time.Minute}}
	for _, s := range servers {
		s.served, _ = Served{}.Next(issue(t, oldCA, names...), oldCA.Certificate, Others{}, start.Add(-24*time.Hour))
		s.history = []Served{s.served}
	}
	at := func(s *server, now time.Time) Served { // what its pods have
		for i := len(s.history) - 1; i > 0; i-- {
			if !now.Before(s.history[i].Changed.Add(delay)) {
				return s.history[i]
			}
		}
		return s.history[0]
	}

	trust := Bundle(newerCA.Certificate)
	for elapsed := time.Duration(0); elapsed < 4*time.Hour; elapsed += 30 * time.Second {
		now := start.Add(elapsed)
		for i, s := range servers {
			if other := servers[1-i].served; elapsed >= s.begins {
				next, _ := s.served.Next(s.wanted, trust, Others{Trust: other.Trusts(trust, now), Switched: other.Check(trust, nil, now) == nil}, now)
				if !next.Changed.Equal(s.served.Changed) {
					s.history = append(s.history, next)
				}
				s.served = next
			}
		}
		for i, s := range servers {
			for _, shown := range []Served{at(servers[1-i], now), servers[1-i].served} { // arrived late, or at once
				for _, trusting := range []Served{at(s, now), s.served} {
					if err := shown.Check(trusting.Trust, nil, now); err != nil {
						t.Fatalf("after %v, server %d refuses the other one: %v", elapsed, i, err)
					}
				}
			}
		}
	}
	for i, s := range servers {
		if !bytes.Equal(s.served.Certificate, s.wanted.Certificate) || !bytes.Equal(s.served.Trust, trust) {
			t.Errorf("server %d did not finish", i)
		}
	}
}

func TestRenewalWithTheSameCAIsImmediate(t *testing.T) {
	ca := newCA(t)
	served, _ := Served{}.Next(issue(t, ca, "db"), Bundle(ca.Certificate), Others{Members: true}, start)
	wanted := issue(t, ca, "db")
	next, wait := served.Next(wanted, Bundle(ca.Certificate), Others{Trust: true, Switched: true}, start.Add(time.Hour))
	if !bytes.Equal(next.Certificate, wanted.Certificate) || wait != 0 {
		t.Error("the certificate was not replaced")
	}
}

func TestReloadUntilItWorks(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tls.crt")
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("one")
	files, reloads := []string{file, file + ".missing"}, 0
	var problem error
	reload := func() error { reloads++; return problem }
	loaded := digest(files)
	if loaded = reloadIfChanged(files, loaded, reload); reloads != 0 {
		t.Error("reloaded without a change")
	}
	write("two")
	problem = errors.New("not running")
	loaded = reloadIfChanged(files, loaded, reload)
	problem = nil
	loaded = reloadIfChanged(files, loaded, reload)
	reloadIfChanged(files, loaded, reload)
	if reloads != 2 {
		t.Errorf("reloaded %d times, want 2", reloads)
	}
}
