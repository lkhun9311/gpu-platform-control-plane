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

package usage

import (
	"errors"
	"strings"
	"testing"
)

// scrape is a gateway metrics page that agrees with recRows.
// The costs are 0.1 and 0.2, whose float sum is 0.30000000000000004, so a pass also shows the rounding bound at work.
const scrape = `# TYPE gpuaas_gateway_usage_requests_total counter
gpuaas_gateway_usage_requests_total{accuracy="engine_final",model="m1",outcome="completed",tenant="acme"} 2
gpuaas_gateway_usage_requests_total{accuracy="unknown",model="",outcome="refused",tenant="acme"} 1
# TYPE gpuaas_gateway_usage_tokens_total counter
gpuaas_gateway_usage_tokens_total{accuracy="engine_final",kind="input",model="m1",tenant="acme"} 20
gpuaas_gateway_usage_tokens_total{accuracy="engine_final",kind="output",model="m1",tenant="acme"} 40
# TYPE gpuaas_gateway_usage_cost_usd_total counter
gpuaas_gateway_usage_cost_usd_total{model="m1",tenant="acme"} 0.3
# TYPE gpuaas_gateway_usage_records_lost_total counter
gpuaas_gateway_usage_records_lost_total 0
# TYPE process_start_time_seconds gauge
process_start_time_seconds 1.7e+09
`

func recRecords() []ExportedRecord {
	return []ExportedRecord{
		invRec(1, "a", func(r *ExportedRecord) { r.CostUSD = new(0.1) }),
		invRec(2, "b", func(r *ExportedRecord) { r.CostUSD = new(0.2) }),
		invRec(3, "c", unknown),
	}
}

func mustParse(t *testing.T, s string) CounterSnapshot {
	t.Helper()
	c, err := ParseCounters(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func findingKinds(r Reconciliation) []string {
	out := make([]string, 0, len(r.Findings))
	for _, f := range r.Findings {
		out = append(out, f.Kind+" "+f.Key+" ledger="+f.Ledger+" counters="+f.Counters)
	}
	return out
}

func TestReconcile(t *testing.T) {
	tests := []struct {
		name   string
		recs   []ExportedRecord
		scrape string
		opt    ReconcileOptions
		want   []string
	}{{
		// Mutation that turns this red: count a refused record under its own model, as the ledger stores it.
		name:   "agreeing ledger and counters pass",
		recs:   recRecords(),
		scrape: scrape,
		want:   []string{},
	}, {
		// Mutation that turns this red: treat a label set absent from the ledger as agreeing.
		name:   "a row missing from the ledger fails on count, tokens and cost",
		recs:   recRecords()[1:],
		scrape: scrape,
		want: []string{
			`requests ["acme","m1","completed","engine_final"] ledger=1 counters=2`,
			`tokens ["acme","m1","input","engine_final"] ledger=10 counters=20`,
			`tokens ["acme","m1","output","engine_final"] ledger=20 counters=40`,
			`cost ["acme","m1"] ledger=0.2 counters=0.3`,
		},
	}, {
		// Mutation that turns this red: compare request totals per tenant and model instead of per label set.
		name: "one more on one outcome and one fewer on another are two findings, not zero",
		recs: append(recRecords()[:1], invRec(2, "b", func(r *ExportedRecord) {
			r.CostUSD, r.Outcome = new(0.2), OutcomeIncomplete
		}), recRecords()[2]),
		scrape: scrape,
		want: []string{
			`requests ["acme","m1","completed","engine_final"] ledger=1 counters=2`,
			`requests ["acme","m1","incomplete","engine_final"] ledger=1 counters=0`,
		},
	}, {
		// Mutation that turns this red: remove the duplicate check from Reconcile.
		name:   "a duplicate entry id fails and is named",
		recs:   append(recRecords(), invRec(4, "a", func(r *ExportedRecord) { r.CostUSD = new(0.1) })),
		scrape: scrape,
		want: []string{
			`duplicate_entry_id a ledger=2 counters=1`,
			`requests ["acme","m1","completed","engine_final"] ledger=3 counters=2`,
			`tokens ["acme","m1","input","engine_final"] ledger=30 counters=20`,
			`tokens ["acme","m1","output","engine_final"] ledger=60 counters=40`,
			`cost ["acme","m1"] ledger=0.4 counters=0.3`,
		},
	}, {
		// Mutation that turns this red: widen the cost bound to a fixed tolerance such as 1e-6.
		name:   "a cost beyond float rounding fails",
		recs:   recRecords(),
		scrape: strings.Replace(scrape, "} 0.3\n", "} 0.3000001\n", 1),
		want:   []string{`cost ["acme","m1"] ledger=0.30000000000000004 counters=0.3000001`},
	}, {
		// Mutation that turns this red: drop the lost-records finding.
		name:   "lost records fail although both sides agree",
		recs:   recRecords(),
		scrape: strings.Replace(scrape, "lost_total 0", "lost_total 2", 1),
		want:   []string{`lost_records gpuaas_gateway_usage_records_lost_total ledger=0 counters=2`},
	}, {
		// Mutation that turns this red: ignore ThroughSeq.
		name:   "rows past the selected seq are not compared",
		recs:   append(recRecords(), invRec(9, "late")),
		scrape: scrape,
		opt:    ReconcileOptions{ThroughSeq: new(int64(3))},
		want:   []string{},
	}, {
		name:   "rows at or before AfterSeq are not compared",
		recs:   append([]ExportedRecord{invRec(1, "early")}, shiftSeq(recRecords(), 1)...),
		scrape: scrape,
		opt:    ReconcileOptions{AfterSeq: 1},
		want:   []string{},
	}, {
		// Mutation that turns this red: apply the tenant filter to the rows only, not to the counters.
		name: "a tenant filter leaves other tenants' series out",
		recs: recRecords(),
		scrape: scrape + `gpuaas_gateway_usage_requests_total{accuracy="unknown",model="",outcome="refused",` +
			`tenant="other"} 5` + "\n",
		opt:  ReconcileOptions{Tenant: "acme"},
		want: []string{},
	}, {
		name: "without the filter another tenant's series fails",
		recs: recRecords(),
		scrape: scrape + `gpuaas_gateway_usage_requests_total{accuracy="unknown",model="",outcome="refused",` +
			`tenant="other"} 5` + "\n",
		want: []string{`requests ["other","","refused","unknown"] ledger=0 counters=5`},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Reconcile(invRows(t, tc.recs...), mustParse(t, reorderTypes(tc.scrape)), tc.opt)
			if err != nil {
				t.Fatal(err)
			}
			kinds := findingKinds(got)
			if strings.Join(kinds, "\n") != strings.Join(tc.want, "\n") {
				t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(kinds, "\n"), strings.Join(tc.want, "\n"))
			}
			if got.Pass != (len(tc.want) == 0) {
				t.Fatalf("pass = %v with findings %v", got.Pass, kinds)
			}
			if strings.HasPrefix(string(got.Text()), "PASS") != got.Pass {
				t.Fatalf("the text verdict disagrees with Pass:\n%s", got.Text())
			}
		})
	}
}

// reorderTypes moves series appended after the fixture into the family they belong to.
// The text format requires a family's samples to be contiguous, and the fixtures append one requests series at the end.
func reorderTypes(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, SeriesRequests+"{") {
		return s
	}
	rest := strings.Join(lines[:len(lines)-1], "\n") + "\n"
	return strings.Replace(rest, "# TYPE "+SeriesTokens, last+"\n# TYPE "+SeriesTokens, 1)
}

func shiftSeq(recs []ExportedRecord, by int64) []ExportedRecord {
	for i := range recs {
		recs[i].Seq += by
	}
	return recs
}

func TestReconcileRefusesRowsFromTwoLedgers(t *testing.T) {
	a := invRows(t, recRecords()...)
	a.Rows[0].LedgerID = "L2"
	if _, err := Reconcile(a, mustParse(t, scrape), ReconcileOptions{}); err == nil {
		t.Fatal("rows from two ledgers were compared against one process's counters")
	}
}

func TestParseCountersRefusesWhatIsNotAGatewayScrape(t *testing.T) {
	tests := map[string]string{
		// Mutation that turns this red: treat a missing lost series as zero.
		"no lost series": strings.Replace(scrape,
			"# TYPE gpuaas_gateway_usage_records_lost_total counter\ngpuaas_gateway_usage_records_lost_total 0\n", "", 1),
		"a gauge": strings.Replace(scrape, "usage_cost_usd_total counter", "usage_cost_usd_total gauge", 1),
		"a missing label": strings.Replace(scrape,
			`{model="m1",tenant="acme"} 0.3`, `{tenant="acme"} 0.3`, 1),
		"an extra label": strings.Replace(scrape,
			`{model="m1",tenant="acme"} 0.3`, `{model="m1",tenant="acme",zone="a"} 0.3`, 1),
		"not a scrape": "this is not { a scrape",
		"process start not a gauge": strings.Replace(scrape, "process_start_time_seconds gauge",
			"process_start_time_seconds counter", 1),
	}
	for name, s := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseCounters(strings.NewReader(s)); err == nil {
				t.Fatal("the scrape was accepted")
			}
		})
	}
}

func TestSince(t *testing.T) {
	before := mustParse(t, scrape)
	after := mustParse(t, scrape)
	diff, err := after.Since(before)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range diff.Requests {
		if v != 0 {
			t.Fatalf("%s rose by %v between identical scrapes", k, v)
		}
	}

	// Mutation that turns this red: let Since return a negative difference.
	lower := mustParse(t, strings.Replace(scrape, `tenant="acme"} 2`, `tenant="acme"} 1`, 1))
	if _, err := lower.Since(before); !errors.Is(err, ErrCounterReset) {
		t.Fatalf("a counter that went down was not refused as a reset: %v", err)
	}

	// A restarted process that climbed past every earlier value looks monotonic, so only the start time shows it.
	// Mutation that turns this red: drop the process start comparison from Since.
	restarted := mustParse(t, strings.NewReplacer("1.7e+09", "1.8e+09", `tenant="acme"} 2`, `tenant="acme"} 9`).
		Replace(scrape))
	if _, err := restarted.Since(before); !errors.Is(err, ErrCounterReset) {
		t.Fatalf("a restart behind monotonic counters was not refused: %v", err)
	}
	// Mutation that turns this red: accept a scrape without the start time.
	noStart := mustParse(t, strings.Replace(scrape,
		"# TYPE process_start_time_seconds gauge\nprocess_start_time_seconds 1.7e+09\n", "", 1))
	if _, err := noStart.Since(before); err == nil {
		t.Fatal("a later scrape without a process start time was accepted")
	}
	if _, err := after.Since(noStart); err == nil {
		t.Fatal("an earlier scrape without a process start time was accepted")
	}
	// Two scrapes that both lack it agree on a zero start time, so only the presence check refuses them.
	if _, err := noStart.Since(noStart); err == nil {
		t.Fatal("two scrapes without a process start time were compared")
	}

	// Mutation that turns this red: only check series present in both scrapes.
	gone := mustParse(t, strings.Replace(scrape,
		"# TYPE gpuaas_gateway_usage_cost_usd_total counter\ngpuaas_gateway_usage_cost_usd_total{model=\"m1\",tenant=\"acme\"} 0.3\n",
		"", 1))
	if _, err := gone.Since(before); !errors.Is(err, ErrCounterReset) {
		t.Fatalf("a series that vanished was not refused as a reset: %v", err)
	}
}

// With a baseline the rows are compared against the increase, so a gateway that had already counted earlier rows
// still reconciles the rows written since.
func TestReconcileAgainstAnIncrease(t *testing.T) {
	base := mustParse(t, scrape)
	later := mustParse(t, strings.NewReplacer(
		`outcome="completed",tenant="acme"} 2`, `outcome="completed",tenant="acme"} 3`,
		`kind="input",model="m1",tenant="acme"} 20`, `kind="input",model="m1",tenant="acme"} 30`,
		`kind="output",model="m1",tenant="acme"} 40`, `kind="output",model="m1",tenant="acme"} 60`,
		"} 0.3\n", "} 0.7\n").Replace(scrape))
	diff, err := later.Since(base)
	if err != nil {
		t.Fatal(err)
	}
	rows := invRows(t, append(recRecords(), invRec(4, "d", func(r *ExportedRecord) { r.CostUSD = new(0.4) }))...)
	got, err := Reconcile(rows, diff, ReconcileOptions{AfterSeq: 3, BaselineCost: base.Cost})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Pass || got.Rows != 1 {
		t.Fatalf("want a pass over one row, got %s", got.Text())
	}
}
