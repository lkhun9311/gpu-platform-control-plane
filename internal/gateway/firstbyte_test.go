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
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// time_to_first_byte_seconds differs from request_duration_seconds in two ways a spec has to pin, because
// both are latencies in seconds over the same population and getting them confused would look plausible.
//
// The first is WHEN: requestDuration is observed after ServeHTTP returns, this one the moment a byte reaches
// the client.
// The second is WHETHER: a request that produced no byte has no first-byte latency at all, and filing the
// elapsed time anyway would enter every cancelled request as a slow success.

// firstByteSamples reads the histogram's observation count for one label pair.
//
// testutil.ToFloat64 cannot do this -- it refuses anything but a single-value metric -- and CollectAndCount
// returns the number of SERIES, which is 1 both before and after an observation.
// The sample count is the only reading that answers "was an observation made", so the child is written out
// and read back directly.
func firstByteSamples(tenant, model string) uint64 {
	m := &dto.Metric{}
	o, err := timeToFirstByte.GetMetricWithLabelValues(tenant, model)
	if err != nil {
		return 0
	}
	if err := o.(prometheus.Metric).Write(m); err != nil {
		return 0
	}
	return m.GetHistogram().GetSampleCount()
}

// failingWriter refuses every body write, as a connection the client already closed does.
type failingWriter struct{ http.ResponseWriter }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("connection closed") }

// failingFlusher reports every flush as failed, as a connection the client already closed does.
type failingFlusher struct{ http.ResponseWriter }

func (failingFlusher) FlushError() error { return errors.New("connection closed") }

var _ = Describe("time_to_first_byte_seconds", func() {
	It("is observed when a backend answers", func() {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()

		s := newProxyServer(upstream.URL, 60)
		before := firstByteSamples(testTenant, testModel)

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`"}`))

		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(firstByteSamples(testTenant, testModel)).To(Equal(before+1),
			"a response the client received has a first-byte latency")
	})

	It("is not observed when the request never reached a backend", func() {
		// Refused at step 2, so nothing was ever written to the client.
		// This pins the guard in server.go: an observation here would be an elapsed time that is not a
		// first-byte latency, filed as if it were.
		s := newProxyServer("", 60)
		before := firstByteSamples("", "")

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))

		Expect(rr.Code).To(Equal(http.StatusUnauthorized))
		Expect(firstByteSamples("", "")).To(Equal(before))
	})

	It("is observed when the gateway writes the error itself", func() {
		// Start and immediately close, so the dial is refused -- the convention proxy_test.go:337 uses.
		//
		// This is the spec that corrected the design.
		// The guard in server.go was written believing a failed request had no first byte; a probe showed
		// the 502 envelope proxy.go's ErrorHandler writes IS one, and the same holds for a header timeout
		// and an already-cancelled context.
		// So the series covers errors, deliberately: one that counted only successes would improve as the
		// backend got worse.
		up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		addr := up.URL
		up.Close()

		s := newProxyServer(addr, 600)
		before := firstByteSamples(testTenant, testModel)

		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`"}`))

		Expect(rr.Code).To(Equal(http.StatusBadGateway))
		Expect(firstByteSamples(testTenant, testModel)).To(Equal(before+1),
			"the error envelope reached the client, so its latency is a real first-byte latency")
	})

	It("stamps the first write and not a later one", func() {
		// markFirstByte guards on the zero value rather than on answered. answered is set by BOTH paths, so a
		// guard on it would let a second write move a timestamp that already meant something -- and for a
		// streaming response the second write is the one that carries tokens, arriving arbitrarily later.
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.WriteHeader(http.StatusOK)
		_, _ = rec.Write([]byte("the first chunk"))
		rec.Flush()
		stamped := rec.firstByteAt
		Expect(stamped.IsZero()).To(BeFalse())

		_, _ = rec.Write([]byte("a later chunk"))
		rec.Flush()
		Expect(rec.firstByteAt).To(Equal(stamped),
			"a second write must not move a timestamp that already means something")
	})

	It("does not stamp a status line that was only buffered", func() {
		// net/http sends nothing on WriteHeader, so a stamp there reported a byte the client had not been sent (issue #709).
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.WriteHeader(http.StatusOK)
		Expect(rec.firstByteAt.IsZero()).To(BeTrue())
	})

	It("stamps an informational status, which net/http sends at once", func() {
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.WriteHeader(http.StatusEarlyHints)
		Expect(rec.firstByteAt.IsZero()).To(BeFalse(), "a 103 reached the client before the final status did")
	})

	It("stamps the flush that puts a status line on the wire", func() {
		// ReverseProxy flushes right after WriteHeader on a stream, before any token exists, and that flush is what the client receives first.
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.WriteHeader(http.StatusOK)
		rec.Flush()
		Expect(rec.firstByteAt.IsZero()).To(BeFalse())
	})

	It("does not stamp a write that failed", func() {
		rec := &statusRecorder{ResponseWriter: failingWriter{httptest.NewRecorder()}, code: http.StatusOK}

		_, _ = rec.Write([]byte("lost"))
		Expect(rec.firstByteAt.IsZero()).To(BeTrue(), "a write that returned an error is not a byte the client got")
		rec.settleFirstByte(time.Now())
		Expect(rec.firstByteAt.IsZero()).To(BeTrue(), "settling must not stamp what the connection refused")
	})

	It("stamps a header-only answer when the proxy stage settles it", func() {
		// net/http sends such a response when the handler returns, so without the settle it would have no first byte at all.
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.WriteHeader(http.StatusNoContent)
		rec.settleFirstByte(time.Now())
		Expect(rec.firstByteAt.IsZero()).To(BeFalse())
	})

	It("stamps a flushed body write that never called WriteHeader", func() {
		// A handler may write a body without a status line, which implicitly means 200.
		// That byte reached the client exactly as a header would have, so it has to stamp too.
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		_, _ = rec.Write([]byte("body first"))
		rec.Flush()
		Expect(rec.firstByteAt.IsZero()).To(BeFalse())
	})

	It("does not stamp a body write net/http may only have buffered", func() {
		// A small Write fills net/http's buffer and sends nothing; the flush after it does (review of 5188d8d).
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		_, _ = rec.Write([]byte("buffered"))
		Expect(rec.firstByteAt.IsZero()).To(BeTrue())
	})

	It("does not stamp a flush that failed", func() {
		// http.Flusher has no error, so a flush to a client that has gone looked like a byte it received.
		rec := &statusRecorder{ResponseWriter: failingFlusher{httptest.NewRecorder()}, code: http.StatusOK}

		rec.WriteHeader(http.StatusOK)
		rec.Flush()
		Expect(rec.firstByteAt.IsZero()).To(BeTrue())
		rec.settleFirstByte(time.Now())
		Expect(rec.firstByteAt.IsZero()).To(BeTrue(), "settling must not stamp what the connection refused")
	})

	It("records the implicit 200 a bare flush sends", func() {
		// net/http answers a flush before any WriteHeader or Write with an implicit 200, so the client got a status line (review of #739, item 4).
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}

		rec.Flush()
		Expect(rec.answered).To(BeTrue(), "the implicit 200 reached the client but the recorder still says nothing did")
		Expect(rec.firstByteAt.IsZero()).To(BeFalse())
	})

	It("does not stamp first content after a flush that failed", func() {
		// The stamp is the request record's first content, and a failed flush delivered none (review of #739, item 6).
		rec := &statusRecorder{ResponseWriter: failingFlusher{httptest.NewRecorder()}, code: http.StatusOK,
			stream: newStreamTiming(time.Now(), "failed-flush-tenant", "failed-flush-model")}

		rec.Header().Set("Content-Type", "text/event-stream")
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.Write([]byte(`data: {"choices":[{"delta":{"content":"Hi"}}]}` + "\n\n"))
		rec.Flush()
		at, _ := rec.stream.firstContent(time.Now())
		Expect(at.IsZero()).To(BeTrue(), "a failed flush was reported to the request record as delivered content")
	})

	It("leaves the stamp zero when nothing was written", func() {
		rec := &statusRecorder{ResponseWriter: httptest.NewRecorder(), code: http.StatusOK}
		Expect(rec.firstByteAt.IsZero()).To(BeTrue(),
			"the zero value is what tells the caller there is no first-byte latency to report")
	})
})
