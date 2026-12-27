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
package incident

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// Endpoint is one source's address and the Authorization header it wants; an empty URL is a source nobody configured.
type Endpoint struct{ URL, Authorization string }

// Sources is where the evidence is read from.
type Sources struct {
	Logs, Traces, Usage, Billing Endpoint
	Client                       *http.Client
	// GatewayNamespace is where the gateway runs; a line from anywhere else is no evidence of a handling.
	GatewayNamespace string
}

// Ask is the question: a request ID, which only finds candidates, and what narrows them to one tenant or one handling.
type Ask struct{ RequestID, Tenant, EntryID string }

// Event is one entry of the timeline.
type Event struct {
	At      time.Time `json:"at"`
	Source  string    `json:"source"`
	EntryID string    `json:"entryId,omitempty"`
	Text    string    `json:"text"`
}

// HandlingReport is one handling with its verdict.
type HandlingReport struct {
	EntryID string `json:"entryId"`
	Tenant  string `json:"tenant"`
	Cause   string `json:"cause"`
	Judged
}

// Report is what the command prints.
type Report struct {
	RequestID string            `json:"requestId"`
	Tenant    string            `json:"tenant,omitempty"`
	EntryID   string            `json:"entryId,omitempty"`
	Sources   map[string]Source `json:"sources"`
	Gaps      []string          `json:"ledgerGaps"`
	Timeline  []Event           `json:"timeline"`
	Handlings []HandlingReport  `json:"handlings"`
	Judged
}

const (
	mostLines  = 1000
	mostAround = 40
	// around is how far before and after the request its neighbours' lines are read, to show an engine or a pull that
	// failed then.
	around = time.Minute
)

// ReadAuthorization turns a credential file into a header: "user:password" is Basic, and anything else a bearer token.
// The credential comes from a file and not a flag, because a flag is readable in the process list.
func ReadAuthorization(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(b))
	switch {
	case v == "":
		return "", fmt.Errorf("%s is empty", path)
	case strings.Contains(v, ":"):
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(v)), nil
	default:
		return "Bearer " + v, nil
	}
}

func (s Sources) get(ctx context.Context, e Endpoint, path string, q url.Values) ([]byte, error) {
	if e.URL == "" {
		return nil, errors.New("no address was given for it")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(e.URL, "/")+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if e.Authorization != "" {
		req.Header.Set("Authorization", e.Authorization)
	}
	resp, err := cmp.Or(s.Client, http.DefaultClient).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("it answered %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// logLine is a stored line; the store returns every field as a string.
type logLine map[string]string

func (l logLine) at() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, l["_time"])
	return t
}

// lines returns the stored lines in time order, and whether the answer was as long as it may be, so there can be more.
func (s Sources) lines(ctx context.Context, query string, limit int) ([]logLine, bool, error) {
	b, err := s.get(ctx, s.Logs, "/select/logsql/query", url.Values{"query": {query}, "limit": {strconv.Itoa(limit)}})
	if err != nil {
		return nil, false, err
	}
	var out []logLine
	sent := 0
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		l := logLine{}
		if err := json.Unmarshal(sc.Bytes(), &l); err != nil {
			return nil, false, fmt.Errorf("its answer is not JSON lines: %w", err)
		}
		sent++
		// A collector that restarted reads a file again, so the same line can be stored twice.
		if !slices.ContainsFunc(out, func(o logLine) bool {
			return o["_time"] == l["_time"] && o["_msg"] == l["_msg"] && o["pod"] == l["pod"] && o[gateway.LogEntryID] == l[gateway.LogEntryID]
		}) {
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b logLine) int { return a.at().Compare(b.at()) })
	return out, sent >= limit, sc.Err()
}

type usageAnswer struct {
	Entries   []Row `json:"entries"`
	Truncated bool  `json:"truncated"`
	Sources   []struct {
		Source     string     `json:"source"`
		CaughtUpAt *time.Time `json:"caughtUpAt"`
		Gaps       []struct {
			From   time.Time  `json:"from"`
			To     *time.Time `json:"to"`
			Reason string     `json:"reason"`
		} `json:"gaps"`
	} `json:"sources"`
}

// state is a source's state from its error and from whether it held anything.
func state(err error, held bool, empty string) Source {
	switch {
	case err != nil:
		return Source{Missing, err.Error()}
	case !held:
		return Source{Empty, empty}
	default:
		return Source{State: Answered}
	}
}

// gatewayWrote says whether a line may name a handling and its tenant.
// The collector sets both fields from the log file's path, so they are not the line's own claim.
func (s Sources) gatewayWrote(l logLine) bool {
	return l["service"] == "gateway" && l["namespace"] == s.GatewayNamespace
}

// found is what the logs and the ledger hold under the request ID, before it is narrowed to what was asked.
type found struct {
	byID  map[string]*Handling
	order []string
}

func (f *found) handling(id string) *Handling {
	if f.byID[id] == nil {
		f.byID[id], f.order = &Handling{EntryID: id}, append(f.order, id)
	}
	return f.byID[id]
}

func (s Sources) find(lines []logLine, rows []Row) *found {
	f := &found{byID: map[string]*Handling{}}
	for _, l := range lines {
		if l[gateway.LogEntryID] == "" || !s.gatewayWrote(l) {
			continue
		}
		h := f.handling(l[gateway.LogEntryID])
		h.Tenant = cmp.Or(h.Tenant, l[gateway.LogTenant])
		if l["_msg"] == gateway.LogFinished {
			code, _ := strconv.Atoi(l["status"])
			h.Finish = &Finish{Status: code, Forwarded: l["forwarded"] != "false", CutShort: l["cut_short"], Reason: l["reason"]}
		}
	}
	for _, e := range rows {
		h := f.handling(e.EntryID)
		h.Disputed = h.Tenant != "" && h.Tenant != e.Tenant
		h.Row, h.Tenant = &e, e.Tenant
	}
	return f
}

// about says whether a handling belongs to the question.
//
// One with no tenant and no end stays in a tenant's question, because the line that named its tenant can be the one lost.
// A finish line always names the tenant if there was one, so with it a handling without a tenant is nobody's.
func (a Ask) about(h *Handling) bool {
	return (a.EntryID == "" || h.EntryID == a.EntryID) &&
		(a.Tenant == "" || h.Tenant == a.Tenant || h.Disputed || h.Tenant == "" && h.Finish == nil)
}

// Investigate reads every source and judges what was asked.
// A source that fails is reported and never stops the others, because an incident often takes one of them with it.
func Investigate(ctx context.Context, s Sources, a Ask) Report {
	r := Report{RequestID: a.RequestID, Tenant: a.Tenant, EntryID: a.EntryID, Sources: map[string]Source{}}
	query := gateway.LogRequestID + ":=" + strconv.Quote(gateway.StoredRequestID(a.RequestID))
	if a.EntryID != "" {
		query += " " + gateway.LogEntryID + ":=" + strconv.Quote(a.EntryID)
	}
	lines, more, logsErr := s.lines(ctx, query, mostLines)

	// The ledger keeps the id as it was sent, up to its bound, because it holds only authenticated requests.
	inLedger := a.RequestID
	if len(inLedger) > maxRequestID {
		inLedger = strings.ToValidUTF8(inLedger[:maxRequestID], "")
	}
	var u usageAnswer
	b, usageErr := s.get(ctx, s.Usage, "/api/v1/usage/requests", url.Values{"requestId": {inLedger}})
	if usageErr == nil {
		usageErr = json.Unmarshal(b, &u)
	}

	f := s.find(lines, u.Entries)
	f.order = slices.DeleteFunc(f.order, func(id string) bool { return !a.about(f.byID[id]) })
	narrowed := a.Tenant != "" || a.EntryID != ""

	traces := map[string]bool{}
	var from, to time.Time
	seen := func(t time.Time) {
		if from.IsZero() || t.Before(from) {
			from = t
		}
		if t.After(to) {
			to = t
		}
	}
	logged, recorded := false, false
	for _, l := range lines {
		id := l[gateway.LogEntryID]
		asked := slices.Contains(f.order, id)
		if s.gatewayWrote(l) && asked {
			logged = true
			seen(l.at())
			traces[l[gateway.LogTraceID]] = true
		}
		// Another tenant's lines are not part of a narrowed answer.
		if asked || !narrowed {
			r.Timeline = append(r.Timeline, Event{l.at(), "log " + strconv.Quote(l["service"]), id, describe(l)})
		}
	}
	for _, e := range u.Entries {
		if !slices.Contains(f.order, e.EntryID) {
			continue
		}
		recorded = true
		seen(e.StartedAt)
		seen(e.EndedAt)
		traces[e.TraceID] = true
		r.Timeline = append(r.Timeline, Event{e.EndedAt, "usage", e.EntryID, fmt.Sprintf("%q, status %d, cut short by %q, %d tokens in and %d out (%q)",
			e.Outcome, e.Status, e.CutShort, e.InputTokens, e.OutputTokens, e.Accuracy)})
	}
	for _, src := range u.Sources {
		if src.CaughtUpAt == nil || src.CaughtUpAt.Before(to) {
			r.Gaps = append(r.Gaps, fmt.Sprintf("%q: not read past the request's end yet, so a row can still arrive", src.Source))
		}
		for _, g := range src.Gaps {
			if !to.IsZero() && g.From.Before(to.Add(around)) && (g.To == nil || g.To.After(from)) {
				r.Gaps = append(r.Gaps, fmt.Sprintf("%q: rows from %s may be missing: %q", src.Source, g.From.Format(time.RFC3339), g.Reason))
			}
		}
	}

	r.Sources["logs"] = state(logsErr, logged, "the store answered and holds no line the gateway wrote about it")
	r.Sources["usage"] = state(usageErr, recorded, "the ledger answered and holds no row of it")
	r.Sources["trace"] = s.trace(ctx, traces, &r)
	r.Sources["invoice"] = s.invoices(ctx, f.order, f.byID, &r)
	if !from.IsZero() && r.Sources["logs"].State != Missing {
		s.neighbours(ctx, from, to, &r)
	}
	slices.SortStableFunc(r.Timeline, func(a, b Event) int { return a.At.Compare(b.At) })

	ev := Evidence{Logs: r.Sources["logs"], Usage: r.Sources["usage"], Truncated: more || u.Truncated, Gaps: r.Gaps}
	for _, id := range f.order {
		ev.Handlings = append(ev.Handlings, *f.byID[id])
	}
	var each []Judged
	r.Judged, each = Decide(ev)
	for i, h := range ev.Handlings {
		r.Handlings = append(r.Handlings, HandlingReport{h.EntryID, h.Tenant, cause(h, ev.Logs), each[i]})
	}
	return r
}

// maxRequestID is the ledger's own bound on a request id.
const maxRequestID = 256

// cause says why the handling ended as it did, from the gateway's finish line or, without one, the usage row.
func cause(h Handling, logs Source) string {
	cut, status := "", 0
	switch {
	case h.Finish != nil:
		cut, status = h.Finish.CutShort, h.Finish.Status
	case h.Row != nil:
		cut, status = h.Row.CutShort, h.Row.Status
	case logs.State == Answered:
		return "the gateway accepted it and no end is stored: it is still running, its gateway was killed, or the line was lost"
	default:
		return "not known"
	}
	switch {
	case cut != "":
		return fmt.Sprintf("the response had started and was cut short by: %q", cut)
	case h.Finish != nil && !h.Finish.Forwarded:
		return fmt.Sprintf("the gateway refused it with %d and asked no backend, for the reason %q", status, h.Finish.Reason)
	case status >= 400:
		return fmt.Sprintf("it ended with status %d", status)
	default:
		return fmt.Sprintf("it ended with status %d and was not cut short", status)
	}
}

// describe quotes every value, because a stored string is somebody's text and must not be able to look like the report's own.
func describe(l logLine) string {
	var out strings.Builder
	out.WriteString(strconv.Quote(l["_msg"]))
	for _, k := range []string{"status", "cut_short", "reason", "model", "backend", "duration_ms", "error", "pod"} {
		if l[k] != "" {
			out.WriteString(" " + k + "=" + strconv.Quote(l[k]))
		}
	}
	return out.String()
}

func (s Sources) trace(ctx context.Context, ids map[string]bool, r *Report) Source {
	delete(ids, "")
	if len(ids) == 0 {
		return Source{Empty, "no source that answered names a sampled trace of this request"}
	}
	var failed error
	held := false
	for id := range ids {
		var a struct {
			Data []struct {
				Spans []struct {
					OperationName string `json:"operationName"`
					StartTime     int64  `json:"startTime"`
					Duration      int64  `json:"duration"`
					Tags          []struct {
						Key   string `json:"key"`
						Value any    `json:"value"`
					} `json:"tags"`
				} `json:"spans"`
			} `json:"data"`
		}
		b, err := s.get(ctx, s.Traces, "/api/traces/"+url.PathEscape(id), nil)
		if err == nil {
			err = json.Unmarshal(b, &a)
		}
		if err != nil {
			failed = err
			continue
		}
		for _, d := range a.Data {
			for _, sp := range d.Spans {
				held = true
				var text strings.Builder
				_, _ = fmt.Fprintf(&text, "%q took %dms", sp.OperationName, sp.Duration/1000)
				for _, t := range sp.Tags {
					if t.Key == "error" || t.Key == "gateway.cut_short" || t.Key == "http.response.status_code" {
						_, _ = fmt.Fprintf(&text, " %s=%q", t.Key, fmt.Sprint(t.Value))
					}
				}
				r.Timeline = append(r.Timeline, Event{time.UnixMicro(sp.StartTime).UTC(), "trace", "", text.String()})
			}
		}
	}
	return state(failed, held, "the trace store answered and holds no span of this request")
}

func (s Sources) invoices(ctx context.Context, order []string, byID map[string]*Handling, r *Report) Source {
	var failed error
	held, asked := false, false
	for _, id := range order {
		h := byID[id]
		if h.Tenant == "" {
			continue
		}
		asked = true
		q := url.Values{}
		if h.Row != nil {
			q.Set("endedAt", h.Row.EndedAt.UTC().Format(time.RFC3339Nano))
		}
		var a struct {
			Invoice *Invoice `json:"invoice"`
			Line    *Line    `json:"line"`
		}
		b, err := s.get(ctx, s.Billing, "/invoices/"+url.PathEscape(h.Tenant)+"/entries/"+url.PathEscape(id), q)
		if err == nil {
			err = json.Unmarshal(b, &a)
		}
		h.Billing = state(err, a.Line != nil, "billing answered and holds no line")
		if err != nil {
			failed = err
			continue
		}
		h.Invoice, h.Line = a.Invoice, a.Line
		if a.Line != nil && a.Invoice != nil {
			held = true
			at, _ := time.Parse(time.RFC3339, a.Invoice.WindowTo)
			r.Timeline = append(r.Timeline, Event{at, "invoice", id, fmt.Sprintf("line of %q USD, %q, final=%t", a.Line.AmountUSDExact, a.Invoice.Status, a.Invoice.Final)})
		}
	}
	if !asked {
		if _, err := s.get(ctx, s.Billing, "/actuator/health", nil); err != nil {
			return Source{Missing, err.Error()}
		}
		return Source{Empty, "no handling with a tenant is known, so there was nothing to ask billing for"}
	}
	return state(failed, held, "billing answered and holds no line of this request")
}

// neighbours adds the lines that name no request but were written while this one ran, where an engine that stopped or a
// ledger that could not be read shows.
func (s Sources) neighbours(ctx context.Context, from, to time.Time, r *Report) {
	q := fmt.Sprintf(`_time:[%s, %s] -%s:* level:in("warn","error","WARN","ERROR","lifecycle") | sort by (_time)`,
		from.Add(-around).UTC().Format(time.RFC3339Nano), to.Add(around).UTC().Format(time.RFC3339Nano), gateway.LogRequestID)
	lines, _, err := s.lines(ctx, q, mostAround)
	if err != nil {
		r.Sources["logs around it"] = Source{Missing, err.Error()}
		return
	}
	for _, l := range lines {
		r.Timeline = append(r.Timeline, Event{l.at(), "around " + strconv.Quote(l["service"]), "", describe(l)})
	}
}

// Text prints the report, the verdict first.
func (r Report) Text() []byte {
	var b bytes.Buffer
	_, _ = fmt.Fprintf(&b, "request %q", r.RequestID)
	if r.Tenant != "" {
		_, _ = fmt.Fprintf(&b, " tenant %q", r.Tenant)
	}
	if r.EntryID != "" {
		_, _ = fmt.Fprintf(&b, " entry %q", r.EntryID)
	}
	_, _ = fmt.Fprintf(&b, "\ncharged: %s\n  %s\n\nsources\n", r.Verdict, r.Why)
	for _, n := range []string{"logs", "trace", "usage", "invoice", "logs around it"} {
		if s, ok := r.Sources[n]; ok {
			_, _ = fmt.Fprintf(&b, "  %-8s %-8s %s\n", n, strings.ToUpper(string(s.State)), s.Reason)
		}
	}
	for _, g := range r.Gaps {
		_, _ = fmt.Fprintf(&b, "  ledger   GAP      %s\n", g)
	}
	for _, h := range r.Handlings {
		_, _ = fmt.Fprintf(&b, "\nhandling %q tenant %q\n  why it ended: %s\n  charged: %s\n    %s\n", h.EntryID, h.Tenant, h.Cause, h.Verdict, h.Why)
	}
	_, _ = fmt.Fprint(&b, "\ntimeline\n")
	for _, e := range r.Timeline {
		_, _ = fmt.Fprintf(&b, "  %s  %-20s %s\n", e.At.UTC().Format("2006-01-02T15:04:05.000Z"), e.Source, e.Text)
	}
	return b.Bytes()
}
