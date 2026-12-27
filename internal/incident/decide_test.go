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
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

var up = Source{State: Answered}

func down(r string) Source { return Source{State: Missing, Reason: r} }

// free is a cut request the engine never counted, settled at zero: the one verdict every missing source must undo.
func free() Evidence {
	return Evidence{Logs: up, Usage: up, Vouched: []string{"gw"}, Handlings: []Handling{{
		EntryID: "e1", Tenant: "team-a", Finish: &Finish{Status: 502, Forwarded: true},
		Row: &Row{EntryID: "e1", Source: "gw", Outcome: "failed"}, Billing: up,
		Invoice: &Invoice{Status: "RECONCILED", Final: true}, Line: &Line{Outcome: "failed", AmountUSDExact: "0.000000000000"},
	}}}
}

func paid() Evidence {
	ev := free()
	ev.Handlings[0].Row.OutputTokens, ev.Handlings[0].Line.OutputTokens = 7, 7
	ev.Handlings[0].Line.AmountUSDExact = "0.000004200000"
	return ev
}

func refusedEarly() Evidence {
	return Evidence{Logs: up, Usage: Source{State: Empty}, Handlings: []Handling{{EntryID: "e1", Finish: &Finish{Status: 401}}}}
}

// TestDecide takes each source away in turn and breaks each rule in turn.
// Every row is held by one case or condition of Decide, decideOne or decideLine.
//
// Mutation that turns "a zero line of no known tenant" red: judge the line before the tenant.
func TestDecide(t *testing.T) {
	for _, c := range []struct {
		name string
		ev   func() Evidence
		edit func(*Evidence)
		want Verdict
	}{
		{"free, every source present", free, func(*Evidence) {}, NotCharged},
		{"free, logs missing", free, func(e *Evidence) { e.Logs = down("x") }, Unknown},
		{"free, logs empty", free, func(e *Evidence) { e.Logs = Source{State: Empty} }, Unknown},
		{"free, usage missing", free, func(e *Evidence) { e.Usage = down("x"); e.Handlings[0].Row = nil }, Unknown},
		{"free, usage missing with a row kept", free, func(e *Evidence) { e.Usage = down("x") }, Unknown},
		{"free, row absent", free, func(e *Evidence) { e.Usage = Source{State: Empty}; e.Handlings[0].Row = nil }, Unknown},
		{"free, billing missing", free, func(e *Evidence) {
			h := &e.Handlings[0]
			h.Billing, h.Invoice, h.Line = down("x"), nil, nil
		}, Unknown},
		{"free, invoice open", free, func(e *Evidence) { e.Handlings[0].Invoice.Final = false }, Unknown},
		{"free, no invoice yet", free, func(e *Evidence) { e.Handlings[0].Invoice, e.Handlings[0].Line = nil, nil }, Unknown},
		{"free, final invoice without the line", free, func(e *Evidence) { e.Handlings[0].Line = nil }, Unknown},
		{"free, tokens disagree", free, func(e *Evidence) { e.Handlings[0].Row.OutputTokens = 9 }, Unknown},
		{"free, input tokens disagree", free, func(e *Evidence) { e.Handlings[0].Row.InputTokens = 9 }, Unknown},
		{"free, amount unreadable", free, func(e *Evidence) { e.Handlings[0].Line.AmountUSDExact = "" }, Unknown},
		{"free, amount negative", free, func(e *Evidence) { e.Handlings[0].Line.AmountUSDExact = "-1" }, Unknown},
		{"free, more handlings than sent", free, func(e *Evidence) { e.LeftOut = []string{"x"} }, Unknown},
		{"paid, more handlings than sent", paid, func(e *Evidence) { e.LeftOut = []string{"x"} }, Charged},
		{"free, its source not listed", free, func(e *Evidence) { e.Vouched = []string{"another"} }, Unknown},
		{"paid, its source not listed", paid, func(e *Evidence) { e.Vouched = nil }, Charged},
		{"free, a row that may be another request's", free, func(e *Evidence) { e.Handlings[0].Unsure = true }, Unknown},
		{"paid, a row that may be another request's", paid, func(e *Evidence) { e.Handlings[0].Unsure = true }, Unknown},
		{"free beside a killed handling", free, func(e *Evidence) {
			e.Handlings = append(e.Handlings, Handling{EntryID: "e2", Tenant: "team-a"})
		}, Unknown},
		{"paid", paid, func(*Evidence) {}, Charged},
		{"paid, logs missing", paid, func(e *Evidence) { e.Logs = down("x") }, Charged},
		{"paid, usage missing", paid, func(e *Evidence) { e.Usage = down("x"); e.Handlings[0].Row = nil }, Charged},
		{"paid, invoice open", paid, func(e *Evidence) { e.Handlings[0].Invoice.Final = false }, Unknown},
		{"paid beside a killed handling", paid, func(e *Evidence) {
			e.Handlings = append(e.Handlings, Handling{EntryID: "e2", Tenant: "team-a"})
		}, Charged},
		{"free, a gap in the ledger", free, func(e *Evidence) { e.Gaps = []string{"killed"} }, Unknown},
		{"free, two tenants named for one handling", free, func(e *Evidence) { e.Handlings[0].Disputed = true }, Unknown},
		{"free beside a handling of no known tenant", free, func(e *Evidence) {
			e.Handlings = append(e.Handlings, refusedEarly().Handlings...)
		}, Unknown},
		{"free beside another tenant's paid one", free, func(e *Evidence) {
			h := paid().Handlings[0]
			h.EntryID, h.Tenant = "e2", "team-b"
			e.Handlings = append(e.Handlings, h)
		}, NoVerdict},
		{"unsettled beside another tenant's free one", free, func(e *Evidence) {
			e.Handlings = append(e.Handlings, Handling{EntryID: "e2", Tenant: "team-b"})
		}, NoVerdict},
		{"paid, a gap in the ledger", paid, func(e *Evidence) { e.Gaps = []string{"killed"} }, Charged},
		{"paid, two tenants named for one handling", paid, func(e *Evidence) { e.Handlings[0].Disputed = true }, Unknown},
		{"paid beside a handling of no known tenant", paid, func(e *Evidence) {
			e.Handlings = append(e.Handlings, refusedEarly().Handlings...)
		}, Charged},
		{"a zero line of no known tenant", free, func(e *Evidence) { e.Handlings[0].Tenant = "" }, Unknown},
		{"refused before a tenant", refusedEarly, func(*Evidence) {}, Unknown},
		{"refused before a tenant, usage missing", refusedEarly, func(e *Evidence) { e.Usage = down("x") }, Unknown},
		{"no tenant but a backend was asked", refusedEarly, func(e *Evidence) { e.Handlings[0].Finish.Forwarded = true }, Unknown},
		{"no tenant and no finish line", refusedEarly, func(e *Evidence) { e.Handlings[0].Finish = nil }, Unknown},
		{"a tenant and no row", refusedEarly, func(e *Evidence) { e.Handlings[0].Tenant = "team-a" }, Unknown},
		{"nothing known", func() Evidence { return Evidence{Logs: Source{State: Empty}, Usage: Source{State: Empty}} }, func(*Evidence) {}, Unknown},
		{"nothing known, logs answered", func() Evidence { return Evidence{Logs: up, Usage: up} }, func(*Evidence) {}, Unknown},
	} {
		ev := c.ev()
		c.edit(&ev)
		got, each := Decide(ev)
		if got.Verdict != c.want || got.Why == "" || len(each) != len(ev.Handlings) {
			t.Errorf("%s: got %+v, want %q", c.name, got, c.want)
		}
		// A report that says "unknown" above and "not charged" beside its only handling would be read as the second.
		if len(each) == 1 && each[0].Verdict != got.Verdict {
			t.Errorf("%s: the only handling is %+v and the whole is %+v", c.name, each[0], got)
		}
	}
}

// TestDecideNamesWhatWasMissing holds the reasons of cases that share a verdict, because each sends a reader elsewhere.
func TestDecideNamesWhatWasMissing(t *testing.T) {
	for want, edit := range map[string]func(*Evidence, *Handling){
		"ledger did not answer: refused": func(e *Evidence, h *Handling) { e.Usage, h.Row, h.Line = down("refused"), nil, nil },
		"holds no row for it":            func(_ *Evidence, h *Handling) { h.Row, h.Line = nil, nil },
		"billing did not answer: closed": func(_ *Evidence, h *Handling) { h.Billing, h.Invoice, h.Line = down("closed"), nil, nil },
		"final invoice over its end":     func(_ *Evidence, h *Handling) { h.Line = nil },
	} {
		ev := free()
		edit(&ev, &ev.Handlings[0])
		if _, each := Decide(ev); !strings.Contains(each[0].Why, want) {
			t.Errorf("the reason is %q, want %q in it", each[0].Why, want)
		}
	}
}

func TestCauseClaimsNoAnswerWithoutAStatus(t *testing.T) {

	for _, h := range []Handling{
		{Finish: &Finish{Forwarded: true}},
		{Finish: &Finish{}},
		{Row: &Row{}},
	} {
		if got := cause(h, up); !strings.Contains(got, "without an HTTP status") {
			t.Errorf("cause(%+v) = %q, want it to say that no status is stored", h, got)
		}
	}
	ok := &Finish{Status: 200, Forwarded: true}
	for want, h := range map[string]Handling{
		"without finishing it":      {Finish: ok, Row: &Row{Status: 200, Outcome: usage.OutcomeIncomplete}},
		`calls it "failed"`:         {Finish: ok, Row: &Row{Status: 200, Outcome: usage.OutcomeFailed}},
		"no ledger row says":        {Finish: ok},
		"cut short by":              {Finish: &Finish{Forwarded: true, CutShort: "upstream_aborted"}},
		"refused it with 401":       {Finish: &Finish{Status: 401}},
		"status 502":                {Finish: &Finish{Status: 502, Forwarded: true}},
		"200 and was not cut short": {Row: &Row{Status: 200, Outcome: usage.OutcomeCompleted}},
	} {
		if got := cause(h, up); !strings.Contains(got, want) {
			t.Errorf("cause(%+v) = %q, want %q in it", h, got, want)
		}
	}
}
