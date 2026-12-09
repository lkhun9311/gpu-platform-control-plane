package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Each way a request can end must reach the release, and the unit tests cannot show that: they call firstContent and
// done themselves.
// These specs run the gateway in front of engines that stop at the moment that matters and read the router there.
var _ = Describe("PendingPrefill's charge through the whole pipeline", func() {
	const policy = platformv1.RoutingPolicyPendingPrefill
	// The prompt is 80 characters, so with its role and separators 86, which is 10 chunks of 8: 20 estimated tokens.
	const charge = 20
	body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"` + strings.Repeat("p", 80) + `"}],"stream":true}`
	content := []byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")

	refTo := func(raw, name string) *BackendRef {
		u, err := url.Parse(raw)
		Expect(err).NotTo(HaveOccurred())
		return &BackendRef{Namespace: testTenantNS, Name: name, URL: u, Model: testModel, Routing: policy}
	}
	serverOn := func(refs ...*BackendRef) *Server {
		s := newAdmissionServer("", tierPremium, AdmissionOff, offAdmitter{})
		Expect(s.SetRoutingConfig(RoutingConfig{ChunkChars: 8, CapacityChunks: 100, MaxBackends: 4, MaxChunks: 64,
			StepBudgetTokens: 512})).To(Succeed())
		s.refsOverride = func(string) []*BackendRef { return refs }
		return s
	}
	// state reads the pending prefill and outstanding count on a backend under the router's lock.
	state := func(s *Server, name string) [2]int {
		r := s.routerFor()
		r.mu.Lock()
		defer r.mu.Unlock()
		return [2]int{r.pending[testTenantNS+"/"+name], r.outstanding[testTenantNS+"/"+name]}
	}
	// staged serves an event stream in steps: headers, then reached is closed and it waits for toContent, writes one
	// content event, and waits for toEnd before finishing.
	// A spec that fails before releasing it must not hang in srv.Close, which waits for the handler, so the handler
	// also returns once the spec is cleaned up.
	staged := func(reached, toContent, toEnd chan struct{}) *httptest.Server {
		stop := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			close(reached)
			select {
			case <-toContent:
			case <-r.Context().Done():
				return
			case <-stop:
				return
			}
			_, _ = w.Write(content)
			w.(http.Flusher).Flush()
			select {
			case <-toEnd:
			case <-r.Context().Done():
			case <-stop:
			}
		}))
		DeferCleanup(srv.Close)
		// Registered after srv.Close, so it runs first.
		DeferCleanup(func() { close(stop) })
		return srv
	}
	// gatewayFor serves s, and on cleanup cuts its connections first, so a request a failed spec left in flight is
	// cancelled rather than waited for.
	gatewayFor := func(s *Server) *httptest.Server {
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() {
			gw.CloseClientConnections()
			gw.Close()
		})
		return gw
	}
	send := func(ctx context.Context, gw *httptest.Server) chan error {
		out := make(chan error, 1)
		go func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+testKey)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, err = resp.Body.Read(make([]byte, 1<<16))
				for err == nil {
					_, err = resp.Body.Read(make([]byte, 1<<16))
				}
				_ = resp.Body.Close()
			}
			out <- err
		}()
		return out
	}

	// Mutation that turns this red: leave rec.stream.onFirst unset, or release the charge again in done.
	It("releases the charge at first content while the request is still outstanding, and nothing more at the end", func() {
		reached, toContent, toEnd := make(chan struct{}), make(chan struct{}), make(chan struct{})
		up := staged(reached, toContent, toEnd)
		s := serverOn(refTo(up.URL, "a"), refTo(up.URL, "b"))
		gw := gatewayFor(s)
		finished := send(context.Background(), gw)
		Eventually(reached).Should(BeClosed())
		Expect(state(s, "a")).To(Equal([2]int{charge, 1}))
		close(toContent)
		Eventually(func() [2]int { return state(s, "a") }).Should(Equal([2]int{0, 1}))
		close(toEnd)
		Eventually(finished).Should(Receive())
		Eventually(func() [2]int { return state(s, "a") }).Should(Equal([2]int{0, 0}))
		Consistently(func() [2]int { return state(s, "a") }).Should(Equal([2]int{0, 0}))
	})

	// Mutation that turns this red: skip the pending release in done.
	It("releases the charge of a request its client cancels before first content", func() {
		reached := make(chan struct{})
		never := make(chan struct{})
		up := staged(reached, never, never)
		s := serverOn(refTo(up.URL, "a"), refTo(up.URL, "b"))
		gw := gatewayFor(s)
		ctx, cancel := context.WithCancel(context.Background())
		finished := send(ctx, gw)
		Eventually(reached).Should(BeClosed())
		Expect(state(s, "a")).To(Equal([2]int{charge, 1}))
		cancel()
		Eventually(finished).Should(Receive())
		Eventually(func() [2]int { return state(s, "a") }).Should(Equal([2]int{0, 0}))
	})

	// Mutation that turns this red: skip the pending release in done.
	It("releases the charge of a request its upstream answers with an error", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
		}))
		DeferCleanup(up.Close)
		s := serverOn(refTo(up.URL, "a"))
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(body))
		Expect(rr.Code).To(Equal(http.StatusInternalServerError))
		Expect(rr.Header().Get(HeaderRoutingPending)).To(Equal("0/0/20"))
		Expect(state(s, "a")).To(Equal([2]int{0, 0}))
	})

	// Mutation that turns this red: drop the pending transfer in move.
	It("moves the charge with a request that falls back, and releases it there", func() {
		dead := httptest.NewServer(http.NotFoundHandler())
		deadURL := dead.URL
		dead.Close()
		reached, toContent, toEnd := make(chan struct{}), make(chan struct{}), make(chan struct{})
		live := staged(reached, toContent, toEnd)
		s := serverOn(refTo(deadURL, "a"), refTo(live.URL, "b"))
		gw := gatewayFor(s)
		finished := send(context.Background(), gw)
		Eventually(reached).Should(BeClosed())
		Expect([][2]int{state(s, "a"), state(s, "b")}).To(Equal([][2]int{{0, 0}, {charge, 1}}), "while b held the prefill")
		close(toContent)
		Eventually(func() [2]int { return state(s, "b") }).Should(Equal([2]int{0, 1}))
		close(toEnd)
		Eventually(finished).Should(Receive())
		Eventually(func() [][2]int { return [][2]int{state(s, "a"), state(s, "b")} }).Should(Equal([][2]int{{0, 0}, {0, 0}}))
	})

	// Mutation that turns this red: skip the pending release in done.
	It("releases the charge of a stream that ends without content", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: [DONE]\n\n"))
		}))
		DeferCleanup(up.Close)
		s := serverOn(refTo(up.URL, "a"), refTo(up.URL, "b"))
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(body))
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(state(s, "a")).To(Equal([2]int{0, 0}))
	})
})
