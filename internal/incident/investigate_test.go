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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

const trace = "0af7651916cd43dd8448eb211c80319c"

// fixture is what the four stores hold; a test changes one part of it.
type fixture struct {
	// answeredAt is the time on the ledger\'s answer, and zero for the usual one.
	answeredAt   time.Time
	lines, usage string
	invoices     map[string]string
	// notices are the gateway's lines about withheld ones, and around how many lines name no request.
	notices string
	around  int
	// spans and lives are the store's counts of gateway lines around the request and of each process as a whole; empty is
	// one gateway that lost nothing, and none is a store that holds no numbered line.
	spans, lives string
	// near is more lines a gateway wrote of itself, which only a question about that one process counts apart.
	near string
}

// nearest answers a question about one gateway process with the first and the last of its lines within the time asked about.
// Both ends of every count are a line, and those of spans are none that a gateway writes of itself.
func (f fixture) nearest(t *testing.T, q string) string {
	of, _, _ := strings.Cut(q, " | stats")
	m := regexp.MustCompile(`_time:([\[(])(\S+), (\S+)([\])]) pod:="([^"]+)"`).FindStringSubmatch(of)
	if m == nil {
		t.Errorf("no time or no Pod in %q", of)
		return ""
	}
	rows := f.lives + f.near
	if !strings.Contains(of, gateway.LogMark) {
		rows += f.spans
	}
	var in []string
	for line := range strings.Lines(rows) {
		var r struct{ Pod, Since, Until string }
		if err := json.Unmarshal([]byte(line), &r); err != nil || r.Pod != m[5] {
			continue
		}
		for _, at := range []string{r.Since, r.Until} {
			if (at > m[2] || at == m[2] && m[1] == "[") && (at < m[3] || at == m[3] && m[4] == "]") {
				in = append(in, at)
			}
		}
	}
	if len(in) == 0 {
		return ""
	}
	return counted(m[5], slices.Min(in), slices.Max(in), 1, 1, 1, 0)
}

const none = "none"

// counted is one row of the store's counts; the times are of 2026-12-27 unless they name a day.
func counted(pod, since, until string, first, last, held, closed int) string {
	day := func(at string) string {
		if len(at) > len("00:00:00Z") {
			return at
		}
		return "2026-12-27T" + at
	}
	return fmt.Sprintf(`{"pod":%q,"log_writer":"w-%s","since":%q,"until":%q,"first":"%d","last":"%d","held":"%d","closed":"%d","asked":"%d"}`+"\n",
		pod, pod, day(since), day(until), first, last, held, closed, time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC).UnixNano())
}

const (
	usageE1 = `{"entryId":"e1","source":"gw","tenant":"team-a","outcome":"cut_short","cutShort":"upstream","startedAt":"2026-12-27T00:00:00Z","endedAt":"2026-12-27T00:00:02Z"}`
	caught  = `"source":"gw","caughtUpAt":"2026-12-27T01:00:00Z"`
	oldGap  = `{"from":"2020-01-01T00:00:00Z","to":"2020-01-02T00:00:00Z","reason":"old"}`
	newGap  = `{"from":"2026-12-27T00:00:01Z","to":null,"reason":"killed"}`
)

func ledger(rows, gaps string) string {
	return `{"entries":[` + rows + `],"sources":[{` + caught + `,"gaps":[` + gaps + `]}]}`
}

func invoice(amount string) string {
	return `{"invoice":{"windowTo":"2026-12-28T00:00:00Z","status":"RECONCILED","final":true},"line":{"outcome":"cut_short","amountUsdExact":"` + amount + `"}}`
}

// line is one stored line of request r1; from says which service and namespace the collector put on it.
func line(sec, from, entry, tenant, rest string) string {
	service, namespace, _ := strings.Cut(from, "@")
	return `{"_time":"2026-12-27T00:00:0` + sec + `Z","request_id":"r1","trace_id":"` + trace + `","entry_id":"` + entry +
		`","tenant":"` + tenant + `","service":"` + service + `","namespace":"` + namespace + `",` + rest + "}\n"
}

const (
	gw       = "gateway@platform"
	accepted = `"_msg":"request accepted"`
	cut      = `"_msg":"request finished","status":"200","forwarded":"true","cut_short":"upstream"`
	refused  = `"_msg":"request finished","status":"401","forwarded":"false"`
)

// oneCut is one cut request whose engine counted nothing.
func oneCut() fixture {
	first := line("0", gw, "e1", "team-a", accepted)
	return fixture{lines: first + first + line("2", gw, "e1", "team-a", cut), usage: ledger(usageE1, oldGap),
		invoices: map[string]string{"team-a/entries/e1": invoice("0.000000000000")}, around: 1}
}

// asked says whether a line holds what a clause of the query names, for the few clauses the command writes.
// hack/incident-logs-store-check.sh asks the real store the same questions.
func asked(query, line string) bool {
	holds := func(clause string) bool {
		name, value, _ := strings.Cut(clause, ":=")
		return strings.Contains(line, `"`+name+`":`+value)
	}
	query, any, some := strings.Cut(strings.TrimSuffix(query, ")"), " (")
	for c := range strings.FieldsSeq(query) {
		if strings.Contains(c, ":=") && !holds(c) {
			return false
		}
	}
	return !some || slices.ContainsFunc(strings.Split(any, " or "), holds)
}

// send answers with the lines the query asks for, as many as the limit allows.
func send(w http.ResponseWriter, r *http.Request, lines string) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	for l := range strings.Lines(lines) {
		if limit > 0 && asked(r.URL.Query().Get("query"), l) {
			limit--
			_, _ = io.WriteString(w, l)
		}
	}
}

func (f fixture) serve(t *testing.T) Sources {
	mux := http.NewServeMux()
	answer := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	}
	mux.HandleFunc("/select/logsql/query", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		switch {
		case strings.HasPrefix(q, "request_id:"):
			send(w, r, f.lines)
		case strings.Contains(q, "count_uniq("):
			body := cmp.Or(f.spans, counted("gw-0", "2026-12-26T23:58:55Z", "00:01:08Z", 100, 120, 21, 0))
			if strings.Contains(q, gateway.LogOpened) {
				body = cmp.Or(f.lives, counted("gw-0", "2026-12-26T00:00:00Z", "00:59:25Z", 1, 900, 9, 0))
			}
			if strings.Contains(q, " pod:=") {
				body = cmp.Or(f.nearest(t, q), none)
			}
			if body != none {
				_, _ = io.WriteString(w, body)
			}
		case strings.Contains(q, gateway.LogWithheld):
			// The message is two words, which asked does not split.
			r.URL.RawQuery = url.Values{"limit": {"1000"}, "query": {strings.Replace(q, `_msg:="`+gateway.LogWithheld+`"`, "", 1)}}.Encode()
			send(w, r, f.notices)
		case strings.Contains(q, "stats count()"):
			_, _ = fmt.Fprintf(w, "{\"n\":\"%d\"}\n", f.around)
		default:
			var all strings.Builder
			for i := range f.around {
				_, _ = fmt.Fprintf(&all, `{"_time":"2026-12-27T00:00:01.%03dZ","_msg":"engine stopped","service":"engine"}`+"\n", i)
			}
			r.URL.RawQuery = "limit=" + r.URL.Query().Get("limit")
			send(w, r, all.String())
		}
	})
	answer("/api/traces/", `{"data":[{"spans":[{"operationName":"gateway.request","startTime":1798329600000000,"duration":2000000}]}]}`)
	mux.HandleFunc("/api/v1/usage/requests", func(w http.ResponseWriter, _ *http.Request) {
		w.Header()["Date"] = nil
		if at := cmp.Or(f.answeredAt, answeredAt); !at.Equal(noDate) {
			w.Header().Set("Date", at.Format(http.TimeFormat))
		}
		_, _ = w.Write([]byte(f.usage))
	})
	for path, body := range f.invoices {
		answer("/invoices/"+path, body)
	}
	answer("/invoices/", `{}`)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e := Endpoint{URL: srv.URL}
	return Sources{Logs: e, Traces: e, Usage: e, Billing: e, GatewayNamespace: "platform"}
}

var (
	// answeredAt is the ledger's clock when it answers, one pull after its source was read last.
	answeredAt = time.Date(2026, 12, 27, 1, 0, 5, 0, time.UTC)
	// noDate stands for a ledger that does not say when it answered.
	noDate = time.Unix(1, 0)
)

func stores(t *testing.T) Sources { return oneCut().serve(t) }

func ask(s Sources, a Ask) Report {
	a.RequestID = "r1"
	return Investigate(context.Background(), s, a)
}

// TestInvestigateCountsOnlyWhatProvesAHandling holds who may say what.
//
// Mutations that turn a case red: take a handling from any service, or from any namespace; take the tenant of a line
// when the row names another; keep the ledger's gaps out of the evidence; drop either narrowing; keep a tenant's
// question open for a refusal that named nobody, or close it for a handling with no end.
func TestInvestigateCountsOnlyWhatProvesAHandling(t *testing.T) {
	killed := fixture{lines: line("0", gw, "e1", "team-a", accepted), usage: ledger("", newGap)}
	with := func(f fixture, more string) fixture { f.lines += more; return f }
	two := with(oneCut(), line("3", gw, "e2", "team-b", accepted)+line("4", gw, "e2", "team-b", cut))
	two.usage = ledger(usageE1+","+strings.NewReplacer("e1", "e2", "team-a", "team-b").Replace(usageE1), "")
	two.invoices["team-b/entries/e2"] = invoice("0.5")
	gap := oneCut()
	gap.usage = ledger(usageE1, newGap)
	// The ledger's answer names another source than the row's, as one that left out a removed gateway did.
	unlisted := oneCut()
	unlisted.usage = strings.Replace(unlisted.usage, `"source":"gw","caught`, `"source":"gw2","caught`, 1)
	removed := oneCut()
	removed.usage = strings.Replace(removed.usage, `"sources":[`, `"sources":[{"source":"gone","caughtUpAt":"2026-12-26T00:00:00Z","gaps":[]},`, 1)
	crowded := oneCut()
	crowded.lines = strings.Repeat(line("0", gw, "e8", "team-b", accepted), mostLines) + crowded.lines
	unlogged := oneCut()
	unlogged.lines = line("1", "billing@platform", "e1", "team-a", accepted)
	disputed := oneCut()
	disputed.usage = strings.Replace(disputed.usage, "team-a", "team-b", 1)
	disputed.invoices["team-b/entries/e1"] = invoice("0.5")

	for _, c := range []struct {
		name  string
		f     fixture
		ask   Ask
		want  Verdict
		known int
	}{
		{"a finish line of an engine", with(killed, line("1", "engine@tenant", "e9", "", refused)), Ask{}, Unknown, 1},
		{"a finish line of the gateway's name in another namespace", with(killed, line("1", "gateway@tenant", "e9", "", refused)), Ask{}, Unknown, 1},
		{"a finish line of another service beside the gateway", with(killed, line("1", "billing@platform", "e9", "", refused)), Ask{}, Unknown, 1},
		{"only lines of other services", fixture{lines: line("1", "engine@tenant", "e9", "team-a", cut), usage: ledger("", "")}, Ask{}, Unknown, 0},
		{"a refused call with the same id", with(killed, line("1", gw, "e9", "", refused)), Ask{}, Unknown, 2},
		{"only a refused call", fixture{lines: line("1", gw, "e9", "", refused), usage: ledger("", "")}, Ask{}, Unknown, 1},
		{"settled at zero beside a refused call", with(oneCut(), line("1", gw, "e9", "", refused)), Ask{}, Unknown, 2},
		{"the same, asked for the tenant", with(oneCut(), line("1", gw, "e9", "", refused)), Ask{Tenant: "team-a"}, NotCharged, 1},
		{"the same with no end stored, asked for the tenant", with(oneCut(), line("1", gw, "e9", "", `"_msg":"x"`)), Ask{Tenant: "team-a"}, Unknown, 2},
		{"two tenants", two, Ask{}, NoVerdict, 2},
		{"two tenants, asked for the first", two, Ask{Tenant: "team-a"}, NotCharged, 1},
		{"two tenants, asked for the second", two, Ask{Tenant: "team-b"}, Charged, 1},
		{"two tenants, asked for one entry", two, Ask{EntryID: "e1"}, NotCharged, 1},
		{"asked for a tenant it does not hold", two, Ask{Tenant: "team-c"}, Unknown, 0},
		{"settled at zero with no line of the gateway", unlogged, Ask{}, Unknown, 1},
		{"a gap over the request", gap, Ask{}, Unknown, 1},
		{"a row of a source the ledger does not list", unlisted, Ask{}, Unknown, 1},
		{"a source last read before the request", removed, Ask{}, Unknown, 1},
		{"another tenant's lines up to the limit, asked for the tenant", crowded, Ask{Tenant: "team-a"}, NotCharged, 1},
		{"the same, asked for the entry", crowded, Ask{EntryID: "e1"}, NotCharged, 1},
		{"a row of another tenant than the line", disputed, Ask{}, Unknown, 1},
		{"the same, asked for the row's tenant", disputed, Ask{Tenant: "team-b"}, Unknown, 1},
		{"the same, asked for the line's tenant", disputed, Ask{Tenant: "team-a"}, Unknown, 1},
	} {
		r := ask(c.f.serve(t), c.ask)
		if r.Verdict != c.want || len(r.Handlings) != c.known {
			t.Errorf("%s: %q with %d handlings, want %q with %d\n%s", c.name, r.Verdict, len(r.Handlings), c.want, c.known, r.Text())
		}
	}
	r := ask(two.serve(t), Ask{})
	if !strings.Contains(r.Why, "team-a") || !strings.Contains(r.Why, "team-b") || !strings.Contains(r.Why, "-tenant") {
		t.Errorf("the report must name the tenants and say how to ask again: %s", r.Why)
	}
	r = ask(two.serve(t), Ask{Tenant: "team-b"})
	if !strings.Contains(r.Why, "team-b") {
		t.Errorf("one tenant's answer must name it: %s", r.Why)
	}
	for _, e := range r.Timeline {
		if e.EntryID == "e1" {
			t.Errorf("one tenant's answer holds an event of another: %+v", e)
		}
	}
}

// withheldLine is the gateway's word that lines were left out, one second into the request unless at says otherwise.
func withheldLine(at, from, tenant, n string) string {
	service, namespace, _ := strings.Cut(from, "@")
	return `{"_time":"` + at + `","_msg":"` + gateway.LogWithheld + `","service":"` + service + `","namespace":"` + namespace +
		`","tenant":"` + tenant + `","lines_left_out":"` + n + "\"}\n"
}

// TestInvestigateNamesWhatWasLeftOut holds that each thing that was cut or withheld is in the report and in the verdict.
//
// Mutations that turn a case red: do not ask for the notices; ask for every tenant's; take a notice from any service;
// ask with no time; leave any one of them out of the evidence.
func TestInvestigateNamesWhatWasLeftOut(t *testing.T) {
	const at = "2026-12-27T00:00:01Z"
	notice := func(from, tenant string) fixture {
		f := oneCut()
		f.notices = withheldLine(at, from, tenant, "7") + withheldLine("2026-12-27T00:00:02Z", from, tenant, "4")
		return f
	}
	cutRows := oneCut()
	cutRows.usage = strings.Replace(cutRows.usage, `"sources"`, `"truncated":true,"sources"`, 1)
	cutLines := oneCut()
	cutLines.lines += strings.Repeat(line("0", gw, "e1", "team-a", accepted), mostLines)
	for _, c := range []struct {
		name string
		f    fixture
		ask  Ask
		want Verdict
		says string
	}{
		{"nothing", oneCut(), Ask{}, NotCharged, ""},
		{"the tenant's lines", notice(gw, "team-a"), Ask{}, Unknown, `withheld 11 lines of refused requests of tenant "team-a"`},
		{"the tenant's lines, asked for it", notice(gw, "team-a"), Ask{Tenant: "team-a"}, Unknown, `withheld 11 lines`},
		{"the tenant's lines, asked for the entry", notice(gw, "team-a"), Ask{EntryID: "e1"}, Unknown, `withheld 11 lines`},
		{"lines without a tenant", notice(gw, ""), Ask{}, Unknown, `withheld 11 lines of requests without a tenant`},
		{"lines without a tenant, asked for one", notice(gw, ""), Ask{Tenant: "team-a"}, NotCharged, ""},
		{"another tenant's lines, asked for one", notice(gw, "team-b"), Ask{Tenant: "team-a"}, NotCharged, ""},
		{"another tenant's lines, asked for the entry", notice(gw, "team-b"), Ask{EntryID: "e1"}, NotCharged, ""},
		{"a notice of another service", notice("engine@tenant", "team-a"), Ask{}, NotCharged, ""},
		{"rows past the ledger's limit", cutRows, Ask{}, Unknown, "more than the 1 rows it sent"},
		{"lines past the store's limit", cutLines, Ask{}, Unknown, "its limit of 1000 lines"},
	} {
		r := ask(c.f.serve(t), c.ask)
		out := string(r.Text())
		if r.Verdict != c.want || (c.says == "") != (len(r.LeftOut) == 0) || !strings.Contains(out, "left out  ") == (c.says != "") {
			t.Errorf("%s: %q, left out %q\n%s", c.name, r.Verdict, r.LeftOut, out)
		}
		if !strings.Contains(r.Why, c.says) || !strings.Contains(strings.Join(r.LeftOut, "\n"), c.says) {
			t.Errorf("%s: want %q in the reason and in the list:\n%s", c.name, c.says, out)
		}
	}
	// With no handling found there is no time to ask for, so every notice is named.
	nothing := fixture{usage: ledger("", ""), notices: withheldLine("2026-12-20T00:00:00Z", gw, "team-a", "3"),
		spans: counted("gw-0", "2026-12-20T02:00:00Z", "00:59:25Z", 1, 900, 900, 0)}
	if r := ask(nothing.serve(t), Ask{}); r.Verdict != Unknown || len(r.LeftOut) != 1 {
		t.Errorf("nothing found: %s", r.Text())
	}
}

// Mutation that turns this red: keep what was decoded before the failure.
func TestInvestigateTakesNothingFromALedgerAnswerItCannotRead(t *testing.T) {
	bad := strings.Replace(usageE1, `"endedAt":"2026-12-27T00:00:02Z"`, `"endedAt":"yesterday"`, 1)
	f := fixture{usage: ledger(bad, ""), invoices: map[string]string{"team-a/entries/e1": invoice("0.002000000000")}}
	r := ask(f.serve(t), Ask{})
	if r.Verdict != Unknown || len(r.Handlings) != 0 || r.Sources["usage"].State != Missing {
		t.Errorf("%q with %d handlings and the ledger %q\n%s", r.Verdict, len(r.Handlings), r.Sources["usage"].State, r.Text())
	}
}

// Mutations that turn a case red: let one question use all the time that is left; or ask the trace store before billing
// with no share of its own.
func TestInvestigateReachesBillingWhenAnotherSourceHangs(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	for name, set := range map[string]func(*Sources){
		"trace": func(s *Sources) { s.Traces.URL = hang.URL },
		"logs":  func(s *Sources) { s.Logs.URL = hang.URL },
	} {
		s := oneCut().serve(t)
		set(&s)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		r := Investigate(ctx, s, Ask{RequestID: "r1"})
		cancel()
		if r.Sources[name].State != Missing || r.Sources["invoice"].State != Answered {
			t.Errorf("%s hangs: it is %q and billing is %q\n%s", name, r.Sources[name].State, r.Sources["invoice"].State, r.Text())
		}
		if name == "trace" && r.Verdict != NotCharged {
			t.Errorf("the verdict is %q without a trace, and no verdict rests on one\n%s", r.Verdict, r.Text())
		}
	}
}

// Mutation that turns this red: print an event without the handling it belongs to.
func TestInvestigateNamesTheHandlingOfEachEvent(t *testing.T) {
	r := ask(oneCut().serve(t), Ask{})
	_, timeline, _ := strings.Cut(string(r.Text()), "\ntimeline\n")
	named := 0
	for i, line := range strings.Split(strings.TrimSuffix(timeline, "\n"), "\n") {
		if id := r.Timeline[i].EntryID; id != "" {
			named++
			if !strings.Contains(line, fmt.Sprintf(" entry %q ", id)) {
				t.Errorf("no entry %q in %s", id, line)
			}
		}
	}
	if named == 0 {
		t.Error("no event names a handling, so nothing was checked")
	}
}

// Mutations that turn this red: do not count the lines, or count what is shown.
func TestInvestigateSaysHowManyNeighboursAreNotShown(t *testing.T) {
	for around, says := range map[int]string{mostAround - 1: "", mostAround: "", mostAround + 17: "40 of 57 lines are shown and 17 were left out"} {
		f := oneCut()
		f.around = around
		r := ask(f.serve(t), Ask{})
		if got := r.Sources[aroundIt].Reason; got != says || !strings.Contains(string(r.Text()), says) || r.Verdict != NotCharged {
			t.Errorf("%d lines: %q, want %q\n%s", around, got, says, r.Text())
		}
	}
}

// TestInvestigateAsksForTheTimeOfTheRequest keeps a notice of another day out of the answer.
func TestInvestigateAsksForTheTimeOfTheRequest(t *testing.T) {
	var queries []string
	s := stores(t)
	s.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		queries = append(queries, r.URL.Query().Get("query"))
		return http.DefaultTransport.RoundTrip(r)
	})}
	ask(s, Ask{})
	n, wider := 0, 0
	for _, q := range queries {
		if strings.HasPrefix(q, "_time:[2026-12-26T23:59:00Z, 2026-12-27T00:01:02Z] ") {
			n++
		}
		// A mark is due within 30 s on either side, and without it a hole at the edge has only one end.
		if strings.HasPrefix(q, "_time:[2026-12-26T23:58:30Z, 2026-12-27T00:01:32Z] ") && strings.Contains(q, "count_uniq(") {
			wider++
		}
	}
	if n != 2 || wider != 1 {
		t.Errorf("%d queries name the time, want the withheld lines' and the neighbours', and %d name the lost lines' wider one: %q", n, wider, queries)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestInvestigateNeedsTheGatewaysLineForALongID holds the ids whose ledger row can be another request's.
//
// Mutations that turn a case red: trust the row alone; put the bound a character higher.
func TestInvestigateNeedsTheGatewaysLineForALongID(t *testing.T) {
	for _, c := range []struct {
		name string
		id   string
		want Verdict
	}{
		{"shorter than any cut id", strings.Repeat("r", usage.MaxIDBytes-4), Charged},
		{"as long as a cut id can be", strings.Repeat("r", usage.MaxIDBytes-3), Unknown},
		{"kept as a hash", strings.Repeat("r", usage.MaxIDBytes+1), Unknown},
		{"with a byte an export replaced", "req-\uFFFD", Unknown},
		{"of the form of a hash", "sha256:x", Unknown},
	} {
		for _, logged := range []bool{false, true} {
			f := oneCut()
			f.invoices["team-a/entries/e1"] = invoice("0.5")
			if f.lines = ""; logged {
				f.lines = strings.Replace(line("2", gw, "e1", "team-a", cut), `"r1"`, strconv.Quote(gateway.StoredRequestID(c.id)), 1)
			}
			want := c.want
			if logged {
				want = Charged
			}
			if r := Investigate(context.Background(), f.serve(t), Ask{RequestID: c.id}); r.Verdict != want {
				t.Errorf("%s, logged %t: %q, want %q\n%s", c.name, logged, r.Verdict, want, r.Text())
			}
		}
	}
}

// TestInvestigateCannotRuleOutALaterRetry holds a retry of the same ID that another gateway served and whose lines were
// lost: only a ledger read up to the question shows there was none.
//
// Mutations that turn a case red: hold the mark against the known handling's end alone; accept a mark ahead of the
// ledger's clock; accept a ledger without a clock; leave out a later gap, or only one that is still open; ask it of one
// entry too.
func TestInvestigateCannotRuleOutALaterRetry(t *testing.T) {
	const later, open = `{"from":"2026-12-27T00:30:00Z","to":"2026-12-27T00:40:00Z","reason":"late"}`, `{"from":"2026-12-27T00:30:00Z","to":null,"reason":"late"}`
	for _, c := range []struct {
		name     string
		answered time.Time
		gap      string
		ask      Ask
		want     Verdict
	}{
		{"read up to the answer", answeredAt, "", Ask{}, NotCharged},
		{"a gap that ended long before", answeredAt, oldGap, Ask{}, NotCharged},
		{"read last an hour before", answeredAt.Add(time.Hour), "", Ask{}, Unknown},
		{"read last an hour before, for the tenant", answeredAt.Add(time.Hour), "", Ask{Tenant: "team-a"}, Unknown},
		{"read last an hour before, for one entry", answeredAt.Add(time.Hour), "", Ask{EntryID: "e1"}, NotCharged},
		{"a mark an hour ahead", answeredAt.Add(-time.Hour), "", Ask{}, Unknown},
		{"no time on the answer", noDate, "", Ask{}, Unknown},
		{"a later gap that ended", answeredAt, later, Ask{}, Unknown},
		{"a later gap that is open", answeredAt, open, Ask{Tenant: "team-a"}, Unknown},
		{"a later gap, for one entry", answeredAt, open, Ask{EntryID: "e1"}, NotCharged},
	} {
		f := oneCut()
		f.answeredAt, f.usage = c.answered, ledger(usageE1, c.gap)
		r := ask(f.serve(t), c.ask)
		if r.Verdict != c.want {
			t.Errorf("%s: %q, want %q\n%s", c.name, r.Verdict, c.want, r.Text())
		}
		if !strings.Contains(string(r.Text()), "READ TO  2026-12-27T01:00:00Z") {
			t.Errorf("%s: the answer does not say how far the ledger was read\n%s", c.name, r.Text())
		}
	}
}

// TestInvestigateDoesNotVouchForRowsUnderAnOldID holds an ID that is stored as a hash now and was not before.
//
// Mutation that turns this red: leave the older form out of what was not seen.
func TestInvestigateDoesNotVouchForRowsUnderAnOldID(t *testing.T) {
	for id, want := range map[string]Verdict{"r1": NotCharged, "sha256:x": Unknown, strings.Repeat("r", usage.MaxIDBytes+1): Unknown} {
		f := oneCut()
		f.lines = strings.ReplaceAll(f.lines, `"r1"`, strconv.Quote(gateway.StoredRequestID(id)))
		if r := Investigate(context.Background(), f.serve(t), Ask{RequestID: id}); r.Verdict != want {
			t.Errorf("%.12s: %q, want %q\n%s", id, r.Verdict, want, r.Text())
		}
	}
}

// Mutation that turns this red: compare the number of lines left after the repeats were dropped with the limit.
func TestInvestigateCountsRepeatedLinesAgainstTheLimit(t *testing.T) {
	f := oneCut()
	f.lines += strings.Repeat(line("0", gw, "e1", "team-a", accepted), mostLines-3)
	if r := ask(f.serve(t), Ask{}); r.Verdict != Unknown {
		t.Errorf("a full answer may have left lines out: %s", r.Text())
	}
}

// TestTextQuotesStoredValues puts a line break, a terminal escape and a bidirectional mark in every stored string.
//
// Mutation that turns this red: print any one of them with %s.
func TestTextQuotesStoredValues(t *testing.T) {
	const bad = `x\ncharged: charged\u001b[2J\u202e`
	f := oneCut()
	f.lines = line("0", gw, "e1"+bad, "team-a"+bad, `"_msg":"`+bad+`","error":"`+bad+`","pod":"`+bad+`"`) +
		line("1", bad+"@"+bad, "", "", `"_msg":"`+bad+`"`) +
		line("2", gw, "e1"+bad, "team-a"+bad, `"_msg":"request finished","status":"200","forwarded":"true","cut_short":"`+bad+`"`) +
		line("3", gw, "e2", "team-a"+bad, `"_msg":"request finished","status":"429","forwarded":"false","reason":"`+bad+`"`)
	f.usage = `{"entries":[{"entryId":"e1` + bad + `","tenant":"team-a` + bad + `","outcome":"` + bad + `","cutShort":"` + bad + `","accuracy":"` + bad +
		`","startedAt":"2026-12-27T00:00:00Z","endedAt":"2026-12-27T00:00:02Z"}],"sources":[{"source":"` + bad + `","gaps":[{"from":"2026-12-27T00:00:01Z","reason":"` + bad + `"}]}]}`
	mux := http.NewServeMux()
	for path, body := range map[string]string{
		"/select/logsql/query":   f.lines,
		"/api/v1/usage/requests": f.usage,
		"/api/traces/":           `{"data":[{"spans":[{"operationName":"` + bad + `","tags":[{"key":"error","value":"` + bad + `"}]}]}]}`,
		"/invoices/":             `{"invoice":{"windowTo":"2026-12-28T00:00:00Z","status":"` + bad + `"},"line":{"amountUsdExact":"` + bad + `"}}`,
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	}
	srv := httptest.NewServer(mux)
	defer srv.Close()
	e := Endpoint{URL: srv.URL}
	out := string(ask(Sources{Logs: e, Traces: e, Usage: e, Billing: e, GatewayNamespace: "platform"}, Ask{}).Text())
	if n := strings.Count(out, `x\ncharged`); n < 15 {
		t.Fatalf("only %d of the stored values are in the report, so it does not test them:\n%s", n, out)
	}
	if strings.ContainsAny(out, "\x1b\u202e") || strings.Contains(out, "\ncharged: charged") {
		t.Errorf("a stored value was printed as it is:\n%q", out)
	}
}

// Mutations that turn this red: ask the log store for the id as it was given; cut a long id for the ledger; keep the entry
// out of the ledger's question.
func TestInvestigateAsksEachStoreForTheIDItHolds(t *testing.T) {
	const id = "an id/with a space"
	long := strings.Repeat("r", usage.MaxIDBytes+1)
	asked := map[string]string{}
	entry := ""
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); strings.HasPrefix(q.Get("query"), "request_id:") || q.Has("requestId") {
			asked[r.URL.Path] = q.Get("query") + q.Get("requestId")
			entry = q.Get("entryId")
		}
	}))
	defer srv.Close()
	e := Endpoint{URL: srv.URL}
	Investigate(context.Background(), Sources{Logs: e, Usage: e}, Ask{RequestID: id})
	if got := asked["/select/logsql/query"]; !strings.Contains(got, gateway.StoredRequestID(id)) {
		t.Errorf("the log store was asked %q", got)
	}
	if got := asked["/api/v1/usage/requests"]; got != id {
		t.Errorf("the ledger was asked %q", got)
	}
	Investigate(context.Background(), Sources{Usage: e}, Ask{RequestID: long, EntryID: "e1"})
	if got := asked["/api/v1/usage/requests"]; got != gateway.StoredRequestID(long) || entry != "e1" {
		t.Errorf("the ledger was asked %q for entry %q", got, entry)
	}
}

// TestInvestigateWithoutEachSource takes the sources away one at a time, by a dead address and by no address.
func TestInvestigateWithoutEachSource(t *testing.T) {
	r := ask(stores(t), Ask{})
	if r.Verdict != NotCharged || len(r.Handlings) != 1 || !strings.Contains(r.Handlings[0].Cause, "upstream") {
		t.Fatalf("with every source: %s", r.Text())
	}
	if len(r.Gaps) != 0 {
		t.Errorf("gaps: %q, want none, because the stored one ended long before", r.Gaps)
	}
	if n := strings.Count(string(r.Text()), "request accepted"); n != 1 {
		t.Errorf("a line stored twice is printed %d times", n)
	}
	dead := httptest.NewServer(nil)
	dead.Close()
	for name, c := range map[string]struct {
		take func(*Sources) *Endpoint
		want Verdict
	}{
		"logs":    {func(s *Sources) *Endpoint { return &s.Logs }, Unknown},
		"usage":   {func(s *Sources) *Endpoint { return &s.Usage }, Unknown},
		"invoice": {func(s *Sources) *Endpoint { return &s.Billing }, Unknown},
		// A trace says nothing of money, so its loss is reported and changes no verdict.
		"trace": {func(s *Sources) *Endpoint { return &s.Traces }, NotCharged},
	} {
		for _, addr := range []string{"", dead.URL} {
			s := stores(t)
			c.take(&s).URL = addr
			r := ask(s, Ask{})
			if r.Verdict != c.want {
				t.Errorf("without %s (%q): %s, want %s", name, addr, r.Verdict, c.want)
			}
			if got := r.Sources[name]; got.State != Missing || got.Reason == "" || !strings.Contains(string(r.Text()), "MISSING") {
				t.Errorf("without %s (%q) the report says %+v", name, addr, got)
			}
		}
	}
}

func TestInvestigateNothingLeft(t *testing.T) {
	r := ask(Sources{}, Ask{})
	if r.Verdict != Unknown || r.Sources["logs"].State != Missing || r.Sources["usage"].State != Missing || r.Sources["invoice"].State != Missing {
		t.Fatalf("with no source: %s", r.Text())
	}
}

// TestExplainRewordsEveryFailedRead holds that no raw error reaches a report whose reader may not see one.
//
// Mutations that turn it red: leave out explain in getAt, or decode with json.Unmarshal at one of the four sources.
func TestExplainRewordsEveryFailedRead(t *testing.T) {
	const raw = "RAW-UPSTREAM"
	whole := oneCut()
	stand := func(broken, body string) Sources {
		s := whole.serve(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) }))
		t.Cleanup(srv.Close)
		at := map[string]*Endpoint{"logs": &s.Logs, "trace": &s.Traces, "usage": &s.Usage, "invoice": &s.Billing}[broken]
		at.URL = srv.URL
		if body == "" {
			// Nobody listens there any more, so the error names the address.
			srv.Close()
		}
		s.Explain = func(error) error { return errors.New("plain words") }
		return s
	}
	for _, source := range []string{"logs", "trace", "usage", "invoice"} {
		for _, body := range []string{"", raw, `{"entries":[{"startedAt":"` + raw + `"}],"data":"` + raw + `","invoice":"` + raw + `","_time":["` + raw + `"]}`} {
			r := ask(stand(source, body), Ask{})
			if got := r.Sources[source]; got.State != Missing || !strings.HasSuffix(got.Reason, "plain words") {
				t.Errorf("%s with the answer %q is %+v", source, body, got)
			}
			if text := string(r.Text()); strings.Contains(text, raw) || strings.Contains(text, "127.0.0.1") {
				t.Errorf("%s with the answer %q put a raw error into the report:\n%s", source, body, text)
			}
		}
	}
}

func TestAnEndpointsOwnClientReadsIt(t *testing.T) {
	s := stores(t)
	asked := 0
	s.Billing.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		asked++
		return http.DefaultTransport.RoundTrip(r)
	})}
	if r := ask(s, Ask{}); r.Verdict != NotCharged || asked != 1 {
		t.Errorf("%q with %d reads through billing's own client", r.Verdict, asked)
	}
}
