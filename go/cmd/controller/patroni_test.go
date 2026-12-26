package controller

import (
	"bestgres/certs"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v2"
)

const patroniConfig = `scope: db
restapi:
  listen: 0.0.0.0:8008
  authentication: {username: patroni, password: secret}
postgresql:
  parameters: {ssl: 'on', shared_buffers: 128MB, port: 5432}
  pg_hba: [local all all peer]
`

func patroniConfigFile(t *testing.T) string {
	file := filepath.Join(t.TempDir(), "patroni.yaml")
	if err := os.WriteFile(file, []byte(patroniConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATRONICTL_CONFIG_FILE", file)
	return file
}

func TestPatroniLogin(t *testing.T) {
	if login, err := readPatroniLogin(patroniConfigFile(t)); login != (patroniLogin{"patroni", "secret"}) || err != nil {
		t.Errorf("wrong login %v %v", login, err)
	}
	if login, err := readPatroniLogin(""); login != (patroniLogin{}) || err != nil {
		t.Errorf("a login without a configuration: %v %v", login, err)
	}
}

// The file has the new password some seconds before Patroni uses it
func TestCallsWorkWhilePatroniTakesOverANewPassword(t *testing.T) {
	file := patroniConfigFile(t)
	t.Setenv("POD_IP", "127.0.0.1")
	t.Setenv("SSL_CERTIFICATE_FILE", certs.CertificateFile)
	password := "secret"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, given, _ := r.BasicAuth(); given != password {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	previous := patroniTransport.DialContext
	t.Cleanup(func() {
		server.Close()
		patroniTransport.DialContext = previous
		patroniTransport.CloseIdleConnections()
		patroniAccepted.Store(nil)
	})
	patroniTransport.CloseIdleConnections()
	patroniTransport.DialContext = dialOnly(t, server.Listener.Addr().String())
	expect := func(when string, ok bool) {
		t.Helper()
		if patroniAnswersOK("/liveness") != ok {
			t.Errorf("%s: expected %v", when, ok)
		}
	}
	expect("at first", true)
	if err := os.WriteFile(file, []byte(strings.Replace(patroniConfig, "secret", "new", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	expect("before Patroni reads the file", true)
	password = "new"
	expect("after that", true)
	password = "other"
	expect("with a password that nobody told", false)
}

// The API answers without TLS, then only with it, while the certificate says nothing about the address
func TestCallsFollowPatroniToTLS(t *testing.T) {
	patroniConfigFile(t)
	t.Setenv("POD_IP", "127.0.0.1")
	t.Setenv("SSL_CERTIFICATE_FILE", certs.CertificateFile)
	t.Cleanup(func() { patroniEncrypts.Store(false) })
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_, _ = w.Write(append([]byte(r.Method+" "), body...))
	})
	previous := patroniTransport.DialContext
	t.Cleanup(func() { patroniTransport.DialContext = previous; patroniTransport.CloseIdleConnections() })

	for _, encrypted := range []bool{false, true, false} {
		server := httptest.NewUnstartedServer(handler)
		if encrypted {
			server.StartTLS()
		} else {
			server.Start()
		}
		patroniTransport.CloseIdleConnections()
		patroniTransport.DialContext = dialOnly(t, server.Listener.Addr().String())
		response, err := askPatroniAPI(t.Context(), http.MethodPatch, "/config", "change", 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if body, _ := io.ReadAll(response.Body); string(body) != "PATCH change" {
			t.Errorf("got %s %q", response.Status, body)
		}
		response.Body.Close()
		if patroniEncrypts.Load() != encrypted {
			t.Error("the protocol was not remembered")
		}
		server.Close()
	}
}

func TestPatroniGetsItsOwnPort(t *testing.T) {
	for ip, want := range map[string][2]string{
		"10.0.0.5": {"0.0.0.0:8009", "10.0.0.5:8009"},
		"fd00::5":  {"[::]:8009", "[fd00::5]:8009"},
	} {
		t.Setenv("PATRONI_RESTAPI_LISTEN", "")
		t.Setenv("PATRONI_RESTAPI_CONNECT_ADDRESS", "")
		t.Setenv("POD_IP", ip)
		t.Setenv("SSL_CERTIFICATE_FILE", certs.CertificateFile)
		if err := configurePatroniAPI(); err != nil {
			t.Fatal(err)
		}
		if got := [2]string{os.Getenv("PATRONI_RESTAPI_LISTEN"), os.Getenv("PATRONI_RESTAPI_CONNECT_ADDRESS")}; got != want {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	t.Setenv("PATRONI_RESTAPI_LISTEN", "")
	t.Setenv("SSL_CERTIFICATE_FILE", "")
	if err := configurePatroniAPI(); err != nil || os.Getenv("PATRONI_RESTAPI_LISTEN") != "" {
		t.Errorf("Spilo has its own settings: %v", err)
	}
}

func TestTurningOnTLSChangesNothingElse(t *testing.T) {
	file := patroniConfigFile(t)
	for range 2 { // again for the next certificate
		if err := encryptPatroniAPI(file); err != nil {
			t.Fatal(err)
		}
	}
	got, want := map[string]any{}, map[string]any{}
	text, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	expected := strings.Replace(patroniConfig, "  listen:", "  certfile: "+certs.CertificateFile+"\n  keyfile: "+certs.PrivateKeyFile+"\n  listen:", 1)
	if yaml.Unmarshal(text, &got) != nil || yaml.Unmarshal([]byte(expected), &want) != nil {
		t.Fatal("not YAML")
	}
	gotText, _ := yaml.Marshal(got)
	wantText, _ := yaml.Marshal(want)
	if string(gotText) != string(wantText) {
		t.Errorf("got\n%s\nwant\n%s", gotText, wantText)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("others can read the passwords: %v", err)
	}
}

func TestHealthChecksRevealOnlyTheStatus(t *testing.T) {
	asked := ""
	handler := healthHandler(func(_ context.Context, path string, _ time.Duration) (*http.Response, error) {
		asked = path
		if path == "/replica" {
			return nil, io.EOF
		}
		return &http.Response{StatusCode: http.StatusTeapot, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("details"))}, nil
	})
	for _, test := range []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/readiness", http.StatusTeapot, ""},
		{"HEAD", "/", http.StatusTeapot, ""},
		{"OPTIONS", "/primary", http.StatusTeapot, ""},
		{"GET", "/replica", http.StatusServiceUnavailable, ""},
		{"GET", "/metrics", http.StatusTeapot, "details"},
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(test.method, test.path, nil))
		if recorder.Code != test.status || recorder.Body.String() != test.body {
			t.Errorf("%s %s: %d %q", test.method, test.path, recorder.Code, recorder.Body)
		}
	}
	for _, request := range [][2]string{{"GET", "/config"}, {"GET", "/cluster"}, {"GET", "/patroni"}, {"GET", "/history"}, {"GET", "/failsafe"}, {"PATCH", "/config"}, {"POST", "/restart"}, {"POST", "/failsafe"}} {
		asked = ""
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(request[0], request[1], nil))
		if recorder.Code < 400 || asked != "" {
			t.Errorf("%v reached Patroni", request)
		}
	}
	if asked != "" {
		t.Error(asked)
	}
}

func dialOnly(t *testing.T, address string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, wanted string) (net.Conn, error) {
		if wanted != "127.0.0.1:"+patroniPort {
			t.Errorf("called %s", wanted)
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
}
