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
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// streamFirstContentObjective is how long a streaming request may wait for its first content and still be on time.
//
// It is the ttftP95Ms: 1500 that docs/02_CONTROL_PLANE_API.md has carried since before any run was measured, so no result chose it.
// It is an edge of time_to_first_content_seconds, so the share under it is counted and not interpolated.
// config/prometheus/gateway_slo_rules.yaml reads the same edge, and slo_rules_test.go fails when the two differ.
const streamFirstContentObjective = 1500 * time.Millisecond

// What became of one streaming request.
// Which of these count against an objective is decided in config/prometheus/gateway_slo_rules.yaml; the reasons are in
// docs/superpowers/specs/2026-12-25-streaming-objectives-design.md.
const (
	// streamComplete reached [DONE] under a 2xx, with no error event before it.
	streamComplete = "complete"
	// streamCutAfterContent stopped after the client had some of the answer, without [DONE].
	streamCutAfterContent = "cut_after_content"
	// streamCutBeforeContent had its status line sent and stopped before any content.
	streamCutBeforeContent = "cut_before_content"
	// streamEngineError carried an error event under a success status, whatever followed it.
	streamEngineError = "engine_error"
	// streamFailed was answered with an error that is the platform's to fix.
	streamFailed = "failed"
	// streamRefused was turned away with 429, by the gateway or by the engine.
	streamRefused = "refused"
	// streamCallerError was answered 4xx for something only the caller can change.
	streamCallerError = "caller_error"
	// streamClientLeft is a client that went away with the answer unfinished, while it was still on time or being served.
	streamClientLeft = "client_left"
	// streamClientLeftLate is a client that went away with no content after streamFirstContentObjective had passed.
	// It is apart from streamClientLeft because the first-content histogram never sees such a request, so the slowest
	// requests of all would otherwise improve the latency objective by giving up.
	streamClientLeftLate = "client_left_late"
	// streamUnknown was answered 2xx in a form the gateway cannot follow to its end: not an event stream, or a compressed one.
	streamUnknown = "unknown"
)

var streamOutcomes = []string{
	streamComplete, streamCutAfterContent, streamCutBeforeContent, streamEngineError, streamFailed,
	streamRefused, streamCallerError, streamClientLeft, streamClientLeftLate, streamUnknown,
}

// streamOutcomesTotal counts every request that asked for a stream, once, by how it ended for the client.
//
// The series that existed cannot be combined into this.
// requests_total holds a cut stream under the 200 it had already sent and does not say which requests were streams.
// responses_cut_short_total does not say whether the client had any content, counts a connection cut after [DONE], and misses a stream that ended cleanly without one.
// Neither sees an engine's error event.
//
// It is counted when the handler returns, so a request held by a gateway process that is killed is in no outcome.
var streamOutcomesTotal = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "stream_outcomes_total",
	Help: "Requests that asked for a stream, counted once each when they end, by tenant, model and what became of them.",
}, []string{"tenant", "model", "outcome"})

// streamEnd is one of the ways a streaming request can end.
type streamEnd int

const (
	// endNone is a request that has not ended.
	endNone streamEnd = iota
	// endDone is [DONE] flushed under a 2xx.
	endDone
	// endError is an engine's error event flushed under a 2xx.
	endError
	// endStatus is a status other than 2xx flushed.
	endStatus
	// endClient is the client going away: its context cancelled, or a write or a flush to it failed.
	endClient
	// endCut is the platform stopping the stream: the engine died, or the idle bound or a lost lease cancelled the attempt.
	endCut
	// endShort is the engine ending the body cleanly with neither [DONE] nor an error event.
	endShort
)

// streamTrace follows one streaming request to the outcome it is counted under; a nil trace counts nothing.
//
// One rule decides the outcome: the first end to happen is the end, and nothing after it changes the outcome.
// What the engine sends happens when a flush delivers it, because until then it is only in the gateway's buffer.
// So an error the engine raised because its client had left is the client leaving, an answer whose [DONE] could not be delivered is too, and a client that leaves after either was delivered changes nothing.
//
// The order is the gateway's view of it.
// A client that left without the gateway's connection noticing yet is seen as leaving when it is noticed.
type streamTrace struct {
	entry         time.Time
	client        context.Context
	tenant, model string
	// status sees the answer the gateway writes itself, for a request no backend was asked about.
	status *codeWriter
	// rec and tw are the proxy stage's writers, nil before it.
	rec *statusRecorder
	tw  *eventTailWriter
	// unwatch stops waiting for the client to leave.
	unwatch func() bool
	// outcome is set by the proxy stage; empty means the request ended before it.
	outcome string

	// mu guards ended and endedAt, because the client, the idle bound and the lease end a stream from their own goroutines.
	mu      sync.Mutex
	ended   streamEnd
	endedAt time.Time
}

// traceStream starts following a request once its body has said it wants a stream.
// Earlier refusals are not followed, because nothing has read yet whether they asked for one.
func traceStream(w http.ResponseWriter, r *http.Request, entry time.Time, tenant string, stream bool) (*streamTrace, http.ResponseWriter) {
	if !stream {
		return nil, w
	}
	cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
	t := &streamTrace{entry: entry, client: r.Context(), tenant: tenant, model: unresolvedModelLabel, status: cw}
	// Stamped when the client leaves and not when the handler unwinds, because an engine can take seconds to wind down and an early client would then read as a late one.
	t.unwatch = context.AfterFunc(t.client, func() { t.end(endClient) })
	return t, cw
}

// follow hands the trace the writers of the proxy stage.
func (t *streamTrace) follow(rec *statusRecorder, tw *eventTailWriter) {
	if t != nil {
		t.rec, t.tw, rec.outcome = rec, tw, t
	}
}

// end records how the stream ended, unless it already had.
// A client already gone came first, even when its own notification has not run yet.
func (t *streamTrace) end(by streamEnd) {
	if t == nil || by == endNone {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended != endNone {
		return
	}
	if t.client.Err() != nil {
		by = endClient
	}
	t.ended, t.endedAt = by, time.Now()
}

// open reports, just before a flush, whether the stream has yet to end.
func (t *streamTrace) open() bool {
	if t == nil {
		return false
	}
	if t.client.Err() != nil {
		t.end(endClient)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ended == endNone
}

// delivered records an end that a successful flush carried to the client.
//
// It overrides an end recorded while the flush ran, because a client may close its connection the moment it reads [DONE], before this line is reached.
// A write larger than net/http's buffer sends its bytes before the flush, so a client that leaves in that instant is counted as leaving: the mistake is then toward an outcome no objective counts.
func (t *streamTrace) delivered(wasOpen bool) {
	if t == nil || !wasOpen {
		return
	}
	if by := t.sent(); by != endNone {
		t.mu.Lock()
		t.ended, t.endedAt = by, time.Now()
		t.mu.Unlock()
	}
}

// sent is the end that the response written so far contains, or endNone.
func (t *streamTrace) sent() streamEnd {
	switch {
	case t.rec.code < 200 || t.rec.code > 299:
		return endStatus
	case t.rec.stream.opaque:
		return endNone
	case t.rec.stream.scanner.errored:
		return endError
	case t.tw.done:
		return endDone
	}
	return endNone
}

// stopped records why the proxy stopped, as cutShortCause named it.
func (t *streamTrace) stopped(cut string) {
	switch cut {
	case "":
	case cutShortClient:
		t.end(endClient)
	default:
		t.end(endCut)
	}
}

// resolved names the model once routing has matched it; before that the name is the caller's text and is no label.
//
// It also creates every outcome at zero, because Prometheus cannot see the increment that creates a series: a model's first cut stream would otherwise never be counted.
func (t *streamTrace) resolved(model string) {
	if t == nil {
		return
	}
	t.model = model
	for _, o := range streamOutcomes {
		streamOutcomesTotal.WithLabelValues(t.tenant, model, o)
	}
	// The rules add clients that gave up to the streams this histogram timed, and a sum over an absent series is empty.
	// A model whose clients all leave during an admission hold has timed none, and its lateness would then be reported nowhere.
	timeToFirstContent.WithLabelValues(t.tenant, model)
}

// left is the outcome of a client that went away, by whether it had already waited past the objective for nothing.
func (t *streamTrace) left(gotContent bool) string {
	if !gotContent && t.endedAt.Sub(t.entry) > streamFirstContentObjective {
		return streamClientLeftLate
	}
	return streamClientLeft
}

// proxied settles the outcome of a request that was handed to a backend, once its status is known.
func (t *streamTrace) proxied() {
	if t == nil {
		return
	}
	// With no end so far nothing failed either, so what was never flushed is sent by net/http as the handler returns.
	if by := t.sent(); by != endNone {
		t.end(by)
	}
	t.end(endShort)
	t.mu.Lock()
	defer t.mu.Unlock()
	// Bytes the gateway could not read are taken as content, because calling that client late would claim it got nothing.
	gotContent := !t.rec.stream.firstAt.IsZero() || t.rec.stream.opaque && t.rec.bodySeen
	switch t.ended {
	case endDone:
		t.outcome = streamComplete
	case endError:
		t.outcome = streamEngineError
	case endStatus:
		t.outcome = proxiedStatusOutcome(t.rec.code)
	case endClient:
		t.outcome = t.left(gotContent)
	case endCut:
		t.outcome = cutOutcome(gotContent)
		// Stopped before any header, the client was answered an error and never had a stream to cut.
		if t.rec.code < 200 || t.rec.code > 299 {
			t.outcome = proxiedStatusOutcome(t.rec.code)
		}
	default:
		// The connection ended cleanly and the answer did not, which a client cannot tell from a whole one by the transport alone.
		t.outcome = cutOutcome(gotContent)
		if t.rec.stream.opaque {
			t.outcome = streamUnknown
		}
	}
}

func cutOutcome(gotContent bool) string {
	if gotContent {
		return streamCutAfterContent
	}
	return streamCutBeforeContent
}

// proxiedStatusOutcome reads a status that came back from the proxy stage.
//
// By then the gateway has authenticated the caller and resolved the model, so an engine that answers 401, 403, 404 or 405 is miswired by the platform.
// Counting those as the caller's would let a deployment that serves no request at all read as having no traffic.
func proxiedStatusOutcome(code int) string {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
		return streamFailed
	}
	return statusOutcome(code)
}

// statusOutcome reads a status as the gateway means it when it answers a request itself.
func statusOutcome(code int) string {
	switch {
	case code == http.StatusTooManyRequests:
		return streamRefused
	case code >= 400 && code < 500:
		return streamCallerError
	default:
		return streamFailed
	}
}

// endedWhen is when the stream ended for the client, zero when nothing ended it.
func (t *streamTrace) endedWhen() time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.endedAt
}

// finish counts the request; it runs on every way out of the handler, a panic included.
func (t *streamTrace) finish() {
	if t == nil {
		return
	}
	// net/http cancels the context as the handler returns, which is not a client leaving.
	t.unwatch()
	if t.outcome == "" {
		// The proxy stage was not reached, or did not return: either way nothing but the gateway's own answer is known.
		// That answer is still in net/http's buffer, so a client already gone left first.
		t.end(endStatus)
		t.mu.Lock()
		if t.ended == endClient {
			t.outcome = t.left(false)
		} else {
			t.outcome = statusOutcome(t.status.code)
		}
		t.mu.Unlock()
	}
	streamOutcomesTotal.WithLabelValues(t.tenant, t.model, t.outcome).Inc()
}
