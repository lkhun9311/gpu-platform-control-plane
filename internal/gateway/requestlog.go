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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/time/rate"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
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
)

// plainRequestID is long enough for a UUID, a trace ID and a prefix with a counter, and too short for a text or a JWT.
var plainRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// StoredRequestID is the form of a caller's X-Request-Id that goes on log lines.
//
// The id arrives before the caller is authenticated, so only a short plain one is kept as it is.
// Any other is replaced by its SHA-256, which still finds the request for whoever knows the id and stores none of it.
// A colon is not a plain character, so a kept id never looks like a hash.
// The header itself is not changed: the caller and the engine see what was sent.
func StoredRequestID(id string) string {
	if plainRequestID.MatchString(id) {
		return id
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(id)))
}

// requestLog writes one request's lines and gives every other line of the request the same identifiers.
//
// The identifiers go on every line whether or not the request lines are on.
// No method takes the request, its headers or its body, so a credential or a prompt has no way into a line.
type requestLog struct {
	out *slog.Logger
	// nameless bounds the lines written before a tenant is known.
	nameless *rate.Limiter
	rs       *requestSpan
	began    time.Time
	entryID  string
	tenant   string
	// model stays empty until a deployment serving it was found, because until then it is any text the caller sent.
	model, backend, reason, cut string
	status                      *codeWriter
	final                       int
	requestID, traceID          string
}

// A request without a tenant writes one line, and these bound how many of them a replica writes.
// Five a second are three million in the store's seven days, which leaves 700 bytes of its 2 GiB for each.
// A stored line takes less than that once compressed, so callers nobody knows do not push a tenant's lines out of it.
const (
	namelessPerSecond = 5
	namelessBurst     = 50
)

var requestLinesWithheld = promauto.With(metrics.Registry).NewCounter(prometheus.CounterOpts{
	Name: metricPrefix + "request_lines_withheld_total",
	Help: "Request lines not written because too many requests without a tenant came at once; a tenant's are always written.",
})

// LogRequests writes three lines per request to w: accepted, handed to a backend, finished.
//
// They do not go through the process logger, because that one samples repeated messages above a hundred a second, and
// a dropped line would read as a request that never came.
//
// Lines of requests without a tenant are the exception: they are bounded, and what is left out is counted.
func (s *Server) LogRequests(w io.Writer) {
	s.namelessLines = rate.NewLimiter(namelessPerSecond, namelessBurst)
	s.requestLines = slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		// The names and the lower-case level the process logger's JSON encoder uses, so the store holds one shape.
		if len(groups) == 0 && a.Key == slog.TimeKey {
			return slog.String("ts", a.Value.Time().UTC().Format(time.RFC3339Nano))
		}
		if len(groups) == 0 && a.Key == slog.LevelKey {
			return slog.String("level", "info")
		}
		return a
	}}))
}

// startRequestLog begins the request's lines and puts the identifiers on its context's logger.
func (s *Server) startRequestLog(rs *requestSpan, ut *usageTrace, status *codeWriter, rid string) *requestLog {
	l := &requestLog{out: s.requestLines, nameless: s.namelessLines, rs: rs, began: time.Now(), status: status, requestID: StoredRequestID(rid)}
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
	l.write(LogAccepted)
	return l.rs.ctx
}

// forwarded writes the line that says a backend was asked, before it is asked: a gateway killed during the answer leaves
// this as its last word on the request.
func (l *requestLog) forwarded(model, backend string) {
	l.model, l.backend = model, backend
	l.write(LogForwarded, slog.String("model", model), slog.String("backend", backend))
}

// decided keeps the admission reason, one of the admitters' fixed words.
func (l *requestLog) decided(reason string) { l.reason = reason }

// outcome records the status the proxy stage resolved and why a started response ended early, if it did.
func (l *requestLog) outcome(code int, cut string) { l.final, l.cut = code, cut }

// finish writes the last line; it runs on every way out of the handler, a panic included.
func (l *requestLog) finish() {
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
	if l.out == nil {
		return
	}
	if l.tenant == "" && !l.nameless.Allow() {
		requestLinesWithheld.Inc()
		return
	}
	all := make([]slog.Attr, 0, 4+len(attrs))
	all = append(all, slog.String(LogRequestID, l.requestID), slog.String(LogEntryID, l.entryID),
		slog.String(LogTraceID, l.traceID), slog.String(LogTenant, l.tenant))
	l.out.LogAttrs(context.Background(), slog.LevelInfo, msg, append(all, attrs...)...)
}
