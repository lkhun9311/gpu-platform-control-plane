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
	"math"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"
)

// InvoiceNotice is what every invoice says about what it cannot cover.
const InvoiceNotice = "covers only the records in the ledgers read: records the gateway could not write " +
	"(gpuaas_gateway_usage_records_lost_total), records retention pruned and ledgers not given are absent; " +
	"cost is the price in force when each request was recorded, and only priced engine records carry it"

// nanosPerUSD is the unit costs are summed in.
// Summing integers makes the total independent of the order the records arrive in, which a float sum is not.
const nanosPerUSD = 1e9

// ErrPeriodPruned refuses an invoice whose period a ledger read cannot be shown to hold in full: it starts before the
// time the ledger was pruned to, or the ledger does not record pruning.
var ErrPeriodPruned = errors.New("a ledger may have lost records of the period to retention")

// PrunedLedger names a ledger that may have lost records of an invoice's period to retention.
type PrunedLedger struct {
	Ledger string `json:"ledger"`
	// PrunedBefore is the time before which the ledger's records may have been deleted, and null for a ledger that
	// does not record pruning, for which no time is known.
	PrunedBefore *time.Time `json:"prunedBefore"`
}

// ErrDuplicateEntries refuses an invoice whose input holds an entry id more than once.
var ErrDuplicateEntries = errors.New("the input holds an entry id more than once")

// InvoiceLine is the records of one model with the same accuracy and price source.
type InvoiceLine struct {
	Model    string `json:"model"`
	Accuracy string `json:"accuracy"`
	// PriceSource is empty for a line that is not priced.
	PriceSource   string `json:"priceSource"`
	Requests      int64  `json:"requests"`
	Completed     int64  `json:"completed"`
	CutShort      int64  `json:"cutShort"`
	Incomplete    int64  `json:"incomplete"`
	Refused       int64  `json:"refused"`
	Failed        int64  `json:"failed"`
	InputTokens   int64  `json:"inputTokens"`
	OutputTokens  int64  `json:"outputTokens"`
	ContentEvents int64  `json:"contentEvents"`
	// CostUSD is a fixed nine-decimal string, null for a line that is not priced, which is unknown and not free.
	CostUSD   *string `json:"costUSD"`
	costNanos int64
}

// InvoiceTotals says what the priced cost covers and what it leaves out.
type InvoiceTotals struct {
	Requests       int64  `json:"requests"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	PricedRequests int64  `json:"pricedRequests"`
	PricedCostUSD  string `json:"pricedCostUSD"`
	// PartialPricedRequests is how many priced requests were cut short, whose cost is a lower bound.
	PartialPricedRequests int64 `json:"partialPricedRequests"`
	// The three counts below are the requests PricedCostUSD does not cover.
	UnpricedEngineRequests int64 `json:"unpricedEngineRequests"`
	EstimatedRequests      int64 `json:"estimatedRequests"`
	UnknownRequests        int64 `json:"unknownRequests"`
}

// Invoice is one tenant's use over a half-open period.
type Invoice struct {
	Notice string `json:"notice"`
	Tenant string `json:"tenant"`
	// From and To bound the records by when they ended: from inclusive, to exclusive.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Ledgers lists the ledger ids read, sorted, whether or not they held a record of the tenant.
	Ledgers []string      `json:"ledgers"`
	Lines   []InvoiceLine `json:"lines"`
	Totals  InvoiceTotals `json:"totals"`
	// Partial is set when retention may have deleted records of the period from a ledger read, so every figure is a
	// lower bound; PrunedLedgers says which and how far.
	// Both are left out of a complete invoice, whose bytes are what they were before the mark existed.
	Partial       bool           `json:"partial,omitempty"`
	PrunedLedgers []PrunedLedger `json:"prunedLedgers,omitempty"`
}

// accuracyRank orders the lines of one model from the most to the least trusted count.
var accuracyRank = map[string]int{AccuracyEngineFinal: 0, AccuracyEnginePartial: 1, AccuracyEstimated: 2, AccuracyUnknown: 3}

// BuildInvoice aggregates the rows of tenant that ended in [from, to).
//
// in must be every row read, not only the tenant's: a duplicate is refused wherever it is, because a copy outside
// the period or under another tenant is still a second account of the same request.
// A period that starts before a ledger's pruning mark is refused: the rows left would sum to a figure that looks
// complete and is not.
func BuildInvoice(in Ledgers, tenant string, from, to time.Time) (Invoice, error) {
	return buildInvoice(in, tenant, from, to, false)
}

// BuildPartialInvoice is BuildInvoice for a caller who accepts a period retention has reached into.
// The invoice it returns for such a period is marked partial and names the ledgers and their marks.
func BuildPartialInvoice(in Ledgers, tenant string, from, to time.Time) (Invoice, error) {
	return buildInvoice(in, tenant, from, to, true)
}

// prunedInto lists the ledgers whose mark is after from and those that record no pruning, sorted by ledger.
func prunedInto(in Ledgers, from time.Time) []PrunedLedger {
	var out []PrunedLedger
	for id, before := range in.PrunedBefore {
		if from.Before(before) {
			out = append(out, PrunedLedger{Ledger: id, PrunedBefore: new(before.UTC())})
		}
	}
	for id := range in.PruningUnrecorded {
		out = append(out, PrunedLedger{Ledger: id})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ledger < out[j].Ledger })
	return out
}

// refusePruned words the refusal by what would make the period whole.
// The latest mark is the one named, because a period moved to an earlier one would be refused again.
func refusePruned(pruned []PrunedLedger, from time.Time) error {
	var latest *PrunedLedger
	for i := range pruned {
		p := &pruned[i]
		if p.PrunedBefore == nil {
			return fmt.Errorf("%w: ledger %s does not record what retention deleted from it, so no period can be shown "+
				"complete; accept a partial invoice", ErrPeriodPruned, p.Ledger)
		}
		if latest == nil || p.PrunedBefore.After(*latest.PrunedBefore) {
			latest = p
		}
	}
	return fmt.Errorf("%w: ledger %s may have deleted records that ended before %s and the period starts at %s; "+
		"a period that starts at that time or later is whole, or accept a partial invoice", ErrPeriodPruned, latest.Ledger,
		latest.PrunedBefore.Format(time.RFC3339Nano), from.UTC().Format(time.RFC3339Nano))
}

func buildInvoice(in Ledgers, tenant string, from, to time.Time, allowPartial bool) (Invoice, error) {
	rows := in.Rows
	if tenant == "" {
		return Invoice{}, errors.New("an invoice needs a tenant")
	}
	if !from.Before(to) {
		return Invoice{}, errors.New("from must be before to")
	}
	if dups := duplicateEntries(rows); len(dups) > 0 {
		return Invoice{}, fmt.Errorf("%w: %s; run the reconciliation to see where they come from",
			ErrDuplicateEntries, describeDuplicates(dups))
	}
	pruned := prunedInto(in, from)
	if len(pruned) > 0 && !allowPartial {
		return Invoice{}, refusePruned(pruned, from)
	}
	inv := Invoice{Notice: InvoiceNotice, Tenant: tenant, From: from.UTC(), To: to.UTC(), Lines: []InvoiceLine{},
		Ledgers: []string{}, Partial: len(pruned) > 0, PrunedLedgers: pruned}
	// The identities come from what was read, not from the rows, so a ledger read and found empty is still named.
	ledgers := map[string]bool{}
	for _, id := range in.IDs {
		ledgers[id] = true
	}
	type key struct{ model, accuracy, source string }
	lines := map[key]*InvoiceLine{}
	for _, r := range rows {
		if r.Tenant != tenant || r.Ended.Before(from) || !r.Ended.Before(to) {
			continue
		}
		k := key{r.Model, r.Accuracy, r.PriceSource}
		l := lines[k]
		if l == nil {
			l = &InvoiceLine{Model: r.Model, Accuracy: r.Accuracy, PriceSource: r.PriceSource}
			lines[k] = l
		}
		if err := l.add(r); err != nil {
			return Invoice{}, err
		}
	}
	for id := range ledgers {
		inv.Ledgers = append(inv.Ledgers, id)
	}
	sort.Strings(inv.Ledgers)
	for _, l := range lines {
		inv.Lines = append(inv.Lines, *l)
	}
	sort.Slice(inv.Lines, func(i, j int) bool {
		a, b := inv.Lines[i], inv.Lines[j]
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.Accuracy != b.Accuracy {
			return accuracyRank[a.Accuracy] < accuracyRank[b.Accuracy]
		}
		return a.PriceSource < b.PriceSource
	})
	var priced int64
	t := &inv.Totals
	for i := range inv.Lines {
		l := &inv.Lines[i]
		t.Requests += l.Requests
		t.InputTokens += l.InputTokens
		t.OutputTokens += l.OutputTokens
		switch {
		case l.PriceSource != "":
			s := formatNanos(l.costNanos)
			l.CostUSD = &s
			var ok bool
			if priced, ok = addNanos(priced, l.costNanos); !ok {
				return Invoice{}, errors.New("the priced cost overflows what the invoice can sum")
			}
			t.PricedRequests += l.Requests
			if l.Accuracy == AccuracyEnginePartial {
				t.PartialPricedRequests += l.Requests
			}
		case l.Accuracy == AccuracyEstimated:
			t.EstimatedRequests += l.Requests
		case l.Accuracy == AccuracyUnknown:
			t.UnknownRequests += l.Requests
		default:
			t.UnpricedEngineRequests += l.Requests
		}
	}
	t.PricedCostUSD = formatNanos(priced)
	return inv, nil
}

func (l *InvoiceLine) add(r LedgerRow) error {
	l.Requests++
	switch r.Outcome {
	case OutcomeCompleted:
		l.Completed++
	case OutcomeCutShort:
		l.CutShort++
	case OutcomeIncomplete:
		l.Incomplete++
	case OutcomeRefused:
		l.Refused++
	case OutcomeFailed:
		l.Failed++
	}
	l.InputTokens += r.InputTokens
	l.OutputTokens += r.OutputTokens
	l.ContentEvents += r.ContentEvents
	if r.CostUSD == nil {
		return nil
	}
	// The ceiling keeps the conversion inside int64; no single request costs anywhere near it.
	c := math.Round(*r.CostUSD * nanosPerUSD)
	if c >= math.MaxInt64/2 {
		return fmt.Errorf("entry %q costs %v USD, more than the invoice can sum", r.EntryID, *r.CostUSD)
	}
	sum, ok := addNanos(l.costNanos, int64(c))
	if !ok {
		return fmt.Errorf("the cost of %s overflows what the invoice can sum", r.Model)
	}
	l.costNanos = sum
	return nil
}

func addNanos(a, b int64) (int64, bool) {
	s := a + b
	return s, s >= a
}

// formatNanos prints nanodollars with exactly nine decimals, so equal totals are equal bytes.
func formatNanos(n int64) string {
	return fmt.Sprintf("%d.%09d", n/nanosPerUSD, n%nanosPerUSD)
}

// describeDuplicates names at most ten duplicated entry ids, sorted, with how often each appears.
func describeDuplicates(dups map[string]int) string {
	ids := make([]string, 0, len(dups))
	for id := range dups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	more := ""
	if len(ids) > 10 {
		more = fmt.Sprintf(" and %d more", len(ids)-10)
		ids = ids[:10]
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("%q x%d", id, dups[id])
	}
	return strings.Join(parts, ", ") + more
}

// JSON renders the invoice; the same invoice always gives the same bytes.
func (inv Invoice) JSON() ([]byte, error) {
	b, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// Text renders the invoice as a table a reader can check by hand.
func (inv Invoice) Text() ([]byte, error) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "tenant   %s\nperiod   [%s, %s) by request end\nledgers  %s\nnotice   %s\n\n",
		cell(inv.Tenant), inv.From.Format(time.RFC3339Nano), inv.To.Format(time.RFC3339Nano), orNoneList(inv.Ledgers),
		inv.Notice)
	if inv.Partial {
		buf.WriteString("PARTIAL  retention may have deleted records of this period, so every figure below is a lower bound\n")
		for _, p := range inv.PrunedLedgers {
			if p.PrunedBefore == nil {
				fmt.Fprintf(&buf, "         ledger %s does not record what retention deleted from it\n", cell(p.Ledger))
				continue
			}
			fmt.Fprintf(&buf, "         ledger %s may have deleted records that ended before %s\n", cell(p.Ledger),
				p.PrunedBefore.Format(time.RFC3339Nano))
		}
		buf.WriteString("\n")
	}
	if len(inv.Lines) == 0 {
		// Said out loud, because an empty table reads the same as a command that printed nothing.
		buf.WriteString("no records of this tenant ended in the period\n\n")
	} else {
		w := tabwriter.NewWriter(&buf, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(w, "MODEL\tACCURACY\tPRICE SOURCE\tREQUESTS\tCOMPLETED\tCUT SHORT\tINCOMPLETE\tREFUSED\t"+
			"FAILED\tINPUT TOKENS\tOUTPUT TOKENS\tCONTENT EVENTS\tCOST USD")
		for _, l := range inv.Lines {
			cost := "not priced"
			if l.CostUSD != nil {
				cost = *l.CostUSD
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n",
				cell(l.Model), l.Accuracy, cell(l.PriceSource), l.Requests, l.Completed, l.CutShort, l.Incomplete,
				l.Refused, l.Failed, l.InputTokens, l.OutputTokens, l.ContentEvents, cost)
		}
		if err := w.Flush(); err != nil {
			return nil, err
		}
		buf.WriteString("\n")
	}
	t := inv.Totals
	fmt.Fprintf(&buf, "requests                  %d\n", t.Requests)
	fmt.Fprintf(&buf, "input tokens              %d\n", t.InputTokens)
	fmt.Fprintf(&buf, "output tokens             %d\n", t.OutputTokens)
	fmt.Fprintf(&buf, "priced cost USD           %s over %d priced requests\n", t.PricedCostUSD, t.PricedRequests)
	fmt.Fprintf(&buf, "  of which lower bounds   %d partial requests\n", t.PartialPricedRequests)
	fmt.Fprintf(&buf, "not covered by the cost   %d unpriced engine, %d estimated, %d unknown\n",
		t.UnpricedEngineRequests, t.EstimatedRequests, t.UnknownRequests)
	return buf.Bytes(), nil
}

// cell renders a value that came from a caller or a file for the text table, which only the text form needs.
// A tab or newline would move the value into another column or row, and a terminal escape would rewrite what the
// reader sees, so such a value is printed quoted with Go escapes.
// A value with a space, a quote or a comma, or one that reads "-", is quoted too, so a quoted cell and a plain one can
// never be the same text, and "-" stays reserved for an empty value.
// Grouping and the JSON form keep the original bytes.
func cell(s string) string {
	if s == "" {
		return "-"
	}
	if s == "-" || strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsGraphic(r) || r == ' ' || r == '"' || r == ',' || r == utf8.RuneError
	}) >= 0 {
		return strconv.QuoteToASCII(s)
	}
	return s
}

func orNoneList(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = cell(v)
	}
	return strings.Join(out, ", ")
}
