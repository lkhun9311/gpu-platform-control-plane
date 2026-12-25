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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// streamOutcomeCounts reads the outcome series from the registry by the name a scrape sees, for one model label.
// It goes through the registry rather than the Go variable so a renamed metric fails here as it would fail the alert rules.
func streamOutcomeCounts(model string) map[string]float64 {
	families, err := metrics.Registry.Gather()
	Expect(err).NotTo(HaveOccurred())
	got := map[string]float64{}
	for _, f := range families {
		if f.GetName() != "gpuaas_gateway_stream_outcomes_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["model"] == model {
				got[labels["outcome"]] += m.GetCounter().GetValue()
			}
		}
	}
	return got
}

// The handler runs behind a real server, because ReverseProxy reports a cut only there (cutshort_pipeline_test.go).
var _ = Describe("what became of a streaming request", func() {
	const (
		content = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"
		role    = "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"
		done    = "data: [DONE]\n\n"
		failure = "data: {\"error\": {\"message\":\"engine core died\",\"code\":500}}\n\n"
	)
	streaming := `{"model":"` + testModel + `","messages":[{"role":"user","content":"hi"}],"stream":true}`

	start := func(s *Server) string {
		gw := httptest.NewServer(s.Handler())
		DeferCleanup(gw.Close)
		return gw.URL
	}
	upstream := func(h http.HandlerFunc) string {
		up := httptest.NewServer(h)
		DeferCleanup(up.Close)
		return up.URL
	}
	send := func(ctx context.Context, url, body string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testKey)
		return http.DefaultClient.Do(req)
	}
	// diff is what one request added, without the outcomes it did not move.
	diff := func(before, after map[string]float64) map[string]float64 {
		d := map[string]float64{}
		for k, v := range after {
			if v != before[k] {
				d[k] = v - before[k]
			}
		}
		return d
	}
	// expectOne waits for the handler to unwind and requires exactly one outcome to have moved, by one.
	expectOne := func(model string, before map[string]float64, want string) {
		GinkgoHelper()
		Eventually(func() map[string]float64 { return diff(before, streamOutcomeCounts(model)) }).
			Should(Equal(map[string]float64{want: 1}))
		Consistently(func() map[string]float64 { return diff(before, streamOutcomeCounts(model)) }, "50ms").
			Should(Equal(map[string]float64{want: 1}), "a request must be counted once")
	}
	// sse answers an event stream made of sent, then ends it cleanly or by aborting the connection.
	sse := func(sent string, abort bool) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(sent))
			w.(http.Flusher).Flush()
			if abort {
				panic(http.ErrAbortHandler)
			}
		}
	}
	// sseStatus answers an event stream under a status that is not a success.
	sseStatus := func(code int, sent string, abort bool) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(code)
			_, _ = w.Write([]byte(sent))
			w.(http.Flusher).Flush()
			if abort {
				panic(http.ErrAbortHandler)
			}
		}
	}
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}

	DescribeTable("a request the client waited out",
		func(h http.HandlerFunc, want string) {
			url := start(newAdmissionServer(upstream(h), tierStandard, AdmissionOff, nil))
			before := streamOutcomeCounts(testModel)
			resp, err := send(context.Background(), url, streaming)
			Expect(err).NotTo(HaveOccurred())
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			expectOne(testModel, before, want)
		},
		Entry("a stream that reached [DONE]", sse(role+content+done, false), "complete"),
		// All three of these carry status 200, which is why no series by status can tell them apart.
		Entry("a stream cut after its first token", sse(role+content, true), "cut_after_content"),
		Entry("a stream cut before any token", sse(role, true), "cut_before_content"),
		Entry("a stream that ends cleanly without [DONE]", sse(content, false), "cut_after_content"),
		// The answer had ended at the event layer, so the client lost nothing.
		Entry("a connection cut after [DONE]", sse(content+done, true), "complete"),
		// An engine reports its own failure as an event and then ends the stream properly.
		Entry("an error event followed by [DONE]", sse(content+failure+done, false), "engine_error"),
		Entry("an answer that quotes an error object", sse(
			"data: {\"choices\":[{\"delta\":{\"content\":\"\\\"error\\\": {\"}}]}\n\n"+done, false), "complete"),
		Entry("a null error member", sse("data: {\"error\":null,\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"+done, false), "complete"),
		Entry("an engine's 500", status(http.StatusInternalServerError), "failed"),
		// The gateway already authenticated the caller and resolved the model, so these are the platform's own miswiring.
		Entry("an engine that refuses the gateway", status(http.StatusUnauthorized), "failed"),
		Entry("an engine that does not serve the model", status(http.StatusNotFound), "failed"),
		Entry("an engine that refuses the request's shape", status(http.StatusBadRequest), "caller_error"),
		Entry("an engine that is full", status(http.StatusTooManyRequests), "refused"),
		// The gateway cannot tell a whole answer from a truncated one here, and saying complete would be a guess.
		// [DONE] ends an answer only under a success status; under any other the status already said what happened.
		Entry("a 500 event stream that ends in [DONE]", sseStatus(http.StatusInternalServerError, failure+done, false), "failed"),
		Entry("a 300 event stream that ends in [DONE]", sseStatus(http.StatusMultipleChoices, content+done, false), "failed"),
		Entry("a 400 event stream that ends in [DONE]", sseStatus(http.StatusBadRequest, failure+done, false), "caller_error"),
		Entry("a 429 event stream that ends in [DONE]", sseStatus(http.StatusTooManyRequests, failure+done, false), "refused"),
		// The client already has the refusal, so losing the rest of its body loses no stream.
		Entry("a 429 whose body is cut", sseStatus(http.StatusTooManyRequests, failure, true), "refused"),
		Entry("a 400 whose body is cut", sseStatus(http.StatusBadRequest, failure, true), "caller_error"),
		Entry("a 500 whose body is cut", sseStatus(http.StatusInternalServerError, failure, true), "failed"),
		Entry("a compressed stream whose bytes happen to spell [DONE]", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write([]byte(done))
		}, "unknown"),
		Entry("a compressed stream", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Encoding", "br")
			_, _ = w.Write([]byte("opaque"))
		}, "unknown"),
		// Encodings may come on more than one header line, and any one of them makes the bytes unreadable here.
		Entry("a stream compressed by its second encoding header", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header()["Content-Encoding"] = []string{"identity", "gzip"}
			_, _ = w.Write([]byte("\x1f\x8b\x08\x00"))
		}, "unknown"),
		Entry("a 200 that is not an event stream", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"x"}}]}`))
		}, "unknown"),
	)

	It("counts an engine nobody can reach as failed", func() {
		gone := httptest.NewServer(http.NotFoundHandler())
		gone.Close()
		before := streamOutcomeCounts(testModel)
		resp, err := send(context.Background(), start(newAdmissionServer(gone.URL, tierStandard, AdmissionOff, nil)), streaming)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		expectOne(testModel, before, "failed")
	})

	// leave sends a request and goes away after wait, once the headers have arrived if there are any.
	leave := func(h http.HandlerFunc, wait time.Duration) map[string]float64 {
		url := start(newAdmissionServer(upstream(h), tierStandard, AdmissionOff, nil))
		before := streamOutcomeCounts(testModel)
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		defer cancel()
		resp, err := send(ctx, url, streaming)
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		return before
	}
	hang := func(sent string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// Read to its end, because net/http notices a closed connection only once the body has been consumed.
			_, _ = io.Copy(io.Discard, r.Body)
			if sent != "" {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(sent))
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		}
	}

	It("keeps a client that left mid-answer apart from a cut", func() {
		expectOne(testModel, leave(hang(content), 200*time.Millisecond), "client_left")
	})
	It("keeps a client that left early, before any answer, apart from a failure", func() {
		expectOne(testModel, leave(hang(""), 200*time.Millisecond), "client_left")
	})
	// These are the slowest requests there are, and the first-content histogram never sees them.
	It("names a client that gave up after the first-content objective had passed", func() {
		expectOne(testModel, leave(hang(role), 1700*time.Millisecond), "client_left_late")
	})
	It("does not call a client late once content had reached it", func() {
		expectOne(testModel, leave(hang(content), 1700*time.Millisecond), "client_left")
	})

	// The gateway cannot read a compressed stream, so it has not seen that nothing arrived and must not claim it.
	It("does not call a client late when the gateway could not read what it got", func() {
		expectOne(testModel, leave(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			hang("\x1f\x8b\x08")(w, r)
		}, 1700*time.Millisecond), "client_left")
	})

	// The client leaves while the gateway is writing to it, after the platform had already ended the stream.
	// The write is held until then, so the order is fixed and not raced for.
	DescribeTable("a client that leaves after the platform ended its stream",
		func(holdAt string, configure func(*Server) func(), abort bool) {
			stopped, read := make(chan struct{}), make(chan struct{})
			s := newAdmissionServer(upstream(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(content))
				w.(http.Flusher).Flush()
				// Not sent sooner, or both frames can arrive in one read and the held write would hold the content too.
				<-read
				if abort {
					close(stopped)
					panic(http.ErrAbortHandler)
				}
				_, _ = w.Write([]byte(": stall\n\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				close(stopped)
			}), tierStandard, AdmissionOff, nil)
			endStream := configure(s)
			ctx, leaveNow := context.WithCancel(context.Background())
			defer leaveNow()
			inner := s.Handler()
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				inner.ServeHTTP(&heldWriter{ResponseWriter: w, at: holdAt, hold: func() {
					endStream()
					<-stopped
					leaveNow()
					<-r.Context().Done()
				}}, r)
			}))
			DeferCleanup(gw.Close)
			before := streamOutcomeCounts(testModel)
			resp, err := send(ctx, gw.URL, streaming)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.ReadFull(resp.Body, make([]byte, len(content)))
			Expect(err).NotTo(HaveOccurred())
			close(read)
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			expectOne(testModel, before, "cut_after_content")
		},
		Entry("the engine died, and the client left during the closing event", cutShortUpstream,
			func(*Server) func() { return func() {} }, true),
		Entry("the idle bound fired while the client was not reading", "stall", func(s *Server) func() {
			s.bodyIdleTimeout = 500 * time.Millisecond
			return func() {}
		}, false),
		Entry("the in-flight lease was lost while the client was not reading", "stall", func(s *Server) func() {
			lease := &lostLease{lost: make(chan struct{})}
			s.inflight, s.inflightLimits = leaseOnce{l: lease}, InflightLimits{Default: 5}
			return func() { close(lease.lost) }
		}, false),
	)

	It("counts the gateway's own refusal, which reaches no backend", func() {
		s := newAdmissionServer(upstream(sse(content+done, false)), tierStandard, AdmissionStaticCap, refuseAll{})
		before := streamOutcomeCounts(testModel)
		resp, err := send(context.Background(), start(s), streaming)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusTooManyRequests))
		expectOne(testModel, before, "refused")
	})

	It("keeps a model nobody serves under the sentinel, not the requested name", func() {
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		before := streamOutcomeCounts(unresolvedModelLabel)
		resp, err := send(context.Background(), start(s), `{"model":"no-such-model","messages":[],"stream":true}`)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusNotFound))
		expectOne(unresolvedModelLabel, before, "caller_error")
		Expect(streamOutcomeCounts("no-such-model")).To(BeEmpty())
	})

	It("leaves a request that did not ask for a stream out", func() {
		url := start(newAdmissionServer(upstream(status(http.StatusInternalServerError)), tierStandard, AdmissionOff, nil))
		before := streamOutcomeCounts(testModel)
		resp, err := send(context.Background(), url, `{"model":"`+testModel+`","messages":[]}`)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Consistently(func() map[string]float64 { return diff(before, streamOutcomeCounts(testModel)) }, "100ms").Should(BeEmpty())
	})

	// Prometheus cannot see the increment that creates a series, so a model's first failure would otherwise be lost.
	It("exposes every outcome at zero while a model's first stream is still running", func() {
		const fresh = "first-stream-model"
		release := make(chan struct{})
		up := upstream(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(content))
			w.(http.Flusher).Flush()
			<-release
			_, _ = w.Write([]byte(done))
		})
		u, err := url.Parse(up)
		Expect(err).NotTo(HaveOccurred())
		s := newAdmissionServer("", tierStandard, AdmissionOff, nil)
		s.backendOverride = func(string) *url.URL { return u }
		resp, err := send(context.Background(), start(s), `{"model":"`+fresh+`","messages":[],"stream":true}`)
		Expect(err).NotTo(HaveOccurred())
		running := streamOutcomeCounts(fresh)
		close(release)
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		Expect(running).To(Equal(map[string]float64{
			"complete": 0, "cut_after_content": 0, "cut_before_content": 0, "engine_error": 0, "failed": 0,
			"refused": 0, "caller_error": 0, "client_left": 0, "client_left_late": 0, "unknown": 0,
		}))
	})
})

// heldWriter runs hold before the first write that carries at, and fails that write as a connection does whose client has gone.
type heldWriter struct {
	http.ResponseWriter
	at   string
	hold func()
}

func (h *heldWriter) Write(b []byte) (int, error) {
	if h.hold != nil && strings.Contains(string(b), h.at) {
		h.hold()
		h.hold = nil
		return 0, io.ErrClosedPipe
	}
	return h.ResponseWriter.Write(b)
}

func (h *heldWriter) FlushError() error { return http.NewResponseController(h.ResponseWriter).Flush() }

func (h *heldWriter) Flush() { _ = h.FlushError() }

func (h *heldWriter) Unwrap() http.ResponseWriter { return h.ResponseWriter }
