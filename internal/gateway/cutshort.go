package gateway

import (
	"context"
	"encoding/json"
	"errors"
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
// These name the four ways that happens.
const (
	// cutShortUpstream is an upstream that stopped mid-response: the engine died or dropped the connection.
	cutShortUpstream = "upstream_aborted"
	// cutShortClient is a client that went away mid-response.
	cutShortClient = "client_gone"
	// cutShortIdle is the gateway's own idle bound ending a response its upstream left silent.
	cutShortIdle = "idle_timeout"
	// cutShortLease is the tenant in-flight cap ending a response whose reservation could no longer be shown held.
	cutShortLease = "inflight_lease_lost"
)

// errLeaseLost is the cause an attempt is cancelled with when its in-flight lease is lost.
// A response that had started is cut short and counted by cause above.
// One that had not is answered by the gateway itself, and the cause is how the proxy tells that from an upstream
// that could not be reached.
var errLeaseLost = errors.New("the in-flight lease was lost")

// leaseEnded reports whether the request's attempt was ended by its lost lease.
func leaseEnded(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errLeaseLost)
}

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
// A lost in-flight lease, like the idle bound, cancels only the attempt, and is checked before the client for the same reason.
func cutShortCause(proxy func(), client context.Context, idleExpired, leaseLost *atomic.Bool) (cause string) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if p != http.ErrAbortHandler { //nolint:errorlint // ReverseProxy panics with this exact sentinel value
			panic(p)
		}
		cause = cutShortBy(client, idleExpired, leaseLost, cutShortUpstream)
	}()
	proxy()
	return ""
}

// cutShortBy names what ended a response early, and otherwise is the cause when it was none of the gateway's own endings and the client is still there.
func cutShortBy(client context.Context, idleExpired, leaseLost *atomic.Bool, otherwise string) string {
	switch {
	case idleExpired.Load():
		return cutShortIdle
	case leaseLost != nil && leaseLost.Load():
		return cutShortLease
	case client.Err() != nil:
		return cutShortClient
	}
	return otherwise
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

// endLastEvent sends the last event the strip writer kept and returns why the response ended early, cut included.
// The event can be more than the client's side takes, so the caller keeps its write watch on until this returns.
// The outcome is recorded before that write, which can wait for a client that may leave meanwhile.
func endLastEvent(ut *usageTrace, so *streamTrace, cut string, because func() string) string {
	so.stopped(cut)
	if ut.endStream() != nil && cut == "" {
		cut = because()
		so.stopped(cut)
	}
	return cut
}

// cutShortMessages are the reasons a client is told when the gateway ends a stream it can no longer finish.
// A client that left is not told anything, because nobody is reading.
var cutShortMessages = map[string]string{
	cutShortUpstream: "the model server stopped before the response was complete",
	cutShortIdle:     "the model server sent nothing within the gateway's idle bound, so the response was ended",
	cutShortLease:    "the gateway could no longer show this request within the tenant's in-flight cap, so the response was ended",
}

// errorEventWriteTimeout bounds the one write of the closing error event.
// The API server has no write timeout, so the write needs a bound of its own for the handler to return.
const errorEventWriteTimeout = 2 * time.Second

// hasDirective reports whether a Cache-Control value carries the named directive.
// Commas inside a quoted argument, such as private="X-A, no-transform", separate field names, not directives.
func hasDirective(value, name string) bool {
	quoted, escaped, start := false, false, 0
	for i := 0; i <= len(value); i++ {
		if i < len(value) {
			c := value[i]
			switch {
			case escaped:
				escaped = false
				continue
			case quoted && c == '\\':
				escaped = true
				continue
			case c == '"':
				quoted = !quoted
				continue
			case quoted || c != ',':
				continue
			}
		}
		d, _, _ := strings.Cut(value[start:i], "=")
		if strings.EqualFold(strings.TrimSpace(d), name) {
			return true
		}
		start = i + 1
	}
	return false
}

// isEventStream reports whether a response's content type is a server-sent event stream.
func isEventStream(h http.Header) bool {
	mt, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return err == nil && mt == "text/event-stream"
}

// contentEncoded reports whether the body is compressed, so its bytes are not the text a client reads.
// Every header line is read, because an encoding may follow an identity on a line of its own.
func contentEncoded(h http.Header) bool {
	for _, ce := range h.Values("Content-Encoding") {
		if ce != "" && !strings.EqualFold(strings.TrimSpace(ce), "identity") {
			return true
		}
	}
	return false
}

// eventTailWriter follows the server-sent event framing of what the client has been sent, so a cut can be told apart
// from a stream that ended cleanly at the event layer.
//
// It sits next to the connection, below the usage strip writer, so it sees the bytes the client got and nothing the
// strip writer held back or removed.
// It parses line by line with fixed state and copies nothing, because it is on the path of every proxied byte.
// It forwards Flush and Unwrap, because the proxy stream depends on reaching the underlying Flusher.
type eventTailWriter struct {
	http.ResponseWriter
	// checked and sse record whether the content type was read yet and whether it is an event stream; other bodies are
	// not parsed.
	checked, sse bool
	// midLine is a line that has started and not ended, and inEvent an event with a line but no blank line yet.
	midLine, inEvent bool
	// afterCR is a line just ended by a carriage return, whose line feed, if it comes, belongs to the same ending.
	afterCR bool
	// line holds the start of the current line, enough to read a data field of [DONE], and lineLen its full length.
	line    [len("data: [DONE]")]byte
	lineLen int
	// dataLines counts the event's data lines and dataDone records that its only data line so far is [DONE].
	dataLines int
	dataDone  bool
	// done records that a complete [DONE] event reached the client.
	done bool
	// started is set once the stream is past its optional leading byte order mark, and bomLen counts the mark's
	// bytes seen so far, which can span writes.
	started bool
	bomLen  int
	// stall is told of each write and flush to the client, so an ended response can end one that is still waiting.
	stall *clientWriteCut
}

// utf8BOM is the byte order mark an event stream may begin with, which clients discard.
const utf8BOM = "\xef\xbb\xbf"

func (t *eventTailWriter) Write(b []byte) (int, error) {
	t.stall.enter()
	n, err := t.ResponseWriter.Write(b)
	t.stall.leave()
	if !t.checked {
		t.checked = true
		t.sse = isEventStream(t.Header())
	}
	if t.sse {
		for _, c := range b[:n] {
			t.scan(c)
		}
	}
	return n, err
}

// scan advances the framing by one byte; a line ends at CR, LF or CRLF, as the event-stream format allows.
func (t *eventTailWriter) scan(c byte) {
	if !t.started {
		if c == utf8BOM[t.bomLen] {
			t.bomLen++
			t.started = t.bomLen == len(utf8BOM)
			return
		}
		// What looked like the start of a mark was content after all, so its bytes join the first line.
		t.started = true
		for i := range t.bomLen {
			t.scan(utf8BOM[i])
		}
	}
	switch {
	case c == '\n' && t.afterCR:
		t.afterCR = false
	case c == '\n' || c == '\r':
		t.afterCR = c == '\r'
		t.endLine()
	default:
		t.afterCR = false
		t.midLine = true
		if t.lineLen < len(t.line) {
			t.line[t.lineLen] = c
		}
		t.lineLen++
	}
}

// endLine dispatches the event on a blank line and otherwise notes a data line, ignoring comments and other fields.
func (t *eventTailWriter) endLine() {
	if t.lineLen == 0 {
		if t.inEvent && t.dataLines == 1 && t.dataDone {
			t.done = true
		}
		t.inEvent, t.dataLines, t.dataDone = false, 0, false
	} else {
		t.inEvent = true
		if t.lineLen <= len(t.line) {
			field, value, _ := strings.Cut(string(t.line[:t.lineLen]), ":")
			if field == "data" {
				t.dataLines++
				t.dataDone = strings.TrimPrefix(value, " ") == "[DONE]"
			}
		} else if string(t.line[:len("data:")]) == "data:" {
			// A data line longer than the buffer cannot be [DONE], but it still makes the event more than [DONE].
			t.dataLines++
			t.dataDone = false
		}
	}
	t.midLine, t.lineLen = false, 0
}

func (t *eventTailWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		t.stall.enter()
		f.Flush()
		t.stall.leave()
	}
}

// FlushError passes a failed flush back up, as codeWriter does.
func (t *eventTailWriter) FlushError() error {
	t.stall.enter()
	defer t.stall.leave()
	return http.NewResponseController(t.ResponseWriter).Flush()
}

func (t *eventTailWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// onBoundary reports whether the bytes sent so far end between events, which is also true before the first byte.
// A byte order mark the client got only part of is not one, because appended bytes would follow a broken character.
func (t *eventTailWriter) onBoundary() bool {
	return !t.midLine && !t.inEvent && (t.started || t.bomLen == 0)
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
//     would exceed or, worse, fill exactly and so turn the abort into a clean end;
//   - not when the upstream sent Cache-Control: no-transform, which forbids an intermediary to change the body.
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
	// Repeated lines are one field value joined by commas, so a quoted argument may span two of them.
	if hasDirective(strings.Join(h.Values("Cache-Control"), ", "), "no-transform") {
		return
	}
	if contentEncoded(h) || !isEventStream(h) {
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
