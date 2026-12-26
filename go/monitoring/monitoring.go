// Package monitoring protects the metrics of the operator, the databases and the poolers. All of them
// have the same certificate and login, so that one configuration of Prometheus fits every pod.
package monitoring

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"bestgres/certs"
)

const (
	// SecretName is the Secret for the pods and for Prometheus
	SecretName = "bestgres-metrics"
	// CASecretName is the Secret with the private key of the CA, which no pod gets
	CASecretName = "bestgres-metrics-ca"
	// ServerName is the name in the certificate. Prometheus connects to addresses of pods, and compares this name.
	ServerName = "bestgres-metrics"
	// Dir is where the pods find the Secret
	Dir = "/etc/bestgres/metrics"

	UsernameKey = "username"
	PasswordKey = "password"
	username    = "prometheus"
)

// Credentials is what a server needs
type Credentials struct {
	certs.Pair
	Username, Password []byte
}

// Files reads the credentials from the mounted Secret. Kubernetes changes the files while the pod runs.
func Files(dir string) func() (Credentials, error) {
	return func() (Credentials, error) {
		result := Credentials{}
		for key, target := range map[string]*[]byte{
			certs.CertificateKey: &result.Certificate, certs.PrivateKeyKey: &result.Key, UsernameKey: &result.Username, PasswordKey: &result.Password,
		} {
			content, err := os.ReadFile(filepath.Join(dir, key))
			if err != nil {
				return Credentials{}, err
			}
			*target = content
		}
		return result, nil
	}
}

// FromSecret does the same with the data of the Secret
func FromSecret(data map[string][]byte) Credentials {
	return Credentials{
		Pair:     certs.Pair{Certificate: data[certs.CertificateKey], Key: data[certs.PrivateKeyKey]},
		Username: data[UsernameKey], Password: data[PasswordKey],
	}
}

// Renew returns what should be in both Secrets. It keeps everything that is still good, so an own
// password or username stays.
func Renew(ca, served map[string][]byte, now time.Time) (newCA, newServed map[string][]byte, err error) {
	authority := certs.Pair{Certificate: ca[certs.CertificateKey], Key: ca[certs.PrivateKeyKey]}
	if !certs.CAUsable(authority, now) {
		if authority, err = certs.NewCA(ServerName, now); err != nil {
			return nil, nil, err
		}
	}
	current := FromSecret(served)
	names := []string{ServerName}
	if current.NeedsRenewal(names, now) || current.Check(authority.Certificate, names, now) != nil {
		if current.Pair, err = authority.Issue(names, now); err != nil {
			return nil, nil, err
		}
	}
	if len(current.Username) == 0 {
		current.Username = []byte(username)
	}
	if len(current.Password) == 0 {
		current.Password = []byte(rand.Text())
	}
	return map[string][]byte{certs.CertificateKey: authority.Certificate, certs.PrivateKeyKey: authority.Key},
		map[string][]byte{
			certs.CertificateKey: current.Certificate, certs.PrivateKeyKey: current.Key, certs.TrustKey: authority.Certificate,
			UsernameKey: current.Username, PasswordKey: current.Password,
		}, nil
}

// Protect lets only requests with the login through
func Protect(read func() (Credentials, error), handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want, err := read()
		if err != nil || len(want.Password) == 0 {
			http.Error(w, "the Secret "+SecretName+" is missing", http.StatusServiceUnavailable)
			return
		}
		user, password, _ := r.BasicAuth()
		if !equal([]byte(user), want.Username) || !equal([]byte(password), want.Password) {
			w.Header().Set("WWW-Authenticate", `Basic realm="metrics"`)
			http.Error(w, "wrong login", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// equal takes the same time wherever the two differ. People put line breaks into Secrets by accident.
func equal(got, want []byte) bool {
	a, b := sha256.Sum256(got), sha256.Sum256(bytes.TrimSpace(want))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// UseCertificate makes a server read its certificate for every new connection
func UseCertificate(read func() (Credentials, error)) func(*tls.Config) {
	return func(config *tls.Config) {
		config.MinVersion = tls.VersionTLS12
		config.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			current, err := read()
			if err != nil {
				return nil, err
			}
			pair, err := tls.X509KeyPair(current.Certificate, current.Key)
			return &pair, err
		}
	}
}

// Serve answers Prometheus until the process ends. The database matters more than its metrics, so
// errors only go to the log.
func Serve(port int, metrics http.Handler) {
	read := Files(Dir)
	mux := http.NewServeMux()
	mux.Handle("/metrics", Protect(read, metrics))
	server := &http.Server{Addr: fmt.Sprintf(":%d", port), Handler: mux, ReadHeaderTimeout: 5 * time.Second, TLSConfig: &tls.Config{}}
	UseCertificate(read)(server.TLSConfig)
	log.Printf("Metrics: %v", server.ListenAndServeTLS("", ""))
}
