package enginetls

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

// handshakeTimeout bounds the handshake, as http.DefaultTransport does for its own.
const handshakeTimeout = 10 * time.Second

// Transport is the gateway's side: it presents the gateway's certificate and verifies the engine's for the host in the request's URL.
type Transport struct {
	loader *Loader
	base   *http.Transport

	mu      sync.Mutex
	of      *Material
	current *http.Transport
}

// NewTransport sends requests as base does, over mutual TLS with the certificate l holds.
func NewTransport(l *Loader, base *http.Transport) *Transport {
	return &Transport{loader: l, base: base}
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	m, err := t.loader.Current()
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.with(m).RoundTrip(req)
	// crypto/tls reports an alert from the other side with this Op, and it has no type to match on.
	if oe, ok := errors.AsType[*net.OpError](err); ok && oe.Op == "remote error" && ErrorCode(err) == "" {
		err = &Error{CodePeerRefused, err}
	}
	return resp, err
}

// Unpooled is a Transport with the same certificate and checks that opens a connection for each request and keeps none.
func (t *Transport) Unpooled() *Transport {
	base := t.base.Clone()
	base.DisableKeepAlives = true
	return NewTransport(t.loader, base)
}

// PinnedTo is a Transport with the same certificate and checks that connects to addr whatever host the URL names.
//
// The host stays the name the engine's certificate has to carry, so one replica of a Service can be asked by its address.
// It keeps no connection, because a pool is found by the host and would hand one replica's connection to a request for another.
func (t *Transport) PinnedTo(addr netip.AddrPort) *Transport {
	pinned := t.Unpooled()
	dial := pinned.base.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	pinned.base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dial(ctx, network, addr.String())
	}
	return pinned
}

// with is the connection pool of one certificate.
//
// A renewed certificate gets a pool of its own, so no later request goes out on a connection made with the earlier one.
// The earlier pool closes what is idle now and the rest as each running response ends, so no stream is cut.
func (t *Transport) with(m *Material) *http.Transport {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.of == m {
		return t.current
	}
	if t.current != nil {
		t.current.CloseIdleConnections()
	}
	next := t.base.Clone()
	// A proxy would be one more party the prompt passes, and it is not the one the certificate names.
	next.Proxy = nil
	// HTTP/1.1 as on the plain path, so turning TLS on changes nothing about how streams share connections.
	next.ForceAttemptHTTP2 = false
	next.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	dial := next.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	// Dialled here rather than by http.Transport, so a failed handshake is told from every other failure by where it happened.
	next.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		raw, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		defer cancel()
		c := tls.Client(raw, clientConfig(m, host))
		if err := c.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, &Error{CodeHandshakeFailed, err}
		}
		return c, nil
	}
	t.of, t.current = m, next
	return next
}

func clientConfig(m *Material, host string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: host,
		RootCAs:    m.roots,
		// Always the one certificate: with Certificates, a server that names another CA would be sent none, and its log would say missing and not wrong.
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &m.cert, nil },
	}
}
