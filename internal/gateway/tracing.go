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
	"strings"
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
	// spanTokenLimit is the token budget being asked, for a tenant whose policy sets a token rate.
	spanTokenLimit = "gateway.token_limit"
	// spanPick is the endpoint picker being asked, repeats included.
	spanPick = "gateway.endpoint_pick"
	// spanUsage is a read of the usage report or export on the metrics port, by the control API.
	spanUsage = "gateway.usage"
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

// maxSpanAttributeLen bounds the gateway attributes whose value a caller chose, such as its X-Request-Id or the model it named.
// They are read before the value is validated, some before the caller is authenticated, so an unbounded one lets any caller write any amount into the trace backend (review of #741).
const maxSpanAttributeLen = 128

// boundedString is an attribute whose value is cut to maxSpanAttributeLen bytes without splitting a character.
func boundedString(key, v string) attribute.KeyValue {
	if len(v) > maxSpanAttributeLen {
		v = strings.ToValidUTF8(v[:maxSpanAttributeLen], "")
	}
	return attribute.String(key, v)
}

// traceHeaders are the W3C headers a caller may send, removed from an untrusted caller's request before it is proxied.
// ReverseProxy forwards request headers as they came, so without this a caller's own trace context and baggage reached the engine whether or not the gateway traced at all.
var traceHeaders = []string{"Traceparent", "Tracestate", "Baggage"}

// requestSpan is a request's root span and the step span open under it, if any.
type requestSpan struct {
	ctx    context.Context
	span   trace.Span
	tracer trace.Tracer
	sw     *spanStatusWriter
	// open is the step span started and not yet ended.
	// Every step ends its span on the line after the call, so one still open when the request finishes is a step that panicked.
	// It is the stage, not its span, because a span is an interface whose dynamic type may not be comparable.
	open *stage
	// cut is the cause of a response cut short after it started, or empty.
	cut string
}

// startRequestSpan opens the request's root span.
//
// The caller's trace context is read before authentication, so it is input from outside the trust boundary (review of #741).
// An untrusted caller's request is a new root, linked to the caller's span so the two traces can still be joined; the gateway's own sampler decides whether it records, and the caller's trace headers are dropped before the engine.
// Only a gateway configured to trust its callers, such as one behind a mesh that sets the header itself, makes the caller's span the parent.
// It returns the writer the handler should use; the writer is wrapped only while the span is recording, so a gateway with tracing off keeps the writer chain it had.
func (s *Server) startRequestSpan(w http.ResponseWriter, r *http.Request) (*requestSpan, http.ResponseWriter) {
	carrier := propagation.HeaderCarrier(r.Header)
	opts := []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.request.method", r.Method), boundedString("url.path", r.URL.Path))}
	ctx := r.Context()
	if s.TrustClientTraceContext {
		ctx = tracing.Propagator.Extract(ctx, carrier)
	} else {
		opts = append(opts, trace.WithNewRoot())
		if sc := trace.SpanContextFromContext(tracing.Propagator.Extract(context.Background(), carrier)); sc.IsValid() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: sc}))
		}
		for _, h := range traceHeaders {
			r.Header.Del(h)
		}
	}
	tracer := s.tracer()
	ctx, span := tracer.Start(ctx, spanRequest, opts...)
	rs := &requestSpan{ctx: ctx, span: span, tracer: tracer}
	if !span.IsRecording() {
		return rs, w
	}
	rs.sw = &spanStatusWriter{ResponseWriter: w}
	return rs, rs.sw
}

// stage is one step in progress: its span, and when it began for pre_proxy_seconds.
type stage struct {
	rs    *requestSpan
	ctx   context.Context
	span  trace.Span
	name  string
	began time.Time
	// observed is false for a step outside pre_proxy_seconds, such as admission, which has a histogram of its own.
	observed bool
}

// stage opens a child span for one pre-proxy step and starts its clock.
//
// One call times both, so the histogram and the trace cannot disagree about where a step starts.
func (rs *requestSpan) stage(name string) *stage {
	st := rs.child("gateway."+name, name)
	st.observed = true
	return st
}

// child opens a step span under the request span and records it as the open one.
func (rs *requestSpan) child(spanName, name string, attrs ...attribute.KeyValue) *stage {
	ctx, span := rs.tracer.Start(rs.ctx, spanName, trace.WithAttributes(attrs...))
	st := &stage{rs: rs, ctx: ctx, span: span, name: name, began: time.Now()}
	rs.open = st
	return st
}

// end observes the step in pre_proxy_seconds and closes its span.
func (st *stage) end() {
	if st.observed {
		observeStage(st.name, st.began)
	}
	st.span.End()
	if st.rs.open == st {
		st.rs.open = nil
	}
}

// endWith is end for a step that returned err, marking the span failed unless err is one of the ordinary outcomes listed.
//
// A missing policy or an unknown model is the gateway answering as designed, so those are not errors in the trace; a broken read is.
func (st *stage) endWith(err error, ordinary ...error) {
	if err != nil && !slices.ContainsFunc(ordinary, func(o error) bool { return errors.Is(err, o) }) {
		tracing.MarkFailed(st.span, st.name+" failed", err)
	}
	st.end()
}

// cutShort records the cause of a response that ended before its upstream finished it.
func (rs *requestSpan) cutShort(cause string) { rs.cut = cause }

// finish stamps the outcome on the root span and closes it, with any step span a panic left open.
//
// It runs deferred, so it also runs while a panic unwinds; a step span left open would otherwise never end and never be exported (review of #741).
func (rs *requestSpan) finish() {
	if rs.open != nil {
		rs.open.span.SetStatus(codes.Error, "step did not return")
		rs.open.span.End()
		rs.span.SetStatus(codes.Error, "a step did not return")
	}
	if rs.sw != nil && rs.sw.code != 0 {
		rs.span.SetAttributes(attribute.Int("http.response.status_code", rs.sw.code))
		// A 4xx is the gateway answering as designed, so only a 5xx marks the request span as failed.
		if rs.sw.code >= 500 {
			rs.span.SetStatus(codes.Error, http.StatusText(rs.sw.code))
		}
	}
	// A stream cut after its 200 still has that 200, so the status code alone exported a truncated answer as a success.
	if rs.cut != "" {
		rs.span.SetAttributes(attribute.String("gateway.cut_short", rs.cut))
		rs.span.SetStatus(codes.Error, "response cut short")
	}
	rs.span.End()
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
	// Only the first final status counts, because net/http ignores a second WriteHeader and the client got the first (review of #741).
	if !informational(c) && w.code == 0 {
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
		tracing.MarkFailed(span, "upstream round trip failed", err)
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
	// eof records that the body was read to its end, so a close before it can be told apart.
	eof bool
}

// errClosedEarly marks an upstream body closed before its end, which is how a stream the client or the idle bound cut ends here.
var errClosedEarly = errors.New("upstream body closed before its end")

func (b *spanEndingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.eof = true
	}
	if err != nil {
		b.end(err)
	}
	return n, err
}

// Close ends the span as failed unless the body had been read to its end, because a close before it left the engine's answer unfinished (review of #741).
func (b *spanEndingBody) Close() error {
	err := b.ReadCloser.Close()
	if b.eof {
		b.end(nil)
	} else {
		b.end(errClosedEarly)
	}
	return err
}

func (b *spanEndingBody) end(err error) {
	b.once.Do(func() {
		if err != nil && !errors.Is(err, io.EOF) {
			tracing.MarkFailed(b.span, "upstream body ended early", err)
		}
		b.span.End()
	})
}
