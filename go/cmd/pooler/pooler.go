// Package pooler runs PgBouncer in the pods of a connection pooler and serves its metrics.
package pooler

import (
	"context"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"bestgres/certs"
	"bestgres/pgbouncer"
)

// drainDelay is how long new connections are still accepted after the pod was told to stop, because
// the Service needs a moment to stop sending them here
const drainDelay = 5 * time.Second

// RunPooler runs PgBouncer until it ends
func RunPooler() {
	log.SetOutput(os.Stdout)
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
	go watchFiles(func() error {
		log.Println("Reloading PgBouncer, because its configuration, users or certificates changed")
		return cmd.Process.Signal(syscall.SIGHUP)
	})

	err := cmd.Wait()
	if err != nil {
		log.Printf("PgBouncer ended: %v", err)
	}
	os.Exit(max(cmd.ProcessState.ExitCode(), 0))
}

// watchFiles tells PgBouncer to read its files again when one of them changes. Connections stay open.
func watchFiles(reload func() error) {
	files := []string{certs.CertificateFile, certs.PrivateKeyFile, certs.TrustFile}
	for _, key := range []string{pgbouncer.ConfigKey, pgbouncer.UsersKey, pgbouncer.RulesKey, pgbouncer.IdentitiesKey,
		pgbouncer.UserCAKey, pgbouncer.ClientCertificateKey, pgbouncer.ClientKeyKey} {
		files = append(files, pgbouncer.ConfigDir+"/"+key)
	}
	certs.Watch(context.Background(), files, reload)
}
