package gateway

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

var _ = Describe("the shared store and PendingPrefill", func() {
	// PendingPrefill routes by an index one process keeps, as PrefixAffinity does.
	// Mutation that turns this red: drop PendingPrefill from singleGatewayFeature.
	It("refuses PendingPrefill with 503 under the shared store", func() {
		var reached atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
		DeferCleanup(up.Close)
		u, err := url.Parse(up.URL)
		Expect(err).NotTo(HaveOccurred())
		ref := func(name string) *BackendRef {
			return &BackendRef{Namespace: testTenantNS, Name: name, URL: u, Model: testModel, Routing: platformv1.RoutingPolicyPendingPrefill}
		}
		s := newAdmissionServer("", tierPremium, AdmissionOff, offAdmitter{})
		s.useSharedLimiter(stubLimiter{allow: true})
		s.refsOverride = func(string) []*BackendRef { return []*BackendRef{ref("a"), ref("b")} }
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`","messages":[{"role":"user","content":"hi"}]}`))
		Expect(rr.Code).To(Equal(http.StatusServiceUnavailable))
		expectJSONError(rr, "single_gateway_required")
		Expect(reached.Load()).To(BeZero())
	})
})
