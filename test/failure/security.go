package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// These faults hit a cluster while its passwords or certificates change, or while Vault is away.

// credentialsSecret has the passwords of the superuser and of replication
func credentialsSecret() string {
	if *sharded != "" {
		return *sharded + "-credentials"
	}
	return *cluster
}

func secretValue(name, key string) (string, error) {
	encoded, err := output("kubectl", "get", "secret", name, "-o", "jsonpath={.data."+strings.ReplaceAll(key, ".", `\.`)+"}")
	if err != nil {
		return "", err
	}
	value, err := base64.StdEncoding.DecodeString(encoded)
	if err == nil && len(value) == 0 {
		err = fmt.Errorf("the Secret %s has no %s", name, key)
	}
	return string(value), err
}

// before is the value that a fault changes, to see later that the change went through
var before string

// changed checks that the change went through in spite of the fault
func changed(secret func() string, key string) func(pod) error {
	return func(pod) error {
		value, err := secretValue(secret(), key)
		if err == nil && value == before {
			err = fmt.Errorf("%s in the Secret %s is still the old one", key, secret())
		}
		return err
	}
}

var (
	passwordChanged    = changed(credentialsSecret, "superuser-password")
	certificateChanged = changed(func() string { return *cluster + "-server-tls" }, "tls.crt")
)

// shortly waits a random time, so that the fault hits another step of the change each time
func shortly(limit time.Duration) { time.Sleep(rand.N(limit)) }

// rotate asks for new passwords: the built-in ones, and that of the user the clients log in with
func rotate() (err error) {
	if before, err = secretValue(credentialsSecret(), "superuser-password"); err != nil {
		return err
	}
	secrets := []string{credentialsSecret()}
	if *user != "" {
		secrets = append(secrets, userSecret())
	}
	for _, secret := range secrets {
		if err := run("kubectl", "annotate", "secret", secret, "bestgres.io/rotate=true", "--overwrite"); err != nil {
			return err
		}
	}
	return nil
}

// thenRotate breaks the primary, and changes the passwords when another one has taken over. So the old
// primary has to come back without ever having seen the new passwords.
func thenRotate(first func(pod) error) func(pod) error {
	return func(p pod) error {
		if err := first(p); err != nil {
			return err
		}
		time.Sleep(45 * time.Second)
		return rotate()
	}
}

// rotatingThen breaks something right after a request for new passwords
func rotatingThen(next func(pod) error) func(pod) error {
	return func(p pod) error {
		if err := rotate(); err != nil {
			return err
		}
		shortly(4 * time.Second)
		return next(p)
	}
}

// renewingThen breaks something right after the certificate got another name, so that it is replaced
func renewingThen(next func(pod) error) func(pod) error {
	return func(p pod) (err error) {
		if before, err = secretValue(*cluster+"-server-tls", "tls.crt"); err != nil {
			return err
		}
		if err := run("kubectl", "patch", "bgcluster", *cluster, "--type=merge", "-p",
			fmt.Sprintf(`{"spec":{"tls":{"dnsNames":["test-%d.example.com"]}}}`, time.Now().Unix())); err != nil {
			return err
		}
		// The kubelet takes up to a minute or so to bring the certificate to the pods
		shortly(75 * time.Second)
		return next(p)
	}
}

// newCAThen makes the operator replace its CA, which takes a bit more than an hour
func newCAThen(next func(pod) error) func(pod) error {
	return func(p pod) error {
		if err := run("kubectl", "delete", "secret", *cluster+"-bestgres-ca"); err != nil {
			return err
		}
		shortly(20 * time.Second)
		return next(p)
	}
}

// loseOperator kills the operator, which Kubernetes starts again, and then does the next thing
func loseOperatorThen(next func(pod) error) func(pod) error {
	return func(p pod) error {
		err := run("kubectl", "delete", "pod", "-l", "app.kubernetes.io/name=bestgres-operator", "--grace-period=0", "--force")
		return errors.Join(err, next(p))
	}
}

func inVault(args ...string) error {
	return run("kubectl", append([]string{"exec", "-n", "vault", "vault", "--", "env", "VAULT_ADDR=https://127.0.0.1:8200",
		"VAULT_CACERT=/certs/vault-ca.pem", "VAULT_TOKEN=root", "vault"}, args...)...)
}

// stopVault takes Vault away from everybody in the cluster
func stopVault() error {
	return run("kubectl", "patch", "service", "-n", "vault", "vault", "-p", `{"spec":{"selector":{"app":"nothing"}}}`)
}

func startVault(pod) error {
	return run("kubectl", "patch", "service", "-n", "vault", "vault", "-p", `{"spec":{"selector":{"app":"vault"}}}`)
}

func withoutVault(next func(pod) error) func(pod) error {
	return func(p pod) error {
		if err := stopVault(); err != nil {
			return err
		}
		time.Sleep(20 * time.Second)
		return next(p)
	}
}

// vaultPasswordsThen changes the built-in passwords in Vault. The operator looks once a minute.
func vaultPasswordsThen(next func(pod) error) func(pod) error {
	return func(p pod) (err error) {
		if before, err = secretValue(credentialsSecret(), "superuser-password"); err != nil {
			return err
		}
		if err := inVault("kv", "patch", "-mount=secret", "databases/builtin", fmt.Sprintf("superuser-password=super-%d", time.Now().Unix()),
			fmt.Sprintf("replication-password=replication-%d", time.Now().Unix())); err != nil {
			return err
		}
		shortly(65 * time.Second)
		return next(p)
	}
}

// settled tells whether the operator is done: the cluster is ready, and so are all of its users
func settled() error {
	kind, name := "bgcluster", *cluster
	if *sharded != "" {
		kind, name = "bgshardedcluster", *sharded
	}
	status, err := output("kubectl", "get", kind, name, "-o",
		`jsonpath={.status.conditions[?(@.type=="Ready")].status} {.status.message} {.status.users[?(@.ready==false)]}`)
	if err == nil && strings.TrimSpace(status) != "True" {
		err = fmt.Errorf("the status of %s is %s", name, status)
	}
	return err
}
