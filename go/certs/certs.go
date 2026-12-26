// Package certs issues, checks and rolls over the server certificates of databases and poolers.
package certs

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

const (
	// Dir is where pods find the files. Kubernetes replaces them while the pod runs.
	Dir = "/etc/bestgres/tls"
	// CertificateKey, PrivateKeyKey and TrustKey are the names of the files, and the keys of the Secrets
	CertificateKey = "tls.crt"
	PrivateKeyKey  = "tls.key"
	// TrustKey holds every CA that a server of the cluster may have its certificate from. Without it,
	// connections are encrypted but not verified.
	TrustKey = "ca.crt"

	// MembersKey is there once every member of the cluster has had the CAs for a while. Only then may a
	// server start to encrypt something that was not encrypted before.
	MembersKey = "members-trust"

	MembersFile     = Dir + "/" + MembersKey
	CertificateFile = Dir + "/" + CertificateKey
	PrivateKeyFile  = Dir + "/" + PrivateKeyKey
	TrustFile       = Dir + "/" + TrustKey

	caLifetime      = 10 * 365 * 24 * time.Hour
	caRenewal       = 365 * 24 * time.Hour
	serverLifetime  = 90 * 24 * time.Hour
	serverRenewal   = 30 * 24 * time.Hour
	clockDifference = time.Hour
)

// Pair is a certificate with its private key, both as PEM. The certificate can be followed by the
// intermediate ones up to its CA.
type Pair struct{ Certificate, Key []byte }

// NewCA creates a CA that cannot sign other CAs
func NewCA(name string, now time.Time) (Pair, error) {
	return create(&x509.Certificate{
		Subject:               pkix.Name{CommonName: shorten(name) + " CA", Organization: []string{"Bestgres"}},
		NotAfter:              now.Add(caLifetime),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}, now, nil)
}

// CAUsable tells whether a CA can go on issuing certificates
func CAUsable(ca Pair, now time.Time) bool {
	pair, err := tls.X509KeyPair(ca.Certificate, ca.Key)
	return err == nil && pair.Leaf.IsCA && now.Add(caRenewal).Before(pair.Leaf.NotAfter)
}

// Issue creates a server certificate for these DNS names
func (ca Pair) Issue(names []string, now time.Time) (Pair, error) {
	parent, err := tls.X509KeyPair(ca.Certificate, ca.Key)
	if err != nil {
		return Pair{}, fmt.Errorf("reading the CA: %w", err)
	}
	return create(&x509.Certificate{
		Subject:     pkix.Name{CommonName: shorten(names[0])},
		DNSNames:    names,
		NotAfter:    now.Add(serverLifetime),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, now, &parent)
}

func create(template *x509.Certificate, now time.Time, parent *tls.Certificate) (Pair, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return Pair{}, err
	}
	if template.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120)); err != nil {
		return Pair{}, err
	}
	template.NotBefore = now.Add(-clockDifference)
	issuer, issuerKey := template, any(key)
	if parent != nil {
		issuer, issuerKey = parent.Leaf, parent.PrivateKey
	}
	certificate, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, issuerKey)
	if err != nil {
		return Pair{}, err
	}
	encodedKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return Pair{}, err
	}
	return Pair{
		Certificate: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate}),
		Key:         pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encodedKey}),
	}, nil
}

// shorten keeps a common name within the limit of X.509
func shorten(name string) string { return name[:min(len(name), 60)] }

// NeedsRenewal tells whether a certificate from our own CA ends soon or has other names than wanted
func (p Pair) NeedsRenewal(names []string, now time.Time) bool {
	pair, err := tls.X509KeyPair(p.Certificate, p.Key)
	return err != nil || !slices.Equal(pair.Leaf.DNSNames, names) || now.Add(serverRenewal).After(pair.Leaf.NotAfter)
}

// Check finds out why clients that trust these CAs would refuse the certificate for one of the names
func (p Pair) Check(trust []byte, names []string, now time.Time) error {
	pair, err := tls.X509KeyPair(p.Certificate, p.Key)
	if err != nil {
		return err
	}
	if pair.Leaf.SignatureAlgorithm == x509.PureEd25519 {
		// SCRAM needs the hash function of the signature, and Ed25519 names none
		return errors.New("PostgreSQL does not support certificates that are signed with Ed25519")
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	if !roots.AppendCertsFromPEM(trust) {
		return errors.New("there is no CA certificate in " + TrustKey)
	}
	for _, der := range pair.Certificate[1:] {
		if certificate, err := x509.ParseCertificate(der); err == nil {
			intermediates.AddCert(certificate)
		}
	}
	if _, err := pair.Leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: intermediates, CurrentTime: now}); err != nil {
		return err
	}
	missing := []string{}
	for _, name := range names {
		if pair.Leaf.VerifyHostname(name) != nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("it is not valid for %s", strings.Join(missing, ", "))
	}
	return nil
}

// Validity returns the time in which a certificate is valid
func Validity(certificate []byte) (from, to time.Time, err error) {
	block, _ := pem.Decode(certificate)
	if block == nil {
		return from, to, errors.New("not a PEM file")
	}
	parsed, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return from, to, err
	}
	return parsed.NotBefore, parsed.NotAfter, nil
}

// Bundle joins PEM files with certificates and leaves out duplicates
func Bundle(files ...[]byte) []byte {
	var bundle bytes.Buffer
	seen := map[string]bool{}
	for _, rest := range files {
		for {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			if block.Type != "CERTIFICATE" || seen[string(block.Bytes)] {
				continue
			}
			seen[string(block.Bytes)] = true
			_ = pem.Encode(&bundle, &pem.Block{Type: block.Type, Bytes: block.Bytes})
		}
	}
	return bundle.Bytes()
}

// Contains tells whether a bundle has all certificates of another one
func Contains(bundle, other []byte) bool {
	return len(Bundle(bundle, other)) == len(Bundle(bundle))
}

const (
	// SpreadTime is how long a changed Secret takes at most to arrive in all pods. The kubelet looks
	// for changes about every minute.
	SpreadTime = 5 * time.Minute
	// forgetTime is how long an old CA stays trusted after nothing uses it any more
	forgetTime = time.Hour
	// retryTime is when to look again at what other members do
	retryTime = 30 * time.Second
)

// Served is what the pods of one server have
type Served struct {
	Pair
	// Trust is the bundle of CAs, or empty while connections are not verified yet
	Trust []byte
	// Members tells whether all members of the cluster have the CAs, see MembersKey. It stays true.
	Members bool
	// TrustAdded is when the last CA was added
	TrustAdded time.Time
	// Changed is when any of this last changed
	Changed time.Time
}

// Trusts tells whether these CAs have arrived in all pods of the server
func (s Served) Trusts(trust []byte, now time.Time) bool {
	return Contains(s.Trust, trust) && !now.Before(s.TrustAdded.Add(SpreadTime))
}

// Others describes the other servers that verify each other with this one
type Others struct {
	// Trust tells whether all of them trust the wanted CAs
	Trust bool
	// Members tells whether all of them have had CAs long enough to be in their pods
	Members bool
	// Switched tells whether all of them have a certificate from the wanted CAs
	Switched bool
}

// Next is the next step towards the wanted certificate and CAs, and when to look again, if that is
// before anything else happens. Nothing else in the cluster can change at the same moment, so a new CA
// takes three steps: everyone trusts it, then the certificates change, then the old CA goes.
func (s Served) Next(wanted Pair, trust []byte, others Others, now time.Time) (Served, time.Duration) {
	next, wait := s.next(wanted, trust, others, now)
	created := len(s.Certificate) == 0
	next.Members = s.Members || len(next.Trust) > 0 && others.Members && (created || next.Trusts(nil, now))
	if len(next.Trust) > 0 && !next.Members && (wait == 0 || wait > retryTime) {
		wait = retryTime
	}
	return next, wait
}

func (s Served) next(wanted Pair, trust []byte, others Others, now time.Time) (Served, time.Duration) {
	if len(s.Certificate) == 0 {
		return Served{Pair: wanted, Trust: trust, TrustAdded: now, Changed: now}, 0
	}
	switch {
	case !Contains(s.Trust, trust):
		return Served{Pair: s.Pair, Trust: Bundle(trust, s.Trust), TrustAdded: now, Changed: now}, SpreadTime
	case !bytes.Equal(s.Certificate, wanted.Certificate) || !bytes.Equal(s.Key, wanted.Key):
		if len(trust) > 0 && !(s.Trusts(trust, now) && others.Trust) {
			return s, retryTime
		}
		next := Served{Pair: wanted, Trust: s.Trust, TrustAdded: s.TrustAdded, Changed: now}
		if !Contains(trust, s.Trust) {
			return next, forgetTime
		}
		return next, 0
	case len(trust) > 0 && !Contains(trust, s.Trust):
		if forget := s.Changed.Add(forgetTime); now.Before(forget) {
			return s, forget.Sub(now)
		}
		if !others.Switched {
			return s, forgetTime
		}
		return Served{Pair: s.Pair, Trust: trust, TrustAdded: s.TrustAdded, Changed: now}, 0
	}
	return s, 0
}
