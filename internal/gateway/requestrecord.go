package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
)

// RequestRecorder writes the gateway's own account of every request it handled, one JSON line per event.
//
// The measurement pilot reads dispatch lag and the gateway's internal delays from these lines, because every
// client-side stamp has a later point at which a delay can hide (docs/superpowers/specs/
// 2026-10-08-measuring-prospective-admission-design.md, "Dispatch fidelity").
// A request that reaches the handler gets a "done" line on every way out, so the join to the client's rows
// can be checked for completeness.
// A request whose body was read also gets an "arrive" line, synced to disk before admission, so a request the
// gateway admitted always has a record even if the process dies before it finishes.
type RequestRecorder struct {
	mu sync.Mutex
	f  *os.File
}

// OpenRequestRecorder opens path for appending, creating it if absent.
func OpenRequestRecorder(path string) (*RequestRecorder, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open request record %s: %w", path, err)
	}
	return &RequestRecorder{f: f}, nil
}

// Close flushes and closes the file.
func (r *RequestRecorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.f.Sync(); err != nil {
		_ = r.f.Close()
		return err
	}
	return r.f.Close()
}

// arriveLine is written once the body has been read, before admission.
type arriveLine struct {
	Ev        string `json:"ev"`
	RequestID string `json:"requestId"`
	Tenant    string `json:"tenant"`
	// ArrivedUnixNanos is when the gateway finished reading the body: after every client-side delay, header and
	// body alike, which is why dispatch lag is measured from here and not from a client stamp.
	ArrivedUnixNanos int64 `json:"arrivedUnixNanos"`
	// Stream says whether the body asked for a stream.
	// It is always written, so a request that was in flight when the process died is known to be in the streaming objectives or out of them.
	Stream bool `json:"stream"`
}

// requestTimes collects one request's stamps as the handler passes them; zero means the stage was not reached.
type requestTimes struct {
	entered      time.Time
	arrived      time.Time
	recorded     time.Time
	decided      time.Time
	deciding     time.Time
	handoff      time.Time
	released     time.Time
	firstContent time.Time
	ended        time.Time
}

// doneLine is written when the handler returns, on every path.
type doneLine struct {
	Ev        string `json:"ev"`
	RequestID string `json:"requestId"`
	Tenant    string `json:"tenant,omitempty"`
	Tier      string `json:"tier,omitempty"`
	// Decision is "admit", "reject", or empty when the request was refused before admission was consulted.
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Status   int    `json:"status"`
	// Priority is the engine priority the gateway wrote, or -1 when it wrote none.
	Priority int `json:"priority"`

	EnteredUnixNanos int64 `json:"enteredUnixNanos"`
	ArrivedUnixNanos int64 `json:"arrivedUnixNanos,omitempty"`
	// RecordedUnixNanos is when the arrive line had been synced, so the cost of the durable write is measured,
	// not assumed: an unbounded delay there would sit after the arrival stamp (review round 21, finding 1).
	RecordedUnixNanos int64 `json:"recordedUnixNanos,omitempty"`
	DecidedUnixNanos  int64 `json:"decidedUnixNanos,omitempty"`
	// DecidingUnixNanos is when the admission decision began, so decided minus deciding is the request's own hold
	// in a holding admitter, refused or admitted; the histogram of holds cannot give one request's (v25 review,
	// finding 5).
	DecidingUnixNanos int64 `json:"decidingUnixNanos,omitempty"`
	// HandoffUnixNanos is when the request was handed to the reverse proxy.
	// Connection acquisition, dialling and sending the request to the backend all come after it, so the segment
	// from here to first content holds gateway transport time as well as the engine's (review of the pilot
	// scope, round 10, finding 4).
	HandoffUnixNanos int64 `json:"handoffUnixNanos,omitempty"`
	// ReleasedUnixNanos is when the admitter's prefill reservation was released.
	// ReleasedAtEnd says the release came from the request's cleanup rather than from the first body byte: a
	// request that never sent a body still gives its reservation back, and the record must not read as if it
	// had kept it.
	ReleasedUnixNanos int64 `json:"releasedUnixNanos,omitempty"`
	ReleasedAtEnd     bool  `json:"releasedAtEnd,omitempty"`
	// Answered says whether anything reached the client from a backend; Status is then the status the gateway
	// counted, which for an unanswered request is the last failure rather than the writer's default 200.
	Answered              bool  `json:"answered"`
	FirstContentUnixNanos int64 `json:"firstContentUnixNanos,omitempty"`
	// FirstContentAtEnd says the first content was never flushed before the handler returned, so its stamp is
	// the handler's end, the latest instant it can have reached the client by.
	FirstContentAtEnd bool  `json:"firstContentAtEnd,omitempty"`
	EndedUnixNanos    int64 `json:"endedUnixNanos"`
	// CutShort names why a response that had started ended before its upstream finished it: upstream_aborted,
	// client_gone or idle_timeout.
	// Status stays the status line the client already had, so without this field a stream cut short read exactly as a
	// complete one (issue #571).
	// Absent for a response that ran to its end.
	CutShort string `json:"cutShort,omitempty"`
	// ResendPhase is how far the first attempt had come when a resend was due, and ResendResult what became of it, as the labels of backend_resends_total; absent when none was due.
	ResendPhase  string `json:"resendPhase,omitempty"`
	ResendResult string `json:"resendResult,omitempty"`
	// The endpoint picker's choice, the Pod that answered and the picker's name for the question, as on the response; absent without a picker.
	EndpointPicked string `json:"endpointPicked,omitempty"`
	EndpointServed string `json:"endpointServed,omitempty"`
	EndpointPickID string `json:"endpointPickId,omitempty"`
	// StreamOutcome is the outcome the request was counted under in stream_outcomes_total, or recordNoStream when it was counted under none.
	// It is always written, so a line without it is known to come from a gateway that could not say.
	// Status and CutShort cannot stand in for it: a stream that ended cleanly without [DONE] and one that carried an engine's error event are both an uncut 200.
	StreamOutcome string `json:"streamOutcome,omitempty"`
	// Model is the label StreamOutcome was counted under, so it is the unresolved sentinel until a deployment was found.
	Model string `json:"model,omitempty"`
	// MaxContentGapNanos is the longest wait between two content events that reached the client, absent when there were fewer than two.
	MaxContentGapNanos int64 `json:"maxContentGapNanos,omitempty"`
	// LastContentUnixNanos is when the last content event reached the client, so the wait from it to the end can be read too.
	LastContentUnixNanos int64 `json:"lastContentUnixNanos,omitempty"`
	// StreamEndedUnixNanos is when the stream ended for the client, which is the end the outcome was decided by.
	// EndedUnixNanos is the handler's return, and an engine that holds its connection open after [DONE] puts that much later.
	StreamEndedUnixNanos int64 `json:"streamEndedUnixNanos,omitempty"`
	// FirstContentWaitNanos is the wait the first-content histogram observed, from the handler's entry.
	// With FirstContentAtEnd it is the wait to this record's own end stamp, a little before the instant the histogram then observes.
	// EnteredUnixNanos is stamped a little later, so the difference of the two stamps is not that wait.
	FirstContentWaitNanos int64 `json:"firstContentWaitNanos,omitempty"`
}

// recordNoStream is the done line's StreamOutcome for a request that asked for no stream, or was refused before its body said.
const recordNoStream = "none"

// nanos keeps an unreached stage at zero rather than at the zero Time's large negative Unix value.
func nanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// arrive writes and syncs the arrive line, returning when it is on disk.
func (r *RequestRecorder) arrive(rid, tenant string, at time.Time, stream bool) error {
	b, err := json.Marshal(arriveLine{Ev: "arrive", RequestID: rid, Tenant: tenant, ArrivedUnixNanos: at.UnixNano(), Stream: stream})
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, err := r.f.Write(append(b, '\n')); err != nil {
		return err
	}
	return r.f.Sync()
}

// done writes the done line without syncing: the arrive line is what must survive a crash, and the done line's
// stamps are only meaningful for a request that finished anyway.
func (r *RequestRecorder) done(l doneLine) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, err = r.f.Write(append(b, '\n'))
	return err
}

// requestTrace carries one request's stamps through the handler; a nil trace records nothing, so the handler
// calls it unconditionally and a gateway started without a record path pays only the nil checks.
type requestTrace struct {
	rec  *RequestRecorder
	t    requestTimes
	line doneLine
	// stream is the response's content timing, the one detector the histograms read too; nil until the proxy stage.
	stream   *streamTiming
	status   *codeWriter
	released bool
	// final is the status the proxy stage resolved, or 0 when the request never reached it.
	final    int
	answered bool
	// diag receives the finished request when diagnostics are on; rec is nil when only diagnostics are.
	diag *diagnosticsRing
	// correlation is the body's CorrelationField and traceID the request span's trace, both kept only for diagnostics.
	correlation, traceID string
	// asked says the body asked for a stream, and outcome is then the trace that counts it; nil when it did not.
	asked   bool
	counted *streamTrace
}

// startTrace begins a trace at handler entry and returns the writer the handler must use from then on.
func (s *Server) startTrace(w http.ResponseWriter) (*requestTrace, http.ResponseWriter) {
	if s.recorder == nil && s.diagnostics == nil {
		return nil, w
	}
	cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
	return &requestTrace{rec: s.recorder, diag: s.diagnostics, t: requestTimes{entered: time.Now()}, line: doneLine{Priority: -1}, status: cw}, cw
}

func (tr *requestTrace) identify(rid string) {
	if tr != nil {
		tr.line.RequestID = rid
	}
}

// traceOf keeps the request span's trace id for diagnostics, when the span belongs to a real trace.
func (tr *requestTrace) traceOf(span trace.Span) {
	if tr != nil && tr.diag != nil && span.SpanContext().HasTraceID() {
		tr.traceID = span.SpanContext().TraceID().String()
	}
}

// correlate keeps the caller's correlation id, cut to a bound so a long one cannot pin memory in the ring.
func (tr *requestTrace) correlate(id string) {
	if tr != nil && tr.diag != nil && id != "" && len(id) <= maxDiagnosticsIDLen {
		tr.correlation = id
	}
}

func (tr *requestTrace) tenant(t string) {
	if tr != nil {
		tr.line.Tenant = t
	}
}

// arrived stamps the end of the body read and syncs the arrive line before returning.
func (tr *requestTrace) arrived() error {
	if tr == nil {
		return nil
	}
	tr.t.arrived = time.Now()
	if tr.rec == nil {
		// Diagnostics alone write nothing at arrival, so there is no record stage to stamp.
		return nil
	}
	if err := tr.rec.arrive(tr.line.RequestID, tr.line.Tenant, tr.t.arrived, tr.asked); err != nil {
		return err
	}
	tr.t.recorded = time.Now()
	return nil
}

// deciding stamps the start of the admission decision, which is where a holding admitter's wait begins.
func (tr *requestTrace) deciding(at time.Time) {
	if tr != nil {
		tr.t.deciding = at
	}
}

func (tr *requestTrace) decided(tier, decision, reason string) {
	if tr != nil {
		tr.t.decided = time.Now()
		tr.line.Tier, tr.line.Decision, tr.line.Reason = tier, decision, reason
	}
}

func (tr *requestTrace) priority(p int) {
	if tr != nil {
		tr.line.Priority = p
	}
}

func (tr *requestTrace) handedOff() {
	if tr != nil {
		tr.t.handoff = time.Now()
	}
}

// release wraps the admitter's prefill release so the instant it ran is recorded beside it.
func (tr *requestTrace) release(res *reservation) func() {
	// A reservation that releases nothing, the fixed-spacing admitter's, only pins the backend; stamping it would
	// record a release that never happened (review of 918b69e).
	if tr == nil || res == nil || res.releasePrefill == nil {
		// No reservation is held in the arms whose admitter does not reserve, so there is nothing to stamp.
		return res.PrefillDone
	}
	done := res.PrefillDone
	return func() {
		if !tr.released {
			tr.released = true
			tr.t.released = time.Now()
		}
		done()
	}
}

// releaseAtEnd wraps the request's final cleanup: if the prefill was not already released at the first body
// byte, this is where it is released, and the record says so.
func (tr *requestTrace) releaseAtEnd(res *reservation) func() {
	if tr == nil || res == nil || res.releasePrefill == nil && res.releaseStream == nil {
		return res.Done
	}
	done := res.Done
	return func() {
		if !tr.released {
			tr.released = true
			tr.t.released = time.Now()
			tr.line.ReleasedAtEnd = true
		}
		done()
	}
}

// outcome records the status the proxy stage resolved and whether any backend answered.
func (tr *requestTrace) outcome(code int, answered bool) {
	if tr != nil {
		tr.final, tr.answered = code, answered
	}
}

// cutShort records why a started response ended before its upstream finished it.
func (tr *requestTrace) cutShort(cause string) {
	if tr != nil {
		tr.line.CutShort = cause
	}
}

// resent records how far the first attempt had come when a resend was due, and what became of it.
func (tr *requestTrace) resent(phase, result string) {
	if tr != nil {
		tr.line.ResendPhase, tr.line.ResendResult = phase, result
	}
}

// streamed takes the trace that counts a streaming request, so the done line names the outcome the counter was given.
//
// The handler defers this trace's finish before the stream trace's, so the outcome is settled when the done line is written.
func (tr *requestTrace) streamed(stream bool, so *streamTrace) {
	if tr != nil {
		tr.asked, tr.counted = stream, so
	}
}

// watch takes the response's content timing, whose first flushed content event is the record's first content.
//
// A write is not the stamp: it lands in the server's buffer, and the client receives nothing until the flush (pilot scope review 10, finding 1).
// streamTiming stamps at the flush that returned without error, as this record always did.
func (tr *requestTrace) watch(st *streamTiming) {
	if tr != nil {
		tr.stream = st
	}
}

// finish writes the done line; it runs on every way out of the handler.
func (tr *requestTrace) finish() {
	if tr == nil {
		return
	}
	tr.t.ended = time.Now()
	// Written and never flushed, it reached the client only when the handler returned and the server flushed.
	tr.t.firstContent, tr.line.FirstContentAtEnd = tr.stream.firstContent(tr.t.ended)
	l := tr.line
	l.Ev = "done"
	l.Status = tr.status.code
	if tr.final != 0 {
		// The proxy stage's resolved status, not the writer's: when no backend answered, nothing was written
		// and the writer still holds its default 200.
		l.Status = tr.final
	}
	l.Answered = tr.answered || tr.status.wrote
	l.EnteredUnixNanos = nanos(tr.t.entered)
	l.ArrivedUnixNanos = nanos(tr.t.arrived)
	l.RecordedUnixNanos = nanos(tr.t.recorded)
	l.DecidedUnixNanos = nanos(tr.t.decided)
	l.DecidingUnixNanos = nanos(tr.t.deciding)
	l.HandoffUnixNanos = nanos(tr.t.handoff)
	l.ReleasedUnixNanos = nanos(tr.t.released)
	l.FirstContentUnixNanos = nanos(tr.t.firstContent)
	l.EndedUnixNanos = nanos(tr.t.ended)
	l.StreamOutcome = recordNoStream
	if tr.counted != nil {
		l.StreamOutcome, l.Model = tr.counted.outcome, tr.counted.model
		l.StreamEndedUnixNanos = nanos(tr.counted.endedWhen())
	}
	if tr.stream != nil {
		l.MaxContentGapNanos, l.LastContentUnixNanos = tr.stream.maxGap.Nanoseconds(), nanos(tr.stream.last)
		if !tr.t.firstContent.IsZero() {
			l.FirstContentWaitNanos = tr.t.firstContent.Sub(tr.stream.entry).Nanoseconds()
		}
	}
	h := tr.status.Header()
	l.EndpointPicked, l.EndpointServed, l.EndpointPickID = h.Get(HeaderEndpointPicked), h.Get(HeaderEndpointServed), h.Get(HeaderEndpointPickID)
	// A failed write cannot be answered to a client that has already been served; the analysis finds the
	// missing line by its join and treats the arm as ineligible, which is the outcome a lost line must have.
	if tr.rec != nil {
		_ = tr.rec.done(l)
	}
	if tr.diag != nil && l.RequestID != "" && len(l.RequestID) <= maxDiagnosticsIDLen && l.Tenant != "" {
		// Only an authenticated request is kept, since an entry is found by its tenant.
		// A caller-chosen request id over the bound is not kept at all, so the ring's memory stays bounded.
		tr.diag.add(tr.diagnosticsEntry(l, tr.status.Header()))
	}
}

// codeWriter records the status the handler wrote, for the done line.
//
// It forwards Flush and Unwrap, because the proxy stream depends on reaching the underlying Flusher.
type codeWriter struct {
	http.ResponseWriter
	code  int
	wrote bool
}

func (c *codeWriter) WriteHeader(code int) {
	// A 1xx is followed by the final status, so it is neither the done line's status nor proof the request was answered.
	if !informational(code) {
		c.code = code
		c.wrote = true
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *codeWriter) Write(b []byte) (int, error) {
	c.wrote = true
	return c.ResponseWriter.Write(b)
}

func (c *codeWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError passes a failed flush back up, so the first-byte stamp above this writer can tell a flush that reached the client from one that did not.
func (c *codeWriter) FlushError() error { return http.NewResponseController(c.ResponseWriter).Flush() }

func (c *codeWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// generatedKey is a JSON key whose non-empty value in a chat-completion chunk is output the engine generated.
type generatedKey struct {
	key []byte
	// array is set for a key whose value is an array, which counts once it holds an element.
	array bool
}

// generatedKeys are the delta fields that show the engine has finished the prompt and is generating.
//
// content is the answer's text, reasoning_content and reasoning are a reasoning model's text under the two names
// engines have used, and tool_calls is a tool call.
// A stream that carries only reasoning or tool calls generates for as long as one that carries text, so waiting for
// a content delta held its backend's turn to the stream's end, which is the hold the turn exists to avoid.
// The value after a key is matched allowing JSON whitespace around the colon, because a serializer that spaces its
// output is still emitting a delta (commit review of d463287).
// The role frame's empty content (""), a null and an empty tool_calls array do not count.
var generatedKeys = []generatedKey{
	{key: []byte(`"content"`)},
	{key: []byte(`"reasoning_content"`)},
	{key: []byte(`"reasoning"`)},
	{key: []byte(`"tool_calls"`), array: true},
}

// longestGeneratedKey is how many bytes of a chunk's end could be the start of a key split across chunks.
var longestGeneratedKey = func() int {
	n := 0
	for _, k := range generatedKeys {
		n = max(n, len(k.key))
	}
	return n
}()

// maxContentTail bounds what is carried between chunks while a key's value is still incomplete, so a stream of
// whitespace cannot grow it without limit.
const maxContentTail = 256

// deltaWatcher finds the first COMPLETE server-sent event carrying a non-empty generated delta, across chunks.
//
// Recognising the delta's first byte is not enough: a frame cut after `"content":"x` and finished a second
// later would be stamped at the cut (pilot scope review 11, finding 1).
// So once the delta is found, the watcher waits for the blank line that ends the event before it reports.
type deltaWatcher struct {
	tail []byte
	seen bool
	// inFrame is set once a non-empty delta has been found and its event has not yet ended.
	inFrame bool
	// atLineStart and pendingCR carry the line-ending state across chunks, so an event end split between two
	// chunks is still found: atLineStart is set when a line has just ended, pendingCR when it ended in a CR that
	// a following LF would complete.
	atLineStart, pendingCR bool
}

// valueStarts reports, for the bytes after a generated key, whether they begin a non-empty value of the key's kind:
// a string with a first byte, or for an array key an array with a first object in it.
// complete is false when the bytes run out before that can be decided.
func valueStarts(rest []byte, array bool) (nonEmpty, complete bool) {
	i := 0
	prefix := []byte("data:")
	// An event's JSON may be written over several data lines, and the prefix of the next line is not part of the value.
	skip := func() {
		for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == '\n' || rest[i] == '\r') {
			lineEnd := rest[i] == '\n' || rest[i] == '\r'
			i++
			if !lineEnd {
				continue
			}
			if next := rest[i:]; bytes.HasPrefix(next, prefix) {
				i += len(prefix)
			} else if bytes.HasPrefix(prefix, next) {
				// The prefix may continue in the next chunk, so the value cannot be decided yet.
				i = len(rest)
			}
		}
	}
	skip()
	if i >= len(rest) {
		return false, false
	}
	if rest[i] != ':' {
		return false, true
	}
	i++
	skip()
	if i >= len(rest) {
		return false, false
	}
	open := byte('"')
	if array {
		open = '['
	}
	if rest[i] != open {
		// null or a value of another kind: nothing generated here.
		return false, true
	}
	i++
	if array {
		// An empty array may be written with whitespace inside it; a string's first byte is its content whatever it is.
		skip()
	}
	if i >= len(rest) {
		return false, false
	}
	if array {
		// Every element of the arrays watched is an object.
		return rest[i] == '{', true
	}
	return rest[i] != '"', true
}

// nextGeneratedKey finds the first generated key in buf at or after from, and returns where it starts and which it is.
func nextGeneratedKey(buf []byte, from int) (int, generatedKey, bool) {
	best, which := -1, generatedKey{}
	for _, k := range generatedKeys {
		if j := bytes.Index(buf[from:], k.key); j >= 0 && (best < 0 || from+j < best) {
			best, which = from+j, k
		}
	}
	return best, which, best >= 0
}

// observe reports whether b completes the event carrying the stream's first non-empty generated delta.
func (c *deltaWatcher) observe(b []byte) bool {
	if c.seen {
		return false
	}
	if c.inFrame {
		return c.endOf(b)
	}
	buf := append(c.tail, b...)
	c.tail = nil
	for i := 0; ; {
		start, k, found := nextGeneratedKey(buf, i)
		if !found {
			break
		}
		nonEmpty, complete := valueStarts(buf[start+len(k.key):], k.array)
		if !complete {
			// The key's value continues in the next chunk; carry the key and what follows it.
			if len(buf)-start <= maxContentTail {
				c.tail = append([]byte(nil), buf[start:]...)
			}
			return false
		}
		if nonEmpty {
			c.inFrame = true
			return c.endOf(buf[start:])
		}
		i = start + len(k.key)
	}
	// Keep only what could be the start of a key split across chunks.
	keep := min(longestGeneratedKey-1, len(buf))
	c.tail = append([]byte(nil), buf[len(buf)-keep:]...)
	return false
}

// endOf reports whether b, following the delta found, ends its event.
//
// An event ends at a blank line, and a server-sent event's lines may end in CRLF, LF or CR, so the end is any
// two line endings in a row with nothing between them, a CRLF counting as one.
// Matching only "\n\n" missed every CRLF-delimited stream, which the client reads and counts (review of
// 71086d8).
func (c *deltaWatcher) endOf(b []byte) bool {
	for _, ch := range b {
		if c.pendingCR {
			c.pendingCR = false
			if ch == '\n' {
				continue
			}
		}
		switch ch {
		case '\r', '\n':
			if c.atLineStart {
				c.seen, c.inFrame = true, false
				return true
			}
			c.atLineStart, c.pendingCR = true, ch == '\r'
		default:
			c.atLineStart = false
		}
	}
	return false
}
