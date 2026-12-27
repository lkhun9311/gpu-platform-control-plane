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
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

const trace = "0af7651916cd43dd8448eb211c80319c"

// fixture is what the four stores hold; a test changes one part of it.
type fixture struct {
	lines, usage string
	invoices     map[string]string
}

const (
	usageE1 = `{"entryId":"e1","tenant":"team-a","outcome":"cut_short","cutShort":"upstream","startedAt":"2026-12-27T00:00:00Z","endedAt":"2026-12-27T00:00:02Z"}`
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
	return fixture{first + first + line("2", gw, "e1", "team-a", cut), ledger(usageE1, oldGap),
		map[string]string{"team-a/entries/e1": invoice("0.000000000000")}}
}

func (f fixture) serve(t *testing.T) Sources {
	mux := http.NewServeMux()
	answer := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	}
	mux.HandleFunc("/select/logsql/query", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Query().Get("query"), "request_id:") {
			_, _ = w.Write([]byte(`{"_time":"2026-12-27T00:00:01Z","_msg":"engine stopped","service":"engine"}` + "\n"))
			return
		}
		_, _ = w.Write([]byte(f.lines))
	})
	answer("/api/traces/", `{"data":[{"spans":[{"operationName":"gateway.request","startTime":1798329600000000,"duration":2000000}]}]}`)
	answer("/api/v1/usage/requests", f.usage)
	for path, body := range f.invoices {
		answer("/invoices/"+path, body)
	}
	answer("/invoices/", `{}`)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	e := Endpoint{URL: srv.URL}
	return Sources{Logs: e, Traces: e, Usage: e, Billing: e, GatewayNamespace: "platform"}
}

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
	killed := fixture{line("0", gw, "e1", "team-a", accepted), ledger("", newGap), nil}
	with := func(f fixture, more string) fixture { f.lines += more; return f }
	two := with(oneCut(), line("3", gw, "e2", "team-b", accepted)+line("4", gw, "e2", "team-b", cut))
	two.usage = ledger(usageE1+","+strings.NewReplacer("e1", "e2", "team-a", "team-b").Replace(usageE1), "")
	two.invoices["team-b/entries/e2"] = invoice("0.5")
	gap := oneCut()
	gap.usage = ledger(usageE1, newGap)
	unlogged := oneCut()
	unlogged.lines = line("1", "billing@platform", "e1", "team-a", accepted)
	disputed := oneCut()
	disputed.usage = strings.Replace(disputed.usage, "team-a", "team-b", 1)
	disputed.invoices["team-b/entries/e1"] = invoice("0")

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
		{"only lines of other services", fixture{line("1", "engine@tenant", "e9", "team-a", cut), ledger("", ""), nil}, Ask{}, Unknown, 0},
		{"a refused call with the same id", with(killed, line("1", gw, "e9", "", refused)), Ask{}, Unknown, 2},
		{"only a refused call", fixture{line("1", gw, "e9", "", refused), ledger("", ""), nil}, Ask{}, Unknown, 1},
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
		{"a row of another tenant than the line", disputed, Ask{}, Unknown, 1},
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

// Mutation that turns this red: ask the log store for the id as it was given.
func TestInvestigateAsksEachStoreForTheIDItHolds(t *testing.T) {
	const id = "an id/with a space"
	asked := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked[r.URL.Path] = r.URL.Query().Get("query") + r.URL.Query().Get("requestId")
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
