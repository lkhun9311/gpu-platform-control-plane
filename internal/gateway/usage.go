package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The usage series count what the ledger inserted, not what the handler submitted, so they agree with the ledger.
// Only requests handed to a backend are labelled by model: a refused request's model is whatever its body named,
// and labelling by it would let a caller mint series at will.
var (
	usageTokens = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_tokens_total",
		Help: "Engine-counted tokens recorded in the usage ledger, by tenant, model, kind (input or output) and accuracy " +
			"(engine_final or engine_partial).",
	}, []string{"tenant", "model", "kind", "accuracy"})
	usageRequests = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_requests_total",
		Help: "Requests recorded in the usage ledger, by tenant, model, outcome and accuracy of the token count.",
	}, []string{"tenant", "model", "outcome", "accuracy"})
	usageCost = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_cost_usd_total",
		Help: "Cost in US dollars recorded in the usage ledger at the price in force when each request was recorded, " +
			"by tenant and model; unpriced records are absent.",
	}, []string{"tenant", "model"})
	// usageExportReads is a vector with no labels so that it has no series until RecordUsage makes one.
	// A gateway without a ledger is never read, and a zero there would alert for ever.
	usageExportReads = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_export_reads_total",
		Help: "Reads of /usage/records answered with a page; the control API makes one every few seconds. " +
			"Absent while the usage ledger is off.",
	}, nil)
	// usageLost reads the recorder's own count, because records are lost in several places, a full queue, a write
	// that failed every attempt and an exit that could not wait, and only the recorder sees them all.
	_ = promauto.With(metrics.Registry).NewCounterFunc(prometheus.CounterOpts{
		Name: metricPrefix + "usage_records_lost_total",
		Help: "Usage records this process could not write, so the ledger is short by these requests.",
	}, func() float64 {
		if l := activeUsage.Load(); l != nil {
			return float64(l.Recorder.Lost())
		}
		return 0
	})
)

// activeUsage is the ledger the lost-records series reads; the process has at most one.
var activeUsage atomic.Pointer[UsageLedger]

// UsageLedger is what the gateway needs to keep the usage ledger.
type UsageLedger struct {
	Store    *usage.Store
	Recorder *usage.Recorder
	// Prices is the table a record is priced with when it is written.
	Prices usage.Prices
	// inflight counts handlers that have started a usage trace and not yet finished it, so shutdown can wait for their
	// records instead of closing the recorder under them.
	inflight sync.WaitGroup
	// mu guards live, the traces not yet finished, so a trace that Drain gave up on and counted lost does not also
	// submit its record when its handler finally returns.
	mu   sync.Mutex
	live map[*usageTrace]struct{}
}

// Drain waits until every started request has submitted its record or ctx is done.
// The requests still running then were served and will not be recorded, so it counts them lost, once, and returns how
// many there were.
// It takes a context so exit can spend one shutdown deadline across every step that needs it.
func (l *UsageLedger) Drain(ctx context.Context) int64 {
	done := make(chan struct{})
	go func() {
		l.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return 0
	case <-ctx.Done():
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	n := int64(len(l.live))
	for t := range l.live {
		t.counted = true
		delete(l.live, t)
	}
	l.Recorder.AddLost(n)
	return n
}

// KeepFor deletes the records older than retention every interval until ctx is done.
// The ledger otherwise grows by one row per request for as long as the volume lasts.
func (l *UsageLedger) KeepFor(ctx context.Context, retention, interval time.Duration) {
	prune := func() {
		if n, err := l.Store.Prune(ctx, time.Now().Add(-retention)); err != nil {
			log.FromContext(ctx).Error(err, "usage ledger retention failed")
		} else if n > 0 {
			log.FromContext(ctx).Info("usage ledger retention deleted old records", "records", n, "retention", retention.String())
		}
	}
	prune()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			prune()
		}
	}
}

// RecordUsage turns the usage ledger on.
func (s *Server) RecordUsage(l *UsageLedger) {
	s.usage = l
	activeUsage.Store(l)
	usageExportReads.WithLabelValues()
}

// Usage is the ledger RecordUsage turned on, or nil.
func (s *Server) Usage() *UsageLedger { return s.usage }

// ObserveUsageWritten is the recorder's onWritten hook: it moves the usage series by a record the ledger inserted.
// The cost is the record's own, fixed when it was written, so the series and the ledger agree on every price.
//
// The OTLP counters of otlp, when it is not nil, move here too and not where the handler submits the record.
// The recorder calls this once for each row its inserts created, so a record the queue dropped or the store refused
// is never counted, a replayed record the ledger already held is not counted again, and the counters reconcile with
// the ledger row for row.
func ObserveUsageWritten(otlp *UsageMeter) func(usage.Record) {
	return func(r usage.Record) {
		otlp.observe(r)
		model := labelModel(r)
		usageRequests.WithLabelValues(r.Tenant, model, r.Outcome, r.Accuracy).Inc()
		if r.InputTokens > 0 {
			usageTokens.WithLabelValues(r.Tenant, model, "input", r.Accuracy).Add(float64(r.InputTokens))
		}
		if r.OutputTokens > 0 {
			usageTokens.WithLabelValues(r.Tenant, model, "output", r.Accuracy).Add(float64(r.OutputTokens))
		}
		if r.CostUSD != nil && *r.CostUSD > 0 {
			usageCost.WithLabelValues(r.Tenant, model).Add(*r.CostUSD)
		}
	}
}

// usageTrace collects one request's usage record as the handler passes; a nil trace records nothing.
type usageTrace struct {
	ledger    *UsageLedger
	rec       usage.Record
	meter     usage.Meter
	status    *codeWriter
	forwarded bool
	final     int
	// strip is set when the gateway asked the engine for a usage chunk the caller did not ask for, so the chunk is
	// kept from the caller.
	strip bool
	// stripRunning is set when the engine will send a running count the caller would not have got from it, so the count
	// is taken out of each chunk.
	stripRunning bool
	stripper     *usageStripWriter
	// servedModel is the model name as the caller sent it, which rec.Model holds only up to the bound.
	// The price is looked up by it, because the engine served that name and the cut one may be priced differently or
	// not at all.
	servedModel string
	// counted is set by Drain when it counted this request lost, under the ledger's lock.
	counted bool
}

// startUsage begins a usage trace at handler entry and returns the writer the handler must use from then on, so a
// status the gateway writes itself is known for a refused request.
func (s *Server) startUsage(w http.ResponseWriter) (*usageTrace, http.ResponseWriter) {
	if s.usage == nil {
		return nil, w
	}
	cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
	t := &usageTrace{ledger: s.usage, status: cw, rec: usage.Record{EntryID: newRequestID(), StartedAt: time.Now()}}
	s.usage.inflight.Add(1)
	s.usage.mu.Lock()
	if s.usage.live == nil {
		s.usage.live = map[*usageTrace]struct{}{}
	}
	s.usage.live[t] = struct{}{}
	s.usage.mu.Unlock()
	return t, cw
}

// boundID keeps a model name within what a record may hold, because the body can make it as long as the caller likes.
// A request id is not cut like this; LedgerRequestID says why.
func boundID(s string) string {
	if len(s) <= usage.MaxIDBytes {
		return s
	}
	return strings.ToValidUTF8(s[:usage.MaxIDBytes], "")
}

func (u *usageTrace) identify(rid string) {
	if u != nil {
		u.rec.RequestID = LedgerRequestID(rid)
	}
}

// traceOf keeps the request span's trace id on the record when the span is sampled.
// An unsampled trace is never exported, so recording its id would give the ledger a link nothing can follow.
func (u *usageTrace) traceOf(sc trace.SpanContext) {
	if u != nil && sc.HasTraceID() && sc.IsSampled() {
		u.rec.TraceID = sc.TraceID().String()
	}
}

func (u *usageTrace) tenant(t string) {
	if u != nil {
		u.rec.Tenant = t
	}
}

func (u *usageTrace) model(m string) {
	if u != nil {
		u.rec.Model, u.servedModel = usage.StorableModel(boundID(m)), m
	}
}

// requestUsage asks the engine to end a stream with its usage object, whatever the caller said.
//
// Without it a stream from vLLM or SGLang carries no usage at all, and the ledger would have no token count for it.
// The ledger's count must not depend on a client option, so a caller's include_usage false is overridden upstream,
// and the usage chunk the caller did not ask for is taken out of its stream: its contract is kept.
// It also drops the caller's Accept-Encoding, because the meter reads the bytes as they pass and cannot read gzip.
//
// running says that every engine the request may reach sends a count on each chunk when it is asked.
// Such a count is what a stream that is cut before its usage chunk is priced by, and the caller who did not ask for it
// does not see it either.
func (u *usageTrace) requestUsage(r *http.Request, meta RequestMeta, running bool) error {
	if u == nil {
		return nil
	}
	u.meter.ExpectChoices(meta.Choices)
	r.Header.Del("Accept-Encoding")
	if !meta.Stream {
		return nil
	}
	return rewritePriority(r, func(fields map[string]json.RawMessage) {
		opts := map[string]json.RawMessage{}
		if raw, ok := fields["stream_options"]; ok && string(raw) != jsonNull {
			// A stream_options that is not an object is the engine's to refuse, so it is passed on as it came.
			if json.Unmarshal(raw, &opts) != nil {
				return
			}
		}
		var asked bool
		if json.Unmarshal(opts["include_usage"], &asked) != nil || !asked {
			u.strip = true
		}
		if setsOption(opts[runningCountOption]) {
			// vLLM ignores the option without include_usage, which is set below, so a caller who named the option alone
			// would get counts its own request does not bring.
			u.stripRunning = !setsOption(opts["include_usage"])
		} else if running {
			opts[runningCountOption] = json.RawMessage("true")
			u.stripRunning = true
		}
		opts["include_usage"] = json.RawMessage("true")
		// Encoded as the body is, so the caller's other options are no longer than they came.
		b, err := encodeFields(opts)
		if err != nil {
			u.strip, u.stripRunning = false, false
			return
		}
		fields["stream_options"] = b
	})
}

// clientWriter is the writer the response goes to the client through, which drops the usage chunk and the running counts
// the caller did not ask for.
// It sits below the status recorder, so the meter, which reads what the recorder passes, still sees them.
func (u *usageTrace) clientWriter(w http.ResponseWriter) http.ResponseWriter {
	if u == nil || (!u.strip && !u.stripRunning) {
		return w
	}
	u.stripper = &usageStripWriter{ResponseWriter: w, running: u.stripRunning, keepFinal: !u.strip}
	return u.stripper
}

// endStream sends whatever the strip writer still holds, which is only ever a last event with no blank line after it.
func (u *usageTrace) endStream() error {
	if u != nil && u.stripper != nil {
		return u.stripper.end()
	}
	return nil
}

// observe wraps the response body hook so the meter sees every byte that reaches the client.
func (u *usageTrace) observe(next func([]byte)) func([]byte) {
	if u == nil {
		return next
	}
	u.forwarded = true
	return func(b []byte) {
		u.meter.Write(b)
		if next != nil {
			next(b)
		}
	}
}

// outcome records the status the proxy stage resolved and why a started response ended early, if it did.
func (u *usageTrace) outcome(code int, cut string) {
	if u != nil {
		u.final, u.rec.CutShort = code, cut
	}
}

// finish submits the record; it runs on every way out of the handler, so a refused request is recorded too.
// A request with no tenant is not recorded, because the ledger's rows are per tenant.
func (u *usageTrace) finish() {
	if u == nil {
		return
	}
	defer u.ledger.inflight.Done()
	u.ledger.mu.Lock()
	counted := u.counted
	delete(u.ledger.live, u)
	u.ledger.mu.Unlock()
	if counted || u.rec.Tenant == "" {
		return
	}
	// EndedAt is left for the recorder to stamp as it registers the record, so its watermark never passes it.
	r := u.rec
	r.Status = u.status.code
	if u.final != 0 {
		r.Status = u.final
	}
	if !u.forwarded {
		r.Outcome, r.Accuracy = usage.OutcomeRefused, usage.AccuracyUnknown
		_ = u.ledger.Recorder.Submit(r)
		return
	}
	reading := u.meter.Reading()
	r.Accuracy, r.InputTokens, r.OutputTokens, r.ContentEvents =
		reading.Accuracy, reading.InputTokens, reading.OutputTokens, reading.ContentEvents
	r.CachedInputTokens = reading.CachedInputTokens
	r.Outcome = recordOutcome(r.CutShort, r.Status, reading.EngineError, reading.Incomplete || reading.EngineAborted)
	if r.Accuracy == usage.AccuracyEngineFinal || r.Accuracy == usage.AccuracyEnginePartial {
		// The record keeps the price's source beside the cost, so the cost stays traceable though its model is cut.
		if c, src, ok := u.ledger.Prices.Cost(u.servedModel, r.InputTokens, r.OutputTokens); ok {
			r.CostUSD, r.PriceSource = &c, src
		}
	}
	// A record the queue cannot take is counted lost by the recorder, which the lost-records series reports.
	_ = u.ledger.Recorder.Submit(r)
}

// recordOutcome is what became of a request the gateway handed to a backend.
// A stream's status went out before its first token, so a success status alone does not say the engine finished: a
// stream is complete only when it reached [DONE] or a finish_reason.
// One the engine ended with finish_reason "abort" reached both and is still not whole, so the caller passes it as incomplete.
// An error object the engine sent under a success status is a failure, whatever followed it.
func recordOutcome(cut string, status int, engineError, incomplete bool) string {
	switch {
	case cut != "":
		return usage.OutcomeCutShort
	case status < 200 || status >= 400, engineError:
		return usage.OutcomeFailed
	case incomplete:
		return usage.OutcomeIncomplete
	default:
		return usage.OutcomeCompleted
	}
}

// maxHeldEvent bounds the bytes the strip writer holds while it waits for an event to end.
// The usage chunk it removes is a few hundred bytes, so an event longer than this is not that chunk and goes on as it
// arrives, without its running count if it has one to lose.
const maxHeldEvent = 64 << 10

// usageStripWriter passes an event stream to the client and drops the one event the caller did not ask for: a chunk
// with empty choices and a usage object.
// With running set it also takes the running count out of the chunks that carry content.
//
// It holds the bytes of one event until the blank line that ends it, because whether to drop an event is known only
// once it is whole.
// A client cannot use half an event either, so holding it delays nothing the client could have read.
// A response that is not an event stream, such as a JSON error, passes straight through.
type usageStripWriter struct {
	http.ResponseWriter
	// running takes the running counts out, and keepFinal leaves the usage chunk to a caller who asked for that alone.
	running, keepFinal bool
	counts             countFilter
	decided, sse       bool
	wroteHeader        bool
	held               []byte
	// passing is set when the current event outgrew maxHeldEvent, so it is written through to its end.
	passing bool
	// lineStart is true when the next byte begins a line; a line end right there is the blank line ending an event.
	lineStart bool
	// cr is set after a CR, so the LF of a CRLF is not read as a second line end.
	cr bool
}

// WriteHeader drops the upstream's Content-Length, because that length counted the usage chunk this writer may take out.
// Passed on, it would promise the client bytes that never come, and the client would read an unexpected EOF.
// Without it the server frames the body itself, which costs a response that is not an event stream nothing it needs.
// An informational 1xx header is not the final one, so it leaves the length to be dropped when the final one is sent.
func (w *usageStripWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.Header().Del("Content-Length")
		w.wroteHeader = code >= http.StatusOK
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *usageStripWriter) Write(b []byte) (int, error) {
	// A Write with no WriteHeader before it sends the header implicitly, so the length is dropped here as well.
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.decided {
		i := bytes.IndexFunc(b, func(r rune) bool { return r != ' ' && r != '\t' && r != '\r' && r != '\n' })
		if i < 0 {
			return w.ResponseWriter.Write(b)
		}
		w.decided, w.sse, w.lineStart = true, b[i] != '{', true
	}
	if !w.sse {
		return w.ResponseWriter.Write(b)
	}
	start := 0
	for i, c := range b {
		if c != '\r' && c != '\n' {
			w.lineStart, w.cr = false, false
			continue
		}
		if c == '\n' && w.cr {
			w.cr = false
			continue
		}
		w.cr = c == '\r'
		if !w.lineStart {
			w.lineStart = true
			continue
		}
		// A blank line: the event that began at start ends here.
		if err := w.emit(b[start : i+1]); err != nil {
			return start, err
		}
		start = i + 1
	}
	w.hold(b[start:])
	if w.passing {
		if err := w.flushHeld(); err != nil {
			return start, err
		}
	}
	return len(b), nil
}

// hold keeps the start of an event that has not ended yet.
func (w *usageStripWriter) hold(b []byte) {
	w.held = append(w.held, b...)
	if len(w.held) > maxHeldEvent {
		w.passing = true
	}
}

// emit writes one whole event unless it is the usage chunk.
func (w *usageStripWriter) emit(tail []byte) error {
	ev := append(w.held, tail...)
	w.held = w.held[:0]
	if w.passing {
		w.passing = false
		return w.send(tail, true)
	}
	return w.sendEvent(ev)
}

// sendEvent writes a whole event, or all there is of the last one, without what the caller did not ask for.
func (w *usageStripWriter) sendEvent(ev []byte) error {
	if isUsageOnlyEvent(ev) {
		if !w.keepFinal {
			return nil
		}
	} else if w.running && bytes.Contains(ev, []byte(`"usage`)) {
		return w.send(ev, true)
	}
	_, err := w.ResponseWriter.Write(ev)
	return err
}

// send writes the next bytes of an event, filtered when running counts are taken out; last says the event ends with them.
func (w *usageStripWriter) send(b []byte, last bool) error {
	if w.running {
		b = w.counts.write(b)
		if last {
			b = append(bytes.Clone(b), w.counts.end()...)
		}
	}
	// The filter may hold all it was given, and there is nothing to write until it knows more.
	if len(b) == 0 {
		return nil
	}
	_, err := w.ResponseWriter.Write(b)
	return err
}

func (w *usageStripWriter) flushHeld() error {
	err := w.send(w.held, false)
	w.held = w.held[:0]
	return err
}

// end sends a last event that never got its blank line.
func (w *usageStripWriter) end() error {
	ev := w.held
	w.held = nil
	switch {
	case w.passing:
		return w.send(ev, true)
	case len(ev) == 0:
		return nil
	}
	return w.sendEvent(ev)
}

// Flush forwards to the client, so the strip writer does not turn a stream into a buffered response.
func (w *usageStripWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// FlushError passes a failed flush back up, for the reason codeWriter has one.
// http.ResponseController calls a Flush method before it unwraps, so without this a flush to a client that has gone read as a success above this writer.
// The first-byte stamp and the content timing above it would then record bytes the client never got.
func (w *usageStripWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the connection underneath.
func (w *usageStripWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// isUsageOnlyEvent reports whether ev is the chunk include_usage adds: empty choices and a usage object.
func isUsageOnlyEvent(ev []byte) bool {
	if !bytes.Contains(ev, []byte(`"usage"`)) {
		return false
	}
	var data []byte
	for _, line := range bytes.FieldsFunc(ev, func(r rune) bool { return r == '\r' || r == '\n' }) {
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(rest, []byte{' '})...)
		}
	}
	var c struct {
		Choices *[]json.RawMessage `json:"choices"`
		Usage   json.RawMessage    `json:"usage"`
	}
	if json.Unmarshal(data, &c) != nil {
		return false
	}
	return c.Choices != nil && len(*c.Choices) == 0 && len(c.Usage) > 0 && string(c.Usage) != jsonNull
}
