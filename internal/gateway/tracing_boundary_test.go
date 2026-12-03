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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The caller's trace context every spec below sends, sampled.
const (
	callerTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	callerSpanID  = "00f067aa0ba902b7"
	callerParent  = "00-" + callerTraceID + "-" + callerSpanID + "-01"
)

// tracedProxy is a proxy server whose spans go to a recorder, with the given sampler when one is set.
func tracedProxy(upstream string, sampler sdktrace.Sampler) (*Server, *tracetest.SpanRecorder) {
	spans := tracetest.NewSpanRecorder()
	opts := []sdktrace.TracerProviderOption{sdktrace.WithSpanProcessor(spans)}
	if sampler != nil {
		opts = append(opts, sdktrace.WithSampler(sampler))
	}
	s := newProxyServer(upstream, 6000)
	s.TracerProvider = sdktrace.NewTracerProvider(opts...)
	return s, spans
}

// spanNamed is the one ended span with this name, or nil.
func spanNamed(spans *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	for _, sp := range spans.Ended() {
		if sp.Name() == name {
			return sp
		}
	}
	return nil
}

// engineHeaders is an upstream that keeps the trace headers the engine received.
func engineHeaders() (*httptest.Server, func() http.Header) {
	var mu sync.Mutex
	got := http.Header{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	return up, func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

// Review of #741: a client's trace headers are input from outside the trust boundary, read before authentication.
var _ = Describe("gateway tracing at the trust boundary", func() {
	It("starts a new root for an external caller and links the caller's span", func() {
		up, seen := engineHeaders()
		defer up.Close()
		s, spans := tracedProxy(up.URL, nil)

		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("Traceparent", callerParent)
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, req)
		Expect(rr.Code).To(Equal(http.StatusOK))

		root := spanNamed(spans, spanRequest)
		Expect(root).NotTo(BeNil())
		Expect(root.Parent().IsValid()).To(BeFalse(), "an unauthenticated caller chose the gateway's parent span")
		Expect(root.SpanContext().TraceID().String()).NotTo(Equal(callerTraceID))
		Expect(root.Links()).To(HaveLen(1), "the caller's trace is kept as a link, so the two can still be joined")
		Expect(root.Links()[0].SpanContext.SpanID().String()).To(Equal(callerSpanID))
		Expect(seen().Get("Traceparent")).To(ContainSubstring(root.SpanContext().TraceID().String()),
			"the engine joins the gateway's trace, not the caller's")
	})

	It("lets the gateway's sampler decide for an external caller", func() {
		up, _ := engineHeaders()
		defer up.Close()
		// The gateway samples none of its own roots, so only a caller's sampled flag could make a span record.
		s, spans := tracedProxy(up.URL, sdktrace.ParentBased(sdktrace.NeverSample()))

		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("Traceparent", callerParent)
		s.Handler().ServeHTTP(httptest.NewRecorder(), req)
		Expect(spans.Ended()).To(BeEmpty(), "a caller's sampled flag forced the gateway to record and export")
	})

	It("drops an external caller's trace headers and baggage before the engine", func() {
		up, seen := engineHeaders()
		defer up.Close()
		s, _ := tracedProxy(up.URL, nil)

		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("Traceparent", callerParent)
		req.Header.Set("Tracestate", "vendor=secret")
		req.Header.Set("Baggage", "user.id=alice,tenant.plan=gold")
		s.Handler().ServeHTTP(httptest.NewRecorder(), req)
		Expect(seen().Get("Baggage")).To(BeEmpty(), "a caller's baggage reached the engine unfiltered")
		Expect(seen().Get("Tracestate")).NotTo(ContainSubstring("vendor=secret"))
	})

	It("joins the trace of a trusted caller", func() {
		up, seen := engineHeaders()
		defer up.Close()
		s, spans := tracedProxy(up.URL, nil)
		s.TrustClientTraceContext = true

		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("Traceparent", callerParent)
		s.Handler().ServeHTTP(httptest.NewRecorder(), req)

		root := spanNamed(spans, spanRequest)
		Expect(root.Parent().SpanID().String()).To(Equal(callerSpanID))
		Expect(seen().Get("Traceparent")).To(ContainSubstring(callerTraceID))
	})

	It("bounds attribute values a caller controls", func() {
		up, _ := engineHeaders()
		defer up.Close()
		s, spans := tracedProxy(up.URL, nil)

		req := authedRequest(`{"model":"` + testModel + `"}`)
		req.Header.Set("X-Request-Id", strings.Repeat("r", 10000))
		s.Handler().ServeHTTP(httptest.NewRecorder(), req)

		id := attrs(spanNamed(spans, spanRequest))["gateway.request_id"]
		Expect(len(id)).To(BeNumerically("<=", maxSpanAttributeLen), "a caller's X-Request-Id was exported at any length")
	})

	It("exports no error text that names an address", func() {
		s, spans := tracedProxy(refusedURL().String(), nil)
		s.Client = interceptor.NewClient(s.Client.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*platformv1.GPUQuotaPolicyList); ok {
					return errors.New("dial tcp 10.96.0.1:443: connect: connection refused")
				}
				return c.List(ctx, list, opts...)
			},
		})
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, authedRequest(`{"model":"`+testModel+`"}`))
		Expect(rr.Code).To(Equal(http.StatusBadGateway), "a failed policy read is answered 502")

		policy := spanNamed(spans, "gateway.policy")
		Expect(policy.Status().Code).To(Equal(codes.Error))
		for _, sp := range spans.Ended() {
			Expect(sp.Status().Description).NotTo(ContainSubstring("10.96.0.1"), "%s status leaked the address", sp.Name())
			for _, ev := range sp.Events() {
				for _, kv := range ev.Attributes {
					Expect(kv.Value.String()).NotTo(ContainSubstring("10.96.0.1"), "%s event leaked the address", sp.Name())
				}
			}
		}
	})

	It("ends every open step span when a step panics", func() {
		s, spans := tracedProxy(refusedURL().String(), nil)
		s.Client = interceptor.NewClient(s.Client.(client.WithWatch), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*platformv1.GPUQuotaPolicyList); ok {
					panic("policy lookup bug")
				}
				return c.List(ctx, list, opts...)
			},
		})
		Expect(func() { s.Handler().ServeHTTP(httptest.NewRecorder(), authedRequest(`{"model":"`+testModel+`"}`)) }).To(Panic())

		policy := spanNamed(spans, "gateway.policy")
		Expect(policy).NotTo(BeNil(), "the step's span was never ended, so it is never exported")
		Expect(policy.Status().Code).To(Equal(codes.Error))
		Expect(spanNamed(spans, spanRequest).Status().Code).To(Equal(codes.Error))
	})
})

var _ = Describe("gateway span status", func() {
	It("marks a response cut short as failed with its cause", func() {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {}\n\n")
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}))
		defer up.Close()
		s, spans := tracedProxy(up.URL, nil)
		gw := httptest.NewServer(s.Handler())
		defer gw.Close()

		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+testModel+`"}`))
		req.Header.Set("Authorization", "Bearer "+testKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		Eventually(func() sdktrace.ReadOnlySpan { return spanNamed(spans, spanRequest) }).ShouldNot(BeNil())
		root := spanNamed(spans, spanRequest)
		Expect(root.Status().Code).To(Equal(codes.Error), "a truncated stream was exported as a success")
		Expect(attrs(root)).To(HaveKeyWithValue(BeEquivalentTo("gateway.cut_short"), cutShortUpstream))
	})

	It("marks an upstream body closed before its end as failed", func() {
		spans := tracetest.NewSpanRecorder()
		tracer := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)).Tracer("t")
		_, span := tracer.Start(context.Background(), spanUpstream)
		body := &spanEndingBody{ReadCloser: io.NopCloser(strings.NewReader("more to come")), span: span}

		_ = body.Close()
		Expect(spans.Ended()).To(HaveLen(1))
		Expect(spans.Ended()[0].Status().Code).To(Equal(codes.Error), "a body abandoned midway was exported as a success")
	})

	It("keeps the first final status and ignores informational ones", func() {
		sw := &spanStatusWriter{ResponseWriter: httptest.NewRecorder()}
		sw.WriteHeader(http.StatusEarlyHints)
		sw.WriteHeader(http.StatusBadGateway)
		sw.WriteHeader(http.StatusOK)
		Expect(sw.code).To(Equal(http.StatusBadGateway), "net/http ignores a second WriteHeader, so the span must too")

		hinted := &spanStatusWriter{ResponseWriter: httptest.NewRecorder()}
		hinted.WriteHeader(http.StatusEarlyHints)
		Expect(hinted.code).To(BeZero(), "a 103 alone is no final status")
	})
})
