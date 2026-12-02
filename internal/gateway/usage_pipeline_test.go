package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// These run the handler behind a real httptest.Server, as the cut-short specs do, because only a real server lets a
// stream end in ReverseProxy's abort panic.
var _ = Describe("the usage ledger", func() {
	const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
	const prompt = 21
	streamBody := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`

	// vllmLike answers like vLLM: n content events, then a usage chunk only when the request asked for one.
	vllmLike := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				StreamOptions struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			_ = json.Unmarshal(raw, &req)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Repeat(frame, n)))
			if req.StreamOptions.IncludeUsage {
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", prompt, n)
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}
	}

	var store *usage.Store
	// serve puts a gateway keeping a usage ledger in front of the given backends, tried in order.
	serve := func(configure func(*Server), backends ...string) string {
		var err error
		store, err = usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 64, nil, nil)
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.backendsOverride = func(string) []*url.URL {
			urls := make([]*url.URL, 0, len(backends))
			for _, b := range backends {
				u, err := url.Parse(b)
				Expect(err).NotTo(HaveOccurred())
				urls = append(urls, u)
			}
			return urls
		}
		s.RecordUsage(&UsageLedger{Store: store, Recorder: rec})
		if configure != nil {
			configure(s)
		}
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(func() { gw.Close(); rec.Close(); _ = store.Close() })
		return gw.URL
	}
	backend := func(h http.HandlerFunc) string {
		up := httptest.NewServer(h)
		DeferCleanup(up.Close)
		return up.URL
	}
	send := func(gw, body, rid string) *http.Response {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, gw+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		if rid != "" {
			req.Header.Set("X-Request-Id", rid)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp
	}
	// rows waits until the ledger holds want requests and returns its rows, summed across hours.
	rows := func(want int64) usage.HourlyRow {
		var sum usage.HourlyRow
		Eventually(func() int64 {
			got, err := store.Hourly(time.Unix(0, 0), time.Now().Add(time.Hour))
			Expect(err).NotTo(HaveOccurred())
			sum = usage.HourlyRow{}
			for _, r := range got {
				sum.Tenant, sum.Model = r.Tenant, r.Model
				sum.Requests += r.Requests
				sum.Completed += r.Completed
				sum.CutShort += r.CutShort
				sum.Refused += r.Refused
				sum.Failed += r.Failed
				sum.WithoutEngineUsage += r.WithoutEngineUsage
				sum.InputTokens += r.InputTokens
				sum.OutputTokens += r.OutputTokens
			}
			return sum.Requests
		}).Should(Equal(want))
		// Nothing more arrives afterwards: a second record for the same request would land within this window.
		Consistently(func() int64 {
			got, _ := store.Hourly(time.Unix(0, 0), time.Now().Add(time.Hour))
			var n int64
			for _, r := range got {
				n += r.Requests
			}
			return n
		}, 200*time.Millisecond).Should(Equal(want))
		return sum
	}

	// Mutation that turns this red: skip requestUsage, so the engine is never asked for its usage chunk and the record
	// is counted rather than the engine's.
	It("records a completed stream with the engine's own counts, having asked the engine for them", func() {
		gw := serve(nil, backend(vllmLike(37)))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Tenant).To(Equal(testTenant))
		Expect(got.Model).To(Equal(testModel))
		Expect(got.Completed).To(BeNumerically("==", 1))
		Expect(got.InputTokens).To(BeNumerically("==", prompt))
		Expect(got.OutputTokens).To(BeNumerically("==", 37))
		Expect(got.WithoutEngineUsage).To(BeNumerically("==", 0))
	})

	// A caller that said include_usage false is not overridden; the gateway counts what it forwarded instead.
	It("leaves a caller's include_usage false alone and counts the events", func() {
		gw := serve(nil, backend(vllmLike(9)))
		body := strings.Replace(streamBody, `"stream":true`, `"stream":true,"stream_options":{"include_usage":false}`, 1)
		send(gw, body, "")
		got := rows(1)
		Expect(got.OutputTokens).To(BeNumerically("==", 9))
		Expect(got.InputTokens).To(BeNumerically("==", 0))
		Expect(got.WithoutEngineUsage).To(BeNumerically("==", 1))
	})

	// Mutation that turns this red: meter nothing on a stream without a usage chunk, so a cut stream bills zero.
	It("records a stream cut short with the tokens that reached the client and its real outcome", func() {
		gw := serve(nil, backend(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Repeat(frame, 6)))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}))
		send(gw, streamBody, "")
		got := rows(1)
		Expect(got.CutShort).To(BeNumerically("==", 1))
		Expect(got.Completed).To(BeNumerically("==", 0))
		Expect(got.OutputTokens).To(BeNumerically("==", 6))
	})

	// Mutation that turns this red: finish the usage trace only on the proxy path, so a refusal leaves no record.
	It("records a refused request with its status and no tokens", func() {
		var hits atomic.Int64
		gw := serve(func(s *Server) { s.admitter = refuseAll{} }, backend(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			vllmLike(5)(w, r)
		}))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusTooManyRequests))
		got := rows(1)
		Expect(got.Refused).To(BeNumerically("==", 1))
		Expect(got.InputTokens + got.OutputTokens).To(BeNumerically("==", 0))
		Expect(hits.Load()).To(BeNumerically("==", 0))
	})

	// The gateway retries a backend it could not reach, and the request is one record carrying the answer the client
	// got, not one per attempt.
	It("records a request the gateway retried on a second backend once", func() {
		dead := httptest.NewServer(http.NotFoundHandler())
		deadURL := dead.URL
		dead.Close()
		gw := serve(nil, deadURL, backend(vllmLike(12)))
		Expect(send(gw, streamBody, "").StatusCode).To(Equal(http.StatusOK))
		got := rows(1)
		Expect(got.Completed).To(BeNumerically("==", 1))
		Expect(got.OutputTokens).To(BeNumerically("==", 12))
		Expect(got.InputTokens).To(BeNumerically("==", prompt))
	})

	// A client that retries with the same X-Request-Id was served twice, so it is recorded twice; keying the ledger on
	// the caller's id would let a client be served for free by reusing one.
	// Mutation that turns this red: take the entry id from the caller's X-Request-Id.
	It("records a client's retry under the same request id as the second serving it was", func() {
		gw := serve(nil, backend(vllmLike(4)))
		send(gw, streamBody, "same-id")
		send(gw, streamBody, "same-id")
		got := rows(2)
		Expect(got.OutputTokens).To(BeNumerically("==", 8))
	})

	It("serves the hourly aggregate and the tenant's total at /usage", func() {
		gw := serve(nil, backend(vllmLike(3)))
		send(gw, streamBody, "")
		rows(1)
		s := &Server{usage: &UsageLedger{Store: store, Recorder: usage.NewRecorder(store, 1, nil, nil),
			Prices: usage.Prices{testModel: {OutputUSDPerMillion: 2, Source: "test"}}}}
		rr := httptest.NewRecorder()
		s.MetricsHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage", nil))
		Expect(rr.Code).To(Equal(http.StatusOK))
		var rep usage.Report
		Expect(json.Unmarshal(rr.Body.Bytes(), &rep)).To(Succeed())
		Expect(rep.Tenants).To(HaveLen(1))
		Expect(rep.Tenants[0].OutputTokens).To(BeNumerically("==", 3))
		Expect(rep.Tenants[0].CostUSD).To(BeNumerically("~", 3*2/1e6, 1e-12))
	})
})
