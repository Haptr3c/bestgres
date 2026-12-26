package sso

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Every cluster has a CA for the certificates that its pods log in to each other with. No other CA can
// be used for that: one that also issues certificates to people could be asked for the name of a pod.
const (
	caLifetime   = 10 * 365 * 24 * time.Hour
	caRenewal    = 2 * 365 * 24 * time.Hour // before the end
	leafLifetime = 365 * 24 * time.Hour
	leafRenewal  = 120 * 24 * time.Hour // before the end
	// trustDelay is how long all pods get to trust a new CA before it is used
	trustDelay = 24 * time.Hour

	// Keys in the Secret of the CA. After a change, previousKey is the old certificate, and
	// before it, the new CA waits in nextCertificateKey and nextKeyKey.
	previousKey        = "previous.crt"
	nextCertificateKey = "next.crt"
	nextKeyKey         = "next.key"
)

// UpdateCA creates the CA, and replaces it in time before it ends. It returns whether data changed.
func UpdateCA(data map[string][]byte, now time.Time) (bool, error) {
	current, err := parseCertificate(data[CertificateKey])
	if err != nil {
		if len(data[CertificateKey]) > 0 {
			return false, fmt.Errorf("the CA for pods is not valid: %w", err)
		}
		data[CertificateKey], data[KeyKey], err = newCA(now)
		return err == nil, err
	}
	if now.Before(current.NotAfter.Add(-caRenewal)) {
		return false, nil
	}
	next, err := parseCertificate(data[nextCertificateKey])
	if err != nil {
		data[nextCertificateKey], data[nextKeyKey], err = newCA(now)
		return err == nil, err
	}
	if now.Before(next.NotBefore.Add(trustDelay)) {
		return false, nil
	}
	data[previousKey] = data[CertificateKey]
	data[CertificateKey], data[KeyKey] = data[nextCertificateKey], data[nextKeyKey]
	delete(data, nextCertificateKey)
	delete(data, nextKeyKey)
	return true, nil
}

// TrustedCAs returns the certificates of the CA that pods have to accept
func TrustedCAs(ca map[string][]byte) []byte {
	return bytes.Join([][]byte{ca[CertificateKey], ca[nextCertificateKey], ca[previousKey]}, nil)
}

// NodeName and PoolerName are the common names of the certificates of database and pooler pods. They
// contain a part of the CA, so that nobody gets a certificate with such a name by accident.
func NodeName(ca []byte) string   { return "bestgres-node-" + fingerprint(ca) }
func PoolerName(ca []byte) string { return "bestgres-pooler-" + fingerprint(ca) }

// PodNames lists these names for all CAs that pods have to accept, for ReadPodNames
func PodNames(ca map[string][]byte) []byte {
	out := &bytes.Buffer{}
	for _, key := range []string{CertificateKey, nextCertificateKey, previousKey} {
		if len(ca[key]) > 0 {
			fmt.Fprintf(out, "%s %s\n", NodeName(ca[key]), PoolerName(ca[key]))
		}
	}
	return out.Bytes()
}

// ReadPodNames returns the names of the certificates of database and pooler pods
func ReadPodNames(data []byte) (nodes, poolers []string) {
	for line := range strings.Lines(string(data)) {
		if names := strings.Fields(line); len(names) == 2 {
			nodes, poolers = append(nodes, names[0]), append(poolers, names[1])
		}
	}
	return nodes, poolers
}

func fingerprint(ca []byte) string {
	sum := sha256.Sum256(ca)
	return hex.EncodeToString(sum[:16])
}

// UpdateCertificate makes sure that data has a certificate of the CA with this name that is valid for
// a while. It returns whether data changed.
func UpdateCertificate(data map[string][]byte, name string, ca map[string][]byte, now time.Time) (bool, error) {
	issuer, err := parseCertificate(ca[CertificateKey])
	if err != nil {
		return false, fmt.Errorf("the CA for pods is not valid: %w", err)
	}
	if current, err := parseCertificate(data[CertificateKey]); err == nil && len(data[KeyKey]) > 0 &&
		current.Subject.CommonName == name && now.Before(current.NotAfter.Add(-leafRenewal)) && current.CheckSignatureFrom(issuer) == nil {
		return false, nil
	}
	block, _ := pem.Decode(ca[KeyKey])
	if block == nil {
		return false, errors.New("the CA for pods has no key")
	}
	issuerKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return false, fmt.Errorf("the key of the CA for pods is not valid: %w", err)
	}
	data[CertificateKey], data[KeyKey], err = issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: name},
		NotBefore:   now.Add(-time.Hour),
		NotAfter:    now.Add(leafLifetime),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, issuer, issuerKey)
	return err == nil, err
}

func newCA(now time.Time) (certificate, key []byte, err error) {
	return issue(&x509.Certificate{
		Subject:               pkix.Name{CommonName: "Bestgres client CA"},
		NotBefore:             now,
		NotAfter:              now.Add(caLifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}, nil, nil)
}

// issue signs a certificate for a new key, with that key itself if there is no issuer
func issue(template, issuer *x509.Certificate, issuerKey any) (certificate, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	if template.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120)); err != nil {
		return nil, nil, err
	}
	if issuer == nil {
		// OpenSSL tells CAs with the same name apart by the key identifiers
		issuer, issuerKey = template, private
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &private.PublicKey, issuerKey)
	if err != nil {
		return nil, nil, err
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}), nil
}

func parseCertificate(data []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no certificate in PEM format")
	}
	return x509.ParseCertificate(block.Bytes)
}

// CleanCAs returns the certificates of a bundle that somebody else provides, without anything else
// that is in there. PostgreSQL would not start with a bundle that it cannot read.
func CleanCAs(data []byte) ([]byte, error) {
	result := []byte{}
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return nil, err
		}
		result = append(result, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: block.Bytes})...)
	}
	if len(result) == 0 {
		return nil, errors.New("no certificate in PEM format")
	}
	return result, nil
}
