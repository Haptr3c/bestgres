package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

type issuer struct {
	*httptest.Server
	keys     map[string]*ecdsa.PrivateKey
	requests atomic.Int32
	down     atomic.Bool
}

func newIssuer(t *testing.T) *issuer {
	i := &issuer{keys: map[string]*ecdsa.PrivateKey{}}
	i.addKey(t, "one")
	i.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i.requests.Add(1)
		if i.down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/keys" {
			set := jose.JSONWebKeySet{}
			for id, key := range i.keys {
				set.Keys = append(set.Keys, jose.JSONWebKey{Key: key.Public(), KeyID: id, Use: "sig", Algorithm: "ES256"})
			}
			_ = json.NewEncoder(w).Encode(set)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": i.URL, "jwks_uri": i.URL + "/keys"})
	}))
	t.Cleanup(i.Close)
	return i
}

func (i *issuer) addKey(t *testing.T, id string) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	i.keys[id] = key
}

func (i *issuer) verifier(t *testing.T) *Verifier {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: i.Certificate().Raw})
	v, err := NewVerifier(Config{Issuer: i.URL, Audience: "db", RequiredScopes: []string{"connect"}, UsernameClaim: "email", CA: string(ca)})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func (i *issuer) token(t *testing.T, kid string, changes map[string]any) string {
	claims := map[string]any{
		"iss": i.URL, "aud": []string{"other", "db"}, "exp": time.Now().Add(time.Hour).Unix(),
		"scope": "openid connect", "sub": "123", "email": "alice@example.com", "email_verified": true,
	}
	for name, value := range changes {
		if value == nil {
			delete(claims, name)
		} else {
			claims[name] = value
		}
	}
	return sign(t, jose.SigningKey{Algorithm: jose.ES256, Key: jose.JSONWebKey{Key: i.keys[kid], KeyID: kid}}, claims)
}

func sign(t *testing.T, key jose.SigningKey, claims any) string {
	signer, err := jose.NewSigner(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestVerify(t *testing.T) {
	i := newIssuer(t)
	v := i.verifier(t)
	now := time.Now()
	for _, test := range []struct {
		name     string
		changes  map[string]any
		identity string
		problem  string
	}{
		{"valid", nil, "alice@example.com", ""},
		{"one audience", map[string]any{"aud": "db"}, "alice@example.com", ""},
		{"scopes of Entra ID", map[string]any{"scope": nil, "scp": "connect"}, "alice@example.com", ""},
		{"scopes of Okta", map[string]any{"scope": nil, "scp": []string{"connect"}}, "alice@example.com", ""},
		{"small clock difference", map[string]any{"exp": now.Add(-30 * time.Second).Unix()}, "alice@example.com", ""},
		{"expired", map[string]any{"exp": now.Add(-2 * time.Minute).Unix()}, "alice@example.com", "not valid now"},
		{"never expires", map[string]any{"exp": nil}, "alice@example.com", "no expiry"},
		{"not valid yet", map[string]any{"nbf": now.Add(time.Hour).Unix()}, "alice@example.com", "not valid now"},
		{"other audience", map[string]any{"aud": "web"}, "alice@example.com", "audience"},
		{"no audience", map[string]any{"aud": nil}, "alice@example.com", "audience"},
		{"no scope", map[string]any{"scope": "openid"}, "alice@example.com", "scope"},
		{"part of the scope", map[string]any{"scope": "connect-all"}, "alice@example.com", "scope"},
		{"other issuer", map[string]any{"iss": "https://evil.example.com"}, "", "issuer"},
		{"no identity", map[string]any{"email": nil}, "", "claim"},
		{"identity is a list", map[string]any{"email": []string{"a"}}, "", "claim"},
		{"control characters", map[string]any{"email": "a\nb"}, "", "claim"},
		{"address not verified", map[string]any{"email_verified": false}, "", "not verified"},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity, err := v.Verify(context.Background(), i.token(t, "one", test.changes))
			if identity != test.identity || (err == nil) != (test.problem == "") || err != nil && !strings.Contains(err.Error(), test.problem) {
				t.Errorf("got %q, %v", identity, err)
			}
		})
	}
	if got := i.requests.Load(); got != 2 {
		t.Errorf("expected 2 requests to the issuer, got %d", got)
	}
}

func TestVerifyRefusesForgedTokens(t *testing.T) {
	i, other := newIssuer(t), newIssuer(t)
	v := i.verifier(t)
	claims := map[string]any{"iss": i.URL, "aud": "db", "exp": time.Now().Add(time.Hour).Unix(), "scope": "connect", "email": "alice@example.com"}
	public, _ := json.Marshal(jose.JSONWebKey{Key: i.keys["one"].Public(), KeyID: "one"})
	valid := strings.Split(i.token(t, "one", nil), ".")
	for name, token := range map[string]string{
		"garbage":                  "abc",
		"key of somebody else":     other.token(t, "one", map[string]any{"iss": i.URL}),
		"public key as the secret": sign(t, jose.SigningKey{Algorithm: jose.HS256, Key: public}, claims),
		"no signature":             "eyJhbGciOiJub25lIn0." + valid[1] + ".",
		"signature removed":        valid[0] + "." + valid[1] + ".",
	} {
		if identity, err := v.Verify(context.Background(), token); err == nil || identity != "" {
			t.Errorf("%s: got %q, %v", name, identity, err)
		} else if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error has the token", name)
		}
	}
}

func TestKeyRotationAndOutage(t *testing.T) {
	i := newIssuer(t)
	v := i.verifier(t)
	now := time.Now()
	v.now = func() time.Time { return now }
	long := map[string]any{"exp": now.Add(100 * time.Hour).Unix()}
	verify := func(kid string) error {
		_, err := v.Verify(context.Background(), i.token(t, kid, long))
		return err
	}
	if err := verify("one"); err != nil {
		t.Fatal(err)
	}
	old := i.token(t, "one", long)

	// A new key works, but unknown ones do not cause a request each
	i.addKey(t, "two")
	if verify("two") == nil {
		t.Error("expected the issuer not to be asked again so soon")
	}
	now = now.Add(keysRetry)
	if err := verify("two"); err != nil {
		t.Error(err)
	}
	before := i.requests.Load()
	foreign := newIssuer(t)
	foreign.addKey(t, "three")
	for range 20 {
		if _, err := v.Verify(context.Background(), foreign.token(t, "three", nil)); err == nil {
			t.Error("accepted an unknown key")
		}
	}
	if i.requests.Load() != before {
		t.Error("unknown keys caused requests to the issuer")
	}

	// A withdrawn key stops working
	delete(i.keys, "one")
	now = now.Add(keysRefresh)
	if err := v.Refresh(context.Background()); err != nil {
		t.Error(err)
	}
	if _, err := v.Verify(context.Background(), old); err == nil {
		t.Error("accepted a withdrawn key")
	}

	// Logins go on without the issuer, but not forever
	i.down.Store(true)
	now = now.Add(keysRefresh)
	if err := v.Refresh(context.Background()); err != nil {
		t.Error(err)
	}
	if err := verify("two"); err != nil {
		t.Error(err)
	}
	now = now.Add(keysExpire)
	if err := verify("two"); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("expected the reason why there are no keys, got %v", err)
	}
}

func TestIssuerMustBeTrusted(t *testing.T) {
	i := newIssuer(t)
	v, err := NewVerifier(Config{Issuer: i.URL, Audience: "db", UsernameClaim: "sub"})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Refresh(context.Background()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Errorf("got %v", err)
	}
	if _, err := NewVerifier(Config{Issuer: "http://example.com", Audience: "db", UsernameClaim: "sub"}); err == nil {
		t.Error("accepted an issuer without TLS")
	}
}

func TestServe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go Serve(listener, func(_ context.Context, role, token string) (string, error) {
		if token == "good" {
			return role + "@example.com", nil
		}
		return "", errors.New("bad\x00token")
	})
	for request, expected := range map[string]string{
		"alice\x00good\x00":        "+alice@example.com\x00\x00",
		"alice\x00no\x00":          "-\x00badtoken\x00",
		"alice\x00good\x00bob":     "",
		"\x00good\x00":             "",
		"alice\x00good\x00bob\x00": "",
	} {
		connection, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(connection, request)
		answer, _ := io.ReadAll(connection)
		connection.Close()
		if string(answer) != expected {
			t.Errorf("%q: got %q", request, answer)
		}
	}
}
