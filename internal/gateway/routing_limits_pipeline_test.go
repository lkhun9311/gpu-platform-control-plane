package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// These specs pin, through the whole pipeline, two limitations of the prefix index that routing_limits_test.go pins
// at the router: a refused request is recorded as if it had been computed.
var _ = Describe("prefix affinity after a refusal (limitation)", func() {
	limitServer := func(admitter Admitter, refs func() []*BackendRef) *Server {
		s := newAdmissionServer("", tierPremium, AdmissionOff, admitter)
		Expect(s.SetRoutingConfig(RoutingConfig{ChunkChars: 8, CapacityChunks: 100, MaxBackends: 4, MaxChunks: 64,
			StepBudgetTokens: 512})).To(Succeed())
		s.refsOverride = func(string) []*BackendRef { return refs() }
		return s
	}
	limitBody := func(prompt string) string {
		return `{"model":"` + testModel + `","messages":[{"role":"user","content":"` + prompt + `"}]}`
	}

	// A backend that answers 429 or 503 has answered, so the request does not fall back, and the prefix it was routed
	// by is already recorded there.
	// Every later request with that prefix then matches the refusing backend, so PrefixAffinity sends all of a
	// prefix's traffic into the refusal where round robin sends half.
	// Mutation that turns this red: forget a prefix on the backend that refused it.
	for _, code := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for _, policy := range []string{platformv1.RoutingPolicyPrefixAffinity, platformv1.RoutingPolicyRoundRobin} {
			It(fmt.Sprintf("under %s sends a prefix's requests to a backend answering %d", policy, code), func() {
				var refusedHits, servedHits atomic.Int64
				refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					refusedHits.Add(1)
					w.WriteHeader(code)
				}))
				DeferCleanup(refusing.Close)
				serving := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					servedHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}))
				DeferCleanup(serving.Close)
				ru, err := url.Parse(refusing.URL)
				Expect(err).NotTo(HaveOccurred())
				su, err := url.Parse(serving.URL)
				Expect(err).NotTo(HaveOccurred())
				// The refusing backend is first, so the first, unmatched request's rotation lands on it.
				s := limitServer(offAdmitter{}, func() []*BackendRef {
					return []*BackendRef{
						{Namespace: testTenantNS, Name: "refusing", URL: ru, Model: testModel, Routing: policy},
						{Namespace: testTenantNS, Name: "serving", URL: su, Model: testModel, Routing: policy},
					}
				})
				const n = 6
				failed := 0
				for i := range n {
					rr := httptest.NewRecorder()
					s.Handler().ServeHTTP(rr, authedRequest(limitBody(strings.Repeat("s", 80)+fmt.Sprint(i))))
					if rr.Code != http.StatusOK {
						failed++
					}
				}
				GinkgoWriter.Printf("%s with one backend answering %d: %d of %d failed (refusing %d, serving %d)\n",
					policy, code, failed, n, refusedHits.Load(), servedHits.Load())
				want := n / 2
				if policy == platformv1.RoutingPolicyPrefixAffinity {
					want = n
				}
				Expect(failed).To(Equal(want))
				Expect(refusedHits.Load()).To(Equal(int64(want)))
			})
		}
	}

	// The gateway's own admission refusal comes after routing, so a request no backend ever saw is recorded too.
	// Mutation that turns this red: route after admission, or record only what was forwarded.
	It("records the prefix of a request admission refused", func() {
		u, err := url.Parse("http://unreached.invalid")
		Expect(err).NotTo(HaveOccurred())
		s := limitServer(refuseAll{}, func() []*BackendRef {
			return []*BackendRef{
				{Namespace: testTenantNS, Name: "a", URL: u, Model: testModel, Routing: platformv1.RoutingPolicyPrefixAffinity},
				{Namespace: testTenantNS, Name: "b", URL: u, Model: testModel, Routing: platformv1.RoutingPolicyPrefixAffinity},
			}
		})
		prompt := strings.Repeat("s", 80)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(limitBody(prompt)))
		Expect(rr.Code).To(Equal(http.StatusTooManyRequests))
		chain := prefixChain(testTenant, testModel, "user\x00"+prompt+"\x00", 8, 64)
		r := s.routerFor()
		r.mu.Lock()
		defer r.mu.Unlock()
		Expect(r.index.matched(rr.Header().Get(HeaderRoutingBackend), chain)).To(Equal(len(chain)))
	})
})
