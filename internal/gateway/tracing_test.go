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
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// Issue #717: one request through the gateway leaves one trace, whose shape is what an operator reads to find the slow step.
// The spec names every span and its parent, so removing a child span or hanging it under the wrong parent fails here.
var _ = Describe("gateway tracing", func() {
	It("records one request as a root span with one child per step, and carries the trace to the engine", func() {
		var mu sync.Mutex
		var engineTraceparent string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			engineTraceparent = r.Header.Get("Traceparent")
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer upstream.Close()

		spans := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
		s := newProxyServer(upstream.URL, 6000)
		s.TracerProvider = tp
		// Trusted, so the root joins the caller's trace; an untrusted caller's request is a new root (tracing_boundary_test.go).
		s.TrustClientTraceContext = true

		// The caller's own trace, so the spec also proves the root span joins it rather than starting a new one.
		const callerTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
		const callerSpan = "00f067aa0ba902b7"
		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("Traceparent", "00-"+callerTrace+"-"+callerSpan+"-01")
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		Expect(rr.Code).To(Equal(http.StatusOK))

		ended := spans.Ended()
		byName := map[string]sdktrace.ReadOnlySpan{}
		for _, sp := range ended {
			Expect(byName).NotTo(HaveKey(sp.Name()), "each step is one span per request")
			byName[sp.Name()] = sp
		}
		root, ok := byName[spanRequest]
		Expect(ok).To(BeTrue(), "the request has a root span")
		Expect(root.SpanKind()).To(Equal(trace.SpanKindServer))
		Expect(root.SpanContext().TraceID().String()).To(Equal(callerTrace))
		Expect(root.Parent().SpanID().String()).To(Equal(callerSpan), "the root joins the caller's trace")

		var children []string
		for _, sp := range ended {
			if sp.Name() == spanRequest {
				continue
			}
			Expect(sp.SpanContext().TraceID()).To(Equal(root.SpanContext().TraceID()))
			Expect(sp.Parent().SpanID()).To(Equal(root.SpanContext().SpanID()),
				"%s must be a child of the request span", sp.Name())
			children = append(children, sp.Name())
		}
		sort.Strings(children)
		Expect(children).To(Equal([]string{
			"gateway.admission", "gateway.auth", "gateway.backend_lookup", "gateway.body", "gateway.policy",
			"gateway.rate_limit", "gateway.routing", spanUpstream,
		}))

		Expect(attrs(byName["gateway.rate_limit"])).To(HaveKeyWithValue(attribute.Key("ratelimit.store"), "memory"))
		Expect(attrs(byName["gateway.rate_limit"])).To(HaveKeyWithValue(attribute.Key("ratelimit.allowed"), "true"))
		Expect(attrs(root)).To(HaveKeyWithValue(attribute.Key("http.response.status_code"), "200"))
		Expect(attrs(root)).To(HaveKeyWithValue(attribute.Key("gateway.tenant"), testTenant))
		Expect(byName[spanUpstream].SpanKind()).To(Equal(trace.SpanKindClient))

		// W3C propagation: the engine sees the gateway's upstream span as its parent, in the caller's trace.
		mu.Lock()
		defer mu.Unlock()
		up := byName[spanUpstream].SpanContext()
		Expect(engineTraceparent).To(Equal("00-" + callerTrace + "-" + up.SpanID().String() + "-01"))
	})

	It("passes a trusted caller's traceparent through untouched when tracing is off", func() {
		var got string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Get("Traceparent")
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		s := newProxyServer(upstream.URL, 6000)
		s.TracerProvider = noop.NewTracerProvider()
		s.TrustClientTraceContext = true

		const tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("Traceparent", tp)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		Expect(rr.Code).To(Equal(http.StatusOK))
		Expect(got).To(Equal(tp), "with export off the engine still joins the caller's trace")
	})
})

// attrs flattens a span's attributes to strings for matching.
func attrs(sp sdktrace.ReadOnlySpan) map[attribute.Key]string {
	out := map[attribute.Key]string{}
	for _, kv := range sp.Attributes() {
		out[kv.Key] = kv.Value.String()
	}
	return out
}
