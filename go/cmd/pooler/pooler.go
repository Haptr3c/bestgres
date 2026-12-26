// Package pooler runs PgBouncer in the pods of a connection pooler and serves its metrics.
package pooler

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"bestgres/pgbouncer"
)

// drainDelay is how long new connections are still accepted after the pod was told to stop, because
// the Service needs a moment to stop sending them here
const drainDelay = 5 * time.Second

// filesInterval is how often the files with users and certificates are checked for changes
const filesInterval = 5 * time.Second

// RunPooler runs PgBouncer until it ends
func RunPooler() {
	log.SetOutput(os.Stdout)
	hostname, _ := os.Hostname()
	if err := writeCertificate(hostname, pgbouncer.CertificateFile, pgbouncer.KeyFile); err != nil {
		log.Fatalf("Failed to create a certificate: %v", err)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)

	cmd := exec.Command("pgbouncer", pgbouncer.ConfigDir+"/"+pgbouncer.ConfigKey)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		log.Fatalf("Failed to start PgBouncer: %v", err)
	}

	go func() {
		<-signals
		log.Printf("Stopping in %v", drainDelay)
		time.Sleep(drainDelay)
		// This lets running transactions finish. SIGTERM would wait until the clients disconnect.
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			log.Printf("Failed to stop PgBouncer: %v", err)
		}
	}()
	go serveMetrics()
	go watchFiles(func() error { return cmd.Process.Signal(syscall.SIGHUP) })

	err := cmd.Wait()
	if err != nil {
		log.Printf("PgBouncer ended: %v", err)
	}
	os.Exit(max(cmd.ProcessState.ExitCode(), 0))
}

// watchFiles tells PgBouncer to read its files again when one of them has changed. That can be a rule
// for a user, or a certificate. A change of the other settings also
// replaces the pods.
func watchFiles(reload func() error) {
	for loaded := hashFiles(pgbouncer.ConfigDir); ; time.Sleep(filesInterval) {
		current := hashFiles(pgbouncer.ConfigDir)
		if current == loaded {
			continue
		}
		log.Println("The files have changed, reloading PgBouncer")
		if err := reload(); err != nil {
			log.Printf("Failed to reload PgBouncer: %v", err)
			continue
		}
		loaded = current
	}
}

func hashFiles(directory string) string {
	hash := sha256.New()
	files, _ := filepath.Glob(filepath.Join(directory, "*"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		fmt.Fprintf(hash, "%q%q", file, data)
	}
	return string(hash.Sum(nil))
}

// writeCertificate creates a self-signed certificate. It encrypts traffic, but does not prove the
// identity of the server.
func writeCertificate(name, certificateFile, keyFile string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	encodedKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encodedKey}), 0o600); err != nil {
		return fmt.Errorf("writing the key: %w", err)
	}
	return os.WriteFile(certificateFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}), 0o644)
}
