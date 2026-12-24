package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 2, 10, 15, 0, 0, time.UTC)

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func rec(id, tenant, outcome string, in, out int64, at time.Time) Record {
	r := Record{EntryID: id, RequestID: "rid-" + id, Tenant: tenant, Model: "m", Status: 200, Outcome: outcome,
		InputTokens: in, OutputTokens: out, Accuracy: AccuracyEngineFinal, StartedAt: at.Add(-time.Second), EndedAt: at}
	switch outcome {
	case OutcomeCutShort:
		r.CutShort, r.Accuracy, r.ContentEvents, r.InputTokens, r.OutputTokens = "upstream_aborted", AccuracyEstimated, out, 0, 0
	case OutcomeRefused:
		r.Status, r.Accuracy = 429, AccuracyUnknown
	}
	return r
}

func priced(r Record, cost float64) Record {
	r.CostUSD, r.PriceSource = &cost, "test"
	return r
}

func totals(t *testing.T, s *Store) map[string]HourlyRow {
	t.Helper()
	rows, err := s.Hourly(context.Background(), time.Unix(0, 0), t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]HourlyRow{}
	for _, r := range rows {
		out[r.Tenant+"@"+r.HourStart.Format("15")] = r
	}
	return out
}

func mustAppend(t *testing.T, s *Store, recs ...Record) []bool {
	t.Helper()
	ins, err := s.Append(recs)
	if err != nil {
		t.Fatal(err)
	}
	return ins
}

// Completed, cut-short and refused requests sum exactly, per tenant and per hour, and an estimated record's content
// events are kept apart from tokens.
func TestHourlySums(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s,
		priced(rec("1", "a", OutcomeCompleted, 512, 128, t0), 0.5),
		rec("2", "a", OutcomeCutShort, 0, 37, t0.Add(10*time.Minute)),
		rec("3", "a", OutcomeRefused, 0, 0, t0.Add(20*time.Minute)),
		rec("4", "a", OutcomeCompleted, 100, 10, t0.Add(time.Hour)),
		rec("5", "b", OutcomeCompleted, 7, 3, t0),
	)
	got := totals(t, s)
	a10 := got["a@10"]
	if a10.Requests != 3 || a10.Completed != 1 || a10.CutShort != 1 || a10.Refused != 1 ||
		a10.InputTokens != 512 || a10.OutputTokens != 128 || a10.ContentEvents != 37 ||
		a10.EngineFinal != 1 || a10.Estimated != 1 || a10.Unknown != 1 || a10.CostUSD == nil || *a10.CostUSD != 0.5 {
		t.Fatalf("tenant a, 10:00: %+v", a10)
	}
	if r := got["a@11"]; r.Requests != 1 || r.OutputTokens != 10 || r.CostUSD != nil || r.Unpriced != 1 {
		t.Fatalf("tenant a, 11:00: %+v", r)
	}
	if r := got["b@10"]; r.InputTokens != 7 || r.OutputTokens != 3 {
		t.Fatalf("tenant b: %+v", r)
	}
}

// A write retried with entries already present adds nothing, and says so per record.
// Mutation that turns this red: drop ON CONFLICT DO NOTHING from the insert.
func TestAppendIsIdempotent(t *testing.T) {
	s := openTemp(t)
	batch := []Record{rec("1", "a", OutcomeCompleted, 512, 128, t0), rec("2", "a", OutcomeCompleted, 512, 128, t0)}
	if ins := mustAppend(t, s, batch...); !ins[0] || !ins[1] {
		t.Fatalf("first append: %v", ins)
	}
	if ins := mustAppend(t, s, batch...); ins[0] || ins[1] {
		t.Fatalf("retried append inserted %v; want nothing", ins)
	}
	if r := totals(t, s)["a@10"]; r.Requests != 2 || r.OutputTokens != 256 {
		t.Fatalf("after retry: %+v", r)
	}
}

// Records that contradict themselves are refused by the schema, and the error says the record is at fault.
func TestSchemaRefusesContradictions(t *testing.T) {
	s := openTemp(t)
	estimatedWithTokens := rec("2", "a", OutcomeCutShort, 0, 3, t0)
	estimatedWithTokens.OutputTokens = 3
	pricedUnknown := rec("3", "a", OutcomeCompleted, 0, 0, t0)
	pricedUnknown.Accuracy = AccuracyUnknown
	pricedUnknown = priced(pricedUnknown, 0)
	overLimit := rec("4", "a", OutcomeCompleted, MaxTokens+1, 0, t0)
	longID := rec("5", "a", OutcomeCompleted, 1, 1, t0)
	longID.RequestID = strings.Repeat("r", MaxIDBytes+1)
	for name, r := range map[string]Record{
		"refused with tokens": rec("1", "a", OutcomeRefused, 0, 5, t0), "estimated with tokens": estimatedWithTokens,
		"priced unknown": pricedUnknown, "over the token bound": overLimit, "overlong request id": longID,
	} {
		_, err := s.Append([]Record{r})
		var re *RecordError
		if !errors.As(err, &re) || !re.Permanent {
			t.Fatalf("%s: got %v, want a permanent record error", name, err)
		}
	}
}

// A ledger at another schema version, version 1 included, is refused rather than read.
func TestOpenRefusesOtherVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM schema_migrations; INSERT INTO schema_migrations VALUES (1, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "schema version 1") {
		t.Fatalf("got %v", err)
	}
}

// testRecorder runs a recorder over append and counts what the metrics hook sees.
func testRecorder(appendFn func([]Record) ([]bool, error)) (*Recorder, *int) {
	var mu sync.Mutex
	written := 0
	r := newRecorder(appendFn, 8, func(Record) { mu.Lock(); written++; mu.Unlock() }, nil)
	r.sleep = func(time.Duration) {}
	r.start()
	return r, &written
}

// The metrics hook sees each record the ledger holds exactly once, in each of the three ways a write can go.
// Mutations that turn this red: call onWritten for every record of a successful batch (row 2), or count only what
// the final attempt inserted (row 3).
func TestRecorderCountsWhatTheLedgerInserted(t *testing.T) {
	for _, tc := range []struct {
		name string
		// prior is already in the ledger before the record is submitted.
		prior bool
		// ambiguous makes the first commit land and still report failure.
		ambiguous    bool
		wantWritten  int
		wantLost     int64
		wantRequests int64
	}{
		{name: "new record, clean commit", wantWritten: 1, wantRequests: 1},
		{name: "resubmitted record already present", prior: true, wantWritten: 0, wantRequests: 1},
		{name: "commit landed and reported failure, then retried", ambiguous: true, wantWritten: 1, wantRequests: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openTemp(t)
			r0 := rec("1", "a", OutcomeCompleted, 512, 128, t0)
			if tc.prior {
				mustAppend(t, s, r0)
			}
			calls := 0
			r, written := testRecorder(func(b []Record) ([]bool, error) {
				calls++
				ins, err := s.Append(b)
				if tc.ambiguous && calls == 1 && err == nil {
					return ins, errors.Join(ErrCommitUnknown, errors.New("disk I/O error reported after the commit"))
				}
				return ins, err
			})
			r.Submit(r0)
			r.Close()
			if got := totals(t, s)["a@10"]; got.Requests != tc.wantRequests {
				t.Fatalf("ledger holds %d, want %d", got.Requests, tc.wantRequests)
			}
			if *written != tc.wantWritten || r.Lost() != tc.wantLost {
				t.Fatalf("written %d, lost %d; want %d and %d", *written, r.Lost(), tc.wantWritten, tc.wantLost)
			}
		})
	}
}

// A record the schema refuses is taken out of its batch, and the rest of the batch is written on the first retry.
// Mutation that turns this red: retry a permanent record error like any other failure.
func TestRecorderIsolatesAPoisonRecord(t *testing.T) {
	s := openTemp(t)
	attempts := 0
	var written int
	r := newRecorder(func(b []Record) ([]bool, error) { attempts++; return s.Append(b) }, 0, func(Record) { written++ }, nil)
	r.sleep = func(time.Duration) { t.Fatal("a permanent record error was retried after a back-off") }
	batch := []Record{rec("1", "a", OutcomeCompleted, 1, 1, t0), rec("2", "a", OutcomeRefused, 0, 5, t0),
		rec("3", "a", OutcomeCompleted, 1, 1, t0)}
	r.pending = int64(len(batch))
	r.write(batch)
	if got := totals(t, s)["a@10"]; got.Requests != 2 || r.Lost() != 1 || written != 2 || r.pending != 0 || attempts != 2 {
		t.Fatalf("stored %d, written %d, lost %d, pending %d, attempts %d; want 2, 2, 1, 0, 2",
			got.Requests, written, r.Lost(), r.pending, attempts)
	}
}

// A record that cannot be queued is counted lost, not silently dropped.
func TestRecorderCountsDropped(t *testing.T) {
	r := newRecorder(nil, 0, nil, nil)
	if r.Submit(rec("1", "a", OutcomeCompleted, 1, 1, t0)) {
		t.Fatal("a full queue took the record")
	}
	if r.Lost() != 1 {
		t.Fatalf("lost %d, want 1", r.Lost())
	}
}

// A writer stuck on the store does not hold the exit, and the records it had not settled are counted lost once: when
// it finally writes them, neither the lost count nor the metrics move again.
// Mutations that turn this red: wait for Close without a bound, or let settle count after the close gave up.
func TestRecorderCloseContextIsBoundedAndCountsOnce(t *testing.T) {
	block := make(chan struct{})
	r, written := testRecorder(func(b []Record) ([]bool, error) {
		<-block
		ins := make([]bool, len(b))
		for i := range ins {
			ins[i] = true
		}
		return ins, nil
	})
	r.Submit(rec("1", "a", OutcomeCompleted, 1, 1, t0))
	time.Sleep(50 * time.Millisecond)
	r.Submit(rec("2", "a", OutcomeCompleted, 1, 1, t0))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if r.CloseContext(ctx) {
		t.Fatal("a blocked writer reported finishing")
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("CloseContext waited %s", waited)
	}
	if r.Lost() != 2 {
		t.Fatalf("lost %d, want 2: one in the unconfirmed batch and one queued", r.Lost())
	}
	close(block)
	r.wg.Wait()
	if r.Lost() != 2 || *written != 0 {
		t.Fatalf("after the writer finished: lost %d, written %d; want 2 and 0, each record counted once", r.Lost(), *written)
	}
}

func TestLoadPrices(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p, err := LoadPrices(write("ok.json", `{"models":{"m":{"inputUSDPerMillion":1,"outputUSDPerMillion":2,"source":"s"}}}`+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c, src, ok := p.Cost("m", 1_000_000, 500_000); !ok || c != 2 || src != "s" {
		t.Fatalf("cost %v %q %v, want 2 from s", c, src, ok)
	}
	if _, _, ok := p.Cost("other", 1, 1); ok {
		t.Fatal("an unpriced model was priced")
	}
	for name, body := range map[string]string{
		"nosource.json": `{"models":{"m":{"inputUSDPerMillion":1,"outputUSDPerMillion":2}}}`,
		"typo.json":     `{"models":{"m":{"inputUSDPerMilion":1,"outputUSDPerMillion":2,"source":"s"}}}`,
		"neg.json":      `{"models":{"m":{"inputUSDPerMillion":-1,"outputUSDPerMillion":2,"source":"s"}}}`,
		"empty.json":    `{"models":{}}`,
		"noprice.json":  `{"models":{"m":{"source":"s"}}}`,
		"nullin.json":   `{"models":{"m":{"inputUSDPerMillion":null,"outputUSDPerMillion":2,"source":"s"}}}`,
		// Mutation that turns this red: stop reading after the first document.
		"trailing.json": `{"models":{"m":{"inputUSDPerMillion":1,"outputUSDPerMillion":2,"source":"s"}}} {"models":{}}`,
	} {
		if _, err := LoadPrices(write(name, body)); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}

// The shipped price table loads, so a deployment that points at it does not fail at start.
func TestShippedPriceTableLoads(t *testing.T) {
	p, err := LoadPrices("../../config/gateway/usage-prices.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p["qwen2.5-3b-instruct"]; !ok {
		t.Fatal("the shipped table does not price the model the A10G runs served")
	}
}

// A record's cost is the one it was written with, so a new price table does not rewrite history, and a tenant with
// no priced record reports an unknown cost rather than zero.
// Mutations that turn this red: price rows at report time, or report an unpriced tenant's cost as 0.
func TestReportCostIsFixedAtRecordTimeAndUnknownIsNull(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, priced(rec("1", "a", OutcomeCompleted, 0, 1_000_000, t0), 1), rec("2", "b", OutcomeCompleted, 1, 1, t0),
		priced(rec("3", "c", OutcomeCompleted, 0, 5, t0), 0))
	ctx := context.Background()
	one, err := BuildReport(ctx, s, Prices{"m": {OutputUSDPerMillion: 1, Source: "s"}}, 0, time.Unix(0, 0), t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	nine, _ := BuildReport(ctx, s, Prices{"m": {OutputUSDPerMillion: 9, Source: "s"}}, 0, time.Unix(0, 0), t0.Add(time.Hour))
	if *one.Tenants[0].CostUSD != 1 || *nine.Tenants[0].CostUSD != 1 {
		t.Fatalf("a past request's cost was %v then %v; want 1 both times", *one.Tenants[0].CostUSD, *nine.Tenants[0].CostUSD)
	}
	b, _ := json.Marshal(one.Tenants[1])
	if !strings.Contains(string(b), `"costUSD":null`) || one.Tenants[1].Unpriced != 1 {
		t.Fatalf("unpriced tenant: %s", b)
	}
	if c := one.Tenants[2].CostUSD; c == nil || *c != 0 {
		t.Fatalf("a tenant priced at zero: %v, want 0 and not null", c)
	}
	if !strings.Contains(one.Notice, "not a billing record") {
		t.Fatalf("notice %q", one.Notice)
	}
}

func serveUsage(t *testing.T, s *Store, query string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	Handler(s, nil, func() int64 { return 0 }).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage"+query, nil))
	return rr
}

// A bound past what Unix nanoseconds hold is refused rather than wrapped into a window that selects nothing.
// Mutation that turns this red: drop the range check in window.
func TestHandlerRefusesOutOfRangeBounds(t *testing.T) {
	s := openTemp(t)
	for _, q := range []string{"?to=2300-01-01T00:00:00Z", "?from=1900-01-01T00:00:00Z"} {
		if rr := serveUsage(t, s, q); rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d, want 400", q, rr.Code)
		}
	}
}

// A bare GET answers the last day, not everything ever recorded, and a window past MaxWindow is refused.
// Mutations that turn this red: default from to the epoch, or drop the MaxWindow check.
func TestHandlerWindowIsBounded(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, rec("1", "a", OutcomeCompleted, 1, 1, time.Now().Add(-48*time.Hour)),
		rec("2", "a", OutcomeCompleted, 1, 1, time.Now().Add(-time.Hour)))
	rr := serveUsage(t, s, "")
	var rep Report
	if err := json.Unmarshal(rr.Body.Bytes(), &rep); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("%d %v", rr.Code, err)
	}
	if len(rep.Tenants) != 1 || rep.Tenants[0].Requests != 1 {
		t.Fatalf("a bare GET answered %+v; want only the record from the last day", rep.Tenants)
	}
	if rr := serveUsage(t, s, "?from=2026-01-01T00:00:00Z&to=2026-03-01T00:00:00Z"); rr.Code != http.StatusBadRequest {
		t.Fatalf("a 59-day window answered %d, want 400", rr.Code)
	}
}

// The report's query runs under the request's context, so a client that left stops it.
// Mutation that turns this red: query with Query instead of QueryContext.
func TestHourlyHonoursTheContext(t *testing.T) {
	s := openTemp(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Hourly(ctx, time.Unix(0, 0), t0); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

// Prune deletes exactly the records that ended before the cut-off.
func TestPruneDeletesOnlyOldRecords(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, rec("1", "a", OutcomeCompleted, 1, 1, t0), rec("2", "a", OutcomeCompleted, 1, 1, t0.Add(2*time.Hour)))
	n, err := s.Prune(context.Background(), t0.Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1", n, err)
	}
	got := totals(t, s)
	if _, ok := got["a@10"]; ok || got["a@12"].Requests != 1 {
		t.Fatalf("after prune: %+v", got)
	}
}

// Two adjacent windows of the hourly report must never share a record, so the window is closed at its start and open
// at its end.
// Mutation that turns this red: select ended_at <= to in Store.Hourly.
func TestHourlyLeavesARecordThatEndsAtTheWindowEndToTheNextWindow(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	edge := t0.Truncate(time.Hour).Add(time.Hour)
	if _, err := s.Append([]Record{
		rec("before", "a", OutcomeCompleted, 1, 1, edge.Add(-time.Nanosecond)),
		rec("edge", "a", OutcomeCompleted, 10, 10, edge),
	}); err != nil {
		t.Fatal(err)
	}
	requests := func(from, to time.Time) int64 {
		t.Helper()
		rows, err := s.Hourly(ctx, from, to)
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		for _, r := range rows {
			n += r.Requests
		}
		return n
	}
	if got := requests(edge.Add(-time.Hour), edge); got != 1 {
		t.Fatalf("the window that ends at the record's end holds %d records, want only the one before it", got)
	}
	if got := requests(edge, edge.Add(time.Hour)); got != 1 {
		t.Fatalf("the window that starts at the record's end holds %d records, want the one on the edge", got)
	}
	if got := requests(edge.Add(-time.Hour), edge.Add(time.Hour)); got != 2 {
		t.Fatalf("the two windows together hold %d records, want 2", got)
	}
}

// A tenant is served one priced request a day through a 31-day month, and the gateway's default 30-day retention has
// run by the time the invoice is built, ten minutes after the month ends.
// The invoice summed the 30 rows left and returned no error, so it read as the whole month.
// Mutations that turn this red: open the ledger without installing the trigger, or let BuildInvoice ignore the mark.
func TestInvoiceOfAPeriodRetentionReachedIsRefusedOrMarkedPartial(t *testing.T) {
	store := openTemp(t)
	ctx := context.Background()
	month := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	next := month.AddDate(0, 1, 0)
	var batch []Record
	for d := range 31 {
		batch = append(batch, priced(rec(fmt.Sprintf("day%02d", d+1), "a", OutcomeCompleted, 1000, 1000,
			month.AddDate(0, 0, d).Add(12*time.Hour)), 1.0))
	}
	if _, err := store.Append(batch); err != nil {
		t.Fatal(err)
	}
	if p, err := store.Pruning(ctx); err != nil || !p.Recorded || p.Pruned {
		t.Fatalf("a ledger never pruned reports %+v, err %v", p, err)
	}
	// A prune that deletes nothing leaves no mark, because nothing is missing.
	if n, err := store.Prune(ctx, month); err != nil || n != 0 {
		t.Fatalf("pruned %d, err %v", n, err)
	}
	if p, _ := store.Pruning(ctx); p.Pruned {
		t.Fatal("a prune that deleted nothing left a mark")
	}
	cutoff := next.Add(10 * time.Minute).Add(-30 * 24 * time.Hour)
	if n, err := store.Prune(ctx, cutoff); err != nil || n != 1 {
		t.Fatalf("pruned %d, err %v; want the first day's record", n, err)
	}
	// An earlier cutoff later never moves the mark back.
	if _, err := store.Prune(ctx, cutoff.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The mark is one nanosecond past the end of the record that was deleted, not the cutoff retention asked for.
	mark := month.Add(12*time.Hour + time.Nanosecond)
	if p, err := store.Pruning(ctx); err != nil || !p.Pruned || !p.Before.Equal(mark) {
		t.Fatalf("mark %+v err=%v, want %v", p, err, mark)
	}

	in, err := ReadStore(ctx, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildInvoice(in, "a", month, next); !errors.Is(err, ErrPeriodPruned) {
		t.Fatalf("the invoice of the whole month: err %v, want ErrPeriodPruned", err)
	}
	inv, err := BuildPartialInvoice(in, "a", month, next)
	if err != nil {
		t.Fatal(err)
	}
	if !inv.Partial || len(inv.PrunedLedgers) != 1 || inv.PrunedLedgers[0].Ledger != store.ID() ||
		inv.PrunedLedgers[0].PrunedBefore == nil || !inv.PrunedLedgers[0].PrunedBefore.Equal(mark) || inv.Totals.Requests != 30 {
		t.Fatalf("partial invoice: %+v", inv)
	}
	text, err := inv.Text()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(text), "PARTIAL") || !strings.Contains(string(text), mark.Format(time.RFC3339Nano)) {
		t.Fatalf("the text form does not say the invoice is partial:\n%s", text)
	}

	// A period that starts at the mark or later lost nothing, so it is built as before and says nothing of pruning.
	whole, err := BuildInvoice(in, "a", mark, next)
	if err != nil {
		t.Fatal(err)
	}
	body, err := whole.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if whole.Partial || whole.Totals.Requests != 30 || strings.Contains(string(body), `"partial":`) ||
		strings.Contains(string(body), "prunedLedgers") {
		t.Fatalf("an invoice after the mark changed: %s", body)
	}

	// The mark is in the file, so a reader that opens it later, read-only, refuses the same period.
	path := store.path
	ro, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	again, err := ReadStore(ctx, ro, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildInvoice(again, "a", month, next); !errors.Is(err, ErrPeriodPruned) {
		t.Fatalf("read-only reader: err %v, want ErrPeriodPruned", err)
	}
}

// Two ledgers are read for one invoice, and only one of them was pruned into the period.
// Mutation that turns this red: drop the marks when Ledgers are merged.
func TestLedgersAddKeepsTheLatestPruningMark(t *testing.T) {
	early, late := t0, t0.Add(time.Hour)
	var all Ledgers
	all.Add(Ledgers{IDs: []string{"a"}, PrunedBefore: map[string]time.Time{"a": late}})
	all.Add(Ledgers{IDs: []string{"a", "b"}, PrunedBefore: map[string]time.Time{"a": early}})
	if got := all.PrunedBefore["a"]; !got.Equal(late) {
		t.Fatalf("mark of a is %v, want the later %v", got, late)
	}
	if _, ok := all.PrunedBefore["b"]; ok {
		t.Fatal("b was never pruned and has a mark")
	}
	if _, err := BuildInvoice(all, "t", early, late.Add(time.Hour)); !errors.Is(err, ErrPeriodPruned) {
		t.Fatalf("err %v, want ErrPeriodPruned", err)
	}
	if _, err := BuildInvoice(all, "t", late, late.Add(time.Hour)); err != nil {
		t.Fatalf("a period starting at the mark was refused: %v", err)
	}
}

// Two replicas were pruned to different times, and the refusal must name the later one.
// A period moved to the earlier one would be refused again.
// Mutation that turns this red: name the first ledger by id.
func TestInvoiceRefusalNamesTheLatestPruningMark(t *testing.T) {
	early, late := t0, t0.Add(time.Hour)
	in := Ledgers{IDs: []string{"a", "b"}, PrunedBefore: map[string]time.Time{"a": early, "b": late}}
	_, err := BuildInvoice(in, "t", early.Add(-time.Hour), late.Add(time.Hour))
	if !errors.Is(err, ErrPeriodPruned) || !strings.Contains(err.Error(), late.Format(time.RFC3339Nano)) ||
		strings.Contains(err.Error(), early.Format(time.RFC3339Nano)) {
		t.Fatalf("err %v, want the refusal to name %s", err, late.Format(time.RFC3339Nano))
	}
}

// A ledger written only by a gateway from before the mark has no pruning table.
// Read as never pruned, a file that gateway had pruned gave a whole-looking invoice of a period it had deleted from.
// Mutations that turn this red: read a file without the table as never pruned, let Open create the table empty in a
// file that already holds records, or start that file's mark at its oldest record.
func TestALedgerThatDoesNotRecordPruningIsNotReadAsUnpruned(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "usage.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// The ends are relative to the clock, because the upgrade's mark is.
	old, newer := time.Now().Add(-72*time.Hour).UTC(), time.Now().Add(-24*time.Hour).UTC()
	if _, err := store.Append([]Record{priced(rec("old", "a", OutcomeCompleted, 1, 1, old), 1), priced(rec("new", "a", OutcomeCompleted, 1, 1, newer), 1)}); err != nil {
		t.Fatal(err)
	}
	// What the earlier gateway left: its retention deleted a record, and the file has neither the table nor the trigger.
	for _, q := range []string{`DROP TRIGGER usage_records_pruned`, `DELETE FROM usage_records WHERE entry_id = 'old'`, `DROP TABLE ledger_pruning`} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	ro, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	in, err := ReadStore(ctx, ro, nil)
	_ = ro.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BuildInvoice(in, "a", newer.Add(-time.Hour), newer.Add(time.Hour)); !errors.Is(err, ErrPeriodPruned) {
		t.Fatalf("archived file: err %v, want ErrPeriodPruned", err)
	}
	inv, err := BuildPartialInvoice(in, "a", old.Add(-time.Hour), newer.Add(time.Hour))
	if err != nil || !inv.Partial || len(inv.PrunedLedgers) != 1 || inv.PrunedLedgers[0].PrunedBefore != nil {
		t.Fatalf("partial invoice %+v, err %v", inv, err)
	}

	// The gateway that opens the file next starts its mark at the time it opened it.
	before := time.Now()
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	p, err := store.Pruning(ctx)
	if err != nil || !p.Pruned || p.Before.Before(before) || p.Before.After(time.Now()) {
		t.Fatalf("after the upgrade the mark is %+v, err %v; want the time of the open", p, err)
	}
	in, err = ReadStore(ctx, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The oldest record left proves nothing: one that ended at the same instant may have been deleted.
	if _, err := BuildInvoice(in, "a", newer, newer.Add(time.Hour)); !errors.Is(err, ErrPeriodPruned) {
		t.Fatalf("upgraded file, period from its oldest record: err %v, want ErrPeriodPruned", err)
	}
	if _, err := BuildInvoice(in, "a", p.Before, p.Before.Add(time.Hour)); err != nil {
		t.Fatalf("upgraded file, period from the upgrade on: %v", err)
	}
}

// The clock was set back before the upgrade, so the file holds a record that ends after the time of the open.
// A mark at the time of the open would call a period whole that the earlier gateway may have deleted from.
// Mutation that turns this red: start the mark at the time of the open whatever the records say.
func TestTheUpgradeMarkIsNotBeforeTheLatestRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ahead := time.Now().Add(72 * time.Hour).UTC()
	if _, err := store.Append([]Record{priced(rec("ahead", "a", OutcomeCompleted, 1, 1, ahead), 1)}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`DROP TRIGGER usage_records_pruned`, `DROP TABLE ledger_pruning`} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p, err := store.Pruning(context.Background())
	if err != nil || !p.Pruned || !p.Before.Equal(ahead.Add(time.Nanosecond)) {
		t.Fatalf("mark %+v, err %v; want one nanosecond past %v", p, err, ahead)
	}
	// A second open finds the table and leaves the mark where it is.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if again, err := store.Pruning(context.Background()); err != nil || !again.Before.Equal(p.Before) {
		t.Fatalf("the mark moved on a second open: %+v, err %v", again, err)
	}
}

// The schema version is unchanged, so a gateway from before the mark can open the file again after a rollback.
// Its retention deletes with its own statement and knows nothing of the mark.
// Mutation that turns this red: record the mark in Prune and not in a trigger.
func TestADeleteThatIsNotPruneStillMovesTheMark(t *testing.T) {
	store := openTemp(t)
	ctx := context.Background()
	// Two records end at the same instant and a third later.
	if _, err := store.Append([]Record{priced(rec("x", "a", OutcomeCompleted, 1, 1, t0), 1),
		priced(rec("y", "a", OutcomeCompleted, 1, 1, t0), 1), priced(rec("z", "a", OutcomeCompleted, 1, 1, t0.Add(time.Hour)), 1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM usage_records WHERE entry_id = 'x'`); err != nil {
		t.Fatal(err)
	}
	p, err := store.Pruning(ctx)
	if err != nil || !p.Pruned || !p.Before.Equal(t0.Add(time.Nanosecond)) {
		t.Fatalf("mark %+v, err %v; want one nanosecond past %v", p, err, t0)
	}
	in, err := ReadStore(ctx, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A period that starts at the instant both ended holds the deleted one.
	if _, err := BuildInvoice(in, "a", t0, t0.Add(2*time.Hour)); !errors.Is(err, ErrPeriodPruned) {
		t.Fatalf("err %v, want ErrPeriodPruned", err)
	}
	if inv, err := BuildInvoice(in, "a", t0.Add(time.Nanosecond), t0.Add(2*time.Hour)); err != nil || inv.Totals.Requests != 1 {
		t.Fatalf("a period after the mark: %+v, err %v", inv.Totals, err)
	}
}
