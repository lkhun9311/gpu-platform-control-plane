package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/enginetls"
)

// A request an engine accepted and never answered is sent once more to another backend, after its first attempt is fenced off.
// docs/superpowers/specs/2026-12-28-fence-and-resend-design.md says which requests that covers and why the others are left alone.

// ResendConfig says when an unanswered request is sent again and how many may be.
type ResendConfig struct {
	// After is how long a streaming request may wait for the first byte of its answer; zero never sends a request again.
	After time.Duration
	// Share is how much of a resend each request pays for, so resends stay below this part of the requests.
	Share float64
	// Burst is how many resends may come at once after a quiet time.
	Burst int
}

// DefaultResendConfig is off, with the budget a gateway gets that turns it on and names no other.
func DefaultResendConfig() ResendConfig { return ResendConfig{Share: 0.1, Burst: 10} }

// wholeResend is one resend in the budget's unit.
// The budget counts in whole numbers, because ten times 0.1 is less than 1 in floating point.
const wholeResend = 1000

// Validate refuses a budget that would never allow a resend or never stop one.
func (c ResendConfig) Validate() error {
	switch {
	case c.After < 0:
		return fmt.Errorf("the resend bound must not be negative, got %s", c.After)
	case !(c.Share >= 1.0/wholeResend && c.Share <= 1):
		return fmt.Errorf("the resend share must be between %g and 1, got %g", 1.0/wholeResend, c.Share)
	// The budget earns in whole thousandths, so any other share would be rounded and earn at a rate nobody configured.
	// The tolerance is for a decimal such as 0.1, whose product with a thousand is not exactly a whole number.
	case math.Abs(c.Share*wholeResend-math.Round(c.Share*wholeResend)) > 1e-9:
		return fmt.Errorf("the resend share must be a whole number of thousandths, got %g", c.Share)
	case c.Burst < 1 || c.Burst > math.MaxInt32:
		return fmt.Errorf("the resend burst must be at least 1, got %d", c.Burst)
	}
	return nil
}

// ResendUnanswered turns resending on; it must be called before the first request.
func (s *Server) ResendUnanswered(c ResendConfig) error {
	if err := c.Validate(); err != nil {
		return err
	}
	s.resends = nil
	if c.After > 0 {
		s.resends = &resendBudgets{cfg: c, left: map[resendKey]int{}}
	}
	return nil
}

// resendKey is what one budget is kept for.
//
// A model in trouble must not spend another's budget.
// Streams have their own, because a long answer without a stream can reach the header timeout on a healthy engine, and such requests would leave nothing for the streams.
type resendKey struct {
	namespace, model string
	stream           bool
}

// resendBudgets bounds resends to a share of the requests, so an outage cannot double the load on what is left.
// It holds an entry per deployed model, because a request that resolved to no backend never gets here.
type resendBudgets struct {
	cfg  ResendConfig
	mu   sync.Mutex
	left map[resendKey]int
}

// earn adds a request's share to its budget.
func (b *resendBudgets) earn(k resendKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	full := b.cfg.Burst * wholeResend
	left, known := b.left[k]
	if !known {
		left = full
	}
	b.left[k] = min(full, left+int(math.Round(b.cfg.Share*wholeResend)))
}

// spend takes one resend and says whether there was one.
func (b *resendBudgets) spend(k resendKey) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left[k] < wholeResend {
		return false
	}
	b.left[k] -= wholeResend
	return true
}

// resendPhase is how far the first attempt had come, as the phase label of backendResends.
type resendPhase int32

const (
	phaseNotConnected resendPhase = iota
	phaseSending
	phaseNoHeader
	phaseNoContent
)

func (p resendPhase) String() string {
	return [...]string{"not_connected", "sending", "no_header", "no_content"}[p]
}

// The results of backendResends.
const (
	resendAnswered = "answered"
	resendFailed   = "failed"
	resendNoBudget = "no_budget"
)

var backendResends = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "backend_resends_total",
	Help: "Requests whose first backend gave no answer although it may have received them, by tenant, model, phase " +
		"(not_connected, sending, no_header or no_content) and result: answered or failed after being sent to a second backend, " +
		"or no_budget when they were not sent again.",
}, []string{"tenant", "model", "phase", "result"})

// resend is one request's right to be sent again; nil never sends it.
type resend struct {
	budgets *resendBudgets
	key     resendKey
	// after bounds the silence, and zero leaves the first attempt to the transport's own timeouts.
	after time.Duration

	mu sync.Mutex
	// due says that the first attempt failed in a way a resend answers, and phase how far it had come.
	due   bool
	phase resendPhase
	// sent says that the budget granted it.
	sent bool
}

// resendFor is the right to send a request to these targets again, or nil when there is none.
//
// One target gives none: the gateway knows a Service and not the engine behind it, so a second try there could reach the engine that just failed.
// A request that admission charged to one backend has one target too, and so has one whose engine was picked.
func (s *Server) resendFor(targets []*BackendRef, meta RequestMeta) *resend {
	if s.resends == nil || len(targets) < 2 {
		return nil
	}
	re := &resend{budgets: s.resends, key: resendKey{namespace: targets[0].Namespace, model: meta.Model, stream: meta.Stream}}
	// An engine says nothing of an answer without a stream until all of it is generated, so silence means nothing there.
	if meta.Stream {
		re.after = s.resends.cfg.After
	}
	s.resends.earn(re.key)
	return re
}

// grant records that a resend is due and says whether the budget allows it.
func (re *resend) grant(phase resendPhase) bool {
	re.mu.Lock()
	defer re.mu.Unlock()
	re.due, re.phase = true, phase
	re.sent = re.budgets.spend(re.key)
	return re.sent
}

// outcome is the phase and the result of a resend that was due, or two empty strings.
func (re *resend) outcome(code int, cut string) (phase, result string) {
	if re == nil {
		return "", ""
	}
	re.mu.Lock()
	defer re.mu.Unlock()
	switch {
	// A refusal while still connecting ends in the ordinary fallback, which needs no budget, so nothing was withheld.
	case !re.due || !re.sent && re.phase == phaseNotConnected:
		return "", ""
	case !re.sent:
		return re.phase.String(), resendNoBudget
	case servedByFallback(true, code) && cut == "":
		return re.phase.String(), resendAnswered
	default:
		return re.phase.String(), resendFailed
	}
}

// resent puts the outcome of a due resend where an operator looks for it.
func (s *Server) resent(re *resend, rs *requestSpan, tr *requestTrace, tenant, model string, code int, cut string) {
	phase, result := re.outcome(code, cut)
	if phase == "" {
		return
	}
	backendResends.WithLabelValues(tenant, model, phase, result).Inc()
	rs.span.SetAttributes(attribute.String("gateway.resend.phase", phase), attribute.String("gateway.resend.result", result))
	tr.resent(phase, result)
}

// firstAttempt is the transport of an attempt that another one may replace.
//
// It returns a stream only once its first byte is there, so until then nothing of it has left the gateway and the attempt can still be given up whole.
type firstAttempt struct {
	base  http.RoundTripper
	re    *resend
	phase atomic.Int32
	// cancel ends the attempt and closes its connection.
	// An answer that is passed on ends with the request's own context, which the handler always cancels.
	cancel context.CancelCauseFunc

	// mu decides between the answer beginning and the attempt being fenced, of which only one can happen.
	mu            sync.Mutex
	begun, fenced bool
	// answered says that the proxy was given a response, after which nothing may follow this attempt.
	answered bool
	// left is closed when the bound passed and no resend was granted.
	left chan struct{}
}

func newFirstAttempt(base http.RoundTripper, re *resend) *firstAttempt {
	return &firstAttempt{base: base, re: re, left: make(chan struct{})}
}

// reach records the furthest phase, because the hook for a written request can run after the response was read.
func (a *firstAttempt) reach(p resendPhase) {
	for {
		at := a.phase.Load()
		if at >= int32(p) || a.phase.CompareAndSwap(at, int32(p)) {
			return
		}
	}
}

func (a *firstAttempt) reached() resendPhase { return resendPhase(a.phase.Load()) }

// RoundTrip implements http.RoundTripper.
func (a *firstAttempt) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	a.cancel = cancel
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { a.reach(phaseSending) },
		WroteRequest: func(i httptrace.WroteRequestInfo) {
			if i.Err == nil {
				a.reach(phaseNoHeader)
			}
		},
	})
	if a.re.after > 0 {
		t := time.AfterFunc(a.re.after, func() { a.silent(ctx) })
		defer t.Stop()
	}
	resp, err := a.base.RoundTrip(req.WithContext(traced))
	if err != nil {
		err = a.failed(err)
		a.cancel(err)
		return nil, err
	}
	a.reach(phaseNoContent)
	// Any other status is the engine's answer, and its client gets it as it came.
	// Without a bound the header is not held either: the idle bound starts only once the client has it, so nothing would end the wait for a body that never comes.
	if resp.StatusCode < 200 || resp.StatusCode > 299 || a.re.after == 0 {
		if !a.answer() {
			return nil, a.drop(resp, nil)
		}
		return resp, nil
	}
	// The first read may still be under way when the proxy gets the response, and at the body's end it writes the trailers into resp.
	// So the proxy gets a copy, and begunBody hands the trailers over.
	out := *resp
	out.Trailer = resp.Trailer.Clone()
	body := &begunBody{ReadCloser: resp.Body, from: resp, to: &out, first: make(chan bodyRead, 1), cancel: a.cancel}
	out.Body = body
	go func() { body.first <- readSome(resp.Body) }()
	select {
	case first := <-body.first:
		if len(first.b) == 0 && !errors.Is(first.err, io.EOF) {
			return nil, a.drop(resp, fmt.Errorf("the response ended before its first byte: %w", first.err))
		}
		body.first <- first
	case <-a.left:
		// The bound passed and no resend was granted, so the client gets the header now and waits as it would without this transport.
	}
	if !a.answer() {
		_ = body.Close()
		return nil, a.failed(nil)
	}
	return &out, nil
}

// silent fences the attempt off if its answer has not begun and the budget allows another.
func (a *firstAttempt) silent(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A client that left needs no second engine, and a lost lease or a failed attempt no fence.
	if a.begun || ctx.Err() != nil {
		return
	}
	if !a.re.grant(a.reached()) {
		close(a.left)
		return
	}
	a.fenced = true
	a.cancel(a.silence())
}

// silence is the error of a fenced attempt; it is a timeout, so it reads as 504 wherever it reaches a client.
func (a *firstAttempt) silence() error {
	return fmt.Errorf("the engine gave no answer within %s and its attempt was ended: %w", a.re.after, os.ErrDeadlineExceeded)
}

// begin settles that the answer has begun, unless the attempt was fenced first.
func (a *firstAttempt) begin() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.begun = !a.fenced
	return a.begun
}

// answer is begin for a response the proxy is about to be given.
func (a *firstAttempt) answer() bool {
	a.answered = a.begin()
	return a.answered
}

// failed ends the attempt, so a bound that passes later asks for nothing, and returns why it ended.
func (a *firstAttempt) failed(err error) error {
	if a.begin() {
		return err
	}
	return a.silence()
}

// drop closes a response nobody will be given.
func (a *firstAttempt) drop(resp *http.Response, err error) error {
	err = a.failed(err)
	a.cancel(err)
	_ = resp.Body.Close()
	return err
}

// mayResend decides whether the request may go to the next backend after this attempt ended in err.
//
// It runs after the attempt has returned, so nothing of it is running any more.
// A nil attempt is one that no resend was arranged for.
func (a *firstAttempt) mayResend(ctx context.Context, err error) bool {
	if a == nil || a.answered || ctx.Err() != nil {
		return false
	}
	// These are the gateway's own refusals and not an engine's silence, so another engine must not be a way around them.
	if grantEnded(err) || enginetls.ErrorCode(err) != "" {
		return false
	}
	a.mu.Lock()
	fenced := a.fenced
	a.mu.Unlock()
	if fenced {
		return true
	}
	// A failure to connect that was not a failed dial is not understood, and is left as it was.
	if a.reached() == phaseNotConnected {
		return false
	}
	// Asked even when the budget refused this request at the bound.
	// That was a guess from silence, and this is a connection known to be gone, whose client gets an error if nothing is sent again.
	return a.re.grant(a.reached())
}

// bodyRead is what one read of a body gave.
type bodyRead struct {
	b   []byte
	err error
}

// readSome reads until the body gives a byte or ends.
func readSome(r io.Reader) bodyRead {
	b := make([]byte, 4096)
	for {
		if n, err := r.Read(b); n > 0 || err != nil {
			return bodyRead{b: b[:n], err: err}
		}
	}
}

// begunBody is a response body whose first read is already under way.
type begunBody struct {
	io.ReadCloser
	// from is the engine's response and to the copy the proxy has.
	from, to *http.Response
	first    chan bodyRead
	cancel   context.CancelCauseFunc
	// got says that first was received, and head is what is left of it.
	got  bool
	head bodyRead
}

func (b *begunBody) Read(p []byte) (int, error) {
	if !b.got {
		b.head, b.got = <-b.first, true
	}
	if len(b.head.b) > 0 {
		n := copy(p, b.head.b)
		b.head.b = b.head.b[n:]
		return n, nil
	}
	n, err := 0, b.head.err
	if err == nil {
		n, err = b.ReadCloser.Read(p)
	}
	if err != nil {
		b.to.Trailer = b.from.Trailer
	}
	return n, err
}

// Close ends the first read before it closes the body, because the two must not run at once.
func (b *begunBody) Close() error {
	if !b.got {
		b.cancel(context.Canceled)
		b.head, b.got = <-b.first, true
	}
	return b.ReadCloser.Close()
}
