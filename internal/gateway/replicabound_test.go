/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	replicaOtherTenant = "team-replica-other"
	replicaOtherKey    = "sk-replica-other"
)

var replicaBody = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`

// unreadBody fails the spec when the gateway reads a request it should have refused first.
type unreadBody struct{ read atomic.Bool }

func (b *unreadBody) Read([]byte) (int, error) { b.read.Store(true); return 0, io.EOF }
func (b *unreadBody) Close() error             { return nil }

// holdingUpstream answers each request only once release is closed, and counts the requests it holds.
type holdingUpstream struct {
	*httptest.Server
	release  chan struct{}
	arrived  atomic.Int64
	now, top atomic.Int64
	once     sync.Once
}

func newHoldingUpstream() *holdingUpstream {
	u := &holdingUpstream{release: make(chan struct{})}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := u.now.Add(1)
		defer u.now.Add(-1)
		for {
			top := u.top.Load()
			if n <= top || u.top.CompareAndSwap(top, n) {
				break
			}
		}
		u.arrived.Add(1)
		select {
		case <-u.release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	DeferCleanup(func() { u.open(); u.Close() })
	return u
}

func (u *holdingUpstream) open() { u.once.Do(func() { close(u.release) }) }

// newReplicaServer is a gateway over two tenants whose rate limits are out of the way.
func newReplicaServer(upstream string, limits ReplicaLimits) *Server {
	secret := &corev1.Secret{Name: testSecret, Namespace: testGatewayNS,
		Data: map[string][]byte{testKey: []byte(testTenant), replicaOtherKey: []byte(replicaOtherTenant)}}
	policy := func(name, tenant string) *platformv1.GPUQuotaPolicy {
		return &platformv1.GPUQuotaPolicy{Name: name, Spec: platformv1.GPUQuotaPolicySpec{Tenant: tenant, TargetNamespace: testTenantNS,
			RateLimit: &platformv1.GPUQuotaRateLimit{RequestsPerMinute: 60000000, Burst: 1000000}}}
	}
	s := newAdmissionServer(upstream, "", AdmissionOff, offAdmitter{})
	s.Client = newRouterClient(secret, policy("replica-p1", testTenant), policy("replica-p2", replicaOtherTenant),
		newInfD("llama", testTenantNS, testModel, 8080, time.Now()))
	Expect(s.SetReplicaLimits(limits)).To(Succeed())
	return s
}

func keyedRequest(key, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	return r
}

// serveHeld starts one request that the upstream will hold, and returns the recorder and a channel closed at its end.
func serveHeld(s *Server, key string) (*httptest.ResponseRecorder, chan struct{}) {
	rr, done := httptest.NewRecorder(), make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(done)
		s.Handler().ServeHTTP(rr, keyedRequest(key, replicaBody))
	}()
	return rr, done
}

func heldNow(s *Server) func() int {
	return func() int { n, _ := s.replica.held(); return n }
}

var _ = Describe("the bound on the requests one replica holds", func() {
	// Mutation that turns this red: let enter admit a request above the bound.
	It("refuses above the bound with 503, a retry hint and the gateway's error body, and reads no body", func() {
		up := newHoldingUpstream()
		s := newReplicaServer(up.URL, ReplicaLimits{Requests: 1})
		first, firstDone := serveHeld(s, testKey)
		Eventually(up.arrived.Load, 2*time.Second).Should(BeEquivalentTo(1))
		Expect(heldNow(s)()).To(Equal(1))

		refusedBefore := testutil.ToFloat64(replicaRefusals.WithLabelValues(codeReplicaFull))
		body := &unreadBody{}
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
		r.Header.Set("Authorization", "Bearer "+testKey)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, r)
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable))
		expectJSONError(rr, codeReplicaFull)
		Expect(rr.Header().Get("Retry-After")).To(MatchRegexp(`^[1-9][0-9]*$`), "a refusal a client can retry must say when")
		Expect(body.read.Load()).To(BeFalse(), "the body of a refused request was read")
		Expect(testutil.ToFloat64(replicaRefusals.WithLabelValues(codeReplicaFull)) - refusedBefore).To(BeEquivalentTo(1))
		Expect(up.arrived.Load()).To(BeEquivalentTo(1), "the refused request reached the engine")

		up.open()
		Eventually(firstDone, 2*time.Second).Should(BeClosed())
		Expect(first.Code).To(Equal(http.StatusOK))
		Expect(heldNow(s)()).To(BeZero())
		// The slot the first request gave back serves the next one.
		rr = httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, keyedRequest(testKey, replicaBody))
		Expect(rr.Code).To(Equal(http.StatusOK))
	})

	// The ramp reads the count on a replica with no bound, so it is kept whether or not anything is refused.
	// Mutation that turns this red: count only when a bound is set.
	It("counts what it holds in the gauges with no bound set", func() {
		up := newHoldingUpstream()
		s := newReplicaServer(up.URL, ReplicaLimits{})
		before := testutil.ToFloat64(replicaRequests)
		_, done := serveHeld(s, testKey)
		Eventually(up.arrived.Load, 2*time.Second).Should(BeEquivalentTo(1))
		Expect(testutil.ToFloat64(replicaRequests) - before).To(BeEquivalentTo(1))
		Expect(testutil.ToFloat64(replicaRequestsPeak)).To(BeNumerically(">=", 1))
		Expect(testutil.ToFloat64(replicaRequestsLimit)).To(BeZero())
		up.open()
		Eventually(done, 2*time.Second).Should(BeClosed())
		Expect(testutil.ToFloat64(replicaRequests) - before).To(BeZero())
	})

	// A recorder hands the handler a whole body, so only a real connection can leave one half sent.
	// Mutation that turns this red: take the slot after the body is read, or leave the route unwrapped.
	It("counts a request whose body is still being uploaded", func() {
		up := newHoldingUpstream()
		s := newReplicaServer(up.URL, ReplicaLimits{Requests: 1})
		srv := httptest.NewServer(s.Handler())
		defer srv.Close()

		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = conn.Close() }()
		_, err = fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\n"+
			"Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", testKey, len(replicaBody), replicaBody[:10])
		Expect(err).NotTo(HaveOccurred())
		Eventually(heldNow(s), 2*time.Second).Should(Equal(1), "a slow upload was not counted as held")
		Expect(up.arrived.Load()).To(BeZero())

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, keyedRequest(testKey, replicaBody))
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable), "a slow upload did not take a slot")

		// The rest of the body arrives, the request is served and its slot comes back.
		_, err = io.WriteString(conn, replicaBody[10:])
		Expect(err).NotTo(HaveOccurred())
		Eventually(up.arrived.Load, 2*time.Second).Should(BeEquivalentTo(1))
		up.open()
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Eventually(heldNow(s), 2*time.Second).Should(BeZero())
	})

	Describe("gives the slot back on every way out", func() {
		// Mutation that turns each of these red: never call leave.
		It("when the client goes away mid-stream", func() {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			DeferCleanup(up.Close)
			s := newReplicaServer(up.URL, ReplicaLimits{Requests: 1})
			srv := httptest.NewServer(s.Handler())
			defer srv.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+testKey)
			resp, err := http.DefaultTransport.RoundTrip(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			Expect(heldNow(s)()).To(Equal(1))
			cancel()
			Eventually(heldNow(s), 2*time.Second).Should(BeZero(), "a client that left kept its slot")
		})

		It("when the stream ends", func() {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\ndata: [DONE]\n\n"))
			}))
			DeferCleanup(up.Close)
			s := newReplicaServer(up.URL, ReplicaLimits{Requests: 1})
			body := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, keyedRequest(testKey, body))
			Expect(rr.Body.String()).To(HaveSuffix("data: [DONE]\n\n"))
			n, peak := s.replica.held()
			Expect(n).To(BeZero())
			Expect(peak).To(Equal(1), "the stream was never counted, so its release proves nothing")
		})

		It("when the engine fails", func() {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				c, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = c.Close()
				}
			}))
			DeferCleanup(up.Close)
			s := newReplicaServer(up.URL, ReplicaLimits{Requests: 1})
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, keyedRequest(testKey, replicaBody))
			Expect(rr.Code).To(Equal(http.StatusBadGateway))
			n, peak := s.replica.held()
			Expect(n).To(BeZero())
			Expect(peak).To(Equal(1))
		})

		It("when the request is refused before it has a tenant", func() {
			s := newReplicaServer("", ReplicaLimits{Requests: 1})
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, keyedRequest("sk-nobody", replicaBody))
			Expect(rr.Code).To(Equal(http.StatusUnauthorized))
			n, peak := s.replica.held()
			Expect(n).To(BeZero())
			Expect(peak).To(Equal(1))
		})

		// Mutation that turns this red: call leave after the handler returns and not in a defer.
		It("when the handler panics", func() {
			s := newReplicaServer("", ReplicaLimits{Requests: 1})
			srv := httptest.NewServer(s.bounded(func(http.ResponseWriter, *http.Request) {
				// The one panic the server does not log, so the spec's output stays readable.
				panic(http.ErrAbortHandler)
			}))
			defer srv.Close()
			resp, err := http.Post(srv.URL, "application/json", strings.NewReader(replicaBody))
			if err == nil {
				_ = resp.Body.Close()
			}
			Expect(err).To(HaveOccurred(), "the handler did not panic")
			Eventually(heldNow(s), 2*time.Second).Should(BeZero(), "a handler that panicked kept its slot")
			_, peak := s.replica.held()
			Expect(peak).To(Equal(1))
		})
	})

	// The kubelet restarts a Pod whose probe fails, so a full replica that refused its probe would be restarted for being busy.
	// Mutation that turns this red: wrap the whole mux and not the completions route.
	It("never refuses the probe or the metrics while it is full", func() {
		up := newHoldingUpstream()
		s := newReplicaServer(up.URL, ReplicaLimits{Requests: 1})
		_, done := serveHeld(s, testKey)
		Eventually(up.arrived.Load, 2*time.Second).Should(BeEquivalentTo(1))
		for _, c := range []struct {
			h    http.Handler
			path string
		}{{s.Handler(), "/readyz"}, {s.MetricsHandler(), "/readyz"}, {s.MetricsHandler(), "/metrics"}} {
			rr := httptest.NewRecorder()
			c.h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, c.path, nil))
			Expect(rr.Code).To(Equal(http.StatusOK), "%s was refused by a full replica", c.path)
		}
		rr := httptest.NewRecorder()
		s.MetricsHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		Expect(rr.Body.String()).To(ContainSubstring("gpuaas_gateway_replica_requests "))
		Expect(rr.Body.String()).To(ContainSubstring("go_memstats_heap_inuse_bytes "), "the ramp reads the heap from this page")
		Expect(rr.Body.String()).To(ContainSubstring("process_resident_memory_bytes "), "the ramp reads resident memory from this page")
		up.open()
		Eventually(done, 2*time.Second).Should(BeClosed())
	})

	Describe("a tenant's share", func() {
		// Mutation that turns this red: let enterTenant admit a tenant above its share.
		It("stops one tenant filling the replica and leaves the rest for the others", func() {
			up := newHoldingUpstream()
			s := newReplicaServer(up.URL, ReplicaLimits{Requests: 3, TenantRequests: 1})
			_, firstDone := serveHeld(s, testKey)
			Eventually(up.arrived.Load, 2*time.Second).Should(BeEquivalentTo(1))

			refusedBefore := testutil.ToFloat64(replicaRefusals.WithLabelValues(codeReplicaTenantFull))
			rr := httptest.NewRecorder()
			s.Handler().ServeHTTP(rr, keyedRequest(testKey, replicaBody))
			Expect(rr.Code).To(Equal(http.StatusServiceUnavailable))
			expectJSONError(rr, codeReplicaTenantFull)
			Expect(rr.Header().Get("Retry-After")).NotTo(BeEmpty())
			Expect(testutil.ToFloat64(replicaRefusals.WithLabelValues(codeReplicaTenantFull)) - refusedBefore).To(BeEquivalentTo(1))
			Expect(heldNow(s)()).To(Equal(1), "the refused request kept the replica's slot")

			_, otherDone := serveHeld(s, replicaOtherKey)
			Eventually(up.arrived.Load, 2*time.Second).Should(BeEquivalentTo(2), "another tenant was refused by the first one's share")
			up.open()
			Eventually(firstDone, 2*time.Second).Should(BeClosed())
			Eventually(otherDone, 2*time.Second).Should(BeClosed())
		})

		// Mutation that turns this red: never call leaveTenant.
		It("comes back when the tenant's request ends", func() {
			up := newHoldingUpstream()
			up.open()
			s := newReplicaServer(up.URL, ReplicaLimits{Requests: 3, TenantRequests: 1})
			for range 3 {
				rr := httptest.NewRecorder()
				s.Handler().ServeHTTP(rr, keyedRequest(testKey, replicaBody))
				Expect(rr.Code).To(Equal(http.StatusOK), "a finished request kept its tenant's share")
			}
			Expect(s.replica.tenants).To(BeEmpty(), "a tenant with nothing held keeps an entry for ever")
		})
	})

	// Run with -race: the count is touched by every request's goroutine.
	// Mutation that turns this red: check the count and raise it in two steps with the lock released between them.
	It("never holds more than the bound under concurrent requests", func() {
		const bound, workers, each = 4, 32, 40
		up := newHoldingUpstream()
		up.open()
		s := newReplicaServer(up.URL, ReplicaLimits{Requests: bound})
		var served, refused, other atomic.Int64
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				defer GinkgoRecover()
				for range each {
					rr := httptest.NewRecorder()
					s.Handler().ServeHTTP(rr, keyedRequest(testKey, replicaBody))
					switch rr.Code {
					case http.StatusOK:
						served.Add(1)
					case http.StatusServiceUnavailable:
						refused.Add(1)
					default:
						other.Add(1)
					}
				}
			})
		}
		wg.Wait()
		n, peak := s.replica.held()
		Expect(n).To(BeZero())
		Expect(peak).To(BeNumerically("<=", bound))
		Expect(up.top.Load()).To(BeNumerically("<=", bound), "the engine saw more requests at once than the bound allows")
		Expect(other.Load()).To(BeZero())
		Expect(served.Load()).To(BeNumerically(">", 0))
		Expect(served.Load() + refused.Load()).To(BeEquivalentTo(workers * each))
	})

	// Mutation that turns each row red: drop that row's check from Validate.
	DescribeTable("refuses limits that cannot be meant",
		func(l ReplicaLimits, want string) {
			err := l.Validate()
			if want == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring(want)))
			Expect((&Server{}).SetReplicaLimits(l)).NotTo(Succeed())
		},
		Entry("no bound", ReplicaLimits{}, ""),
		Entry("a bound alone", ReplicaLimits{Requests: 8}, ""),
		Entry("a share inside the bound", ReplicaLimits{Requests: 8, TenantRequests: 8}, ""),
		Entry("a negative bound", ReplicaLimits{Requests: -1}, "below zero"),
		Entry("a negative share", ReplicaLimits{Requests: 8, TenantRequests: -1}, "below zero"),
		Entry("a share with no bound", ReplicaLimits{TenantRequests: 4}, "needs"),
		Entry("a share above the bound", ReplicaLimits{Requests: 4, TenantRequests: 5}, "cannot exceed"),
	)
})
