package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// Until a model name has matched a deployment it is text from the request body, so it is never a label value.
var _ = Describe("a request refused before its model is resolved", func() {
	// Mutation that turns this red: count the refusal under the requested model name.
	It("is counted under the one unresolved label when its arrival cannot be recorded", func() {
		s := newAdmissionServer("http://127.0.0.1:1", tierStandard, AdmissionOff, nil)
		rec, err := OpenRequestRecorder(filepath.Join(GinkgoT().TempDir(), "requests.jsonl"))
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.f.Close()).To(Succeed())
		s.RecordRequests(rec)
		h := s.Handler()

		const names = 100
		unresolved := requests.WithLabelValues(testTenant, unresolvedModelLabel, "503")
		before, series := testutil.ToFloat64(unresolved), testutil.CollectAndCount(requests)
		for i := range names {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, authedRequest(fmt.Sprintf(`{"model":"label-probe-%d","messages":[]}`, i)))
			Expect(rr.Code).To(Equal(http.StatusServiceUnavailable))
		}
		Expect(testutil.ToFloat64(unresolved) - before).To(Equal(float64(names)))
		Expect(testutil.CollectAndCount(requests)-series).To(BeNumerically("<=", 1), "the refusals made a series per model name")
		// A whole scrape carries none of the names, under any metric.
		rr := httptest.NewRecorder()
		s.MetricsHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(rr.Body.String()).NotTo(ContainSubstring("label-probe-"))
	})
})
