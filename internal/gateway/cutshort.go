package gateway

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// A response that has started can still end before its upstream finishes it, and under a real http.Server ReverseProxy
// says so only by panicking with http.ErrAbortHandler when copying the body fails (issue #571).
// These name the three ways that happens.
const (
	// cutShortUpstream is an upstream that stopped mid-response: the engine died or dropped the connection.
	cutShortUpstream = "upstream_aborted"
	// cutShortClient is a client that went away mid-response.
	cutShortClient = "client_gone"
	// cutShortIdle is the gateway's own idle bound ending a response its upstream left silent.
	cutShortIdle = "idle_timeout"
)

// responsesCutShort counts started responses that ended before their upstream finished them, by cause.
// requests_total cannot carry this: the status line was already sent, so those requests count under the 200 they had.
var responsesCutShort = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "responses_cut_short_total",
	Help: "Responses that had started and ended before their upstream finished them, by tenant, model and cause.",
}, []string{"tenant", "model", "cause"})

// cutShortCause runs proxy and reports why the response it was streaming ended early, or "" when it did not.
// Only http.ErrAbortHandler is caught; any other panic is a bug and continues to unwind.
// The idle bound cancels only the attempt, never the client's own context, so an idle cut is not mistaken for a client
// that left.
// It is checked first for the rarer case of a client leaving after the bound already fired, where the bound is what
// ended the stream.
func cutShortCause(proxy func(), client context.Context, idleExpired *atomic.Bool) (cause string) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if p != http.ErrAbortHandler { //nolint:errorlint // ReverseProxy panics with this exact sentinel value
			panic(p)
		}
		switch {
		case idleExpired.Load():
			cause = cutShortIdle
		case client.Err() != nil:
			cause = cutShortClient
		default:
			cause = cutShortUpstream
		}
	}()
	proxy()
	return ""
}

// countCutShort counts a response cut short; it does nothing for one that ran to its end.
func countCutShort(tenant, model, cause string) {
	if cause != "" {
		responsesCutShort.WithLabelValues(tenant, model, cause).Inc()
	}
}

// abortIfCutShort raises the abort again once the bookkeeping is done, so net/http still closes the connection without
// a clean end; returning normally would finish the chunked body and hand the client a truncated answer as a whole one.
func abortIfCutShort(cause string) {
	if cause != "" {
		panic(http.ErrAbortHandler)
	}
}

// cutShortMessages are the reasons a client is told when the gateway ends a stream it can no longer finish.
// A client that left is not told anything, because nobody is reading.
var cutShortMessages = map[string]string{
	cutShortUpstream: "the model server stopped before the response was complete",
	cutShortIdle:     "the model server sent nothing within the gateway's idle bound, so the response was ended",
}

// errorEventWriteTimeout bounds the one write of the closing error event.
// The API server has no write timeout, so a client that stopped reading would otherwise hold the handler in this write
// and keep the request's accounting and reservations from ever being released.
const errorEventWriteTimeout = 2 * time.Second

// doneMarker is the line that ends an OpenAI stream.
const doneMarker = "data: [DONE]"

// eventTailWriter remembers what the client has been sent of a server-sent event stream, so a cut can be told apart
// from a stream that ended cleanly at the event layer.
//
// It sits next to the connection, below the usage strip writer, so it sees the bytes the client got and nothing the
// strip writer held back or removed.
// It forwards Flush and Unwrap, because the proxy stream depends on reaching the underlying Flusher.
type eventTailWriter struct {
	http.ResponseWriter
	// tail holds the last bytes written, enough to tell whether they end on an event boundary and to find [DONE] split
	// across writes.
	tail []byte
	// done records that a complete [DONE] event reached the client.
	done bool
}

func (t *eventTailWriter) Write(b []byte) (int, error) {
	n, err := t.ResponseWriter.Write(b)
	t.tail = append(t.tail, b[:n]...)
	if !t.done && strings.Contains(string(t.tail), doneMarker+"\n\n") {
		t.done = true
	}
	if keep := len(doneMarker) + 2; len(t.tail) > keep {
		t.tail = t.tail[len(t.tail)-keep:]
	}
	return n, err
}

func (t *eventTailWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError passes a failed flush back up, as codeWriter does.
func (t *eventTailWriter) FlushError() error {
	return http.NewResponseController(t.ResponseWriter).Flush()
}

func (t *eventTailWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// onBoundary reports whether the bytes sent so far end between events, which is also true before the first byte.
func (t *eventTailWriter) onBoundary() bool {
	return len(t.tail) == 0 || strings.HasSuffix(string(t.tail), "\n\n")
}

// endEventStreamWithError writes one OpenAI-style error event to a server-sent event stream that was cut short.
//
// Aborting the connection alone tells a client the answer is incomplete only through connection state.
// In the 2026-12-06 end-to-end run the cut reached the client with no [DONE] and no error event, so only their absence
// said anything, and a client that checks neither would take the truncated answer as whole.
// Whether a proxy in front of the gateway passes the abort on is the proxy's choice.
// An error event does not depend on it, because it is data rather than connection state.
// [DONE] is still not sent, so a client that does check for it sees the stream unfinished as before.
//
// The event is written only where it cannot change what the client already has:
//   - on an event boundary, because after a cut in the middle of an event any bytes added would complete that event,
//     malformed, or even complete a [DONE] whose blank line was never sent;
//   - not after a complete [DONE], because the answer had already ended at the event layer;
//   - not into a compressed body, where plain bytes would corrupt it, or one with a Content-Length, which the event
//     would exceed or, worse, fill exactly and so turn the abort into a clean end.
//
// A cut in the middle of an event is left to the abort, and the client's parser then meets a truncated event.
// The status line counts as committed even before any body, because an engine can send the headers and stall in
// prefill, and that client is waiting for an event as much as one that got tokens.
//
// It writes to tw, below rec, because rec's hooks measure what the engine sent (the usage meter, the content timing and
// the idle bound), and this event is the gateway's own.
// The ledger's outcome would stay cut_short either way, because a cut outranks an engine error there, so no test can
// tell the two paths apart through the record.
func endEventStreamWithError(tw *eventTailWriter, rec *statusRecorder, cause string) {
	msg, ok := cutShortMessages[cause]
	if !ok || !rec.answered || rec.writeFailed || rec.code < 200 || rec.code > 299 || tw.done || !tw.onBoundary() {
		return
	}
	h := rec.Header()
	if h.Get("Content-Length") != "" {
		return
	}
	for _, ce := range h.Values("Content-Encoding") {
		if ce != "" && !strings.EqualFold(strings.TrimSpace(ce), "identity") {
			return
		}
	}
	if mt, _, err := mime.ParseMediaType(h.Get("Content-Type")); err != nil || mt != "text/event-stream" {
		return
	}
	event, err := json.Marshal(errorBody{Error: errorDetail{Code: cause, Message: msg}})
	if err != nil {
		return
	}
	rc := http.NewResponseController(tw)
	// Without a deadline the write could block for as long as the client does not read, so no deadline means no event.
	if rc.SetWriteDeadline(time.Now().Add(errorEventWriteTimeout)) != nil {
		return
	}
	// Errors are ignored: the connection is about to be aborted anyway, and a client that has gone cannot be told.
	_, _ = tw.Write([]byte("data: " + string(event) + "\n\n"))
	_ = rc.Flush()
}
