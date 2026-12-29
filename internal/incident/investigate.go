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
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// Endpoint is one source's address and the Authorization header it wants; an empty URL is a source nobody configured.
type Endpoint struct {
	URL, Authorization string
	// Client reads this source alone, such as one that trusts a private CA; nil uses the one of Sources.
	Client *http.Client
}

// ErrNoAddress is a source nobody configured.
var ErrNoAddress = errors.New("no address was given for it")

// StatusError is the status of an answer that was not 200.
type StatusError int

func (e StatusError) Error() string { return fmt.Sprintf("it answered %d", int(e)) }

// Sources is where the evidence is read from.
type Sources struct {
	Logs, Traces, Usage, Billing Endpoint
	Client                       *http.Client
	// GatewayNamespace is where the gateway runs; a line from anywhere else is no evidence of a handling.
	GatewayNamespace string
	// Explain, when set, rewords each failed read before the report quotes it.
	// A raw error names addresses and can hold a source's own text, which not every reader of a report may see.
	Explain func(error) error
}

func (s Sources) explain(err error) error {
	if err == nil || s.Explain == nil {
		return err
	}
	return s.Explain(err)
}

// decode reads an answer into v.
func (s Sources) decode(b []byte, v any) error { return s.explain(json.Unmarshal(b, v)) }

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
	// ReadTo is how far the ledger was read, and nothing in the answer speaks of what ended after it.
	ReadTo time.Time `json:"ledgerReadTo,omitzero"`
	// LeftOut names what the answer does not rest on because a limit was reached or a line was never written.
	LeftOut   []string         `json:"leftOut"`
	Timeline  []Event          `json:"timeline"`
	Handlings []HandlingReport `json:"handlings"`
	Judged
	// Began and Ended bound the gateway's lines and the ledger's rows of the handlings, and are zero when there are none.
	// They are not printed, because the timeline has them; a caller asks other sources about the same time with them.
	Began time.Time `json:"-"`
	Ended time.Time `json:"-"`
}

const (
	mostLines  = 1000
	mostAround = 40
	// around is how far before and after the request its neighbours' lines are read, to show an engine or a pull that
	// failed then.
	around = time.Minute

	// behind is how far a source's mark may be from the time of the ledger's answer.
	// It is several times the control API's pull interval, so a source that is still read is never behind.
	behind = time.Minute
	// aroundIt names those lines among the sources.
	aroundIt = "logs around it"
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
	b, _, err := s.getAt(ctx, e, path, q)
	return b, err
}

// getAt also returns when the source answered by its own clock, and zero if it did not say.
func (s Sources) getAt(ctx context.Context, e Endpoint, path string, q url.Values) ([]byte, time.Time, error) {
	b, at, err := s.read(ctx, e, path, q)
	return b, at, s.explain(err)
}

func (s Sources) read(ctx context.Context, e Endpoint, path string, q url.Values) ([]byte, time.Time, error) {
	if e.URL == "" {
		return nil, time.Time{}, ErrNoAddress
	}
	// One question takes at most half of the time that is left, so a source that hangs leaves time for those after it.
	if end, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(end)/2)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(e.URL, "/")+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, time.Time{}, err
	}
	if e.Authorization != "" {
		req.Header.Set("Authorization", e.Authorization)
	}
	resp, err := cmp.Or(e.Client, s.Client, http.DefaultClient).Do(req)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, time.Time{}, StatusError(resp.StatusCode)
	}
	at, _ := http.ParseTime(resp.Header.Get("Date"))
	b, err := io.ReadAll(resp.Body)
	return b, at, err
}

// logLine is a stored line; the store returns every field as a string.
type logLine map[string]string

func (l logLine) at() time.Time {
	t, _ := time.Parse(time.RFC3339Nano, l["_time"])
	return t
}

// lines returns the stored lines in time order, each once, and how many the store sent.
// As many as the limit means that there can be more.
func (s Sources) lines(ctx context.Context, query string, limit int) ([]logLine, int, error) {
	all, err := s.rows(ctx, query, limit)
	if err != nil {
		return nil, 0, err
	}
	var out []logLine
	for _, l := range all {
		// A collector that restarted reads a file again, so the same line can be stored twice.
		if !slices.ContainsFunc(out, func(o logLine) bool {
			return o["_time"] == l["_time"] && o["_msg"] == l["_msg"] && o["pod"] == l["pod"] && o[gateway.LogEntryID] == l[gateway.LogEntryID]
		}) {
			out = append(out, l)
		}
	}
	slices.SortStableFunc(out, func(a, b logLine) int { return a.at().Compare(b.at()) })
	return out, len(all), nil
}

// rows returns what the store answers, as it is.
func (s Sources) rows(ctx context.Context, query string, limit int) ([]logLine, error) {
	b, err := s.get(ctx, s.Logs, "/select/logsql/query", url.Values{"query": {query}, "limit": {strconv.Itoa(limit)}})
	if err != nil {
		return nil, err
	}
	var out []logLine
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		l := logLine{}
		if err := s.decode(sc.Bytes(), &l); err != nil {
			return nil, fmt.Errorf("its answer is not JSON lines: %w", err)
		}
		out = append(out, l)
	}
	return out, s.explain(sc.Err())
}

type usageAnswer struct {
	// answeredAt is the ledger's own clock, so the marks are never held against the clock of whoever asks.
	answeredAt time.Time
	Entries    []Row `json:"entries"`
	Truncated  bool  `json:"truncated"`
	Sources    []struct {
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

// find joins the lines and the rows.
// unsure says that a row alone does not show that it is of the request ID asked for.
func (s Sources) find(lines []logLine, rows []Row, unsure bool) *found {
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
		_, logged := f.byID[e.EntryID]
		h := f.handling(e.EntryID)
		h.Unsure = unsure && !logged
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

// lineQuery asks for the lines of the request, narrowed in the store and not here, so the limit is spent on what was asked.
//
// A line without a tenant stays in a tenant's question, as Ask.about says why.
// So does any line of an entry the ledger has for that tenant, because one that names another tenant is a dispute.
func (a Ask) lineQuery(rows []Row) string {
	q := gateway.LogRequestID + ":=" + strconv.Quote(gateway.StoredRequestID(a.RequestID))
	if a.EntryID != "" {
		q += " " + gateway.LogEntryID + ":=" + strconv.Quote(a.EntryID)
	}
	if a.Tenant == "" {
		return q
	}
	q += " (" + gateway.LogTenant + ":=" + strconv.Quote(a.Tenant) + " or " + gateway.LogTenant + `:=""`
	for _, e := range rows {
		if e.Tenant == a.Tenant {
			q += " or " + gateway.LogEntryID + ":=" + strconv.Quote(e.EntryID)
		}
	}
	return q + ")"
}

// unsureInLedger says that a ledger row under this request ID can be another ID's.
//
// Gateways before LedgerRequestID cut an ID to the bound, less the up to three bytes of a character the cut split, and
// kept an ID that looks like a hash as it was.
// They also kept bytes that are no UTF-8, and the export writes each of them as U+FFFD, so many IDs read as one.
// Their rows stay in the ledger, so for an ID of such a length or form only the gateway's line settles whose row it is.
func unsureInLedger(id string) bool {
	return len(id) > usage.MaxIDBytes-utf8.UTFMax || gateway.LedgerRequestID(id) != id || strings.ContainsRune(id, utf8.RuneError)
}

// withheld names the lines the gateway says it did not write while the request ran.
//
// The gateway withholds only lines of requests that asked no backend, so outside that time nothing it left out can have
// been charged.
// With no time known every such notice is named.
func (s Sources) withheld(ctx context.Context, tenant string, from, to time.Time, r *Report) {
	q := fmt.Sprintf("_msg:=%q service:=%q namespace:=%q", gateway.LogWithheld, "gateway", s.GatewayNamespace)
	if tenant != "" {
		q += " " + gateway.LogTenant + ":=" + strconv.Quote(tenant)
	}
	if !from.IsZero() {
		q = window(from, to) + " " + q
	}
	lines, sent, err := s.lines(ctx, q, mostLines)
	if err != nil {
		r.LeftOut = append(r.LeftOut, "whether the gateway withheld lines could not be read: "+err.Error())
		return
	}
	count := map[string]int{}
	for _, l := range lines {
		n, _ := strconv.Atoi(l[gateway.LogLeftOut])
		count[l[gateway.LogTenant]] += n
	}
	more := ""
	if sent >= mostLines {
		more = " or more"
	}
	for _, t := range slices.Sorted(maps.Keys(count)) {
		who := "requests without a tenant"
		if t != "" {
			who = "refused requests of tenant " + strconv.Quote(t)
		}
		r.LeftOut = append(r.LeftOut, fmt.Sprintf("the gateway withheld %d%s lines of %s", count[t], more, who))
	}
}

// window is the query's part for the time of the request and what is around it.
func window(from, to time.Time) string {
	return fmt.Sprintf("_time:[%s, %s]", from.Add(-around).UTC().Format(time.RFC3339Nano), to.Add(around).UTC().Format(time.RFC3339Nano))
}

// ledger asks the usage ledger for the request's rows, and names it when there are more than it sent.
func (s Sources) ledger(ctx context.Context, a Ask, r *Report) (usageAnswer, error) {
	q := url.Values{"requestId": {gateway.LedgerRequestID(a.RequestID)}}
	if a.EntryID != "" {
		q.Set("entryId", a.EntryID)
	}
	var u usageAnswer
	b, at, err := s.getAt(ctx, s.Usage, "/api/v1/usage/requests", q)
	if err == nil {
		err = s.decode(b, &u)
	}
	if err != nil {
		// A failed decode leaves the fields before the failure filled, and half an answer must not name an entry to charge.
		return usageAnswer{}, err
	}
	u.answeredAt = at
	if u.Truncated {
		r.LeftOut = append(r.LeftOut, fmt.Sprintf("the ledger holds more than the %d rows it sent; -entry-id asks for one", len(u.Entries)))
	}
	return u, nil
}

// unseen names what the ledger cannot vouch for after the handlings that are known, which began at from.
//
// A retry can carry the same request ID to another gateway long after them, and its lines can be lost, so then only a
// ledger that was read up to its answer and has no gap since shows that there was none.
func (u usageAnswer) unseen(from time.Time) []string {
	var out []string
	const rest = "so a later handling of the same request ID can be missing; -entry-id asks for one"
	for _, src := range u.Sources {
		// A mark ahead of the ledger's clock is no more to be trusted than one that is behind it.
		if src.CaughtUpAt == nil || u.answeredAt.IsZero() || u.answeredAt.Sub(*src.CaughtUpAt).Abs() > behind {
			out = append(out, fmt.Sprintf("the ledger's source %q is not known to be read up to its answer, %s", src.Source, rest))
		}
		for _, g := range src.Gaps {
			if g.To == nil || g.To.After(from) {
				out = append(out, fmt.Sprintf("the ledger's source %q may miss rows from %s, %s", src.Source, g.From.UTC().Format(time.RFC3339), rest))
			}
		}
	}
	return out
}

// readTo is the time up to which every source of the ledger was read, and zero if one did not say.
func (u usageAnswer) readTo() time.Time {
	var to time.Time
	for _, src := range u.Sources {
		if src.CaughtUpAt == nil {
			return time.Time{}
		}
		if to.IsZero() || src.CaughtUpAt.Before(to) {
			to = *src.CaughtUpAt
		}
	}
	return to
}

// gaps names the spans over the request that a source of the ledger cannot vouch for.
func (u usageAnswer) gaps(from, to time.Time) []string {
	var out []string
	for _, src := range u.Sources {
		if src.CaughtUpAt == nil || src.CaughtUpAt.Before(to) {
			out = append(out, fmt.Sprintf("%q: not read past the request's end, so a row can still arrive or, if it is read no longer, be missing", src.Source))
		}
		for _, g := range src.Gaps {
			if !to.IsZero() && g.From.Before(to.Add(around)) && (g.To == nil || g.To.After(from)) {
				out = append(out, fmt.Sprintf("%q: rows from %s may be missing: %q", src.Source, g.From.Format(time.RFC3339), g.Reason))
			}
		}
	}
	return out
}

// Investigate reads every source and judges what was asked.
// A source that fails is reported and never stops the others, because an incident often takes one of them with it.
func Investigate(ctx context.Context, s Sources, a Ask) Report {
	r := Report{RequestID: a.RequestID, Tenant: a.Tenant, EntryID: a.EntryID, Sources: map[string]Source{}}

	// The ledger is read first, because its rows say which other lines the question needs.
	u, usageErr := s.ledger(ctx, a, &r)
	if gateway.LedgerRequestID(a.RequestID) != a.RequestID {
		r.LeftOut = append(r.LeftOut, "a gateway before IDs were hashed stored such a request ID in another form, and those rows were not asked for")
	}
	lines, sent, logsErr := s.lines(ctx, a.lineQuery(u.Entries), mostLines)
	if sent >= mostLines {
		r.LeftOut = append(r.LeftOut, fmt.Sprintf("the log store sent its limit of %d lines, so it can hold more", mostLines))
	}

	f := s.find(lines, u.Entries, unsureInLedger(a.RequestID))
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
		about := slices.Contains(f.order, id)
		if s.gatewayWrote(l) && about {
			logged = true
			seen(l.at())
			traces[l[gateway.LogTraceID]] = true
		}
		// Another tenant's lines are not part of a narrowed answer.
		if about || !narrowed {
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
	r.Began, r.Ended = from, to
	r.Gaps, r.ReadTo = u.gaps(from, to), u.readTo()
	if a.EntryID == "" {
		r.LeftOut = append(r.LeftOut, u.unseen(from)...)
	}

	r.Sources["logs"] = state(logsErr, logged, "the store answered and holds no line the gateway wrote about it")
	r.Sources["usage"] = state(usageErr, recorded, "the ledger answered and holds no row of it")
	r.Sources["invoice"] = s.invoices(ctx, f.order, f.byID, &r)
	if logsErr == nil {
		of := a.Tenant
		if of == "" && a.EntryID != "" && len(f.order) == 1 {
			of = f.byID[f.order[0]].Tenant
		}
		s.withheld(ctx, of, from, to, &r)
		s.lost(ctx, from, to, &r)
		if !from.IsZero() {
			s.neighbours(ctx, from, to, &r)
		}
	}
	// Asked last, because no verdict rests on it.
	r.Sources["trace"] = s.trace(ctx, traces, &r)
	slices.SortStableFunc(r.Timeline, func(a, b Event) int { return a.At.Compare(b.At) })

	ev := Evidence{Logs: r.Sources["logs"], Usage: r.Sources["usage"], LeftOut: r.LeftOut, Gaps: r.Gaps}
	for _, src := range u.Sources {
		ev.Vouched = append(ev.Vouched, src.Source)
	}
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
	case status == 0:
		// The gateway writes no status when its handler ended before any answer, as after a panic, so nothing says how the client's response went.
		return "the gateway stored an end without an HTTP status, so no answer to the client is recorded"
	case h.Finish != nil && !h.Finish.Forwarded:
		return fmt.Sprintf("the gateway refused it with %d and asked no backend, for the reason %q", status, h.Finish.Reason)
	case status >= 400:
		return fmt.Sprintf("it ended with status %d", status)
	case h.Row == nil:
		// The finish line has no word on it, and an engine's error or a missing end mark can follow a 200.
		return fmt.Sprintf("it ended with status %d and was not cut short, and no ledger row says whether the answer was whole", status)
	case h.Row.Outcome == usage.OutcomeCompleted:
		return fmt.Sprintf("it ended with status %d and was not cut short", status)
	case h.Row.Outcome == usage.OutcomeIncomplete:
		return fmt.Sprintf("the engine ended the answer after status %d without finishing it", status)
	default:
		return fmt.Sprintf("it ended with status %d, and the ledger calls it %q", status, h.Row.Outcome)
	}
}

// describe quotes every value, because a stored string is somebody's text and must not be able to look like the report's own.
func describe(l logLine) string {
	var out strings.Builder
	out.WriteString(strconv.Quote(l["_msg"]))
	for _, k := range []string{"status", "cut_short", "reason", "model", "backend", "duration_ms", "error", "pod", "log_count"} {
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
			err = s.decode(b, &a)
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
			err = s.decode(b, &a)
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
	q := fmt.Sprintf(`%s -%s:* level:in("warn","error","WARN","ERROR","lifecycle")`, window(from, to), gateway.LogRequestID)
	lines, sent, err := s.lines(ctx, q+" | sort by (_time)", mostAround)
	if err != nil {
		r.Sources[aroundIt] = Source{Missing, err.Error()}
		return
	}
	// These lines prove nothing about a charge, so a missing one is named and changes no verdict.
	if sent >= mostAround {
		all, _, err := s.lines(ctx, q+" | stats count() as n", 1)
		n := 0
		if err == nil && len(all) == 1 {
			n, err = strconv.Atoi(all[0]["n"])
		}
		switch {
		case err != nil || n < sent:
			r.Sources[aroundIt] = Source{Answered, fmt.Sprintf("%d lines are shown, and how many were left out could not be read", sent)}
		case n > sent:
			r.Sources[aroundIt] = Source{Answered, fmt.Sprintf("%d of %d lines are shown and %d were left out", sent, n, n-sent)}
		}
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
	for _, n := range []string{"logs", "trace", "usage", "invoice", aroundIt} {
		if s, ok := r.Sources[n]; ok {
			_, _ = fmt.Fprintf(&b, "  %-8s %-8s %s\n", n, strings.ToUpper(string(s.State)), s.Reason)
		}
	}
	if !r.ReadTo.IsZero() {
		_, _ = fmt.Fprintf(&b, "  ledger   READ TO  %s, so a handling that ended later is not in this answer\n", r.ReadTo.UTC().Format(time.RFC3339))
	}
	for _, g := range r.Gaps {
		_, _ = fmt.Fprintf(&b, "  ledger   GAP      %s\n", g)
	}
	for _, l := range r.LeftOut {
		_, _ = fmt.Fprintf(&b, "  left out          %s\n", l)
	}
	for _, h := range r.Handlings {
		_, _ = fmt.Fprintf(&b, "\nhandling %q tenant %q\n  why it ended: %s\n  charged: %s\n    %s\n", h.EntryID, h.Tenant, h.Cause, h.Verdict, h.Why)
	}
	_, _ = fmt.Fprint(&b, "\ntimeline\n")
	for _, e := range r.Timeline {
		entry := ""
		if e.EntryID != "" {
			entry = fmt.Sprintf("entry %q ", e.EntryID)
		}
		_, _ = fmt.Fprintf(&b, "  %s  %-20s %s%s\n", e.At.UTC().Format("2006-01-02T15:04:05.000Z"), e.Source, entry, e.Text)
	}
	return b.Bytes()
}
