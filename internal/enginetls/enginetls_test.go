package enginetls_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls/enginetlstest"
)

// Every handshake here is a real one over TCP.

const chatURL = "https://chat.serve-a.svc:8080"

func open(t *testing.T, dir string) *enginetls.Loader {
	t.Helper()
	l, err := enginetls.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// logBuffer is what the proxy logs, which is where an operator reads why a client was refused.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startProxy puts a proxy with the certificate in dir in front of engine, and returns its address and its log.
func startProxy(t *testing.T, dir string, engine http.Handler) (string, *logBuffer) {
	t.Helper()
	behind := httptest.NewServer(engine)
	t.Cleanup(behind.Close)
	at, err := url.Parse(behind.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := enginetls.NewProxy(open(t, dir), at)
	said := &logBuffer{}
	p.ErrorLog = log.New(said, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.Serve(ctx, ln, time.Second) }()
	t.Cleanup(func() { cancel(); <-done })
	return ln.Addr().String(), said
}

// clientOf is the gateway's transport with the certificate in dir, whose every host leads to addr as a cluster's DNS would.
func clientOf(t *testing.T, dir, addr string) *http.Client {
	t.Helper()
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	tr := enginetls.NewTransport(open(t, dir), base)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

func text(s string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, s) })
}

func get(t *testing.T, c *http.Client, address string) (int, string, error) {
	t.Helper()
	resp, err := c.Get(address)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

func TestTheGatewayReachesTheEngineAndNobodyElseDoes(t *testing.T) {
	ca, other := enginetlstest.NewCA(t), enginetlstest.NewCA(t)
	addr, said := startProxy(t, ca.Dir(enginetlstest.Engine("chat", "serve-a")), text("tokens"))
	if code, body, err := get(t, clientOf(t, ca.Dir(enginetlstest.Gateway()), addr), chatURL); err != nil || code != 200 || body != "tokens" {
		t.Fatalf("the gateway got %d %q %v", code, body, err)
	}

	// Each of these trusts the engine, so what fails is what the engine thinks of it.
	roots := x509.NewCertPool()
	pem, err := os.ReadFile(filepath.Join(ca.Dir(enginetlstest.Gateway()), "..data", "ca.crt"))
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		t.Fatal("no CA to trust", err)
	}
	for name, tc := range map[string]struct {
		dir string
		why string
	}{
		"no certificate":                     {"", "client didn't provide a certificate"},
		"the gateway's name from another CA": {other.Dir(enginetlstest.Gateway()), "certificate signed by unknown authority"},
		"another engine's certificate":       {ca.Dir(enginetlstest.Engine("chat", "serve-b")), "incompatible key usage"},
		"a client certificate that is not the gateway's": {ca.Dir(enginetlstest.Leaf{URI: "spiffe://gpuaas/other", Usage: x509.ExtKeyUsageClientAuth}),
			"is not the gateway's"},
		"the gateway's certificate, expired": {ca.Dir(enginetlstest.Leaf{URI: enginetls.GatewayURI, Usage: x509.ExtKeyUsageClientAuth, Expired: true}),
			"certificate has expired"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := &tls.Config{RootCAs: roots, ServerName: "chat.serve-a.svc"}
			if tc.dir != "" {
				pair, err := tls.LoadX509KeyPair(filepath.Join(tc.dir, "..data", "tls.crt"), filepath.Join(tc.dir, "..data", "tls.key"))
				if err != nil {
					t.Fatal(err)
				}
				cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
			}
			c, err := tls.Dial("tcp", addr, cfg)
			if err != nil {
				t.Fatalf("the engine's certificate was refused, so this shows nothing about the client's: %v", err)
			}
			defer func() { _ = c.Close() }()
			_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: chat\r\n\r\n")
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			if got, err := io.ReadAll(c); err == nil || len(got) != 0 {
				t.Fatalf("it was answered %q, %v", got, err)
			}
			for end := time.Now().Add(5 * time.Second); !strings.Contains(said.String(), tc.why); time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("the proxy does not say %q: %s", tc.why, said)
				}
			}
		})
	}
	resp, err := http.Get("http://" + addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if b, _ := io.ReadAll(resp.Body); resp.StatusCode != 400 || strings.Contains(string(b), "tokens") {
		t.Fatalf("a plain request got %d %q", resp.StatusCode, b)
	}
}

func TestTheGatewaySendsNothingToAnEngineItCannotVerify(t *testing.T) {
	ca, other := enginetlstest.NewCA(t), enginetlstest.NewCA(t)
	gateway := ca.Dir(enginetlstest.Gateway())
	reached := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the request reached the engine") })
	for name, dir := range map[string]string{
		"another tenant's engine of the same name": ca.Dir(enginetlstest.Engine("chat", "serve-b")),
		"another engine of the tenant":             ca.Dir(enginetlstest.Engine("other", "serve-a")),
		"the right name from another CA":           other.Dir(enginetlstest.Engine("chat", "serve-a")),
		"the gateway's own certificate":            ca.Dir(enginetlstest.Gateway()),
	} {
		t.Run(name, func(t *testing.T) {
			addr, _ := startProxy(t, dir, reached)
			_, _, err := get(t, clientOf(t, gateway, addr), chatURL)
			if enginetls.ErrorCode(err) != enginetls.CodeHandshakeFailed {
				t.Fatalf("got %v, want %s", err, enginetls.CodeHandshakeFailed)
			}
		})
	}
	t.Run("an engine without TLS", func(t *testing.T) {
		plain := httptest.NewServer(reached)
		defer plain.Close()
		_, _, err := get(t, clientOf(t, gateway, plain.Listener.Addr().String()), chatURL)
		if enginetls.ErrorCode(err) != enginetls.CodeHandshakeFailed {
			t.Fatalf("got %v, want %s", err, enginetls.CodeHandshakeFailed)
		}
	})
	// The other direction of a refusal: the engine is right and does not take this certificate.
	t.Run("an engine that refuses the gateway", func(t *testing.T) {
		addr, _ := startProxy(t, ca.Dir(enginetlstest.Engine("chat", "serve-a")), reached)
		wrong := ca.Dir(enginetlstest.Leaf{URI: "spiffe://gpuaas/other", Usage: x509.ExtKeyUsageClientAuth})
		_, _, err := get(t, clientOf(t, wrong, addr), chatURL)
		if enginetls.ErrorCode(err) != enginetls.CodePeerRefused {
			t.Fatalf("got %v, want %s", err, enginetls.CodePeerRefused)
		}
	})
}

// Two replicas carry one certificate, so only the address tells them apart.
// Mutations that turn this red: dial the host, keep the connection, or check the address instead of the host.
func TestAPinnedTransportAsksTheOneReplicaByTheServicesName(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	nowhere := http.DefaultTransport.(*http.Transport).Clone()
	tr := enginetls.NewTransport(open(t, ca.Dir(enginetlstest.Gateway())), nowhere)
	for _, name := range []string{"a", "b"} {
		addr, _ := startProxy(t, ca.Dir(enginetlstest.Engine("chat", "serve-a")), text(name))
		pinned := &http.Client{Transport: tr.PinnedTo(netip.MustParseAddrPort(addr))}
		for range 2 {
			reused := false
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, chatURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := pinned.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if string(got) != name || reused {
				t.Errorf("replica %s: got %q, on a kept connection %t", name, got, reused)
			}
		}
		if _, _, err := get(t, pinned, "https://other.serve-a.svc:8080"); enginetls.ErrorCode(err) != enginetls.CodeHandshakeFailed {
			t.Errorf("the replica passes for another deployment: %v", err)
		}
	}
}

// A Service with several engines picks one when a connection opens, so a kept connection would keep one engine.
// Mutations that turn this red: keep the connection, and build the twin with a certificate or a check of its own.
func TestAnUnpooledTransportOpensAConnectionForEachRequestAndChecksTheSame(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	addr, _ := startProxy(t, ca.Dir(enginetlstest.Engine("chat", "serve-a")), text("a"))
	pooled := clientOf(t, ca.Dir(enginetlstest.Gateway()), addr)
	unpooled := &http.Client{Transport: pooled.Transport.(*enginetls.Transport).Unpooled(), Timeout: pooled.Timeout}
	reusedBy := func(c *http.Client) (last bool) {
		for range 2 {
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { last = i.Reused }})
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, chatURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		return last
	}
	if !reusedBy(pooled) {
		t.Fatal("the pooled transport kept no connection, so this test would show nothing")
	}
	// The pool above holds an idle connection to the same host by now.
	if reusedBy(unpooled) {
		t.Error("a request took a kept connection")
	}
	if _, _, err := get(t, unpooled, "https://other.serve-a.svc:8080"); enginetls.ErrorCode(err) != enginetls.CodeHandshakeFailed {
		t.Errorf("the engine passes for another deployment: %v", err)
	}
}

// A renewal on both sides while a response is streaming: the stream ends whole, and a request sent meanwhile uses the new certificates.
func TestAStreamOutlivesARenewalAndTheNextRequestUsesTheNewCertificate(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	engineDir, gatewayDir := ca.Dir(enginetlstest.Engine("chat", "serve-a")), ca.Dir(enginetlstest.Gateway())
	more := make(chan struct{})
	engine := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream" {
			_, _ = io.WriteString(w, "short")
			return
		}
		for i := range 4 {
			_, _ = fmt.Fprintf(w, "data: %d\n", i)
			w.(http.Flusher).Flush()
			<-more
		}
	})
	addr, said := startProxy(t, engineDir, engine)

	release := sync.OnceFunc(func() { close(more) })
	// Before the engine is closed, which waits for its handler.
	t.Cleanup(release)

	c := clientOf(t, gatewayDir, addr)
	serial := func(path string) (int64, *http.Response) {
		t.Helper()
		resp, err := c.Get(chatURL + path)
		if err != nil {
			t.Fatal(err)
		}
		return resp.TLS.PeerCertificates[0].SerialNumber.Int64(), resp
	}
	before, stream := serial("/stream")
	defer func() { _ = stream.Body.Close() }()
	lines := bufio.NewScanner(stream.Body)
	if !lines.Scan() || lines.Text() != "data: 0" {
		t.Fatalf("the stream did not start: %q %v", lines.Text(), lines.Err())
	}

	// A second connection is left idle, so a pool that kept it would hand it to the next request.
	_, idle := serial("/short")
	_, _ = io.Copy(io.Discard, idle.Body)
	_ = idle.Body.Close()

	renewed := ca.Renew(engineDir, enginetlstest.Engine("chat", "serve-a"))
	renewedGateway := ca.Renew(gatewayDir, enginetlstest.Gateway())
	time.Sleep(1100 * time.Millisecond)
	after, short := serial("/short")
	_ = short.Body.Close()
	if after != renewed || after == before {
		t.Fatalf("the request after the renewal met certificate %d; the renewed one is %d and the first %d", after, renewed, before)
	}
	// The gateway's side of the same connection, as the engine's proxy saw it.
	if want := fmt.Sprintf("the gateway's certificate %x with the engine's %x", renewedGateway, renewed); !strings.Contains(said.String(), want) {
		t.Fatalf("the proxy never served %s: %s", want, said)
	}

	release()
	got := 1
	for lines.Scan() {
		if want := fmt.Sprintf("data: %d", got); lines.Text() != want {
			t.Fatalf("the stream went on with %q, want %q", lines.Text(), want)
		}
		got++
	}
	if lines.Err() != nil || got != 4 {
		t.Fatalf("the stream ended after %d of 4 lines: %v", got, lines.Err())
	}
}

// The engine alone is renewed, so the gateway has no reason of its own to leave its connection.
func TestAConnectionOfAnEarlierCertificateServesOneMoreResponseAtMost(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	engineDir := ca.Dir(enginetlstest.Engine("chat", "serve-a"))
	addr, _ := startProxy(t, engineDir, text("ok"))
	c := clientOf(t, ca.Dir(enginetlstest.Gateway()), addr)
	serial := func() int64 {
		t.Helper()
		resp, err := c.Get(chatURL)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.TLS.PeerCertificates[0].SerialNumber.Int64()
	}
	first := serial()
	if again := serial(); again != first {
		t.Fatalf("without a renewal the connection was not kept: %d then %d", first, again)
	}
	renewed := ca.Renew(engineDir, enginetlstest.Engine("chat", "serve-a"))
	time.Sleep(1100 * time.Millisecond)
	_ = serial()
	if got := serial(); got != renewed {
		t.Fatalf("the second request after the renewal still met certificate %d, want %d", got, renewed)
	}
}

func TestACertificateThatIsMissingOrExpiredRefusesByName(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	if _, err := enginetls.Open(t.TempDir()); enginetls.ErrorCode(err) != enginetls.CodeCertificateMissing {
		t.Fatalf("an empty directory gave %v", err)
	}
	engineDir := ca.Dir(enginetlstest.Engine("chat", "serve-a"))
	addr, _ := startProxy(t, engineDir, text("ok"))
	gone := enginetlstest.Gateway()
	gone.Expired = true
	if _, _, err := get(t, clientOf(t, ca.Dir(gone), addr), chatURL); enginetls.ErrorCode(err) != enginetls.CodeCertificateExpired {
		t.Fatalf("the gateway used its expired certificate: %v", err)
	}

	// An engine's certificate that expires while the gateway holds a connection made with it.
	c := clientOf(t, ca.Dir(enginetlstest.Gateway()), addr)
	if code, _, err := get(t, c, chatURL); err != nil || code != 200 {
		t.Fatalf("before it expired: %d %v", code, err)
	}
	expired := enginetlstest.Engine("chat", "serve-a")
	expired.Expired = true
	ca.Renew(engineDir, expired)
	time.Sleep(1100 * time.Millisecond)
	code, body, err := get(t, c, chatURL)
	if err != nil || code != http.StatusServiceUnavailable || !strings.Contains(body, enginetls.CodeCertificateExpired) {
		t.Fatalf("on the kept connection: %d %q %v", code, body, err)
	}
	if _, _, err := get(t, c, chatURL); enginetls.ErrorCode(err) == "" {
		t.Fatalf("a new connection was made to an engine whose certificate has expired: %v", err)
	}
}

// The gateway's own transport stops at its expired certificate, so the client here is one that does not.
func TestAConnectionDoesNotOutliveItsClientCertificate(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	addr, _ := startProxy(t, ca.Dir(enginetlstest.Engine("chat", "serve-a")), text("ok"))
	short := enginetlstest.Gateway()
	short.TTL = 2 * time.Second
	dir := ca.Dir(short)
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "..data", "tls.crt"), filepath.Join(dir, "..data", "tls.key"))
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, Certificates: []tls.Certificate{pair}}}}
	if code, _, err := get(t, c, "https://"+addr); err != nil || code != 200 {
		t.Fatalf("while it was valid: %d %v", code, err)
	}
	time.Sleep(2100 * time.Millisecond)
	if code, body, err := get(t, c, "https://"+addr); err != nil || code != http.StatusUnauthorized || !strings.Contains(body, enginetls.CodeClientExpired) {
		t.Fatalf("on the kept connection: %d %q %v", code, body, err)
	}
}

func TestAHalfWrittenRenewalKeepsTheCertificateInUse(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	dir := ca.Dir(enginetlstest.Gateway())
	addr, _ := startProxy(t, ca.Dir(enginetlstest.Engine("chat", "serve-a")), text("ok"))
	c := clientOf(t, dir, addr)
	if err := os.WriteFile(filepath.Join(dir, "..data", "tls.key"), []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	if code, _, err := get(t, c, chatURL); err != nil || code != 200 {
		t.Fatalf("got %d %v", code, err)
	}
}

// The proxy's own port is open to readers without a certificate, so nothing a tenant sent may pass it.
func TestTheOpsPortPassesHealthAndMetricsAndNothingElse(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Method+" "+r.URL.Path) }))
	defer engine.Close()
	at, _ := url.Parse(engine.URL)
	dir := ca.Dir(enginetlstest.Engine("chat", "serve-a"))
	h := enginetls.NewProxy(open(t, dir), at).OpsHandler()
	ask := func(method, path string) (int, string) {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(method, path, nil))
		return rr.Code, rr.Body.String()
	}
	for path, want := range map[string]string{"/health": "GET /health", "/metrics": "GET /metrics", "/live": "", "/ready": ""} {
		if code, body := ask(http.MethodGet, path); code != 200 || body != want {
			t.Errorf("GET %s: %d %q", path, code, body)
		}
	}
	for _, r := range [][2]string{{"POST", "/v1/chat/completions"}, {"GET", "/v1/models"}, {"POST", "/metrics"}, {"GET", "/"}, {"GET", "/health/../v1/models"}} {
		if code, body := ask(r[0], r[1]); code == 200 || strings.Contains(body, "/v1/") && code < 300 {
			t.Errorf("%s %s was passed on: %d %q", r[0], r[1], code, body)
		}
	}
	expired := enginetlstest.Engine("chat", "serve-a")
	expired.Expired = true
	ca.Renew(dir, expired)
	time.Sleep(1100 * time.Millisecond)
	if code, body := ask(http.MethodGet, "/ready"); code != http.StatusServiceUnavailable || !strings.Contains(body, enginetls.CodeCertificateExpired) {
		t.Errorf("ready with an expired certificate: %d %q", code, body)
	}
	if code, _ := ask(http.MethodGet, "/live"); code != 200 {
		t.Errorf("an expired certificate would restart the proxy: %d", code)
	}
}

// startOps serves the port without a certificate in front of an engine that answers with raw bytes on its connection, and returns the port's address and what the engine received.
func startOps(t *testing.T, answer string) (string, *logBuffer) {
	t.Helper()
	engine, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = engine.Close() })
	got := &logBuffer{}
	go func() {
		for {
			c, err := engine.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				first := make([]byte, 4096)
				n, _ := c.Read(first)
				_, _ = got.Write(first[:n])
				_, _ = io.WriteString(c, answer)
				_, _ = io.Copy(got, c)
			}()
		}
	}()
	ca := enginetlstest.NewCA(t)
	p := enginetls.NewProxy(open(t, ca.Dir(enginetlstest.Engine("chat", "serve-a"))), &url.URL{Scheme: "http", Host: engine.Addr().String()})
	p.ErrorLog = log.New(io.Discard, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.ServeOps(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })
	return ln.Addr().String(), got
}

// Mutations that turn this red: hand the request to the reverse proxy, pass the caller's headers on, and pass a 101 on.
func TestTheOpsPortGivesTheEngineNothingOfTheCallers(t *testing.T) {
	for name, tc := range map[string]struct {
		request, answer string
		status          string
	}{
		"another protocol": {"GET /metrics HTTP/1.1\r\nHost: e\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n\r\n",
			"HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n", "502"},
		"a body": {"GET /metrics HTTP/1.1\r\nHost: e\r\nX-Prompt: SMUGGLED\r\nContent-Length: 8\r\n\r\nSMUGGLED",
			"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok", "200"},
		"a chunked body and a query": {"GET /health?q=SMUGGLED HTTP/1.1\r\nHost: e\r\nTransfer-Encoding: chunked\r\n\r\n8\r\nSMUGGLED\r\n0\r\n\r\n",
			"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok", "200"},
	} {
		t.Run(name, func(t *testing.T) {
			addr, got := startOps(t, tc.answer)
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			_, _ = io.WriteString(c, tc.request)
			line, err := bufio.NewReader(c).ReadString('\n')
			if err != nil || !strings.HasPrefix(line, "HTTP/1.1 "+tc.status) {
				t.Errorf("answered %q %v, want %s", line, err, tc.status)
			}
			// What a caller would send once it had the connection to itself.
			_, _ = io.WriteString(c, "SMUGGLED")
			time.Sleep(200 * time.Millisecond)
			if s := got.String(); strings.Contains(s, "SMUGGLED") || strings.Contains(strings.ToLower(s), "upgrade") {
				t.Errorf("the engine received %q", s)
			}
		})
	}
	// The pass above says nothing unless what an engine sends back does arrive.
	addr, _ := startOps(t, "HTTP/1.1 200 OK\r\nContent-Type: text/plain; version=0.0.4\r\nX-Engine: x\r\nContent-Length: 2\r\n\r\nok")
	resp, err := http.Head("http://" + addr + "/metrics")
	if err != nil || resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/plain; version=0.0.4" || resp.Header.Get("X-Engine") != "" {
		t.Errorf("HEAD: %v %v", resp, err)
	}
	if err == nil {
		_ = resp.Body.Close()
	}
}

// Mutations that turn this red: leave out the header bound, the idle timeout, or the listener's bound.
func TestTheOpsPortKeepsLittleForACaller(t *testing.T) {
	addr, _ := startOps(t, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	dial := func() net.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	big, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/live", nil)
	big.Header.Set("X-Big", strings.Repeat("x", 64<<10))
	resp, err := http.DefaultClient.Do(big)
	if err != nil || resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("64 KiB of headers: %v %v", resp, err)
	}
	if err == nil {
		_ = resp.Body.Close()
	}

	const live = "GET /live HTTP/1.1\r\nHost: e\r\n\r\n"
	answered := func(c net.Conn, within time.Duration) bool {
		_ = c.SetReadDeadline(time.Now().Add(within))
		line, err := bufio.NewReader(c).ReadString('\n')
		return err == nil && strings.HasPrefix(line, "HTTP/1.1 200")
	}
	held := make([]net.Conn, 64)
	for i := range held {
		held[i] = dial()
		_, _ = io.WriteString(held[i], live)
		if !answered(held[i], 5*time.Second) {
			t.Fatalf("connection %d was not served", i)
		}
	}
	late := dial()
	_, _ = io.WriteString(late, live)
	if answered(late, 500*time.Millisecond) {
		t.Error("a connection past the bound was served beside the others")
	}
	// The held ones are idle, so each ends by itself and makes room.
	if !answered(late, 15*time.Second) {
		t.Error("idle connections kept the port from the next caller")
	}
}

// The engine here takes each request and never answers, which holds the readers that wait for it.
// Mutations that turn this red: read without a deadline, and let any number wait.
func TestAStalledEngineLeavesTheProxysOwnProbesAnswered(t *testing.T) {
	addr, _ := startOps(t, "")
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 12 * time.Second}
	status := make(chan int, 100)
	began := time.Now()
	for range cap(status) {
		go func() {
			resp, err := c.Get("http://" + addr + "/metrics")
			if err != nil {
				status <- 0
				return
			}
			_ = resp.Body.Close()
			status <- resp.StatusCode
		}()
	}
	// All but the few that may wait are told at once, so none of them keeps a connection.
	for range cap(status) - 8 {
		select {
		case got := <-status:
			if got != http.StatusServiceUnavailable {
				t.Fatalf("a reader past the bound got %d", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("readers past the bound were left waiting for the engine")
		}
	}
	for _, path := range []string{"/live", "/ready"} {
		if code, _, err := get(t, &http.Client{Timeout: time.Second}, "http://"+addr+path); err != nil || code != 200 {
			t.Errorf("%s while the engine stalls: %d %v", path, code, err)
		}
	}
	for range 8 {
		if got := <-status; got != http.StatusBadGateway {
			t.Errorf("a reader that waited got %d", got)
		}
	}
	if took := time.Since(began); took > 9*time.Second {
		t.Errorf("the wait for a stalled engine ended after %s", took)
	}
}

// Mutation that turns this red: end the response as if the engine had finished it.
func TestAnExpositionThatWasCutIsNotReadAsWhole(t *testing.T) {
	addr, _ := startOps(t, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nhalf\r\n")
	if _, body, err := get(t, &http.Client{Timeout: 10 * time.Second}, "http://"+addr+"/metrics"); err == nil {
		t.Errorf("half an answer read as %q", body)
	}
}

// What keeps an engine that ignores --host from answering without a certificate: the proxy has the port on the Pod's address.
// 127.0.0.2 stands for that address.
func TestAnEngineCannotTakeThePortTheProxyHolds(t *testing.T) {
	ca := enginetlstest.NewCA(t)
	engine, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(engine.Addr().String())
	srv := &http.Server{Handler: text("tokens"), ReadHeaderTimeout: time.Second}
	defer func() { _ = srv.Close() }()

	p := enginetls.NewProxy(open(t, ca.Dir(enginetlstest.Engine("chat", "serve-a"))), &url.URL{Scheme: "http", Host: engine.Addr().String()})
	p.ErrorLog = log.New(io.Discard, "", 0)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx, "127.0.0.2:"+port, "127.0.0.2:0", time.Second) }()
	defer func() { cancel(); <-done }()

	pod := "127.0.0.2:" + port
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c, err := net.Dial("tcp", pod)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal(err)
		}
	}
	// The loopback listener is closed, so only the proxy's hold on the Pod's address is in the way.
	_ = engine.Close()
	if ln, err := net.Listen("tcp4", "0.0.0.0:"+port); err == nil {
		_ = ln.Close()
		t.Fatal("an engine could listen on every address beside the proxy")
	}
	again, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatalf("an engine on the loopback address could not start: %v", err)
	}
	go func() { _ = srv.Serve(again) }()
	if code, body, err := get(t, clientOf(t, ca.Dir(enginetlstest.Gateway()), pod), chatURL); err != nil || code != 200 || body != "tokens" {
		t.Fatalf("the gateway got %d %q %v", code, body, err)
	}
}
