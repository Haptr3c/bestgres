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
	"slices"
	"time"
)

// CommonName is the name in the subject of a certificate for these DNS names
func CommonName(names []string) string { return shorten(names[0]) }

// NewRequest creates a private key, and a request that a CA can sign, both as PEM
func NewRequest(names []string) (request, key []byte, err error) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	encodedKey, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: CommonName(names)}, DNSNames: names,
	}, private)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encodedKey}), nil
}

// SplitChain sorts the certificates of CAs into the roots, which clients trust, and the intermediate ones,
// which a server has to send with its own certificate. PostgreSQL clients only accept a chain that ends
// at a root.
func SplitChain(cas []byte) (roots, intermediates []byte, err error) {
	for rest := Bundle(cas); ; {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, nil, err
		}
		if bytes.Equal(certificate.RawIssuer, certificate.RawSubject) && certificate.CheckSignatureFrom(certificate) == nil {
			roots = append(roots, pem.EncodeToMemory(block)...)
		} else {
			intermediates = append(intermediates, pem.EncodeToMemory(block)...)
		}
	}
	if len(roots) == 0 {
		return nil, nil, errors.New("the certificate of the root CA is missing")
	}
	return roots, intermediates, nil
}

// RenewalTime is when to replace a certificate from an outside CA, after two thirds of its lifetime. It is
// now if the certificate is missing or has not all of these names.
func (p Pair) RenewalTime(names []string, now time.Time) time.Time {
	pair, err := tls.X509KeyPair(p.Certificate, p.Key)
	if err != nil || slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(pair.Leaf.DNSNames, name) }) {
		return now
	}
	return pair.Leaf.NotAfter.Add(-pair.Leaf.NotAfter.Sub(pair.Leaf.NotBefore) / 3)
}
