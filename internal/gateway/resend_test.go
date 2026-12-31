package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// standIn is an engine that answers with a text and a token count of its own, so an answer and a usage row say who made them.
type standIn struct {
	*httptest.Server
	word   string
	tokens int
	// asked counts the requests that reached it, and ended the ones it finished writing.
	asked, ended atomic.Int32
	// lost is closed when the connection of a request was closed under the handler.
	lost chan struct{}
}

func (e *standIn) answer(w http.ResponseWriter, stream bool) {
	if !stream {
		_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":3,"completion_tokens":%d}}`, e.word, e.tokens)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for range e.tokens {
		_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", e.word)
		_ = http.NewResponseController(w).Flush()
	}
	_, _ = fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":%d}}\n\ndata: [DONE]\n\n", e.tokens)
}

// newStandIn runs before each answer, with the request read, and answers when it returns true.
func newStandIn(word string, tokens int, before func(http.ResponseWriter, *http.Request) bool) *standIn {
	e := &standIn{word: word, tokens: tokens, lost: make(chan struct{}, 64)}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		e.asked.Add(1)
		go func() {
			<-r.Context().Done()
			e.lost <- struct{}{}
		}()
		if before != nil && !before(w, r) {
			return
		}
		e.answer(w, strings.Contains(string(raw), `"stream":true`))
		e.ended.Add(1)
	}))
	DeferCleanup(e.Close)
	DeferCleanup(e.CloseClientConnections)
	return e
}

const (
	resendStream = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
	resendWhole  = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`
	// resendSoon is a bound the healthy stand-ins stay far below.
	resendSoon = 200 * time.Millisecond
	// resendNever is a bound no spec reaches.
	resendNever = time.Hour
)

var _ = Describe("sending an unanswered request again", func() {
	var (
		s      *Server
		store  *usage.Store
		record string
		spans  *tracetest.InMemoryExporter
		// over is closed when a spec ends, before the servers are.
		over chan struct{}
	)
	BeforeEach(func() { over = make(chan struct{}) })
	AfterEach(func() { close(over) })
	// serve puts a gateway in front of the backends, which one round-robin policy routes, so the outstanding counts are kept.
	serve := func(cfg ResendConfig, configure func(*Server), backends ...string) string {
		var err error
		store, err = usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		ledger := usage.NewRecorder(store, 256, nil, nil)
		record = filepath.Join(GinkgoT().TempDir(), "record.jsonl")
		rec, err := OpenRequestRecorder(record)
		Expect(err).NotTo(HaveOccurred())
		spans = tracetest.NewInMemoryExporter()
		s = newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSyncer(spans))
		s.RecordUsage(&UsageLedger{Store: store, Recorder: ledger})
		s.RecordRequests(rec)
		s.refsOverride = func(string) []*BackendRef {
			var refs []*BackendRef
			for i, b := range backends {
				u, err := url.Parse(b)
				Expect(err).NotTo(HaveOccurred())
				refs = append(refs, &BackendRef{Namespace: testTenantNS, Name: fmt.Sprint("engine-", i), URL: u, Model: testModel, Routing: platformv1.RoutingPolicyRoundRobin})
			}
			return refs
		}
		Expect(s.ResendUnanswered(cfg)).To(Succeed())
		if configure != nil {
			configure(s)
		}
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); ledger.Close(); _ = store.Close(); _ = rec.Close() })
		return gw.URL
	}
	after := func(d time.Duration) ResendConfig { return ResendConfig{After: d, Share: 0.1, Burst: 10} }
	post := func(ctx context.Context, gw, body string) (int, string, error) {
		// Far above every bound here, so only a gateway that waits for ever meets it.
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(got), err
	}
	ledger := func() (rows, output, final int64) {
		got, err := store.Hourly(context.Background(), time.Unix(0, 0), time.Now().Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		for _, r := range got {
			rows, output, final = rows+r.Requests, output+r.OutputTokens, final+r.EngineFinal
		}
		return rows, output, final
	}
	resends := func(phase resendPhase, result string) float64 {
		return testutil.ToFloat64(backendResends.WithLabelValues(testTenant, testModel, phase.String(), result))
	}
	outstanding := func() map[string]int {
		s.router.mu.Lock()
		defer s.router.mu.Unlock()
		out := map[string]int{}
		for k, n := range s.router.outstanding {
			if n != 0 {
				out[k] = n
			}
		}
		return out
	}
	done := func() map[string]any {
		var line map[string]any
		Eventually(func() bool {
			for _, l := range readRecord(record) {
				if l["ev"] == "done" {
					line = l
				}
			}
			return line != nil
		}).Should(BeTrue())
		return line
	}
	// answeredOnce holds what must be true of a request the second engine answered, also after the first one woke up.
	answeredOnce := func(code int, got string, err error, second *standIn) {
		GinkgoHelper()
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK))
		Expect(got).To(ContainSubstring(second.word))
		Expect(got).NotTo(ContainSubstring("late"))
		Eventually(func() int64 { n, _, _ := ledger(); return n }).Should(BeNumerically("==", 1))
		Consistently(func() int64 { n, _, _ := ledger(); return n }, 200*time.Millisecond).Should(BeNumerically("==", 1), "a second usage row")
		_, output, final := ledger()
		Expect(output).To(BeNumerically("==", second.tokens), "the row must hold the count of the engine that answered")
		Expect(final).To(BeNumerically("==", 1))
		Eventually(outstanding).Should(BeEmpty())
		Expect(second.asked.Load()).To(BeNumerically("==", 1))
	}
	// frozen waits for wake and then goes on as if nothing had happened, whatever became of its connection.
	// It wakes when its spec has ended too, so a failed spec does not wait for it.
	frozen := func(wake <-chan struct{}, header bool) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			if header {
				w.Header().Set("Content-Type", "text/event-stream")
				_ = http.NewResponseController(w).Flush()
			}
			select {
			case <-wake:
				return true
			case <-over:
				return false
			}
		}
	}

	// Mutations that turn these red: do not cancel the fenced attempt, or hand the header on before the first byte.
	for _, c := range []struct {
		phase  resendPhase
		header bool
	}{{phaseNoHeader, false}, {phaseNoContent, true}} {
		It("fences off a silent engine and takes nothing from it when it wakes: "+c.phase.String(), func() {
			wake := make(chan struct{})
			first := newStandIn("late", 5, frozen(wake, c.header))
			var during map[string]int
			second := newStandIn("second", 7, func(http.ResponseWriter, *http.Request) bool {
				during = outstanding()
				return true
			})
			gw := serve(after(resendSoon), nil, first.URL, second.URL)
			answered, failed := resends(c.phase, resendAnswered), testutil.ToFloat64(upstreamErrors.WithLabelValues(testTenant, testModel))
			ok, tried := testutil.ToFloat64(requests.WithLabelValues(testTenant, testModel, "200")), attemptsFor(testTenant, testModel)

			code, got, err := post(context.Background(), gw, resendStream)
			Expect(first.lost).To(Receive(), "the first connection must be closed before the second answer ends")
			close(wake)
			Eventually(first.ended.Load).Should(BeNumerically("==", 1), "the first engine never tried to finish")

			answeredOnce(code, got, err, second)
			Expect(first.asked.Load()).To(BeNumerically("==", 1))
			Expect(during).To(Equal(map[string]int{testTenantNS + "/engine-1": 1}), "the request must be outstanding on the engine that serves it and no other")
			Expect(resends(c.phase, resendAnswered) - answered).To(BeNumerically("==", 1))
			Expect(testutil.ToFloat64(upstreamErrors.WithLabelValues(testTenant, testModel)) - failed).To(BeNumerically("==", 1))
			Expect(testutil.ToFloat64(requests.WithLabelValues(testTenant, testModel, "200")) - ok).To(BeNumerically("==", 1))
			Expect(attemptsFor(testTenant, testModel) - tried).To(BeNumerically("==", 1))
			Expect(done()).To(And(HaveKeyWithValue("resendPhase", c.phase.String()), HaveKeyWithValue("resendResult", resendAnswered)))
			var asked int
			for _, sp := range spans.GetSpans() {
				switch sp.Name {
				case spanUpstream:
					asked++
				case spanRequest:
					Expect(fmt.Sprint(sp.Attributes)).To(And(ContainSubstring(c.phase.String()), ContainSubstring(resendAnswered)))
				}
			}
			Expect(asked).To(Equal(2), "each attempt has a span of its own")
		})
	}

	// Mutation that turns these red: ask only for a fenced attempt in mayResend.
	for name, c := range map[string]struct {
		body   string
		header bool
		phase  resendPhase
	}{
		"a stream before its header":            {resendStream, false, phaseNoHeader},
		"a stream after its header":             {resendStream, true, phaseNoContent},
		"an answer without a stream, no header": {resendWhole, false, phaseNoHeader},
	} {
		It("sends a request again at once when its connection is lost: "+name, func() {
			first := newStandIn("late", 5, func(w http.ResponseWriter, _ *http.Request) bool {
				if c.header {
					_ = http.NewResponseController(w).Flush()
				}
				panic(http.ErrAbortHandler)
			})
			second := newStandIn("second", 7, nil)
			gw := serve(after(resendNever), nil, first.URL, second.URL)
			before := resends(c.phase, resendAnswered)
			code, got, err := post(context.Background(), gw, c.body)
			answeredOnce(code, got, err, second)
			Expect(first.asked.Load()).To(BeNumerically("==", 1))
			Expect(resends(c.phase, resendAnswered) - before).To(BeNumerically("==", 1))
		})
	}

	// Mutation that turns this red: give a request without a stream the bound too.
	It("waits for the header timeout and not the bound when the request is no stream", func() {
		wake := make(chan struct{})
		first := newStandIn("late", 5, frozen(wake, false))
		second := newStandIn("second", 7, nil)
		gw := serve(after(20*time.Millisecond), func(s *Server) { s.responseHeaderTimeout = 400 * time.Millisecond }, first.URL, second.URL)
		began := time.Now()
		code, got, err := post(context.Background(), gw, resendWhole)
		Expect(time.Since(began)).To(BeNumerically(">=", 400*time.Millisecond))
		close(wake)
		answeredOnce(code, got, err, second)
	})

	// Mutation that turns this red: hold the header of a request without a stream as well.
	It("does not hold a header it has no bound for", func() {
		first := newStandIn("late", 5, func(w http.ResponseWriter, r *http.Request) bool {
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return false
		})
		second := newStandIn("second", 7, nil)
		gw := serve(after(resendSoon), func(s *Server) { s.bodyIdleTimeout = 100 * time.Millisecond }, first.URL, second.URL)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		code, _, err := post(ctx, gw, resendWhole)
		Expect(code).To(Equal(http.StatusOK))
		Expect(err).To(MatchError(io.ErrUnexpectedEOF), "the idle bound must still end it")
		Expect(second.asked.Load()).To(BeZero())
	})

	// The two phases before the request is written are reached by a connection that stops there.
	// Mutation that turns these red: treat every phase but no_header as answered.
	for _, c := range []struct {
		phase resendPhase
		dial  func(context.Context, net.Conn) (net.Conn, error)
	}{
		{phaseNotConnected, func(ctx context.Context, conn net.Conn) (net.Conn, error) {
			_ = conn.Close()
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		{phaseSending, func(_ context.Context, conn net.Conn) (net.Conn, error) {
			return &stuckConn{Conn: conn, closed: make(chan struct{})}, nil
		}},
	} {
		It("fences off an attempt that never got its request through: "+c.phase.String(), func() {
			first := newStandIn("late", 5, nil)
			second := newStandIn("second", 7, nil)
			gw := serve(after(resendSoon), func(s *Server) {
				t := newTransport(0)
				dial := t.DialContext
				t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := dial(ctx, network, addr)
					if err != nil || "http://"+addr != first.URL {
						return conn, err
					}
					return c.dial(ctx, conn)
				}
				s.transportOnce.Do(func() { s.transport = t })
			}, first.URL, second.URL)
			before := resends(c.phase, resendAnswered)
			body := strings.Replace(resendStream, "hi", strings.Repeat("a long prompt ", 4096), 1)
			code, got, err := post(context.Background(), gw, body)
			answeredOnce(code, got, err, second)
			Expect(first.asked.Load()).To(BeZero())
			Expect(resends(c.phase, resendAnswered) - before).To(BeNumerically("==", 1))
		})
	}

	It("falls back from a refused connection as before, without the budget", func() {
		gone := httptest.NewServer(nil)
		gone.Close()
		second := newStandIn("second", 7, nil)
		gw := serve(ResendConfig{After: resendNever, Share: 0.001, Burst: 1}, nil, gone.URL, second.URL)
		code, got, err := post(context.Background(), gw, resendStream)
		answeredOnce(code, got, err, second)
		Expect(s.resends.left).To(HaveEach(wholeResend))
		Expect(done()).NotTo(HaveKey("resendPhase"))
	})

	It("ends a begun stream with the explicit error and asks no other engine", func() {
		first := newStandIn("first", 5, func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(2 * resendSoon)
			panic(http.ErrAbortHandler)
		})
		second := newStandIn("second", 7, nil)
		gw := serve(after(resendSoon), nil, first.URL, second.URL)
		_, got, err := post(context.Background(), gw, resendStream)
		Expect(err).To(MatchError(io.ErrUnexpectedEOF))
		Expect(got).To(ContainSubstring("first"))
		Expect(got).To(ContainSubstring(cutShortUpstream))
		Expect(got).NotTo(ContainSubstring("[DONE]"))
		Expect(second.asked.Load()).To(BeZero())
		Eventually(func() int64 { n, _, _ := ledger(); return n }).Should(BeNumerically("==", 1))
	})

	It("does not ask another engine for a usage count that never came", func() {
		first := newStandIn("first", 5, func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\ndata: [DONE]\n\n")
			return false
		})
		second := newStandIn("second", 7, nil)
		gw := serve(after(resendSoon), nil, first.URL, second.URL)
		code, got, err := post(context.Background(), gw, resendStream)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusOK))
		Expect(got).To(HaveSuffix("data: [DONE]\n\n"))
		Eventually(func() int64 { n, _, _ := ledger(); return n }).Should(BeNumerically("==", 1))
		_, _, final := ledger()
		Expect(final).To(BeZero())
		Expect(second.asked.Load()).To(BeZero())
	})

	// The proxy refuses such an answer after it was given it, which is the one failure that follows an answer without a byte to the client.
	// Mutation that turns this red: let mayResend follow an attempt whose answer the proxy already had.
	It("asks no other engine after an answer the proxy itself refused", func() {
		first := newStandIn("first", 5, func(w http.ResponseWriter, _ *http.Request) bool {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: other\r\n\r\n")
				_ = conn.Close()
			}
			return false
		})
		second := newStandIn("second", 7, nil)
		gw := serve(after(resendSoon), nil, first.URL, second.URL)
		code, _, err := post(context.Background(), gw, resendStream)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusBadGateway))
		Expect(second.asked.Load()).To(BeZero())
	})

	// Mutation that turns this red: hold and judge any status as if it were an answer still to come.
	It("passes on a status the engine gave, although its body never comes", func() {
		first := newStandIn("first", 5, func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = http.NewResponseController(w).Flush()
			time.Sleep(resendSoon / 2)
			panic(http.ErrAbortHandler)
		})
		second := newStandIn("second", 7, nil)
		gw := serve(after(resendSoon), nil, first.URL, second.URL)
		code, _, _ := post(context.Background(), gw, resendStream)
		Expect(code).To(Equal(http.StatusServiceUnavailable))
		Expect(second.asked.Load()).To(BeZero())
	})

	// Mutation that turns this red: drop the context check of mayResend, which then spends the budget.
	It("asks no other engine for a client that left", func() {
		wake := make(chan struct{})
		defer close(wake)
		first := newStandIn("late", 5, frozen(wake, true))
		second := newStandIn("second", 7, nil)
		gw := serve(after(3*resendSoon), nil, first.URL, second.URL)
		// It leaves once the engine has its request, however long a busy machine takes to bring it there.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for first.asked.Load() == 0 && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
			cancel()
		}()
		_, _, err := post(ctx, gw, resendStream)
		Expect(err).To(MatchError(context.Canceled))
		Eventually(first.lost).Should(Receive())
		Expect(done()).NotTo(HaveKey("resendPhase"))
		Consistently(second.asked.Load, 3*resendSoon).Should(BeZero())
		Eventually(outstanding).Should(BeEmpty())
		Expect(s.resends.left).To(HaveEach(10*wholeResend), "a client that left must not cost the budget anything")
	})

	// Mutation that turns this red: fence the attempt off before the budget is asked.
	for _, header := range []bool{false, true} {
		It(fmt.Sprintf("leaves the first attempt alone when the budget is empty (header sent: %t)", header), func() {
			wake := make(chan struct{})
			var once sync.Once
			first := newStandIn("first", 5, func(w http.ResponseWriter, r *http.Request) bool {
				// The clock starts when the engine has the request, because one started before the request can run out first on a slow machine.
				once.Do(func() { time.AfterFunc(3*resendSoon, func() { close(wake) }) })
				return frozen(wake, header)(w, r)
			})
			second := newStandIn("second", 7, nil)
			gw := serve(ResendConfig{After: resendSoon, Share: 0.001, Burst: 1}, nil, first.URL, second.URL)
			s.resends.left[resendKey{testTenantNS, testModel, true}] = 0
			phase := phaseNoHeader
			if header {
				phase = phaseNoContent
			}
			before := resends(phase, resendNoBudget)
			code, got, err := post(context.Background(), gw, resendStream)
			answeredOnce(code, got, err, first)
			Expect(got).To(HaveSuffix("data: [DONE]\n\n"))
			Expect(strings.Count(got, "first")).To(Equal(5), "the byte read ahead must not be lost or doubled")
			Expect(second.asked.Load()).To(BeZero())
			Expect(resends(phase, resendNoBudget) - before).To(BeNumerically("==", 1))
		})
	}

	// Mutation that turns this red: do not hand the trailers over from the engine's response.
	It("keeps the trailers of an answer it held, without the ones only the gateway may write", func() {
		first := newStandIn("first", 5, func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Trailer", "X-Engine-Took, "+HeaderEndpointServed)
			_, _ = io.WriteString(w, "whole")
			w.Header().Set("X-Engine-Took", "5")
			w.Header().Set(HeaderEndpointServed, "a-lie")
			return false
		})
		second := newStandIn("second", 7, nil)
		gw := serve(after(resendSoon), nil, first.URL, second.URL)
		req, _ := http.NewRequest(http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(resendStream))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("whole"))
		Expect(resp.Trailer.Get("X-Engine-Took")).To(Equal("5"))
		Expect(resp.Trailer.Get(HeaderEndpointServed)).To(BeEmpty())
	})

	// Mutation that turns this red: arrange a resend for the last attempt too.
	It("sends a request again only once, and never to the engine that failed", func() {
		wake := make(chan struct{})
		defer close(wake)
		first := newStandIn("late", 5, frozen(wake, false))
		second := newStandIn("late", 7, frozen(wake, false))
		gw := serve(after(resendSoon), func(s *Server) { s.responseHeaderTimeout = 3 * resendSoon }, first.URL, second.URL)
		before := resends(phaseNoHeader, resendFailed)
		code, got, err := post(context.Background(), gw, resendStream)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusGatewayTimeout))
		Expect(strings.Count(got, "upstream_timeout")).To(Equal(1))
		Expect(first.asked.Load()).To(BeNumerically("==", 1))
		Expect(second.asked.Load()).To(BeNumerically("==", 1))
		Eventually(func() float64 { return resends(phaseNoHeader, resendFailed) - before }).Should(BeNumerically("==", 1))
		Expect(s.resends.left).To(HaveEach(9*wholeResend), "only the first attempt may ask the budget")
	})

	// Mutation that turns this red: turn resending on by default.
	It("leaves an unanswered request alone when it is off", func() {
		wake := make(chan struct{})
		defer close(wake)
		first := newStandIn("late", 5, frozen(wake, false))
		second := newStandIn("second", 7, nil)
		gw := serve(DefaultResendConfig(), func(s *Server) { s.responseHeaderTimeout = resendSoon }, first.URL, second.URL)
		code, _, err := post(context.Background(), gw, resendStream)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusGatewayTimeout))
		Expect(second.asked.Load()).To(BeZero())
	})

	// Mutation that turns this red: do not pin a charged request to its head.
	It("never sends a request again that admission charged to one backend", func() {
		wake := make(chan struct{})
		defer close(wake)
		first := newStandIn("late", 5, frozen(wake, false))
		second := newStandIn("second", 7, nil)
		gw := serve(after(50*time.Millisecond), func(s *Server) {
			s.SetAdmitter(AdmissionStaticCap, NewStaticCapAdmitter(1000, 1000, 1))
			s.responseHeaderTimeout = resendSoon
		}, first.URL, second.URL)
		code, _, err := post(context.Background(), gw, resendStream)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Equal(http.StatusGatewayTimeout))
		Expect(second.asked.Load()).To(BeZero())
	})

	// The first byte and the bound arrive together here, so each side wins some of the requests.
	// Mutation that turns this red: begin an answer although the attempt was fenced.
	It("gives every client one whole answer when the first engine answers right at the bound", func() {
		var n atomic.Int32
		first := newStandIn("late", 5, func(http.ResponseWriter, *http.Request) bool {
			time.Sleep(20*time.Millisecond + time.Duration(n.Add(1)%9-4)*500*time.Microsecond)
			return true
		})
		second := newStandIn("second", 7, nil)
		const clients = 95
		gw := serve(ResendConfig{After: 20 * time.Millisecond, Share: 1, Burst: clients}, nil, first.URL, second.URL)
		var wg sync.WaitGroup
		var byFirst, bySecond atomic.Int64
		var wrong sync.Map
		for i := range clients {
			wg.Go(func() {
				time.Sleep(time.Duration(i) * 2 * time.Millisecond)
				code, got, err := post(context.Background(), gw, resendStream)
				a, b := strings.Count(got, `"late"`), strings.Count(got, `"second"`)
				switch {
				case err == nil && code == http.StatusOK && a == 5 && b == 0:
					byFirst.Add(1)
				case err == nil && code == http.StatusOK && a == 0 && b == 7:
					bySecond.Add(1)
				default:
					wrong.Store(i, fmt.Sprint(code, err, a, b))
				}
			})
		}
		wg.Wait()
		wrong.Range(func(k, v any) bool { Fail(fmt.Sprint("client ", k, ": ", v)); return false })
		Eventually(func() int64 { n, _, _ := ledger(); return n }).Should(BeNumerically("==", clients))
		_, output, _ := ledger()
		Expect(output).To(Equal(5*byFirst.Load()+7*bySecond.Load()), "the ledger must count what the clients got")
		Eventually(outstanding).Should(BeEmpty())
		GinkgoWriter.Printf("answered by the first engine %d, by the second %d\n", byFirst.Load(), bySecond.Load())
	})

	attempt := func(rt roundTrip) (*firstAttempt, *resend) {
		re := &resend{after: resendNever, budgets: &resendBudgets{cfg: after(resendNever), left: map[resendKey]int{{}: 5 * wholeResend}}}
		return newFirstAttempt(rt, re), re
	}
	connected := func(r *http.Request) { httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{}) }

	// Mutations that turn this red: drop the check for a begun answer from silent, or the one for an ended context.
	It("lets a late bound do nothing to an answer that began or a client that left", func() {
		a, re := attempt(func(r *http.Request) (*http.Response, error) {
			connected(r)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("whole"))}, nil
		})
		resp, err := a.RoundTrip(httptest.NewRequest(http.MethodPost, "/", nil))
		Expect(err).NotTo(HaveOccurred())
		a.silent(context.Background())
		Expect(a.fenced).To(BeFalse())
		Expect(io.ReadAll(resp.Body)).To(Equal([]byte("whole")))

		a, _ = attempt(nil)
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		a.silent(gone)
		Expect(a.fenced).To(BeFalse())
		Expect(re.due).To(BeFalse())
	})

	// Mutations that turn these red: answer although the attempt was fenced in the same instant, or leave the dropped body open.
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		It(fmt.Sprintf("drops an answer that arrives after the fence, status %d", status), func() {
			var a *firstAttempt
			body := &closeCounter{Reader: strings.NewReader("late")}
			a, _ = attempt(func(r *http.Request) (*http.Response, error) {
				connected(r)
				a.silent(r.Context())
				return &http.Response{StatusCode: status, Body: body}, nil
			})
			resp, err := a.RoundTrip(httptest.NewRequest(http.MethodPost, "/", nil))
			Expect(resp).To(BeNil())
			var timeout net.Error
			Expect(errors.As(err, &timeout) && timeout.Timeout()).To(BeTrue(), "a fenced attempt reads as a timeout")
			Expect(body.closed).To(Equal(1))
			Expect(a.mayResend(context.Background(), err)).To(BeTrue())
		})
	}

	// Mutation that turns this red: let a refusal at the bound also stand for the connection that is lost later.
	It("asks the budget again when the connection of an attempt refused at the bound is lost", func() {
		var a *firstAttempt
		var re *resend
		a, re = attempt(func(r *http.Request) (*http.Response, error) {
			connected(r)
			re.budgets.left[re.key] = 0
			a.silent(r.Context())
			re.budgets.left[re.key] = wholeResend
			return nil, io.ErrUnexpectedEOF
		})
		_, err := a.RoundTrip(httptest.NewRequest(http.MethodPost, "/", nil))
		Expect(a.fenced).To(BeFalse(), "the control: the bound was refused")
		Expect(a.mayResend(context.Background(), err)).To(BeTrue())
		_, result := re.outcome(http.StatusOK, "")
		Expect(result).NotTo(Equal(resendNoBudget))
	})

	// Mutations that turn this red: resend after any failure to connect, or report a refusal that the ordinary fallback made moot.
	It("leaves a failure before the connection to the ordinary fallback", func() {
		broken := errors.New("a handshake nobody knows")
		a, re := attempt(func(*http.Request) (*http.Response, error) { return nil, broken })
		_, err := a.RoundTrip(httptest.NewRequest(http.MethodPost, "/", nil))
		Expect(a.mayResend(context.Background(), err)).To(BeFalse())
		re.budgets.left[re.key] = 0
		Expect(re.grant(phaseNotConnected)).To(BeFalse())
		phase, _ := re.outcome(http.StatusOK, "")
		Expect(phase).To(BeEmpty())
	})

	// Mutation that turns this red: fence a request off that has no second copy of its body.
	It("leaves a request alone whose body cannot be sent twice", func() {
		first := newStandIn("first", 5, func(http.ResponseWriter, *http.Request) bool { time.Sleep(3 * resendSoon); return true })
		second := newStandIn("second", 7, nil)
		a, errA := url.Parse(first.URL)
		b, errB := url.Parse(second.URL)
		Expect(errors.Join(errA, errB)).NotTo(HaveOccurred())
		_, re := attempt(nil)
		re.after = resendSoon
		rr := httptest.NewRecorder()
		tryBackendsObserved(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(resendStream)), []*url.URL{a, b}, newTransport(0), nil, nil, re)
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(rr.Body.String()).To(ContainSubstring("first"))
		Expect(second.asked.Load()).To(BeZero())
	})

	// Mutation that turns this red: drop the refusals of the gateway from mayResend.
	It("does not take the gateway's own refusal for a silent engine", func() {
		for _, refusal := range []error{&grantEndedError{errGoneSince}, enginetls.Required()} {
			a, _ := attempt(func(r *http.Request) (*http.Response, error) {
				connected(r)
				return nil, refusal
			})
			_, err := a.RoundTrip(httptest.NewRequest(http.MethodPost, "/", nil))
			Expect(errors.Is(err, refusal)).To(BeTrue())
			Expect(a.mayResend(context.Background(), err)).To(BeFalse())
			Expect(a.mayResend(context.Background(), io.ErrUnexpectedEOF)).To(BeTrue(), "the control: another error at the same point is resent")
		}
	})

	// Mutation that turns this red: let a request earn a whole resend, or let the budget grow past its burst.
	It("keeps resends to a share of the requests and one burst", func() {
		b := &resendBudgets{cfg: ResendConfig{After: time.Second, Share: 0.1, Burst: 3}, left: map[resendKey]int{}}
		k := resendKey{model: "m", stream: true}
		var sent int
		for range 1000 {
			b.earn(k)
			if b.spend(k) {
				sent++
			}
		}
		Expect(sent).To(And(BeNumerically("<=", 103), BeNumerically(">=", 100)))
		other := resendKey{model: "m"}
		b.earn(other)
		Expect(b.spend(other)).To(BeTrue(), "requests without a stream have a budget of their own")
	})

	It("refuses a budget that never allows or never stops a resend", func() {
		for _, c := range []ResendConfig{{After: -1, Share: 0.1, Burst: 1}, {Share: 0, Burst: 1}, {Share: 1.1, Burst: 1}, {Share: 0.1}} {
			Expect((&Server{}).ResendUnanswered(c)).NotTo(Succeed())
		}
	})
})

// roundTrip is a transport made of one function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// closeCounter is a body that counts how often it was closed.
type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }

// stuckConn takes the start of a request and then nothing more, as a peer whose window is full does.
type stuckConn struct {
	net.Conn
	written int
	once    sync.Once
	closed  chan struct{}
}

func (c *stuckConn) Write(b []byte) (int, error) {
	if c.written += len(b); c.written <= 8192 {
		return c.Conn.Write(b)
	}
	<-c.closed
	return 0, net.ErrClosed
}

func (c *stuckConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}
