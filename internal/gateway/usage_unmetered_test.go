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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// A cost of 0 USD with a price source reads on an invoice as a priced request, which is billed in full.
// A response the gateway could not meter must stay unknown or estimated, and so outside the priced count.
// Mutation that turns the first table red: ask the price table for a cost whatever the record's accuracy.
var _ = Describe("the cost of a response whose token counts the engine did not send", func() {
	const stream = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`
	const whole = `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}]}`
	const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"

	// record serves one request of a priced model from an upstream that answers with body, and returns its stored row.
	record := func(request, contentType, body string) (usage.LedgerRow, usage.InvoiceTotals) {
		GinkgoHelper()
		store, err := usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 64, nil, nil)
		DeferCleanup(func() { rec.Close(); _ = store.Close() })
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write([]byte(body))
		}))
		DeferCleanup(up.Close)
		s := newAdmissionServer(up.URL, tierStandard, AdmissionOff, nil)
		s.RecordUsage(&UsageLedger{Store: store, Recorder: rec,
			Prices: usage.Prices{testModel: {InputUSDPerMillion: 1, OutputUSDPerMillion: 2, Source: "test"}}})
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(request))
		Expect(rr.Code).To(Equal(http.StatusOK))
		var in usage.Ledgers
		Eventually(func() int {
			in, err = usage.ReadStore(context.Background(), store, nil)
			Expect(err).NotTo(HaveOccurred())
			return len(in.Rows)
		}).Should(Equal(1))
		inv, err := usage.BuildInvoice(in, testTenant, time.Unix(0, 0), time.Now().Add(time.Hour))
		Expect(err).NotTo(HaveOccurred())
		return in.Rows[0], inv.Totals
	}

	DescribeTable("is unknown and never a priced 0",
		func(request, contentType, body, accuracy string) {
			row, totals := record(request, contentType, body)
			Expect(row.Accuracy).To(Equal(accuracy))
			Expect(row.CostUSD).To(BeNil(), "the record carries a cost the engine never gave the counts for")
			Expect(row.PriceSource).To(BeEmpty())
			Expect(totals.Requests).To(BeNumerically("==", 1))
			Expect(totals.PricedRequests).To(BeNumerically("==", 0), "the invoice counts the request as priced")
			Expect(totals.EstimatedRequests + totals.UnknownRequests).To(BeNumerically("==", 1))
		},
		Entry("a whole body with no usage object", whole, "application/json",
			`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`, usage.AccuracyUnknown),
		Entry("a whole body whose usage is null", whole, "application/json",
			`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":null}`, usage.AccuracyUnknown),
		Entry("a whole body whose usage is empty", whole, "application/json",
			`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{}}`, usage.AccuracyUnknown),
		Entry("a whole body whose usage has one count", whole, "application/json",
			`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5}}`, usage.AccuracyUnknown),
		Entry("a whole body whose counts are null", whole, "application/json",
			`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":null,"completion_tokens":null}}`, usage.AccuracyUnknown),
		Entry("a stream that ends with no usage chunk", stream, "text/event-stream",
			frame+frame+"data: [DONE]\n\n", usage.AccuracyEstimated),
		Entry("a stream whose every chunk says usage null", stream, "text/event-stream",
			"data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":null}\n\ndata: [DONE]\n\n", usage.AccuracyEstimated),
		Entry("a stream with no content and no usage", stream, "text/event-stream",
			"data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: [DONE]\n\n", usage.AccuracyUnknown),
	)

	// The control: the same model with the engine's counts is priced, so the table above is not passing on a price table nothing reads.
	It("is priced when the engine sends both counts", func() {
		row, totals := record(whole, "application/json",
			`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000000,"completion_tokens":1000000}}`)
		Expect(row.Accuracy).To(Equal(usage.AccuracyEngineFinal))
		Expect(row.CostUSD).NotTo(BeNil())
		Expect(*row.CostUSD).To(BeNumerically("==", 3))
		Expect(row.PriceSource).To(Equal("test"))
		Expect(totals.PricedRequests).To(BeNumerically("==", 1))
	})
})

// The retention loop deletes what an invoice is built from, and nothing called it.
var _ = Describe("the usage ledger's retention loop", func() {
	var store *usage.Store
	BeforeEach(func() {
		var err error
		store, err = usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = store.Close() })
	})
	appendAt := func(id string, age time.Duration) {
		GinkgoHelper()
		at := time.Now().Add(-age)
		_, err := store.Append([]usage.Record{{EntryID: id, Tenant: "t", Model: "m", Status: 200, Outcome: usage.OutcomeCompleted,
			Accuracy: usage.AccuracyEngineFinal, InputTokens: 1, OutputTokens: 1, StartedAt: at, EndedAt: at}})
		Expect(err).NotTo(HaveOccurred())
	}
	left := func() []string {
		GinkgoHelper()
		in, err := usage.ReadStore(context.Background(), store, nil)
		Expect(err).NotTo(HaveOccurred())
		ids := []string{}
		for _, r := range in.Rows {
			ids = append(ids, r.EntryID)
		}
		return ids
	}
	// keep runs the loop until the spec ends and fails the spec if the loop does not return when cancelled.
	keep := func(retention, interval time.Duration) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			(&UsageLedger{Store: store}).KeepFor(ctx, retention, interval)
		}()
		DeferCleanup(func() {
			cancel()
			Eventually(done).Should(BeClosed(), "KeepFor did not return when its context ended")
		})
	}

	// Two records are inside the retention, because Prune always keeps the newest row and one alone would hide a cutoff in the future.
	// Mutations that turn this red: a cutoff of now plus the retention, or no pass before the first tick.
	It("deletes at once what is older than the retention and nothing newer", func() {
		appendAt("old-1", 3*time.Hour)
		appendAt("old-2", 2*time.Hour)
		appendAt("new-1", 30*time.Minute)
		appendAt("new-2", time.Minute)
		// The first tick is an hour away, so only the pass at the start can have deleted anything.
		keep(time.Hour, time.Hour)
		Eventually(left).Should(Equal([]string{"new-1", "new-2"}))
		Consistently(left, "200ms", "20ms").Should(Equal([]string{"new-1", "new-2"}))
	})

	// Mutation that turns this red: return after the first pass.
	It("deletes again on every interval", func() {
		appendAt("old-first", 3*time.Hour)
		appendAt("new-1", time.Minute)
		keep(time.Hour, 20*time.Millisecond)
		// The first pass is over once its record is gone, so only a later pass can delete what is written next.
		Eventually(left).Should(Equal([]string{"new-1"}))
		appendAt("old-late", 2*time.Hour)
		appendAt("new-2", time.Second)
		Eventually(left).Should(Equal([]string{"new-1", "new-2"}))
	})

	It("keeps every record while all are inside the retention", func() {
		for i := range 3 {
			appendAt(fmt.Sprintf("new-%d", i), time.Duration(i+1)*time.Minute)
		}
		keep(time.Hour, 20*time.Millisecond)
		Consistently(left, "200ms", "20ms").Should(HaveLen(3))
	})
})
