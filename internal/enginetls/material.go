// Package enginetls is the mutual TLS between the gateway and the engines: the certificates both sides hold, the gateway's transport, and the proxy that stands in front of an engine.
//
// docs/superpowers/specs/2026-12-26-gateway-engine-mtls-design.md says why the proxy terminates TLS and not the engine.
package enginetls

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// GatewayURI is the name in the gateway's client certificate, and the only one an engine's proxy lets in.
	// It is a URI because an engine's certificate names a Service, and no Service name can equal it.
	GatewayURI = "spiffe://gpuaas/gateway"

	// OpsPort is where the proxy answers the kubelet's probes and metrics readers, in plain HTTP and with nothing a tenant sent.
	OpsPort = 18081

	// The files cert-manager writes into a Secret.
	certFile = "tls.crt"
	keyFile  = "tls.key"
	caFile   = "ca.crt"

	// reloadEvery is how old the certificate in memory may be before the files are read again.
	// The kubelet takes up to about a minute to project a renewed Secret, so a second adds nothing to notice.
	reloadEvery = time.Second
)

// The codes a request is refused with when its engine cannot be reached over mutual TLS.
const (
	// CodeRequired is a model that one of its deployments wants reached over mutual TLS, with only plain ones left to serve it.
	CodeRequired           = "engine_tls_required"
	CodeNotConfigured      = "engine_tls_not_configured"
	CodeCertificateMissing = "engine_tls_certificate_missing"
	CodeCertificateExpired = "engine_tls_certificate_expired"
	// CodeHandshakeFailed is an engine whose certificate this side does not accept, or that does not speak TLS.
	CodeHandshakeFailed = "engine_tls_handshake_failed"
	// CodePeerRefused is an engine that did not accept this side's certificate.
	// TLS 1.3 reports it on the first read, after the handshake looked complete to the client.
	CodePeerRefused = "engine_tls_peer_refused"
	// CodeClientExpired is what the proxy answers on a connection whose client certificate expired after the handshake.
	CodeClientExpired = "engine_tls_client_certificate_expired"
)

// Error is a refusal with the code its caller is told.
type Error struct {
	Code  string
	cause error
}

func (e *Error) Error() string { return e.Code + ": " + e.cause.Error() }
func (e *Error) Unwrap() error { return e.cause }

// ErrorCode is the code of err, or "" when TLS to an engine is not what failed.
func ErrorCode(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Code
	}
	return ""
}

// NotConfigured is what a gateway without a certificate answers for an engine that asks for one.
func NotConfigured() error {
	return &Error{CodeNotConfigured, errors.New("the engine requires mutual TLS and this gateway has no client certificate")}
}

// Required is why a request is not sent to an engine without mutual TLS.
func Required() error {
	return &Error{CodeRequired, errors.New("a deployment of this model asks for mutual TLS, so no request for the model goes out in the clear")}
}

// Material is one side's certificate and the CA it verifies the other side against.
type Material struct {
	cert  tls.Certificate
	roots *x509.CertPool
	files [3][]byte
}

// Loader reads the certificate from the directory a Secret is mounted at, and reads it again as cert-manager renews it.
type Loader struct {
	dir string
	now func() time.Time

	mu      sync.Mutex
	read    time.Time
	current *Material
	// failed is why the last read gave nothing new, or nil.
	failed error
}

// Open reads the certificate in dir.
// A directory without one is refused here, so a process that was told to use mutual TLS does not start without it.
func Open(dir string) (*Loader, error) {
	l := &Loader{dir: dir, now: time.Now}
	m, err := readMaterial(dir)
	if err != nil {
		return nil, &Error{CodeCertificateMissing, err}
	}
	l.current, l.read = m, l.now()
	return l, nil
}

// Current is the certificate to use now, or why there is none.
//
// Files that cannot be read or do not belong together leave the last good certificate in use, because it is still valid and the next read usually mends it.
// An expired one is never used, so a renewal that does not arrive ends in a refusal.
func (l *Loader) Current() (*Material, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.read) >= reloadEvery {
		l.read = now
		m, err := readMaterial(l.dir)
		l.failed = err
		if err == nil && !m.same(l.current) {
			l.current = m
		}
	}
	if end := l.current.cert.Leaf.NotAfter; now.After(end) {
		err := fmt.Errorf("the certificate in %s expired at %s", l.dir, end.UTC().Format(time.RFC3339))
		if l.failed != nil {
			err = fmt.Errorf("%w, and reading a newer one failed: %w", err, l.failed)
		}
		return nil, &Error{CodeCertificateExpired, err}
	}
	return l.current, nil
}

func (m *Material) same(o *Material) bool {
	for i := range m.files {
		if !bytes.Equal(m.files[i], o.files[i]) {
			return false
		}
	}
	return true
}

func readMaterial(dir string) (*Material, error) {
	// The kubelet replaces a Secret's files by moving the link ..data, so a certificate and a key read through it once belong together.
	if at, err := filepath.EvalSymlinks(filepath.Join(dir, "..data")); err == nil {
		dir = at
	}
	m := &Material{roots: x509.NewCertPool()}
	for i, name := range []string{certFile, keyFile, caFile} {
		b, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // the process's own flag names the directory
		if err != nil {
			return nil, err
		}
		m.files[i] = b
	}
	var err error
	if m.cert, err = tls.X509KeyPair(m.files[0], m.files[1]); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	if !m.roots.AppendCertsFromPEM(m.files[2]) {
		return nil, fmt.Errorf("%s holds no PEM certificate", filepath.Join(dir, caFile))
	}
	return m, nil
}
