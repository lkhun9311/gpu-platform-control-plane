// Package enginetlstest issues certificates for tests, in the layout and with the usages cert-manager writes for the platform.
// Every key is made while the test runs, so none is in the repository.
package enginetlstest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

// CA signs certificates and numbers them from 1.
type CA struct {
	t      testing.TB
	key    *ecdsa.PrivateKey
	cert   *x509.Certificate
	pem    []byte
	serial int64
}

// NewCA makes a CA.
func NewCA(t testing.TB) *CA {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(48 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &CA{t: t, key: key, cert: cert, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// Leaf is what a certificate is issued for.
type Leaf struct {
	DNS     string
	URI     string
	Usage   x509.ExtKeyUsage
	Expired bool
	// TTL ends the certificate this long from now; zero is a day.
	TTL time.Duration
}

// Gateway is the gateway's client certificate, as config/gateway-engine-mtls asks for it.
func Gateway() Leaf {
	return Leaf{URI: enginetls.GatewayURI, Usage: x509.ExtKeyUsageClientAuth}
}

// Engine is an engine's serving certificate, as the operator asks for it.
func Engine(name, namespace string) Leaf {
	return Leaf{DNS: name + "." + namespace + ".svc", Usage: x509.ExtKeyUsageServerAuth}
}

// Dir writes a new certificate for leaf into a new directory and returns it.
func (c *CA) Dir(leaf Leaf) string {
	c.t.Helper()
	dir := c.t.TempDir()
	c.Renew(dir, leaf)
	return dir
}

// Renew replaces the certificate in dir as the kubelet does, by moving the link ..data, and returns the new serial number.
func (c *CA) Renew(dir string, leaf Leaf) int64 {
	c.t.Helper()
	c.serial++
	key := newKey(c.t)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(c.serial), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{leaf.Usage},
		NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	if leaf.TTL > 0 {
		tmpl.NotAfter = time.Now().Add(leaf.TTL)
	}
	if leaf.Expired {
		tmpl.NotAfter = time.Now().Add(-time.Hour)
	}
	if leaf.DNS != "" {
		tmpl.DNSNames = []string{leaf.DNS}
	}
	if leaf.URI != "" {
		u, err := url.Parse(leaf.URI)
		c.must(err)
		tmpl.URIs = []*url.URL{u}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	c.must(err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	c.must(err)
	at, err := os.MkdirTemp(dir, "..v")
	c.must(err)
	for name, b := range map[string][]byte{
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		"ca.crt":  c.pem,
	} {
		c.must(os.WriteFile(filepath.Join(at, name), b, 0o600))
	}
	next := filepath.Join(dir, "..next")
	c.must(os.Symlink(filepath.Base(at), next))
	c.must(os.Rename(next, filepath.Join(dir, "..data")))
	return c.serial
}

func (c *CA) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func newKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}
