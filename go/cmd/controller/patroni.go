package controller

import (
	"bestgres/certs"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gopkg.in/yaml.v2"
)

const (
	// healthPort is where Kubernetes asks whether a pod is ready. In Spilo that is Patroni itself.
	healthPort = "8008"
	// patroniPort is only for the members of the cluster, and needs the password of Patroni
	patroniPort = "8009"
)

// patroniEncrypts tells whether the local Patroni expected TLS at the last call
var patroniEncrypts atomic.Bool

// patroniAccepted is the last login that the local Patroni accepted
var patroniAccepted atomic.Pointer[patroniLogin]

type patroniLogin struct{ username, password string }

// patroniConfigLock is held while something changes the configuration file of Patroni
var patroniConfigLock sync.Mutex

// managesPatroniAPI is false for images like Spilo, where Patroni keeps its own settings
func managesPatroniAPI() bool { return os.Getenv("SSL_CERTIFICATE_FILE") != "" }

// configurePatroniAPI moves the API of Patroni to a port of its own, with TLS if all members can
// already verify that. It has to run before Patroni starts, which prefers these variables to its file.
func configurePatroniAPI() error {
	if !managesPatroniAPI() {
		return nil
	}
	ip, listen := os.Getenv("POD_IP"), "0.0.0.0"
	if address := net.ParseIP(ip); address != nil && address.To4() == nil {
		listen = "::"
	}
	variables := map[string]string{
		"PATRONI_RESTAPI_LISTEN":          net.JoinHostPort(listen, patroniPort),
		"PATRONI_RESTAPI_CONNECT_ADDRESS": net.JoinHostPort(ip, patroniPort),
	}
	if apiCanEncrypt() {
		variables["PATRONI_RESTAPI_CERTFILE"] = certs.CertificateFile
		variables["PATRONI_RESTAPI_KEYFILE"] = certs.PrivateKeyFile
		patroniEncrypts.Store(true)
	}
	for name, value := range variables {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}

// apiCanEncrypt tells whether all members can verify the certificate of this one
func apiCanEncrypt() bool {
	_, err := os.Stat(certs.MembersFile)
	return managesPatroniAPI() && err == nil
}

// reloadPatroniAPI loads a new certificate, and turns TLS on once all members can verify it
func reloadPatroniAPI() error {
	if !apiCanEncrypt() {
		return nil // Patroni does not use the certificate yet
	}
	patroniConfigLock.Lock()
	defer patroniConfigLock.Unlock()
	log.Println("Loading the certificate for the API of Patroni")
	if err := encryptPatroniAPI(os.Getenv("PATRONICTL_CONFIG_FILE")); err != nil {
		return err
	}
	return mainProcess.Signal(syscall.SIGHUP)
}

func encryptPatroniAPI(file string) error {
	text, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	config := yaml.MapSlice{}
	if err := yaml.Unmarshal(text, &config); err != nil {
		return err
	}
	for i := range config {
		section, ok := config[i].Value.(yaml.MapSlice)
		if config[i].Key != "restapi" || !ok {
			continue
		}
		kept := yaml.MapSlice{}
		for _, item := range section {
			if item.Key != "certfile" && item.Key != "keyfile" {
				kept = append(kept, item)
			}
		}
		config[i].Value = append(kept,
			yaml.MapItem{Key: "certfile", Value: certs.CertificateFile},
			yaml.MapItem{Key: "keyfile", Value: certs.PrivateKeyFile})
		if text, err = yaml.Marshal(config); err != nil {
			return err
		}
		// Patroni must never read half a file
		written := filepath.Join(filepath.Dir(file), ".patroni.yaml.new")
		if err := os.WriteFile(written, text, 0o600); err != nil {
			return err
		}
		return os.Rename(written, file)
	}
	return fmt.Errorf("%s has no section restapi", file)
}

// patroniClient is only for the Patroni in the same pod. It does not verify the certificate, because
// nobody else can answer there, and because a primary must not stop only because its certificate ended.
func patroniClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: patroniTransport}
}

var patroniTransport = &http.Transport{
	TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true},
	IdleConnTimeout: 30 * time.Second,
}

// askPatroniAPI calls the local Patroni. In our image, Patroni accepts changes only with its password,
// and from the address of a member, which localhost is not. With TLS it needs the password for everything.
func askPatroniAPI(ctx context.Context, method, path, body string, timeout time.Duration) (*http.Response, error) {
	encrypted := patroniEncrypts.Load()
	response, err := tryPatroniAPI(ctx, method, path, body, timeout, encrypted)
	var netError net.Error
	if err == nil || !managesPatroniAPI() || errors.As(err, &netError) && netError.Timeout() || ctx.Err() != nil {
		return response, err
	}
	// Patroni takes a few seconds to turn TLS on
	response, otherErr := tryPatroniAPI(ctx, method, path, body, timeout, !encrypted)
	if otherErr != nil {
		return nil, err
	}
	patroniEncrypts.Store(!encrypted)
	return response, nil
}

func tryPatroniAPI(ctx context.Context, method, path, body string, timeout time.Duration, encrypted bool) (*http.Response, error) {
	scheme, port := "http", healthPort
	if managesPatroniAPI() {
		port = patroniPort
	}
	if encrypted {
		scheme = "https"
	}
	call := func(login patroniLogin) (*http.Response, error) {
		request, err := http.NewRequestWithContext(ctx, method, scheme+"://"+net.JoinHostPort(os.Getenv("POD_IP"), port)+path, strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/json")
		if login.username != "" {
			request.SetBasicAuth(login.username, login.password)
		}
		response, err := patroniClient(timeout).Do(request)
		if err == nil && response.StatusCode != http.StatusUnauthorized {
			patroniAccepted.Store(&login)
		}
		return response, err
	}
	login, err := readPatroniLogin(os.Getenv("PATRONICTL_CONFIG_FILE"))
	if err != nil {
		return nil, err
	}
	accepted := patroniAccepted.Load()
	response, err := call(login)
	if err != nil || response.StatusCode != http.StatusUnauthorized || accepted == nil || *accepted == login {
		return response, err
	}
	// Patroni takes up to 10 seconds to use a new password. If it looked dead meanwhile, the pod would
	// not be ready, and the fence could stop a primary.
	response.Body.Close()
	return call(*accepted)
}

// readPatroniLogin returns nothing for Spilo, which sets no password
func readPatroniLogin(file string) (login patroniLogin, err error) {
	if file == "" {
		return login, nil
	}
	text, err := os.ReadFile(file)
	if err != nil {
		return login, err
	}
	var config struct {
		RestAPI struct {
			Authentication struct{ Username, Password string }
		}
	}
	if err := yaml.Unmarshal(text, &config); err != nil {
		return login, err
	}
	return patroniLogin{config.RestAPI.Authentication.Username, config.RestAPI.Authentication.Password}, nil
}

func getPatroni(ctx context.Context, path string, timeout time.Duration) (*http.Response, error) {
	return askPatroniAPI(ctx, http.MethodGet, path, "", timeout)
}

// healthChecks are the paths where Patroni answers with a status code. The kubelet and load balancers
// have no password, so they get that code from here, and nothing else.
var healthChecks = []string{
	"/{$}", "/liveness", "/readiness", "/health", "/primary", "/read-write", "/leader", "/standby-leader", "/standby_leader",
	"/replica", "/read-only", "/synchronous", "/sync", "/read-only-sync", "/quorum", "/read-only-quorum", "/asynchronous", "/async",
}

func healthHandler(ask func(ctx context.Context, path string, timeout time.Duration) (*http.Response, error)) http.Handler {
	forward := func(w http.ResponseWriter, r *http.Request, body bool) {
		response, err := ask(r.Context(), r.URL.RequestURI(), 5*time.Second)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer response.Body.Close()
		if body {
			w.Header().Set("Content-Type", response.Header.Get("Content-Type"))
		}
		w.WriteHeader(response.StatusCode)
		if body {
			_, _ = io.Copy(w, response.Body)
		}
	}
	mux := http.NewServeMux()
	for _, path := range healthChecks {
		for _, method := range []string{http.MethodGet, http.MethodOptions} { // GET includes HEAD
			mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) { forward(w, r, false) })
		}
	}
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) { forward(w, r, true) })
	return mux
}

// serveHealth answers the health checks until the process ends
func serveHealth() {
	server := &http.Server{Addr: ":" + healthPort, Handler: healthHandler(getPatroni), ReadHeaderTimeout: 5 * time.Second}
	// Without it the pod would never be ready
	log.Printf("Health checks: %v", server.ListenAndServe())
	os.Exit(1)
}
