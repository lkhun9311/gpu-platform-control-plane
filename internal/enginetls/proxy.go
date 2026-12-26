package enginetls

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sync/atomic"
	"time"
)

const (
	// loopbackIdle is shorter than vLLM's 5 s keep-alive, for the reason the gateway's idleConnTimeout gives: a connection this side still holds is one the engine has not closed.
	loopbackIdle = 4 * time.Second

	// readHeaderTimeout ends a connection that never sends its request.
	readHeaderTimeout = 10 * time.Second

	// gatewayIdle is longer than the gateway keeps an idle connection, so the gateway is the side that closes it.
	gatewayIdle = time.Minute

	// The ops port asks its callers for nothing, so each of them gets little: a request of a few headers, a short wait and a share of a bounded number of connections.
	// The kubelet opens a connection per probe and Prometheus one per scrape, so opsConns is far above what they use.
	opsTimeout      = 5 * time.Second
	opsWriteTimeout = 15 * time.Second
	opsHeaderBytes  = 8 << 10
	opsConns        = 64

	// An engine that stalls holds what waits for it, so a wait ends and only a few of each path wait at once.
	// The probes that the proxy answers itself need neither, and stay answered.
	opsEngineTimeout = 5 * time.Second
	opsReads         = 8

	codeUnreachable = "engine_unreachable"
)

// Proxy stands in front of one engine: mutual TLS on the serving port, plain HTTP to the engine on the loopback address.
type Proxy struct {
	loader *Loader
	engine *httputil.ReverseProxy
	// at and transport reach the same engine for the readers without a certificate.
	at        *url.URL
	transport http.RoundTripper
	// ErrorLog receives refused handshakes and each new pair of certificates; nil is the standard logger.
	ErrorLog *log.Logger
	// pair is the certificates of the last connection, so a renewal is one line in the log and a connection is none.
	pair atomic.Pointer[string]
}

// NewProxy forwards to the engine at engine, such as http://127.0.0.1:8080, with the certificate l holds.
func NewProxy(l *Loader, engine *url.URL) *Proxy {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.IdleConnTimeout = loopbackIdle
	// One engine is the only host, so the per-host default of 2 would close almost every connection a burst made.
	t.MaxIdleConns, t.MaxIdleConnsPerHost = 0, 600
	// The gateway decided about compression; this side asking for it would decode what the client was to get encoded.
	t.DisableCompression = true
	p := &Proxy{loader: l, at: engine, transport: t}
	p.engine = &httputil.ReverseProxy{
		Transport: t,
		// Flushed at once, because a token held back here is latency the engine did not cause.
		FlushInterval: -1,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(engine)
			r.Out.Host = r.In.Host
			// Rewrite drops these, and the engine is to see the request the gateway sent.
			for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := r.In.Header[h]; ok {
					r.Out.Header[h] = v
				}
			}
			r.Out.URL.RawQuery = r.In.URL.RawQuery
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			refuse(w, http.StatusBadGateway, codeUnreachable, "the engine behind the proxy did not answer")
			p.logger().Printf("engine request failed: %v", err)
		},
	}
	return p
}

func (p *Proxy) logger() *log.Logger {
	if p.ErrorLog != nil {
		return p.ErrorLog
	}
	return log.Default()
}

// Serve answers the gateway on ln until ctx ends, and then lets running responses finish for at most grace.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener, grace time.Duration) error {
	srv := &http.Server{
		Handler:           http.HandlerFunc(p.serveGateway),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       gatewayIdle,
		ErrorLog:          p.ErrorLog,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c.(*tls.Conn).NetConn())
		},
	}
	return serveUntil(ctx, srv, tls.NewListener(connListener{ln}, p.serverConfig()), grace)
}

// ServeOps answers probes and metrics readers on ln until ctx ends.
func (p *Proxy) ServeOps(ctx context.Context, ln net.Listener) error {
	return serveUntil(ctx, p.opsServer(), newLimitListener(ln, opsConns), time.Second)
}

func (p *Proxy) opsServer() *http.Server {
	return &http.Server{Handler: p.OpsHandler(), ReadHeaderTimeout: opsTimeout, ReadTimeout: opsTimeout, WriteTimeout: opsWriteTimeout,
		IdleTimeout: opsTimeout, MaxHeaderBytes: opsHeaderBytes, ErrorLog: p.ErrorLog}
}

func serveUntil(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration) error {
	ended := make(chan error, 1)
	go func() { ended <- srv.Serve(ln) }()
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	}
	// Not ctx, which has ended.
	stop, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	return srv.Shutdown(stop)
}

// OpsHandler answers what cannot present a certificate, and only what carries nothing a tenant sent.
//
// The kubelet has no client certificate to give, and neither has Prometheus or the autoscaler.
func (p *Proxy) OpsHandler() http.Handler {
	mux := http.NewServeMux()
	// live says the serving port is held, which is what the engine's start waits for.
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	// ready says the certificate can be used, apart from the engine's own health, so an expired one takes the Pod out of its Service without restarting the engine.
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := p.loader.Current(); err != nil {
			refuse(w, http.StatusServiceUnavailable, ErrorCode(err), err.Error())
		}
	})
	// GET matches HEAD as well, and nothing else.
	for _, path := range []string{"/health", "/metrics"} {
		// Of its own for each path, so metrics readers do not take the place of the engine's probe.
		waiting := make(chan struct{}, opsReads)
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			select {
			case waiting <- struct{}{}:
				defer func() { <-waiting }()
				p.read(w, r, path)
			default:
				refuse(w, http.StatusServiceUnavailable, "engine_busy", "too many readers are waiting for the engine")
			}
		})
	}
	return mux
}

// read asks the engine for one path and answers with its status and body.
//
// The request to the engine is a new one and not the caller's passed on, so nothing the caller chose but the method and the accepted encodings reaches the engine.
func (p *Proxy) read(w http.ResponseWriter, r *http.Request, path string) {
	ctx, cancel := context.WithTimeout(r.Context(), opsEngineTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, p.at.JoinPath(path).String(), nil)
	if err != nil {
		refuse(w, http.StatusBadGateway, codeUnreachable, "the engine cannot be asked")
		return
	}
	for _, h := range []string{"Accept", "Accept-Encoding"} {
		if v, ok := r.Header[h]; ok {
			req.Header[h] = v
		}
	}
	resp, err := p.transport.RoundTrip(req)
	if err != nil {
		refuse(w, http.StatusBadGateway, codeUnreachable, "the engine behind the proxy did not answer")
		p.logger().Printf("engine %s failed: %v", path, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	// Nothing asked for another protocol, and its body would be a connection both ways.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		refuse(w, http.StatusBadGateway, "engine_switched_protocols", "the engine answered with another protocol")
		return
	}
	for _, h := range []string{"Content-Type", "Content-Encoding", "Content-Length"} {
		if v, ok := resp.Header[h]; ok {
			w.Header()[h] = v
		}
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		// The connection is cut, or half an exposition would read as a whole one.
		panic(http.ErrAbortHandler)
	}
}

func (p *Proxy) serveGateway(w http.ResponseWriter, r *http.Request) {
	m, err := p.loader.Current()
	if err != nil {
		// A connection made while the certificate was valid does not outlive it.
		w.Header().Set("Connection", "close")
		refuse(w, http.StatusServiceUnavailable, ErrorCode(err), "the engine's certificate cannot be used")
		return
	}
	// Checked for each request, because the handshake checked it once and a busy connection has no end of its own.
	if time.Now().After(r.TLS.PeerCertificates[0].NotAfter) {
		w.Header().Set("Connection", "close")
		refuse(w, http.StatusUnauthorized, CodeClientExpired, "the client certificate of this connection has expired")
		return
	}
	if c, ok := r.Context().Value(connKey{}).(*servedConn); ok && c.with.Load() != m {
		// The client is asked to leave a connection made with an earlier certificate; closing an idle one instead could lose the request that is just arriving on it.
		w.Header().Set("Connection", "close")
	}
	p.engine.ServeHTTP(w, r)
}

func (p *Proxy) serverConfig() *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		m, err := p.loader.Current()
		if err != nil {
			return nil, err
		}
		if c, ok := h.Conn.(*servedConn); ok {
			c.with.Store(m)
		}
		return p.serverConfigWith(m), nil
	}}
}

func (p *Proxy) serverConfigWith(m *Material) *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{m.cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    m.roots,
		NextProtos:   []string{"http/1.1"},
		// A resumed session would skip the certificates, and with them a renewal.
		SessionTicketsDisabled: true,
		// The CA signs every engine's certificate too, so a valid one is not enough: it has to be the gateway's.
		VerifyConnection: func(s tls.ConnectionState) error {
			leaf := s.PeerCertificates[0]
			if !slices.ContainsFunc(leaf.URIs, func(u *url.URL) bool { return u.String() == GatewayURI }) {
				return fmt.Errorf("the client certificate for %v %v is not the gateway's, %s", leaf.DNSNames, leaf.URIs, GatewayURI)
			}
			pair := fmt.Sprintf("serving the gateway's certificate %x with the engine's %x", leaf.SerialNumber, m.cert.Leaf.SerialNumber)
			if last := p.pair.Swap(&pair); last == nil || *last != pair {
				p.logger().Print(pair)
			}
			return nil
		},
	}
}

// refuse answers in the error envelope the gateway and vLLM use.
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "{\"error\":{\"code\":%q,\"message\":%q}}\n", code, message)
}

type connKey struct{}

// servedConn remembers which certificate its handshake used.
type servedConn struct {
	net.Conn
	with atomic.Pointer[Material]
}

type connListener struct{ net.Listener }

func (l connListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &servedConn{Conn: c}, nil
}

// Run holds the serving port at listen and the probes' port at ops until ctx ends.
//
// Both ports are taken before either is served, so whoever waits for /live knows that the engine cannot take the serving port on this address.
func (p *Proxy) Run(ctx context.Context, listen, ops string, grace time.Duration) error {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("the serving port: %w", err)
	}
	opsLn, err := net.Listen("tcp", ops)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("the probes' port: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ended := make(chan error, 2)
	go func() { ended <- p.Serve(ctx, ln, grace) }()
	go func() { ended <- p.ServeOps(ctx, opsLn) }()
	// One that ends takes the other with it: a proxy that serves without its probes, or the other way, is not running.
	first := <-ended
	cancel()
	return errors.Join(first, <-ended)
}
