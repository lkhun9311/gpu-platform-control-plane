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
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The names every service writes these identifiers under, so one query finds a request in all of them
// (docs/superpowers/specs/2026-12-27-incident-reconstruction-design.md).
const (
	LogRequestID = "request_id"
	LogTraceID   = "trace_id"
	LogTenant    = "tenant"
	LogEntryID   = "entry_id"
)

// The request lines' messages, which internal/incident reads back.
const (
	LogAccepted  = "request accepted"
	LogForwarded = "request handed to backend"
	LogFinished  = "request finished"
	// LogWithheld says that lines of a tenant, or of requests without one, were left out, and LogLeftOut how many.
	LogWithheld = "request lines withheld"
	LogLeftOut  = "lines_left_out"
)

// What makes a lost request line visible in the store, without the process that wrote it or its Pod.
//
// Every request line carries its writer, one random ID for each process, and its number, which counts from one without a
// break, so a number that is missing between two stored ones is a line that was lost.
// A number cannot show what is missing after the last stored one, so a process also writes a mark at a fixed interval, and
// says when it ends: a writer that went quiet without saying so has lines that may be missing.
const (
	LogWriter = "log_writer"
	LogLineNo = "line_no"
	LogOpened = "request log opened"
	LogMark   = "request log mark"
	LogClosed = "request log closed"
	// LogMarkEvery is how long a living process stays without a line at most.
	LogMarkEvery = 10 * time.Second
)

// numberedLines writes every request line of this process, each with the writer and the next number.
type numberedLines struct {
	mu     sync.Mutex
	out    *slog.Logger
	n      int64
	closed bool
	mark   *time.Timer
	// open counts the requests that may still write a line.
	open int
	// owed writes the lines that somebody still has to write before the last one; nil when nobody has.
	owed func()
}

var requestLogLines = promauto.With(metrics.Registry).NewCounterVec(prometheus.CounterOpts{
	Name: metricPrefix + "request_log_lines_total",
	Help: "Request log lines this process wrote; the series exists only with --request-log, and the log store must hold a line of every Pod that has it.",
}, nil)

// write holds the lock over the write itself, so the lines are in the file in the order of their numbers.
func (l *numberedLines) write(msg string, attrs ...slog.Attr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.locked(msg, attrs...)
}

func (l *numberedLines) locked(msg string, attrs ...slog.Attr) {
	l.n++
	requestLogLines.WithLabelValues().Inc()
	l.out.LogAttrs(context.Background(), slog.LevelInfo, msg, append(attrs, slog.Int64(LogLineNo, l.n))...)
}

// say writes msg now and a mark after every interval from then on, until close.
func (l *numberedLines) say(msg string, every time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.locked(msg)
	l.mark = time.AfterFunc(every, func() { l.say(LogMark, every) })
}

// enter counts a request that will write lines, until leave.
// It refuses one after the last line, because what such a request wrote would come after the end that a reader trusts.
func (l *numberedLines) enter() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.open++
	return true
}

func (l *numberedLines) leave() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.open--
}

// close waits until no request is open and says that no line is expected after this one.
//
// A drain that ran out of time leaves handlers that were cut but have not returned.
// The last line of one can come after the end or never, and a reader who sees the end does not look for it.
// So when ctx ends first the end is not written, and the store shows a process that went quiet.
func (l *numberedLines) close(ctx context.Context) error {
	for {
		open := l.end()
		if open == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d requests may still write a line, so the request log does not say that it ended", open)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// end writes what is still owed and then the last line if no request is open, and returns how many are.
func (l *numberedLines) end() int {
	if open, closed := l.state(); open > 0 || closed {
		return open
	}
	// It writes lines, so it cannot run under the lock, and a request can come in meanwhile.
	if l.owed != nil {
		l.owed()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.open > 0 || l.closed {
		return l.open
	}
	l.closed = true
	l.mark.Stop()
	l.locked(LogClosed)
	return 0
}

func (l *numberedLines) state() (open int, closed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open, l.closed
}

// plainRequestID is long enough for a UUID, a trace ID and a prefix with a counter, and too short for a text or a JWT.
var plainRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// MaskedInLogs is what config/incident-logs/collector-config.yaml masks in every line and attribute.
// A test holds the two equal.
const MaskedInLogs = `(?i)bearer\s+\S+|gpk_[A-Za-z0-9_-]+|eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`

var maskedInLogs = regexp.MustCompile(MaskedInLogs)

// StoredRequestID is the form of a caller's X-Request-Id that goes on log lines.
//
// The id arrives before the caller is authenticated, so only a short plain one is kept as it is.
// One the collector would mask is not kept either, because the stored line could not be found by it.
// Any other is replaced by its SHA-256, which still finds the request for whoever knows the id and stores none of it.
// A colon is not a plain character, so a kept id never looks like a hash.
// The header itself is not changed: the caller and the engine see what was sent.
func StoredRequestID(id string) string {
	if plainRequestID.MatchString(id) && !maskedInLogs.MatchString(id) {
		return id
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(id)))
}

// LedgerRequestID is the form of a caller's X-Request-Id that the usage ledger keeps.
//
// The id is kept as it is when it fits a row.
// One that is too long is never cut, because two ids can agree in what a cut leaves, and one that is not UTF-8 would
// have its bytes replaced on the way.
// Both become the hash the log lines use, and so does an id that looks like such a hash, so no two ids share a row's key.
func LedgerRequestID(id string) string {
	if len(id) <= usage.MaxIDBytes && utf8.ValidString(id) && !strings.HasPrefix(id, "sha256:") {
		return id
	}
	return StoredRequestID(id)
}

// requestLog writes one request's lines and gives every other line of the request the same identifiers.
//
// The identifiers go on every line whether or not the request lines are on.
// No method takes the request, its headers or its body, so a credential or a prompt has no way into a line.
type requestLog struct {
	out     *numberedLines
	budget  *lineBudget
	rs      *requestSpan
	began   time.Time
	entryID string
	tenant  string
	// listed says that the first line is written; without it the request has used none of its tenant's budget.
	listed bool
	// model stays empty until a deployment serving it was found, because until then it is any text the caller sent.
	model, backend, reason, cut string
	status                      *codeWriter
	final                       int
	requestID, traceID          string
}

// These bound what requests that ask no backend write, on each replica, so that they do not push the lines of others out
// of the store's 2 GiB before its seven days end; the design does the sum.
//
// A request without a tenant writes one line, and a tenant's refused request two.
// A request that is handed to a backend is not bounded here: its tenant's rate limit let it through, and its lines are the
// evidence of what may have been charged.
const (
	namelessPerSecond = 5
	refusedPerSecond  = 0.5
	// requestBurst is how many requests of either kind may come at once.
	requestBurst = 50
	noticeEvery  = 10 * time.Second
)

var requestLinesWithheld = promauto.With(metrics.Registry).NewCounter(prometheus.CounterOpts{
	Name: metricPrefix + "request_lines_withheld_total",
	Help: "Request lines not written because too many requests without a tenant, or refused ones of one tenant, came at once; a request handed to a backend always has its lines.",
})

// lineBudget is how many lines of requests that ask no backend may still be written, for each tenant and for no tenant.
// Each tenant has its own, so one tenant's refusals never withhold another's lines.
// It holds an entry for each tenant whose budget is not full or whose withheld lines are not all told, and forgets the rest.
type lineBudget struct {
	out         *numberedLines
	noticeEvery time.Duration
	mu          sync.Mutex
	byTenant    map[string]*tenantLines
	// swept is when forgetIdle last went through byTenant.
	swept time.Time
	// now is the clock; nil is the wall clock.
	now func() time.Time
	// settled says that the process is ending, so a notice is written at once and none is left for later.
	settled bool
}

// clock reads now, or the wall clock when a test set none.
func (b *lineBudget) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// forgetIdle drops every tenant whose budget has refilled completely and who has no notice owed; the caller holds mu.
// A full budget and a new one are the same, so a tenant that comes back may write what it could have written anyway.
// One with lines still untold is kept, because the notice that names them is written from its entry.
func (b *lineBudget) forgetIdle(now time.Time) {
	if now.Sub(b.swept) < idleSweepEvery {
		return
	}
	b.swept = now
	for tenant, t := range b.byTenant {
		if !t.telling && t.untold == 0 && t.left+now.Sub(t.at).Seconds()*perSecond(tenant) >= requestBurst {
			delete(b.byTenant, tenant)
		}
	}
}

// tenantLines is a token bucket that can be given a token back, which rate.Limiter does not do for one already spent.
type tenantLines struct {
	left float64
	at   time.Time
	// untold counts withheld lines no notice has named yet, and telling says that a later notice will.
	untold  int
	telling bool
}

func perSecond(tenant string) float64 {
	if tenant == "" {
		return namelessPerSecond
	}
	return refusedPerSecond
}

// of returns the tenant's bucket; the caller holds mu.
func (b *lineBudget) of(tenant string) *tenantLines {
	t := b.byTenant[tenant]
	if t == nil {
		t = &tenantLines{left: requestBurst, at: b.clock()}
		b.byTenant[tenant] = t
	}
	return t
}

// take spends one request's lines and says whether there was room for them.
func (b *lineBudget) take(tenant string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock()
	b.forgetIdle(now)
	t := b.of(tenant)
	t.left = min(requestBurst, t.left+now.Sub(t.at).Seconds()*perSecond(tenant))
	t.at = now
	if t.left < 1 {
		return false
	}
	t.left--
	return true
}

// giveBack returns what take spent, for a request that turned out to reach a backend.
func (b *lineBudget) giveBack(tenant string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.of(tenant)
	t.left = min(requestBurst, t.left+1)
}

// withhold counts n lines that were not written, and has the lines say so, because a reader of the store sees no metric.
// The first notice is written at once, as a killed process writes no later one, and the next ones once per interval.
func (b *lineBudget) withhold(tenant string, n int) {
	requestLinesWithheld.Add(float64(n))
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.of(tenant)
	t.untold += n
	if !t.telling || b.settled {
		b.tell(tenant, t)
	}
}

// tell writes what is untold and comes back after the interval; the caller holds mu.
func (b *lineBudget) tell(tenant string, t *tenantLines) {
	t.telling = t.untold > 0
	if !t.telling {
		return
	}
	b.out.write(LogWithheld, slog.String(LogTenant, tenant), slog.Int(LogLeftOut, t.untold))
	t.untold = 0
	time.AfterFunc(b.noticeEvery, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.tell(tenant, t)
	})
}

// settle writes the notices that wait for their interval, because none may come after the line that ends the log.
// A timer that is still running finds nothing left to tell.
func (b *lineBudget) settle() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.settled = true
	for tenant, t := range b.byTenant {
		b.tell(tenant, t)
	}
}

// LogRequests writes three lines per request to w: accepted, handed to a backend, finished.
//
// They do not go through the process logger, because that one samples repeated messages above a hundred a second, and
// a dropped line would read as a request that never came.
//
// Lines of requests that ask no backend are the exception: they are bounded, and a line says how many were left out.
//
// The function it returns waits for the requests that are open and writes the last line.
// A process that ends without that line looks, in the store, like one whose last lines were lost.
func (s *Server) LogRequests(w io.Writer) func(context.Context) error {
	out := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		// The names and the lower-case level the process logger's JSON encoder uses, so the store holds one shape.
		if len(groups) == 0 && a.Key == slog.TimeKey {
			return slog.String("ts", a.Value.Time().UTC().Format(time.RFC3339Nano))
		}
		if len(groups) == 0 && a.Key == slog.LevelKey {
			return slog.String("level", "info")
		}
		return a
	}})).With(LogWriter, newRequestID())
	s.requestLines = &numberedLines{out: out}
	s.requestLines.say(LogOpened, LogMarkEvery)
	s.lineBudget = &lineBudget{out: s.requestLines, noticeEvery: noticeEvery, byTenant: map[string]*tenantLines{}}
	s.requestLines.owed = s.lineBudget.settle
	return s.requestLines.close
}

// startRequestLog begins the request's lines and puts the identifiers on its context's logger.
func (s *Server) startRequestLog(rs *requestSpan, ut *usageTrace, status *codeWriter, rid string) *requestLog {
	l := &requestLog{out: s.requestLines, budget: s.lineBudget, rs: rs, began: time.Now(), status: status, requestID: StoredRequestID(rid)}
	// The ledger's own entry id when there is one, because a request id can name several handlings and only the entry
	// id joins a line to a usage row and an invoice line.
	if ut != nil {
		l.entryID = ut.rec.EntryID
	} else {
		l.entryID = newRequestID()
	}
	// An unsampled trace is never exported, so its id would send a reader after a trace that does not exist.
	if sc := rs.span.SpanContext(); sc.HasTraceID() && sc.IsSampled() {
		l.traceID = sc.TraceID().String()
	}
	kv := []any{"request_id", l.requestID, "entry_id", l.entryID}
	if l.traceID != "" {
		kv = append(kv, "trace_id", l.traceID)
	}
	rs.ctx = log.IntoContext(rs.ctx, log.FromContext(rs.ctx).WithValues(kv...))
	return l
}

// accepted records the tenant and writes the first line.
// It returns the context whose logger names the tenant from here on.
func (l *requestLog) accepted(tenant string) context.Context {
	l.tenant = tenant
	l.rs.ctx = log.IntoContext(l.rs.ctx, log.FromContext(l.rs.ctx).WithValues("tenant", tenant))
	if l.out != nil && l.budget.take(tenant) {
		l.write(LogAccepted)
		l.listed = true
	}
	return l.rs.ctx
}

// forwarded writes the line that says a backend was asked, before it is asked: a gateway killed during the answer leaves
// this as its last word on the request.
func (l *requestLog) forwarded(model, backend string) {
	l.model, l.backend = model, backend
	switch {
	case l.out == nil:
		return
	case l.listed:
		l.budget.giveBack(l.tenant)
	default:
		// Its first line was held back until it was known that a backend is asked.
		l.write(LogAccepted)
		l.listed = true
	}
	l.write(LogForwarded, slog.String("model", model), slog.String("backend", backend))
}

// movedTo keeps the backend the current attempt goes to, so the last line names the one that answered and not the first that was asked.
func (l *requestLog) movedTo(backend string) { l.backend = backend }

// decided keeps the admission reason, one of the admitters' fixed words.
func (l *requestLog) decided(reason string) { l.reason = reason }

// outcome records the status the proxy stage resolved and why a started response ended early, if it did.
func (l *requestLog) outcome(code int, cut string) { l.final, l.cut = code, cut }

// finish writes the last line; it runs on every way out of the handler, a panic included.
func (l *requestLog) finish() {
	if l.out == nil {
		return
	}
	switch {
	case l.tenant == "" && !l.budget.take(""):
		l.budget.withhold("", 1)
		return
	case l.tenant != "" && !l.listed:
		// The first line was not written either.
		l.budget.withhold(l.tenant, 2)
		return
	}
	// Nothing was written when the handler panicked before an answer, and the writer's default 200 would claim one.
	status := 0
	if l.status.wrote {
		status = l.status.code
	}
	if l.final != 0 {
		status = l.final
	}
	l.write(LogFinished,
		slog.Int("status", status),
		slog.Bool("forwarded", l.backend != ""),
		slog.String("cut_short", l.cut),
		slog.String("reason", l.reason),
		slog.String("model", l.model),
		slog.String("backend", l.backend),
		slog.Int64("duration_ms", time.Since(l.began).Milliseconds()))
}

func (l *requestLog) write(msg string, attrs ...slog.Attr) {
	all := make([]slog.Attr, 0, 4+len(attrs))
	all = append(all, slog.String(LogRequestID, l.requestID), slog.String(LogEntryID, l.entryID),
		slog.String(LogTraceID, l.traceID), slog.String(LogTenant, l.tenant))
	l.out.write(msg, append(all, attrs...)...)
}
