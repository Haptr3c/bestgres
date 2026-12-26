package monitoring

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"bestgres/certs"
)

func renew(t *testing.T, ca, served map[string][]byte, now time.Time) (map[string][]byte, map[string][]byte) {
	t.Helper()
	ca, served, err := Renew(ca, served, now)
	if err != nil {
		t.Fatal(err)
	}
	return ca, served
}

func TestRenewKeepsWhatIsGood(t *testing.T) {
	now := time.Now()
	ca, served := renew(t, nil, nil, now)
	if len(served[PasswordKey]) < 20 || bytes.Contains(served[certs.TrustKey], []byte("PRIVATE")) {
		t.Fatal("weak password, or the key of the CA got out")
	}
	sameCA, same := renew(t, ca, served, now.Add(24*time.Hour))
	for key := range served {
		if !bytes.Equal(same[key], served[key]) {
			t.Errorf("%s changed without a reason", key)
		}
	}

	served[PasswordKey] = []byte("own")
	laterCA, later := renew(t, sameCA, served, now.Add(80*24*time.Hour))
	if bytes.Equal(later[certs.CertificateKey], served[certs.CertificateKey]) {
		t.Error("the certificate was not renewed")
	}
	if !bytes.Equal(laterCA[certs.CertificateKey], ca[certs.CertificateKey]) || !bytes.Equal(later[certs.TrustKey], served[certs.TrustKey]) {
		t.Error("Prometheus would need another CA")
	}
	if string(later[PasswordKey]) != "own" {
		t.Error("the password changed")
	}
}

func TestOnlyWithLoginAndCertificate(t *testing.T) {
	_, served := renew(t, nil, nil, time.Now())
	dir := t.TempDir()
	read := Files(dir)
	server := httptest.NewUnstartedServer(Protect(read, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("bestgres_up 1")) })))
	server.TLS = &tls.Config{}
	UseCertificate(read)(server.TLS)
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(served[certs.TrustKey])
	get := func(user, password string) (int, error) {
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: ServerName}}}
		request, _ := http.NewRequest(http.MethodGet, server.URL, nil)
		if user != "" {
			request.SetBasicAuth(user, password)
		}
		response, err := client.Do(request)
		if err != nil {
			return 0, err
		}
		response.Body.Close()
		return response.StatusCode, nil
	}

	write := func(data map[string][]byte) {
		for key, value := range data {
			if err := os.WriteFile(filepath.Join(dir, key), value, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(served)
	for _, test := range []struct {
		user, password string
		status         int
	}{
		{"", "", http.StatusUnauthorized},
		{"prometheus", "wrong", http.StatusUnauthorized},
		{"other", string(served[PasswordKey]), http.StatusUnauthorized},
		{"prometheus", string(served[PasswordKey]), http.StatusOK},
	} {
		if status, err := get(test.user, test.password); status != test.status || err != nil {
			t.Errorf("%q %q: %d %v", test.user, test.password, status, err)
		}
	}
	// A new password counts at once, also with a line break after it
	write(map[string][]byte{PasswordKey: []byte("new\n")})
	if status, err := get("prometheus", "new"); status != http.StatusOK || err != nil {
		t.Errorf("the new password: %d %v", status, err)
	}
	write(map[string][]byte{PasswordKey: nil})
	if status, _ := get("prometheus", ""); status != http.StatusServiceUnavailable {
		t.Errorf("an empty password: %d", status)
	}
}
