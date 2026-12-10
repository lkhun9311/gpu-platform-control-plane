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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"sort"
	"strconv"
	"strings"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// The gateway's usage series, spelled in full because the gateway assembles them from its metric prefix.
// A test in internal/gateway gathers the real registry through this parser, so a rename on either side fails there.
const (
	SeriesRequests = "gpuaas_gateway_usage_requests_total"
	SeriesTokens   = "gpuaas_gateway_usage_tokens_total"
	SeriesCost     = "gpuaas_gateway_usage_cost_usd_total"
	SeriesLost     = "gpuaas_gateway_usage_records_lost_total"
	// SeriesProcessStart is the process collector's start time, which the gateway binary registers on the registry
	// its metrics port serves; a test in cmd/gateway pins that.
	SeriesProcessStart = "process_start_time_seconds"
)

// CounterSnapshot is the gateway's usage counters as one scrape, or the increase between two, read them.
// Each map is keyed by the series' label values, as a JSON array in the order the gateway declares them.
type CounterSnapshot struct {
	// Requests is keyed by tenant, model, outcome, accuracy.
	Requests map[string]float64
	// Tokens is keyed by tenant, model, kind, accuracy.
	Tokens map[string]float64
	// Cost is keyed by tenant, model.
	Cost map[string]float64
	Lost float64
	// ProcessStart is the scraped process's start time, and HasProcessStart says the scrape carried it.
	ProcessStart    float64
	HasProcessStart bool
}

// joinKey encodes label values as a JSON array.
// A model name comes from the caller's body and may hold any character, so a separator byte could make two label sets
// one key, and JSON quoting cannot.
func joinKey(v ...string) string {
	// A series with no labels must key the same whether its values came as nil or as an empty slice.
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// keyTenant is the first label value of a key, which is the tenant in every usage series.
func keyTenant(k string) string {
	var v []string
	if err := json.Unmarshal([]byte(k), &v); err != nil || len(v) == 0 {
		return ""
	}
	return v[0]
}

// ParseCounters reads the usage series from a Prometheus text scrape of the gateway's metrics port.
//
// A scrape without the lost series is refused.
// Every gateway registers it whether or not a ledger is on, so its absence means the file is not a gateway scrape,
// and comparing against one would read as a ledger full of rows nobody counted.
// The other three families are absent until their first increment, so their absence is zero.
func ParseCounters(r io.Reader) (CounterSnapshot, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return CounterSnapshot{}, fmt.Errorf("parse metrics scrape: %w", err)
	}
	snap := CounterSnapshot{Requests: map[string]float64{}, Tokens: map[string]float64{}, Cost: map[string]float64{}}
	lost, ok := families[SeriesLost]
	if !ok {
		return snap, fmt.Errorf("the scrape has no %s, so it is not a gateway's metrics", SeriesLost)
	}
	lostVals, err := readCounter(lost, nil)
	if err != nil {
		return snap, err
	}
	snap.Lost = lostVals[joinKey()]
	if f, ok := families[SeriesProcessStart]; ok {
		// Two scrapes that agree on a value that is no time, such as +Inf, would otherwise read as one process.
		if f.GetType() != dto.MetricType_GAUGE || len(f.GetMetric()) != 1 || len(f.GetMetric()[0].GetLabel()) != 0 {
			return snap, fmt.Errorf("%s is not one unlabelled gauge", SeriesProcessStart)
		}
		v := f.GetMetric()[0].GetGauge().GetValue()
		if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return snap, fmt.Errorf("%s is %v, which is not a start time", SeriesProcessStart, v)
		}
		snap.ProcessStart, snap.HasProcessStart = v, true
	}
	for name, dst := range map[string]struct {
		m      map[string]float64
		labels []string
	}{
		SeriesRequests: {snap.Requests, []string{"tenant", "model", "outcome", "accuracy"}},
		SeriesTokens:   {snap.Tokens, []string{"tenant", "model", "kind", "accuracy"}},
		SeriesCost:     {snap.Cost, []string{"tenant", "model"}},
	} {
		f, ok := families[name]
		if !ok {
			continue
		}
		vals, err := readCounter(f, dst.labels)
		if err != nil {
			return snap, err
		}
		maps.Copy(dst.m, vals)
	}
	return snap, nil
}

// readCounter reads a counter family whose series carry exactly labels, and refuses any other shape.
// A series with a label more or less would otherwise be merged into, or missed from, the key it resembles.
func readCounter(f *dto.MetricFamily, labels []string) (map[string]float64, error) {
	if f.GetType() != dto.MetricType_COUNTER {
		return nil, fmt.Errorf("%s is a %s, not a counter", f.GetName(), f.GetType())
	}
	out := map[string]float64{}
	for _, m := range f.GetMetric() {
		got := map[string]string{}
		for _, lp := range m.GetLabel() {
			got[lp.GetName()] = lp.GetValue()
		}
		if len(got) != len(labels) {
			return nil, fmt.Errorf("%s has a series with labels %v, want exactly %v", f.GetName(), got, labels)
		}
		vals := make([]string, len(labels))
		for i, l := range labels {
			v, ok := got[l]
			if !ok {
				return nil, fmt.Errorf("%s has a series without the %s label", f.GetName(), l)
			}
			vals[i] = v
		}
		v := m.GetCounter().GetValue()
		if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, fmt.Errorf("%s{%s} is %v, which no counter can be", f.GetName(), strings.Join(vals, ","), v)
		}
		k := joinKey(vals...)
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("%s{%s} appears twice in the scrape", f.GetName(), strings.Join(vals, ","))
		}
		out[k] = v
	}
	return out, nil
}

// ErrCounterReset refuses an increase between two scrapes when a counter went down or vanished between them.
// The process restarted, so the later scrape counts from zero and the difference describes nothing.
var ErrCounterReset = errors.New("a counter went down between the two scrapes, so the gateway restarted")

// Since is the increase from base to s.
//
// Both scrapes must carry the process start time and it must not have changed.
// A restarted process can climb past every value the earlier one had before the second scrape, so a monotonic look
// proves nothing, and only the start time says the two scrapes counted in the same process.
func (s CounterSnapshot) Since(base CounterSnapshot) (CounterSnapshot, error) {
	out := CounterSnapshot{Requests: map[string]float64{}, Tokens: map[string]float64{}, Cost: map[string]float64{}}
	if !s.HasProcessStart || !base.HasProcessStart {
		return out, fmt.Errorf("both scrapes must carry %s, so a restart between them can be seen", SeriesProcessStart)
	}
	if s.ProcessStart != base.ProcessStart {
		return out, fmt.Errorf("%w: %s %v then %v", ErrCounterReset, SeriesProcessStart, base.ProcessStart,
			s.ProcessStart)
	}
	if s.Lost < base.Lost {
		return out, fmt.Errorf("%w: %s %v then %v", ErrCounterReset, SeriesLost, base.Lost, s.Lost)
	}
	out.Lost = s.Lost - base.Lost
	for _, p := range []struct {
		name            string
		now, then, diff map[string]float64
	}{
		{SeriesRequests, s.Requests, base.Requests, out.Requests},
		{SeriesTokens, s.Tokens, base.Tokens, out.Tokens},
		{SeriesCost, s.Cost, base.Cost, out.Cost},
	} {
		for k, was := range p.then {
			now, ok := p.now[k]
			if !ok || now < was {
				return out, fmt.Errorf("%w: %s%s %v then %v", ErrCounterReset, p.name, k, was, now)
			}
		}
		for k, now := range p.now {
			p.diff[k] = now - p.then[k]
		}
	}
	return out, nil
}

// The kinds of finding whose key is not a series' label values.
const (
	findingDuplicate = "duplicate_entry_id"
	findingLost      = "lost_records"
)

// textKey renders a series key for the text report: its label values, each escaped as the invoice's cells are.
func textKey(k string) string {
	var v []string
	if err := json.Unmarshal([]byte(k), &v); err != nil {
		return cell(k)
	}
	for i := range v {
		v[i] = cell(v[i])
	}
	return "{" + strings.Join(v, ", ") + "}"
}

// ReconcileOptions selects the rows and series compared.
type ReconcileOptions struct {
	// AfterSeq and ThroughSeq bound the rows by seq, the order they were written in, as (AfterSeq, ThroughSeq].
	// A nil ThroughSeq means no upper bound, and one equal to AfterSeq selects no row, which an idle interval needs.
	AfterSeq   int64
	ThroughSeq *int64
	// Tenant, when set, compares only that tenant's rows and series.
	Tenant string
	// BaselineCost is the cost series of the earlier scrape when Counters is an increase, for the rounding bound.
	BaselineCost map[string]float64
}

// Finding is one difference between the ledger and the counters.
type Finding struct {
	// Kind is duplicate_entry_id, requests, tokens, cost or lost_records.
	Kind string `json:"kind"`
	// Key is the series' label values, or the entry id for a duplicate.
	Key      string `json:"key"`
	Ledger   string `json:"ledger"`
	Counters string `json:"counters"`
	Detail   string `json:"detail"`
}

// Reconciliation is the result: Pass is true only when there is no finding.
type Reconciliation struct {
	Pass     bool      `json:"pass"`
	LedgerID string    `json:"ledgerId"`
	Rows     int64     `json:"rows"`
	Findings []Finding `json:"findings"`
}

// Reconcile compares the ledger rows against the gateway's counters label set by label set.
//
// The rows are projected onto the counters' labels the way the gateway's onWritten hook moves them: a refused record
// under model "", tokens only when positive, cost only when positive.
// Counts and tokens must be equal, cost must agree within the rounding of the two float sums, and the lost counter must
// not have moved, because a lost record is missing from both sides alike and their agreement would hide it.
// Nothing is netted: each label set that differs is its own finding.
func Reconcile(in Ledgers, counters CounterSnapshot, opt ReconcileOptions) (Reconciliation, error) {
	rec := Reconciliation{Findings: []Finding{}}
	if opt.ThroughSeq != nil && *opt.ThroughSeq < opt.AfterSeq {
		return rec, errors.New("ThroughSeq is below AfterSeq")
	}
	ids := map[string]bool{}
	for _, id := range in.IDs {
		ids[id] = true
	}
	var sel []LedgerRow
	for _, r := range in.Rows {
		ids[r.LedgerID] = true
		if r.Seq <= opt.AfterSeq || (opt.ThroughSeq != nil && r.Seq > *opt.ThroughSeq) {
			continue
		}
		if opt.Tenant != "" && r.Tenant != opt.Tenant {
			continue
		}
		sel = append(sel, r)
	}
	// One process's counters describe one file, so rows from two files cannot be compared against them.
	if len(ids) > 1 {
		names := make([]string, 0, len(ids))
		for id := range ids {
			names = append(names, id)
		}
		sort.Strings(names)
		return rec, fmt.Errorf("the rows come from %d ledgers (%s); one gateway's counters describe one",
			len(ids), strings.Join(names, ", "))
	}
	for id := range ids {
		rec.LedgerID = id
	}
	rec.Rows = int64(len(sel))
	// Duplicates are looked for in the whole input, as the invoice does, because a second copy outside the selected
	// seqs or under another tenant is still a second account of the same request.
	dups := duplicateEntries(in.Rows)
	dupIDs := make([]string, 0, len(dups))
	for id := range dups {
		dupIDs = append(dupIDs, id)
	}
	sort.Strings(dupIDs)
	for _, id := range dupIDs {
		rec.Findings = append(rec.Findings, Finding{Kind: findingDuplicate, Key: id,
			Ledger: strconv.Itoa(dups[id]), Counters: "1",
			Detail: "the input holds this entry more than once; the gateway counted it at most once"})
	}

	// Rows are summed in seq order, the order the gateway wrote and counted them.
	sort.SliceStable(sel, func(i, j int) bool { return sel[i].Seq < sel[j].Seq })
	ledReq, ledTok, ledCost := map[string]float64{}, map[string]float64{}, map[string]float64{}
	costN := map[string]int{}
	for _, r := range sel {
		m := r.Model
		if r.Outcome == OutcomeRefused {
			m = ""
		}
		ledReq[joinKey(r.Tenant, m, r.Outcome, r.Accuracy)]++
		if r.InputTokens > 0 {
			ledTok[joinKey(r.Tenant, m, "input", r.Accuracy)] += float64(r.InputTokens)
		}
		if r.OutputTokens > 0 {
			ledTok[joinKey(r.Tenant, m, "output", r.Accuracy)] += float64(r.OutputTokens)
		}
		if r.CostUSD != nil && *r.CostUSD > 0 {
			k := joinKey(r.Tenant, m)
			ledCost[k] += *r.CostUSD
			costN[k]++
		}
	}
	keep := func(k string) bool { return opt.Tenant == "" || keyTenant(k) == opt.Tenant }
	rec.Findings = append(rec.Findings, exact("requests", ledReq, counters.Requests, keep)...)
	rec.Findings = append(rec.Findings, exact("tokens", ledTok, counters.Tokens, keep)...)
	for _, k := range unionKeys(ledCost, counters.Cost, keep) {
		l, c := ledCost[k], counters.Cost[k]
		bound := float64(costN[k]+2) * 0x1p-52 * (math.Abs(l) + math.Abs(c) + math.Abs(opt.BaselineCost[k]))
		if math.Abs(l-c) > bound {
			rec.Findings = append(rec.Findings, Finding{Kind: "cost", Key: k,
				Ledger: strconv.FormatFloat(l, 'g', -1, 64), Counters: strconv.FormatFloat(c, 'g', -1, 64),
				Detail: fmt.Sprintf("differs by %g, beyond the rounding bound %g of %d summed costs",
					l-c, bound, costN[k])})
		}
	}
	if counters.Lost != 0 {
		rec.Findings = append(rec.Findings, Finding{Kind: findingLost, Key: SeriesLost, Ledger: "0",
			Counters: strconv.FormatFloat(counters.Lost, 'f', -1, 64),
			Detail:   "the gateway could not write these records, so the ledger and the counters both lack them"})
	}
	rec.Pass = len(rec.Findings) == 0
	return rec, nil
}

// exact compares integer-valued sums, which a float64 counter holds exactly up to 2^53.
func exact(kind string, ledger, counters map[string]float64, keep func(string) bool) []Finding {
	var out []Finding
	for _, k := range unionKeys(ledger, counters, keep) {
		l, c := ledger[k], counters[k]
		if l == c {
			continue
		}
		side := "the ledger has more than the counters"
		if c > l {
			side = "the counters have more than the ledger"
		}
		out = append(out, Finding{Kind: kind, Key: k, Ledger: strconv.FormatFloat(l, 'f', -1, 64),
			Counters: strconv.FormatFloat(c, 'f', -1, 64), Detail: side})
	}
	return out
}

func unionKeys(a, b map[string]float64, keep func(string) bool) []string {
	set := map[string]bool{}
	for k := range a {
		set[k] = true
	}
	for k := range b {
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		if keep(k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// JSON renders the reconciliation.
func (r Reconciliation) JSON() ([]byte, error) {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Text renders the reconciliation with its verdict first.
func (r Reconciliation) Text() []byte {
	var buf bytes.Buffer
	verdict := "PASS"
	if !r.Pass {
		verdict = "FAIL"
	}
	fmt.Fprintf(&buf, "%s  ledger %s, %d rows compared, %d findings\n", verdict, cell(r.LedgerID), r.Rows,
		len(r.Findings))
	for _, f := range r.Findings {
		// JSON quoting leaves format characters such as U+202E as they are, so every value is escaped for a terminal.
		key := cell(f.Key)
		if f.Kind != findingDuplicate && f.Kind != findingLost {
			key = textKey(f.Key)
		}
		fmt.Fprintf(&buf, "  %s %s: ledger %s, counters %s: %s\n", f.Kind, key, f.Ledger, f.Counters, f.Detail)
	}
	return buf.Bytes()
}
