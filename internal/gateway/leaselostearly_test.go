package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// A request ended by its lost in-flight lease before any answer began is the gateway's own refusal.
// It is answered and counted as one, and not as a model server that could not be reached.
var _ = Describe("a request whose in-flight lease is lost before its response begins", func() {
	// Mutation that turns this red: cancel the attempt without saying that the lease is why.
	It("is answered 503 inflight_lease_lost and counts no upstream error", func() {
		lease := &lostLease{lost: make(chan struct{})}
		reached := make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			// The body is read first, because the server only notices a closed connection once it has been.
			_, _ = io.Copy(io.Discard, r.Body)
			close(reached)
			<-r.Context().Done()
		}))
		DeferCleanup(up.Close)
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, nil)
		s.inflight, s.inflightLimits = leaseOnce{l: lease}, InflightLimits{Default: 5}
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)

		errorsBefore := testutil.ToFloat64(upstreamErrors.WithLabelValues(testTenant, testModel))
		refusedBefore := testutil.ToFloat64(requests.WithLabelValues(testTenant, testModel, "503"))
		go func() {
			<-reached
			close(lease.lost)
		}()
		req, err := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"`+testModel+`","messages":[{"role":"user","content":"hi"}]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		raw, err := io.ReadAll(resp.Body)
		Expect(resp.Body.Close()).To(Succeed())
		Expect(err).NotTo(HaveOccurred())

		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(resp.Header.Get("Retry-After")).To(Equal("1"))
		var body errorBody
		Expect(json.Unmarshal(raw, &body)).To(Succeed())
		Expect(body.Error.Code).To(Equal(cutShortLease))
		Expect(testutil.ToFloat64(upstreamErrors.WithLabelValues(testTenant, testModel))-errorsBefore).To(BeZero(),
			"a lease the gateway lost was counted as an upstream error")
		Expect(testutil.ToFloat64(requests.WithLabelValues(testTenant, testModel, "503")) - refusedBefore).To(Equal(1.0))
		Eventually(lease.released.Load).Should(Equal(int32(1)))
	})
})
