package gateway

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The request ends when the gateway ends its response, whatever its client does with the connection.
// What the request holds is given back when the handler returns, so each spec asserts the return and the holdings.
var _ = Describe("a response the gateway ends while its client is not reading", func() {
	const (
		// bound also ends a stream whose engine is silent that long, and a race build on a shared runner can pause the engine for hundreds of milliseconds.
		bound = time.Second
		// margin is what the handler may take past the bound, for the scheduler of a loaded test machine.
		margin = 1500 * time.Millisecond
		// fillWait is what the response may take to fill the client's side on such a machine.
		fillWait = 30 * time.Second
		// smallBuffer is the least an HTTP/2 stream may be given to receive into, and it serves the sockets too.
		smallBuffer = 64 << 10
	)
	streamChunk := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + strings.Repeat("x", 32<<10) + "\"}}]}\n\n")
	streamBody := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
	plainBody := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`

	// engine answers with contentType and writes chunk until its request ends.
	type engine struct {
		srv  *httptest.Server
		gone atomic.Bool
	}
	newEngine := func(contentType string, chunk []byte) *engine {
		e := &engine{}
		e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			for r.Context().Err() == nil {
				if _, err := w.Write(chunk); err != nil {
					break
				}
				w.(http.Flusher).Flush()
			}
			e.gone.Store(true)
		}))
		DeferCleanup(e.srv.Close)
		return e
	}
	// gateway serves s as the API server does, over plain HTTP/1.1 with no write timeout, and reports each return.
	type gateway struct {
		srv      *httptest.Server
		returned chan struct{}
		// waiting is when the write or flush to the client that is in progress began, and zero between them.
		waiting atomic.Int64
		// waited is set once a write or flush has ended after waiting as long as stalled asks for.
		waited atomic.Bool
	}
	// stalled reports that one write to the client waits, or waited, for a while, so the client's side is full.
	// A write the gateway ends at its idle bound waits only that long, and a loaded machine can poll too late to see it.
	// The engine's own writes do not show that: it also pauses while a slow gateway works through what is buffered.
	stalled := func(g *gateway) func() bool {
		return func() bool {
			at := g.waiting.Load()
			return g.waited.Load() || at != 0 && time.Since(time.Unix(0, at)) > stallAfter
		}
	}
	// neverStalled says whether the response was still being written, so a failure on a runner tells a slow fill from an early end.
	neverStalled := func(g *gateway) func() string {
		return func() string {
			return fmt.Sprintf("the response never backed up; the gateway had ended %d request(s) by then", len(g.returned))
		}
	}
	serve := func(s *Server, tlsH2 bool) *gateway {
		g := &gateway{returned: make(chan struct{}, 8)}
		h := s.Handler()
		g.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() { g.returned <- struct{}{} }()
			h.ServeHTTP(&watchedWriter{ResponseWriter: w, waiting: &g.waiting, waited: &g.waited}, r)
		}))
		// A small send buffer fills after a few chunks, where the kernel's own grows to megabytes that a race build on a
		// shared runner did not write within the spec's wait.
		g.srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
			if wrapped, ok := c.(*tls.Conn); ok {
				c = wrapped.NetConn()
			}
			_ = c.(*net.TCPConn).SetWriteBuffer(smallBuffer)
			return ctx
		}
		if tlsH2 {
			g.srv.EnableHTTP2 = true
			g.srv.StartTLS()
		} else {
			g.srv.Start()
		}
		DeferCleanup(g.srv.CloseClientConnections)
		return g
	}
	// sendAndNeverRead writes one request on a raw connection and leaves the response unread and the connection open.
	sendAndNeverRead := func(g *gateway, body string) net.Conn {
		conn, err := net.Dial("tcp", g.srv.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		Expect(conn.(*net.TCPConn).SetReadBuffer(smallBuffer)).To(Succeed())
		var req bytes.Buffer
		fmt.Fprintf(&req, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			testKey, len(body), body)
		_, err = conn.Write(req.Bytes())
		Expect(err).NotTo(HaveOccurred())
		return conn
	}
	// leased gives the server an in-flight cap whose one lease the spec can read and declare lost.
	leased := func(s *Server) *lostLease {
		lease := &lostLease{lost: make(chan struct{})}
		s.inflight, s.inflightLimits = leaseOnce{l: lease}, InflightLimits{Default: 5}
		return lease
	}
	backend := func(e *engine) *BackendRef {
		u, err := url.Parse(e.srv.URL)
		Expect(err).NotTo(HaveOccurred())
		return &BackendRef{URL: u}
	}

	// Mutation that turns this red: leave the write deadline unset when the idle bound expires.
	It("ends a stream within the idle bound, gives back its holdings and closes the connection", func() {
		e := newEngine("text/event-stream", streamChunk)
		p := newProspectiveAdmitter(1<<20, 4)
		s := newAdmissionServer(e.srv.URL, tierStandard, AdmissionProspective, p)
		s.bodyIdleTimeout = bound
		lease := leased(s)
		g := serve(s, false)

		conn := sendAndNeverRead(g, streamBody)
		Eventually(stalled(g), fillWait, 10*time.Millisecond).Should(BeTrue(), neverStalled(g))
		Eventually(g.returned, bound+margin).Should(Receive(), "the request was still held past the idle bound")
		Expect(lease.released.Load()).To(Equal(int32(1)), "the in-flight lease was not released")
		tokens, streams := p.held(backend(e))
		Expect([]int{tokens, streams}).To(Equal([]int{0, 0}), "the admission reservation was not given back")
		Eventually(e.gone.Load, 2*time.Second).Should(BeTrue(), "the engine was not released")

		// The connection is closed without the chunked body's end, so what the client later reads is not a whole answer.
		Expect(conn.SetReadDeadline(time.Now().Add(5 * time.Second))).To(Succeed())
		rest, err := io.ReadAll(conn)
		Expect(err).NotTo(HaveOccurred(), "the connection was left open after the response was ended")
		Expect(bytes.HasSuffix(rest, []byte("0\r\n\r\n"))).To(BeFalse(), "a response that was cut ended as a whole one")
		Expect(bytes.Contains(rest, []byte("[DONE]"))).To(BeFalse())
	})

	// Mutation that turns this red: leave the write deadline unset when the lease is lost.
	It("ends a stream whose in-flight lease is lost, long before the idle bound", func() {
		e := newEngine("text/event-stream", streamChunk)
		s := newAdmissionServer(e.srv.URL, tierStandard, AdmissionOff, offAdmitter{})
		s.bodyIdleTimeout = time.Minute
		lease := leased(s)
		g := serve(s, false)

		sendAndNeverRead(g, streamBody)
		Eventually(stalled(g), fillWait, 10*time.Millisecond).Should(BeTrue(), neverStalled(g))
		close(lease.lost)
		Eventually(g.returned, margin).Should(Receive(), "the request was still held after its lease was lost")
		Expect(lease.released.Load()).To(Equal(int32(1)))
	})

	// The strip writer keeps a last event that has no blank line and sends it once the engine is done.
	// That write waits for the client like any other, so it has to end at the idle bound and with the lease too.
	// Mutation that turns this red: stop the write watch before the last event is sent.
	for _, by := range []string{cutShortIdle, cutShortLease} {
		It("ends the write of a last event that has no blank line: "+by, func() {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"" + lastContent + "\"}}]}"))
			}))
			DeferCleanup(up.Close)
			s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, offAdmitter{})
			// A ledger makes the gateway ask for usage and hold back the last event until it is known not to be that.
			store, err := usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(store.Close)
			recorder := usage.NewRecorder(store, 4, nil, nil)
			DeferCleanup(recorder.Close)
			s.RecordUsage(&UsageLedger{Store: store, Recorder: recorder})
			s.bodyIdleTimeout = bound
			if by == cutShortLease {
				s.bodyIdleTimeout = time.Minute
			}
			lease := leased(s)
			before := testutil.ToFloat64(responsesCutShort.WithLabelValues(testTenant, testModel, by))

			w := &fullWriter{ResponseWriter: httptest.NewRecorder(), waiting: make(chan struct{}), deadline: make(chan struct{})}
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(streamBody))
			r.Header.Set("Authorization", "Bearer "+testKey)
			ended := make(chan any, 1)
			go func() {
				defer func() { ended <- recover() }()
				s.Handler().ServeHTTP(w, r)
			}()
			Eventually(w.waiting, fillWait).Should(BeClosed(), "the last event was never sent")
			if by == cutShortLease {
				close(lease.lost)
			}
			Eventually(ended, bound+margin).Should(Receive(Equal(http.ErrAbortHandler)), "the write of the last event was not ended as a cut")
			Expect(lease.released.Load()).To(Equal(int32(1)))
			Expect(testutil.ToFloat64(responsesCutShort.WithLabelValues(testTenant, testModel, by))-before).To(Equal(1.0),
				"the response was not counted as cut short")
		})
	}

	// The idle bound is on every proxied response, so a body that is not an event stream ends the same way.
	It("ends a response that is not a stream within the idle bound", func() {
		e := newEngine("application/json", bytes.Repeat([]byte(" "), 32<<10))
		s := newAdmissionServer(e.srv.URL, tierStandard, AdmissionOff, offAdmitter{})
		s.bodyIdleTimeout = bound
		lease := leased(s)
		g := serve(s, false)

		sendAndNeverRead(g, plainBody)
		Eventually(stalled(g), fillWait, 10*time.Millisecond).Should(BeTrue(), neverStalled(g))
		Eventually(g.returned, bound+margin).Should(Receive(), "the request was still held past the idle bound")
		Expect(lease.released.Load()).To(Equal(int32(1)))
	})

	// A client that reads slowly keeps completing writes, so the bound never expires however long the answer takes.
	It("does not cut a client that reads slowly for many times the idle bound", func() {
		const frames = 512
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for range frames {
				if _, err := w.Write(streamChunk); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}))
		DeferCleanup(up.Close)
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, offAdmitter{})
		const slowBound = 500 * time.Millisecond
		s.bodyIdleTimeout = slowBound
		g := serve(s, false)

		conn, err := net.Dial("tcp", g.srv.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Close)
		// A small receive buffer makes the gateway's writes wait for this reader instead of for the kernel.
		Expect(conn.(*net.TCPConn).SetReadBuffer(64 << 10)).To(Succeed())
		_, err = fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
			testKey, len(streamBody), streamBody)
		Expect(err).NotTo(HaveOccurred())

		start := time.Now()
		var got bytes.Buffer
		buf := make([]byte, 64<<10)
		for !bytes.HasSuffix(got.Bytes(), []byte("0\r\n\r\n")) {
			// The deadline is for one read: a loaded runner has needed more than a minute for the whole answer while bytes kept arriving.
			Expect(conn.SetReadDeadline(time.Now().Add(60 * time.Second))).To(Succeed())
			n, err := conn.Read(buf)
			got.Write(buf[:n])
			if err != nil {
				break
			}
			// Slow for several bounds is what the spec is about, and a runner that hands over a few KB a read would need minutes to go on like that.
			if time.Since(start) < 4*slowBound {
				time.Sleep(15 * time.Millisecond)
			}
		}
		took := time.Since(start)
		_, _ = fmt.Fprintf(GinkgoWriter, "slow reader took %s for %d bytes\n", took.Round(time.Millisecond), got.Len())
		Expect(took).To(BeNumerically(">", 3*slowBound), "the reader was not slow enough to outlast the bound")
		Expect(got.Len()).To(BeNumerically(">", frames*len(streamChunk)), "the slow reader did not get the whole answer")
		Expect(bytes.Contains(got.Bytes()[got.Len()-256:], []byte("data: [DONE]"))).To(BeTrue(), "the slow reader's stream was cut")
		Expect(bytes.HasSuffix(got.Bytes(), []byte("0\r\n\r\n"))).To(BeTrue(), "the slow reader's answer did not end cleanly")
	})

	// A healthy stream outlasts the bound many times, ends cleanly, and leaves its connection fit for the next request.
	It("does not cut a long stream that is being read, and keeps its connection", func() {
		// Each pause of the engine is a quarter of this bound.
		const pausedBound = 200 * time.Millisecond
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for range 20 {
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}))
		DeferCleanup(up.Close)
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, offAdmitter{})
		s.bodyIdleTimeout = pausedBound
		g := serve(s, false)

		client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1}}
		DeferCleanup(client.CloseIdleConnections)
		reused := false
		for i := range 2 {
			trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodPost,
				g.srv.URL+"/v1/chat/completions", strings.NewReader(streamBody))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+testKey)
			start := time.Now()
			resp, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			b, err := io.ReadAll(resp.Body)
			Expect(resp.Body.Close()).To(Succeed())
			Expect(err).NotTo(HaveOccurred(), "request %d: a stream that never paused for the bound was cut", i)
			Expect(string(b)).To(HaveSuffix("data: [DONE]\n\n"))
			Expect(time.Since(start)).To(BeNumerically(">", 4*pausedBound))
		}
		Expect(reused).To(BeTrue(), "the second request did not ride the first one's connection")
	})

	// The API server speaks HTTP/1.1 only.
	// This pins what the same handler does over HTTP/2, where a deadline ends one stream and not the connection.
	It("over HTTP/2 ends the one stream and leaves the connection to its other requests", func() {
		e := newEngine("text/event-stream", streamChunk)
		s := newAdmissionServer(e.srv.URL, tierStandard, AdmissionOff, offAdmitter{})
		s.bodyIdleTimeout = bound
		g := serve(s, true)
		client := g.srv.Client()
		tr := client.Transport.(*http.Transport)
		tr.TLSClientConfig.NextProtos = []string{"h2"}
		tr.TLSClientConfig.MinVersion = tls.VersionTLS12
		tr.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: smallBuffer}

		post := func(body, key string) (*http.Response, bool) {
			reused := false
			trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodPost,
				g.srv.URL+"/v1/chat/completions", strings.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+key)
			resp, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			return resp, reused
		}
		// The body is never read, so the stream's flow-control window fills and the gateway's write waits.
		resp, _ := post(streamBody, testKey)
		DeferCleanup(resp.Body.Close)
		Expect(resp.ProtoMajor).To(Equal(2))
		Eventually(stalled(g), fillWait, 10*time.Millisecond).Should(BeTrue(), neverStalled(g))
		Eventually(g.returned, bound+margin).Should(Receive(), "the request was still held past the idle bound")

		// A request the gateway refuses needs no engine, and its answer shows the connection still serves.
		again, reused := post(plainBody, "not-a-key")
		_, err := io.ReadAll(again.Body)
		Expect(again.Body.Close()).To(Succeed())
		Expect(err).NotTo(HaveOccurred())
		Expect(again.StatusCode).To(Equal(http.StatusUnauthorized))
		Expect(reused).To(BeTrue(), "the connection did not survive the ended stream")
		_, err = io.ReadAll(resp.Body)
		Expect(err).To(HaveOccurred(), "the ended stream read as a whole answer")
	})

	// A cut that fires after the proxy stage is over must not reach the connection, which may be on its next request.
	It("leaves the writer alone once the proxy stage has ended", func() {
		w := &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
		c := newClientWriteCut(w)
		c.cut()
		Expect(w.set).To(HaveLen(1))
		Expect(time.Until(w.set[0])).To(BeNumerically(">", errorEventWriteTimeout/2), "an idle writer was given no time for the closing event")
		c.settle("")
		Expect(w.set).To(HaveLen(2))
		Expect(w.set[1].IsZero()).To(BeTrue(), "a response that ran to its end kept a deadline on its connection")
		c.cut()
		Expect(w.set).To(HaveLen(2), "a late cut reached the writer")

		w = &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
		c = newClientWriteCut(w)
		c.enter()
		c.cut()
		Expect(time.Until(w.set[0])).To(BeNumerically("<=", 0), "a write in progress was not ended at once")
		c.leave()
		c.settle(cutShortIdle)
		Expect(w.set).To(HaveLen(1), "a response that was cut had its deadline taken back")
	})
})

// lastContent marks the event a fullWriter does not take.
const lastContent = "the last words"

// fullWriter is a client's side that has no room for the last event, until a write deadline is set.
type fullWriter struct {
	http.ResponseWriter
	waiting, deadline chan struct{}
	once              sync.Once
}

func (f *fullWriter) Write(b []byte) (int, error) {
	if !bytes.Contains(b, []byte(lastContent)) {
		return f.ResponseWriter.Write(b)
	}
	close(f.waiting)
	<-f.deadline
	return 0, os.ErrDeadlineExceeded
}

func (f *fullWriter) Flush() {}

func (f *fullWriter) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() {
		f.once.Do(func() { close(f.deadline) })
	}
	return nil
}

// deadlineWriter records the write deadlines it is given.
type deadlineWriter struct {
	http.ResponseWriter
	set []time.Time
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.set = append(d.set, t)
	return nil
}

// stallAfter is how long one write or flush waits before the client's side counts as full.
const stallAfter = 100 * time.Millisecond

// watchedWriter says since when a write or flush to the client has been waiting, and whether one waited for stallAfter.
type watchedWriter struct {
	http.ResponseWriter
	waiting *atomic.Int64
	waited  *atomic.Bool
}

// watch marks a write or flush as begun and returns what marks its end.
func (w *watchedWriter) watch() func() {
	began := time.Now()
	w.waiting.Store(began.UnixNano())
	return func() {
		if time.Since(began) > stallAfter {
			w.waited.Store(true)
		}
		w.waiting.Store(0)
	}
}

func (w *watchedWriter) Write(b []byte) (int, error) {
	defer w.watch()()
	return w.ResponseWriter.Write(b)
}

func (w *watchedWriter) Flush() { _ = w.FlushError() }

func (w *watchedWriter) FlushError() error {
	defer w.watch()()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *watchedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
