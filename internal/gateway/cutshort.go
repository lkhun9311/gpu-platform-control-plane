package gateway

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"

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

// endEventStreamWithError writes one OpenAI-style error event to a server-sent event stream that was cut short.
//
// Aborting the connection alone tells a client the answer is incomplete only through connection state.
// In the 2026-12-06 end-to-end run the cut reached the client with no [DONE] and no error event, so only their absence
// said anything, and a client that checks neither would take the truncated answer as whole.
// Whether a proxy in front of the gateway passes the abort on is the proxy's choice.
// An error event does not depend on it, because it is data rather than connection state.
// [DONE] is still not sent, so a client that does check for it sees the stream unfinished as before.
//
// It writes to w, the connection's own writer, rather than through rec.
// rec's hooks measure what the engine sent (the usage meter, the content timing and the idle bound), and this event is
// the gateway's own.
// The ledger's outcome would stay cut_short either way, because a cut outranks an engine error there, so no test can
// tell the two paths apart through the record.
// Two newlines go first, because the upstream may have stopped in the middle of an event, and without them the error
// would be appended to that event's last line.
// Blank lines between events dispatch nothing, so they are harmless when the stream had stopped on a boundary.
// A compressed stream is left alone, because plain bytes appended to it would corrupt it rather than inform the client.
func endEventStreamWithError(w http.ResponseWriter, rec *statusRecorder, cause string) {
	msg, ok := cutShortMessages[cause]
	if !ok || !rec.bodySeen || rec.writeFailed || rec.code < 200 || rec.code > 299 {
		return
	}
	h := rec.Header()
	if ce := h.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		return
	}
	if mt, _, err := mime.ParseMediaType(h.Get("Content-Type")); err != nil || mt != "text/event-stream" {
		return
	}
	event, err := json.Marshal(errorBody{Error: errorDetail{Code: cause, Message: msg}})
	if err != nil {
		return
	}
	// Errors are ignored: the connection is about to be aborted anyway, and a client that has gone cannot be told.
	_, _ = w.Write([]byte("\n\ndata: " + string(event) + "\n\n"))
	_ = http.NewResponseController(w).Flush()
}
