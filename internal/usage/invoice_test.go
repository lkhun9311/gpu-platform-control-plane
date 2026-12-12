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
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	invFrom = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	invTo   = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
)

// rec builds a valid exported record; the options adjust it.
func invRec(seq int64, id string, opts ...func(*ExportedRecord)) ExportedRecord {
	r := ExportedRecord{Seq: seq, EntryID: id, RequestID: "rid-" + id, Tenant: "acme", Model: "m1", Status: 200,
		Outcome: OutcomeCompleted, Accuracy: AccuracyEngineFinal, InputTokens: 10, OutputTokens: 20,
		CostUSD: new(0.000123456), PriceSource: "table-a",
		StartedAt: invFrom.Add(time.Hour - time.Second).Format(time.RFC3339Nano),
		EndedAt:   invFrom.Add(time.Hour).Format(time.RFC3339Nano)}
	for _, o := range opts {
		o(&r)
	}
	return r
}

func endedAt(t time.Time) func(*ExportedRecord) {
	return func(r *ExportedRecord) {
		r.StartedAt = t.Add(-time.Second).Format(time.RFC3339Nano)
		r.EndedAt = t.Format(time.RFC3339Nano)
	}
}

func unpriced(r *ExportedRecord) { r.CostUSD, r.PriceSource = nil, "" }

func estimated(r *ExportedRecord) {
	unpriced(r)
	r.Accuracy, r.Outcome, r.CutShort = AccuracyEstimated, OutcomeCutShort, "upstream_aborted"
	r.InputTokens, r.OutputTokens, r.ContentEvents = 0, 0, 7
}

func unknown(r *ExportedRecord) {
	unpriced(r)
	r.Accuracy, r.Outcome, r.Status = AccuracyUnknown, OutcomeRefused, 429
	r.InputTokens, r.OutputTokens = 0, 0
}

func partial(r *ExportedRecord) {
	r.Accuracy, r.Outcome, r.CutShort = AccuracyEnginePartial, OutcomeCutShort, "client_gone"
}

// invRows reads the records as one ledger, L1, would give them.
func invRows(t *testing.T, recs ...ExportedRecord) Ledgers {
	t.Helper()
	out := Ledgers{IDs: []string{"L1"}, Rows: make([]LedgerRow, 0, len(recs))}
	for _, r := range recs {
		row, err := newLedgerRow("L1", r)
		if err != nil {
			t.Fatal(err)
		}
		out.Rows = append(out.Rows, row)
	}
	return out
}

func lineOf(inv Invoice, model, accuracy, source string) *InvoiceLine {
	for i := range inv.Lines {
		l := &inv.Lines[i]
		if l.Model == model && l.Accuracy == accuracy && l.PriceSource == source {
			return l
		}
	}
	return nil
}

func TestBuildInvoice(t *testing.T) {
	tests := []struct {
		name  string
		recs  []ExportedRecord
		check func(t *testing.T, inv Invoice)
	}{{
		// Mutation that turns this red: return an error for a period with no records.
		name: "empty period states zero records",
		recs: []ExportedRecord{invRec(1, "a", endedAt(invTo.Add(time.Hour)))},
		check: func(t *testing.T, inv Invoice) {
			if len(inv.Lines) != 0 || inv.Totals.Requests != 0 || inv.Totals.PricedCostUSD != "0.000000000" {
				t.Fatalf("want an empty invoice with a zero cost, got %+v", inv)
			}
			if len(inv.Ledgers) != 1 || inv.Ledgers[0] != "L1" {
				t.Fatalf("the ledger read must be listed even when it held nothing in the period: %v", inv.Ledgers)
			}
		},
	}, {
		// Mutation that turns this red: compare ended with After(from) instead of !Before(from), or with !After(to).
		name: "a record at exactly from is in and one at exactly to is out",
		recs: []ExportedRecord{
			invRec(1, "at-from", endedAt(invFrom)),
			invRec(2, "at-to", endedAt(invTo)),
			invRec(3, "before-from", endedAt(invFrom.Add(-time.Nanosecond))),
			invRec(4, "before-to", endedAt(invTo.Add(-time.Nanosecond))),
		},
		check: func(t *testing.T, inv Invoice) {
			if inv.Totals.Requests != 2 {
				t.Fatalf("want the records at from and just before to, 2, got %d", inv.Totals.Requests)
			}
		},
	}, {
		// Mutation that turns this red: price a nil cost as 0, or drop the record.
		name: "nil cost on an engine record is an unpriced line with its tokens",
		recs: []ExportedRecord{invRec(1, "p"), invRec(2, "u", unpriced)},
		check: func(t *testing.T, inv Invoice) {
			l := lineOf(inv, "m1", AccuracyEngineFinal, "")
			if l == nil || l.CostUSD != nil || l.InputTokens != 10 || l.Requests != 1 {
				t.Fatalf("want an unpriced line with 10 input tokens and a null cost, got %+v", l)
			}
			if inv.Totals.UnpricedEngineRequests != 1 || inv.Totals.PricedRequests != 1 {
				t.Fatalf("totals must say one priced and one unpriced: %+v", inv.Totals)
			}
			if inv.Totals.PricedCostUSD != "0.000123456" {
				t.Fatalf("priced cost %s, want only the priced record's 0.000123456", inv.Totals.PricedCostUSD)
			}
		},
	}, {
		// Mutation that turns this red: fold estimated or unknown records into the unpriced count, or drop them.
		name: "estimated and unknown accuracy are their own lines and are never priced",
		recs: []ExportedRecord{invRec(1, "e", estimated), invRec(2, "k", unknown), invRec(3, "p")},
		check: func(t *testing.T, inv Invoice) {
			e := lineOf(inv, "m1", AccuracyEstimated, "")
			k := lineOf(inv, "m1", AccuracyUnknown, "")
			if e == nil || e.ContentEvents != 7 || e.CostUSD != nil || e.CutShort != 1 {
				t.Fatalf("estimated line %+v", e)
			}
			if k == nil || k.Refused != 1 || k.CostUSD != nil {
				t.Fatalf("unknown line %+v", k)
			}
			tt := inv.Totals
			if tt.EstimatedRequests != 1 || tt.UnknownRequests != 1 || tt.UnpricedEngineRequests != 0 ||
				tt.Requests != 3 || tt.PricedRequests != 1 {
				t.Fatalf("totals %+v", tt)
			}
		},
	}, {
		// Mutation that turns this red: key lines by model and accuracy only, which blends the two sources.
		name: "two price sources for one model are two lines",
		recs: []ExportedRecord{
			invRec(1, "a"),
			invRec(2, "b", func(r *ExportedRecord) { r.PriceSource, r.CostUSD = "table-b", new(0.5) }),
		},
		check: func(t *testing.T, inv Invoice) {
			a := lineOf(inv, "m1", AccuracyEngineFinal, "table-a")
			b := lineOf(inv, "m1", AccuracyEngineFinal, "table-b")
			if a == nil || b == nil || len(inv.Lines) != 2 {
				t.Fatalf("want one line per source, got %+v", inv.Lines)
			}
			if *a.CostUSD != "0.000123456" || *b.CostUSD != "0.500000000" {
				t.Fatalf("line costs %s and %s", *a.CostUSD, *b.CostUSD)
			}
			if inv.Totals.PricedCostUSD != "0.500123456" {
				t.Fatalf("priced total %s", inv.Totals.PricedCostUSD)
			}
		},
	}, {
		// Mutation that turns this red: stop counting partial priced requests.
		name: "partial accuracy is its own line and marks the cost a lower bound",
		recs: []ExportedRecord{invRec(1, "f"), invRec(2, "p", partial)},
		check: func(t *testing.T, inv Invoice) {
			if lineOf(inv, "m1", AccuracyEnginePartial, "table-a") == nil {
				t.Fatalf("no partial line: %+v", inv.Lines)
			}
			if inv.Totals.PartialPricedRequests != 1 || inv.Totals.PricedRequests != 2 {
				t.Fatalf("totals %+v", inv.Totals)
			}
		},
	}, {
		name: "another tenant's records are not billed",
		recs: []ExportedRecord{invRec(1, "a"), invRec(2, "b", func(r *ExportedRecord) { r.Tenant = "other" })},
		check: func(t *testing.T, inv Invoice) {
			if inv.Totals.Requests != 1 {
				t.Fatalf("requests %d, want 1", inv.Totals.Requests)
			}
		},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := BuildInvoice(invRows(t, tc.recs...), "acme", invFrom, invTo)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, inv)
		})
	}
}

// Mutation that turns this red: remove the duplicate check from BuildInvoice.
func TestBuildInvoiceRefusesDuplicateEntries(t *testing.T) {
	// The second copy lies outside the period, so a check over the period's rows alone would not see it.
	in := invRows(t, invRec(1, "a"), invRec(2, "a", endedAt(invTo.Add(time.Hour))))
	_, err := BuildInvoice(in, "acme", invFrom, invTo)
	if !errors.Is(err, ErrDuplicateEntries) || !strings.Contains(err.Error(), `"a" x2`) {
		t.Fatalf("want a refusal naming entry a twice, got %v", err)
	}
}

func TestBuildInvoiceRefusesBadArguments(t *testing.T) {
	if _, err := BuildInvoice(Ledgers{}, "", invFrom, invTo); err == nil {
		t.Fatal("an invoice without a tenant was built")
	}
	if _, err := BuildInvoice(Ledgers{}, "acme", invTo, invTo); err == nil {
		t.Fatal("an invoice over an empty period was built")
	}
}

// Mutation that turns this red: drop any one check from newLedgerRow.
func TestNewLedgerRowRefusesWhatTheSchemaWould(t *testing.T) {
	tests := map[string]func(*ExportedRecord){
		"cost on estimated":   func(r *ExportedRecord) { estimated(r); r.CostUSD, r.PriceSource = new(1.0), "x" },
		"cost without source": func(r *ExportedRecord) { r.PriceSource = "" },
		"source without cost": func(r *ExportedRecord) { r.CostUSD = nil },
		"negative cost":       func(r *ExportedRecord) { r.CostUSD = new(-1.0) },
		"tokens on unknown":   func(r *ExportedRecord) { unknown(r); r.InputTokens = 1 },
		"events on final":     func(r *ExportedRecord) { r.ContentEvents = 1 },
		"refused with tokens": func(r *ExportedRecord) { r.Outcome = OutcomeRefused },
		"bad outcome":         func(r *ExportedRecord) { r.Outcome = "done" },
		"bad accuracy":        func(r *ExportedRecord) { r.Accuracy = "exact" },
		"no tenant":           func(r *ExportedRecord) { r.Tenant = "" },
		"no entry id":         func(r *ExportedRecord) { r.EntryID = "" },
		"bad time":            func(r *ExportedRecord) { r.EndedAt = "yesterday" },
		"ends before start":   func(r *ExportedRecord) { r.StartedAt = invTo.Format(time.RFC3339Nano) },
		"tokens past max":     func(r *ExportedRecord) { r.OutputTokens = MaxTokens + 1 },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := newLedgerRow("L1", invRec(1, "a", mutate)); err == nil {
				t.Fatal("the row was accepted")
			}
		})
	}
}

func mixedRecords() []ExportedRecord {
	return []ExportedRecord{
		invRec(1, "a"),
		invRec(2, "b", func(r *ExportedRecord) { r.CostUSD = new(0.1) }),
		invRec(3, "c", func(r *ExportedRecord) { r.CostUSD = new(0.2) }),
		invRec(4, "d", func(r *ExportedRecord) { r.PriceSource, r.CostUSD = "table-b", new(1.0/3) }),
		invRec(5, "e", partial),
		invRec(6, "f", unpriced),
		invRec(7, "g", estimated),
		invRec(8, "h", unknown),
		invRec(9, "i", func(r *ExportedRecord) { r.Model = "m0" }),
	}
}

// The same records in any order give the same bytes, which a float sum in arrival order would not promise.
// Mutation that turns this red: sum costs as float64 in arrival order and print them with %v.
func TestInvoiceIsByteIdenticalWhateverTheOrder(t *testing.T) {
	base := invRows(t, mixedRecords()...)
	want, err := BuildInvoice(base, "acme", invFrom, invTo)
	if err != nil {
		t.Fatal(err)
	}
	wantText, err := want.Text()
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := want.JSON()
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 50 {
		shuffled := append([]LedgerRow(nil), base.Rows...)
		rng.Shuffle(len(shuffled), func(a, b int) { shuffled[a], shuffled[b] = shuffled[b], shuffled[a] })
		got, err := BuildInvoice(Ledgers{IDs: base.IDs, Rows: shuffled}, "acme", invFrom, invTo)
		if err != nil {
			t.Fatal(err)
		}
		gotText, _ := got.Text()
		gotJSON, _ := got.JSON()
		if !bytes.Equal(gotText, wantText) || !bytes.Equal(gotJSON, wantJSON) {
			t.Fatalf("order %d changed the output:\n%s\nwant:\n%s", i, gotText, wantText)
		}
	}
}

// The rendering is pinned in full once, so a change in decimals, column order or line order is seen.
// Mutation that turns this red: print the cost with fewer decimals, or order accuracies alphabetically.
func TestInvoiceText(t *testing.T) {
	inv, err := BuildInvoice(invRows(t, mixedRecords()...), "acme", invFrom, invTo)
	if err != nil {
		t.Fatal(err)
	}
	got, err := inv.Text()
	if err != nil {
		t.Fatal(err)
	}
	want := `tenant   acme
period   [2026-12-01T00:00:00Z, 2026-12-02T00:00:00Z) by request end
ledgers  L1
notice   ` + InvoiceNotice + `

MODEL  ACCURACY        PRICE SOURCE  REQUESTS  COMPLETED  CUT SHORT  INCOMPLETE  REFUSED  FAILED  INPUT TOKENS  OUTPUT TOKENS  CONTENT EVENTS  COST USD
m0     engine_final    table-a       1         1          0          0           0        0       10            20             0               0.000123456
m1     engine_final    -             1         1          0          0           0        0       10            20             0               not priced
m1     engine_final    table-a       3         3          0          0           0        0       30            60             0               0.300123456
m1     engine_final    table-b       1         1          0          0           0        0       10            20             0               0.333333333
m1     engine_partial  table-a       1         0          1          0           0        0       10            20             0               0.000123456
m1     estimated       -             1         0          1          0           0        0       0             0              7               not priced
m1     unknown         -             1         0          0          0           1        0       0             0              0               not priced

requests                  9
input tokens              70
output tokens             140
priced cost USD           0.633703701 over 6 priced requests
  of which lower bounds   1 partial requests
not covered by the cost   1 unpriced engine, 1 estimated, 1 unknown
`
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// An invoice read from a real ledger file matches one read from its export, so the two inputs are one source.
func TestInvoiceFromStoreAndExportAgree(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var recs []Record
	for _, e := range mixedRecords() {
		row, err := newLedgerRow("x", e)
		if err != nil {
			t.Fatal(err)
		}
		started, _ := time.Parse(time.RFC3339Nano, e.StartedAt)
		recs = append(recs, Record{EntryID: e.EntryID, RequestID: e.RequestID, Tenant: e.Tenant, Model: e.Model,
			Status: e.Status, Outcome: e.Outcome, CutShort: e.CutShort, Accuracy: e.Accuracy,
			InputTokens: e.InputTokens, OutputTokens: e.OutputTokens, ContentEvents: e.ContentEvents,
			CostUSD: e.CostUSD, PriceSource: e.PriceSource, StartedAt: started, EndedAt: row.Ended})
	}
	if _, err := s.Append(recs); err != nil {
		t.Fatal(err)
	}
	fromStore, err := ReadStore(context.Background(), s, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := s.After(context.Background(), 0, MaxExportLimit)
	if err != nil {
		t.Fatal(err)
	}
	pageJSON, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	fromExport, err := ReadExport(bytes.NewReader(pageJSON))
	if err != nil {
		t.Fatal(err)
	}
	a, err := BuildInvoice(fromStore, "acme", invFrom, invTo)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildInvoice(fromExport, "acme", invFrom, invTo)
	if err != nil {
		t.Fatal(err)
	}
	at, _ := a.JSON()
	bt, _ := b.JSON()
	if !bytes.Equal(at, bt) || a.Totals.Requests != 9 {
		t.Fatalf("store and export disagree:\n%s\n%s", at, bt)
	}
}

func TestReadExportIsStrict(t *testing.T) {
	if _, err := ReadExport(strings.NewReader(`{"ledgerId":"L","maxSeq":0,"records":[],"extra":1}`)); err == nil {
		t.Fatal("an unknown field was accepted")
	}
	if _, err := ReadExport(strings.NewReader(``)); err == nil {
		t.Fatal("an empty export was accepted")
	}
	if _, err := ReadExport(strings.NewReader(`{"maxSeq":0,"records":[]}`)); err == nil {
		t.Fatal("a page without a ledger id was accepted")
	}
	two := `{"ledgerId":"L","maxSeq":1,"records":[]}` + "\n" + `{"ledgerId":"L","maxSeq":1,"records":[]}`
	if _, err := ReadExport(strings.NewReader(two)); err != nil {
		t.Fatalf("concatenated pages were refused: %v", err)
	}
}
