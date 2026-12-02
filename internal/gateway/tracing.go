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
	"slices"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
)

// tracerName is the instrumentation scope every gateway span carries.
const tracerName = "github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"

// Span names, one per step a slow request can be slow in (issue #717).
// The pre-proxy ones match the stage label of pre_proxy_seconds, so a stage that is slow in the histogram is found by the same word in a trace.
const (
	spanRequest   = "gateway.request"
	spanAdmission = "gateway.admission"
	spanUpstream  = "gateway.upstream"
)

// tracer is the gateway's tracer, from the Server's provider when a test set one and the global one otherwise.
//
// The global provider is a no-op until tracing.Setup installs an exporter, so with tracing off every span below is a no-op.
func (s *Server) tracer() trace.Tracer {
	if s.TracerProvider != nil {
		return s.TracerProvider.Tracer(tracerName)
	}
	return otel.GetTracerProvider().Tracer(tracerName)
}

// startRequestSpan opens the request's root span as a child of the caller's trace, when the caller sent one.
//
// It returns the writer the handler should use and the function that closes the span with the status the client got.
// The writer is wrapped only while the span is recording, so a gateway with tracing off keeps the writer chain it had.
func (s *Server) startRequestSpan(w http.ResponseWriter, r *http.Request) (context.Context, trace.Span, http.ResponseWriter, func()) {
	ctx := tracing.Propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := s.tracer().Start(ctx, spanRequest, trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.request.method", r.Method), attribute.String("url.path", r.URL.Path)))
	if !span.IsRecording() {
		return ctx, span, w, func() { span.End() }
	}
	sw := &spanStatusWriter{ResponseWriter: w}
	return ctx, span, sw, func() { finishRequestSpan(span, sw) }
}

// stage is one pre-proxy step in progress: its span, and when it began for pre_proxy_seconds.
type stage struct {
	ctx   context.Context
	span  trace.Span
	name  string
	began time.Time
}

// startStage opens a child span for one pre-proxy step and starts its clock.
//
// One call times both, so the histogram and the trace cannot disagree about where a step starts.
func (s *Server) startStage(ctx context.Context, name string) stage {
	ctx, span := s.tracer().Start(ctx, "gateway."+name)
	return stage{ctx: ctx, span: span, name: name, began: time.Now()}
}

// end observes the step in pre_proxy_seconds and closes its span.
func (st stage) end() {
	observeStage(st.name, st.began)
	st.span.End()
}

// endWith is end for a step that returned err, marking the span failed unless err is one of the ordinary outcomes listed.
//
// A missing policy or an unknown model is the gateway answering as designed, so those are not errors in the trace; a broken read is.
func (st stage) endWith(err error, ordinary ...error) {
	if err != nil && !slices.ContainsFunc(ordinary, func(o error) bool { return errors.Is(err, o) }) {
		st.span.RecordError(err)
		st.span.SetStatus(codes.Error, err.Error())
	}
	st.end()
}

// routingAttributes records which backend the routing step put first and how many it left to try.
func routingAttributes(span trace.Span, targets []*BackendRef) {
	span.SetAttributes(attribute.Int("routing.candidates", len(targets)))
	if len(targets) > 0 && targets[0].URL != nil {
		span.SetAttributes(attribute.String("routing.head", targets[0].URL.Host))
	}
}

// spanStatusWriter keeps the status the client was sent, so the request span can carry it on every way out.
//
// Installed only while the span is recording, so a gateway with tracing off keeps the writer chain it had.
type spanStatusWriter struct {
	http.ResponseWriter
	code int
}

func (w *spanStatusWriter) WriteHeader(c int) {
	// A 1xx is not the final status, and the final one follows it.
	if c >= 200 || w.code == 0 {
		w.code = c
	}
	w.ResponseWriter.WriteHeader(c)
}

func (w *spanStatusWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush is declared because ReverseProxy streams only through a writer that is an http.Flusher.
func (w *spanStatusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError passes a failed flush back up, so the first-byte stamp above this writer still sees a flush the client did not get.
func (w *spanStatusWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the server's writer for deadlines and hijacking.
func (w *spanStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// finishRequestSpan stamps the status the client got and closes the root span.
func finishRequestSpan(span trace.Span, sw *spanStatusWriter) {
	if sw.code != 0 {
		span.SetAttributes(attribute.Int("http.response.status_code", sw.code))
		// A 4xx is the gateway answering as designed, so only a 5xx marks the request span as failed.
		if sw.code >= 500 {
			span.SetStatus(codes.Error, http.StatusText(sw.code))
		}
	}
	span.End()
}

// tracedTransport opens one client span per upstream attempt and carries the trace to the engine in a W3C traceparent header.
//
// It wraps the shared Transport per request rather than replacing it, so the connection pool stays the one every request shares.
type tracedTransport struct {
	base   http.RoundTripper
	tracer trace.Tracer
}

func (t tracedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, span := t.tracer.Start(req.Context(), spanUpstream, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("server.address", req.URL.Host)))
	// With no trace at all there is nothing to record or carry, so the request goes out untouched and the clone is not paid for.
	if !span.SpanContext().IsValid() {
		span.End()
		return t.base.RoundTrip(req)
	}
	// A RoundTripper must not modify the request it was given, so the header goes on a clone.
	out := req.Clone(ctx)
	tracing.Propagator.Inject(ctx, propagation.HeaderCarrier(out.Header))
	resp, err := t.base.RoundTrip(out)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		span.End()
		return nil, err
	}
	span.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	if resp.StatusCode >= 500 {
		span.SetStatus(codes.Error, strconv.Itoa(resp.StatusCode))
	}
	// The span ends when the body does, because for a stream the upstream call lasts until the last token, not until the headers.
	resp.Body = &spanEndingBody{ReadCloser: resp.Body, span: span}
	return resp, nil
}

// spanEndingBody ends the upstream span at the body's end or close, whichever comes first.
type spanEndingBody struct {
	io.ReadCloser
	span trace.Span
	once sync.Once
}

func (b *spanEndingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.end(err)
	}
	return n, err
}

func (b *spanEndingBody) Close() error {
	err := b.ReadCloser.Close()
	b.end(nil)
	return err
}

func (b *spanEndingBody) end(err error) {
	b.once.Do(func() {
		if err != nil && err != io.EOF {
			b.span.RecordError(err)
			b.span.SetStatus(codes.Error, err.Error())
		}
		b.span.End()
	})
}
