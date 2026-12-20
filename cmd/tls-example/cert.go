package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// cert.go — the self-signed certificates the example generates when it is given none.
//
// There are two: a server certificate for localhost, 127.0.0.1 and ::1, and a client
// certificate for trying mutual TLS. Each is its own trust anchor, so a client trusts
// the server by being handed cert.pem, and the server trusts a client by being handed
// client.pem (-client-ca). That is deliberately the simplest arrangement that works;
// it is not how a deployment issues certificates.

// demoLifetime is long enough that Breeze's diagnostic probe does not report the
// certificate as about to expire (it does within 14 days).
const demoLifetime = 30 * 24 * time.Hour

// demoFiles is where writeDemoCertificates put the four PEM files.
type demoFiles struct {
	cert, key             string // server
	clientCert, clientKey string // client, for -client-auth
}

// writeDemoCertificates writes a fresh pair of each into dir, replacing the files
// that are already there. A replaced file is written whole and renamed into place, so
// a server polling the directory never reads half of one; it can still catch the
// certificate and key of a pair from different moments, which Breeze refuses and
// retries on its next poll.
func writeDemoCertificates(dir string) (demoFiles, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return demoFiles{}, err
	}
	f := demoFiles{
		cert:       filepath.Join(dir, "cert.pem"),
		key:        filepath.Join(dir, "key.pem"),
		clientCert: filepath.Join(dir, "client.pem"),
		clientKey:  filepath.Join(dir, "client-key.pem"),
	}
	now := time.Now()

	server := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "breeze tls-example server"},
		DNSNames:    []string{"localhost"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		KeyUsage:    x509.KeyUsageDigitalSignature,
	}
	client := &x509.Certificate{
		Subject:     pkix.Name{CommonName: "breeze tls-example client"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		KeyUsage:    x509.KeyUsageDigitalSignature,
	}

	for _, item := range []struct {
		tmpl              *x509.Certificate
		certPath, keyPath string
	}{
		{server, f.cert, f.key},
		{client, f.clientCert, f.clientKey},
	} {
		certPEM, keyPEM, err := selfSigned(item.tmpl, now)
		if err != nil {
			return demoFiles{}, err
		}
		// The key first, with owner-only permissions, then the certificate.
		if err := writeFileReplacing(item.keyPath, keyPEM, 0o600); err != nil {
			return demoFiles{}, err
		}
		if err := writeFileReplacing(item.certPath, certPEM, 0o644); err != nil {
			return demoFiles{}, err
		}
	}
	return f, nil
}

// selfSigned makes an ECDSA P-256 key and a certificate for it signed by itself,
// valid from five minutes ago (clock skew) for demoLifetime.
func selfSigned(tmpl *x509.Certificate, now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}

	t := *tmpl // never modify the caller's template
	t.SerialNumber = serial.Add(serial, big.NewInt(1))
	t.NotBefore = now.Add(-5 * time.Minute)
	t.NotAfter = now.Add(demoLifetime)
	t.BasicConstraintsValid = true // IsCA stays false: a leaf that is its own anchor

	der, err := x509.CreateCertificate(rand.Reader, &t, &t, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		nil
}

// writeFileReplacing writes data to a temporary file beside path and renames it over
// path, so path is never seen half-written.
func writeFileReplacing(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
