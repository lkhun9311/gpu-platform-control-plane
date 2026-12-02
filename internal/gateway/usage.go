package gateway

import (
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The usage series count what the ledger accepted, not what the handler submitted, so they agree with the ledger.
// Only requests handed to a backend are labelled by model: a refused request's model is whatever its body named,
// and labelling by it would let a caller mint series at will.
var (
	usageTokens = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_tokens_total",
		Help: "Tokens recorded in the usage ledger, by tenant, model, kind (input or output) and source of the count.",
	}, []string{"tenant", "model", "kind", "source"})
	usageRequests = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_requests_total",
		Help: "Requests recorded in the usage ledger, by tenant, model and outcome.",
	}, []string{"tenant", "model", "outcome"})
	usageCost = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
		Name: metricPrefix + "usage_cost_usd_total",
		Help: "Cost in US dollars of the tokens recorded in the usage ledger, by tenant and model; unpriced models are absent.",
	}, []string{"tenant", "model"})
	// usageLost reads the recorder's own count, because records are lost in two places, a full queue and a write
	// that failed every attempt, and only the recorder sees both.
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
	Prices   usage.Prices
	// inflight counts handlers that have started a usage trace and not yet submitted it, so shutdown can wait for
	// their records instead of closing the recorder under them.
	inflight sync.WaitGroup
	active   atomic.Int64
}

// Drain waits up to timeout for every started request to submit its record, and returns how many had not.
// Those requests were served and will never be recorded, so the caller counts them lost.
func (l *UsageLedger) Drain(timeout time.Duration) int64 {
	done := make(chan struct{})
	go func() {
		l.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return 0
	case <-time.After(timeout):
		return l.active.Load()
	}
}

// RecordUsage turns the usage ledger on.
func (s *Server) RecordUsage(l *UsageLedger) {
	s.usage = l
	activeUsage.Store(l)
}

// ObserveUsageWritten is the recorder's onWritten hook: it moves the usage series by a record the ledger accepted.
func ObserveUsageWritten(prices usage.Prices) func(usage.Record) {
	return func(r usage.Record) {
		model := ""
		if r.Outcome != usage.OutcomeRefused {
			model = r.Model
		}
		usageRequests.WithLabelValues(r.Tenant, model, r.Outcome).Inc()
		if r.InputTokens > 0 {
			usageTokens.WithLabelValues(r.Tenant, model, "input", r.UsageSource).Add(float64(r.InputTokens))
		}
		if r.OutputTokens > 0 {
			usageTokens.WithLabelValues(r.Tenant, model, "output", r.UsageSource).Add(float64(r.OutputTokens))
		}
		if c, ok := prices.Cost(r.Model, r.InputTokens, r.OutputTokens); ok && c > 0 {
			usageCost.WithLabelValues(r.Tenant, model).Add(c)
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
}

// startUsage begins a usage trace at handler entry and returns the writer the handler must use from then on, so a
// status the gateway writes itself is known for a refused request.
func (s *Server) startUsage(w http.ResponseWriter) (*usageTrace, http.ResponseWriter) {
	if s.usage == nil {
		return nil, w
	}
	cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
	s.usage.inflight.Add(1)
	s.usage.active.Add(1)
	return &usageTrace{ledger: s.usage, status: cw,
		rec: usage.Record{EntryID: newRequestID(), StartedAt: time.Now()}}, cw
}

func (u *usageTrace) identify(rid string) {
	if u != nil {
		u.rec.RequestID = rid
	}
}

func (u *usageTrace) tenant(t string) {
	if u != nil {
		u.rec.Tenant = t
	}
}

func (u *usageTrace) model(m string) {
	if u != nil {
		u.rec.Model = m
	}
}

// requestUsage asks the engine to end a stream with its usage object, unless the caller already said either way.
//
// Without it a stream from vLLM or SGLang carries no usage at all, and every streamed request would be billed from a
// count of content events.
// The caller then receives one extra chunk with empty choices before [DONE], which is the OpenAI stream shape for
// include_usage.
// A caller that set include_usage false is left alone and metered by counting.
// It also drops the caller's Accept-Encoding, because the meter reads the bytes as they pass and cannot read gzip.
func (u *usageTrace) requestUsage(r *http.Request, meta RequestMeta) error {
	if u == nil {
		return nil
	}
	r.Header.Del("Accept-Encoding")
	if !meta.Stream {
		return nil
	}
	var opts map[string]json.RawMessage
	return rewritePriority(r, func(fields map[string]json.RawMessage) {
		if raw, ok := fields["stream_options"]; ok && string(raw) != jsonNull {
			if json.Unmarshal(raw, &opts) != nil {
				return
			}
			if _, set := opts["include_usage"]; set {
				return
			}
		}
		if opts == nil {
			opts = map[string]json.RawMessage{}
		}
		opts["include_usage"] = json.RawMessage("true")
		b, err := json.Marshal(opts)
		if err != nil {
			return
		}
		fields["stream_options"] = b
	})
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
// A request with no tenant is not recorded, because there is nobody to bill and the ledger's rows are per tenant.
func (u *usageTrace) finish() {
	if u == nil {
		return
	}
	defer u.ledger.inflight.Done()
	defer u.ledger.active.Add(-1)
	if u.rec.Tenant == "" {
		return
	}
	r := u.rec
	r.EndedAt = time.Now()
	r.Status = u.status.code
	if u.final != 0 {
		r.Status = u.final
	}
	switch {
	case !u.forwarded:
		r.Outcome, r.UsageSource = usage.OutcomeRefused, usage.SourceNone
	default:
		reading := u.meter.Reading()
		r.InputTokens, r.OutputTokens, r.UsageSource = reading.InputTokens, reading.OutputTokens, reading.Source
		switch {
		case r.CutShort != "":
			r.Outcome = usage.OutcomeCutShort
		case r.Status >= 200 && r.Status < 400:
			r.Outcome = usage.OutcomeCompleted
		default:
			r.Outcome = usage.OutcomeFailed
		}
	}
	// A record the queue cannot take is counted lost by the recorder, which the lost-records series reports.
	_ = u.ledger.Recorder.Submit(r)
}
