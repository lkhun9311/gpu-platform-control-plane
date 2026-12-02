package usage

import (
	"errors"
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
		InputTokens: in, OutputTokens: out, UsageSource: SourceEngine, StartedAt: at.Add(-time.Second), EndedAt: at}
	switch outcome {
	case OutcomeCutShort:
		r.CutShort, r.UsageSource = "upstream_aborted", SourceCounted
	case OutcomeRefused:
		r.Status, r.UsageSource = 429, SourceNone
	}
	return r
}

func totals(t *testing.T, s *Store) map[string]HourlyRow {
	t.Helper()
	rows, err := s.Hourly(time.Unix(0, 0), t0.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]HourlyRow{}
	for _, r := range rows {
		out[r.Tenant+"@"+r.HourStart.Format("15")] = r
	}
	return out
}

// Completed, cut-short and refused requests sum exactly, per tenant and per hour.
func TestHourlySums(t *testing.T) {
	s := openTemp(t)
	_, err := s.Append([]Record{
		rec("1", "a", OutcomeCompleted, 512, 128, t0),
		rec("2", "a", OutcomeCutShort, 0, 37, t0.Add(10*time.Minute)),
		rec("3", "a", OutcomeRefused, 0, 0, t0.Add(20*time.Minute)),
		rec("4", "a", OutcomeCompleted, 100, 10, t0.Add(time.Hour)),
		rec("5", "b", OutcomeCompleted, 7, 3, t0),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := totals(t, s)
	a10 := got["a@10"]
	if a10.Requests != 3 || a10.Completed != 1 || a10.CutShort != 1 || a10.Refused != 1 ||
		a10.InputTokens != 512 || a10.OutputTokens != 165 || a10.WithoutEngineUsage != 2 {
		t.Fatalf("tenant a, 10:00: %+v", a10)
	}
	if r := got["a@11"]; r.Requests != 1 || r.OutputTokens != 10 {
		t.Fatalf("tenant a, 11:00: %+v", r)
	}
	if r := got["b@10"]; r.InputTokens != 7 || r.OutputTokens != 3 {
		t.Fatalf("tenant b: %+v", r)
	}
}

// A write retried with entries already present adds nothing.
// Mutation that turns this red: drop ON CONFLICT DO NOTHING from the insert.
func TestAppendIsIdempotent(t *testing.T) {
	s := openTemp(t)
	batch := []Record{rec("1", "a", OutcomeCompleted, 512, 128, t0), rec("2", "a", OutcomeCompleted, 512, 128, t0)}
	if n, err := s.Append(batch); err != nil || n != 2 {
		t.Fatalf("first append: %d, %v", n, err)
	}
	if n, err := s.Append(batch); err != nil || n != 0 {
		t.Fatalf("retried append: added %d, %v; want 0 and no error", n, err)
	}
	if r := totals(t, s)["a@10"]; r.Requests != 2 || r.OutputTokens != 256 {
		t.Fatalf("after retry: %+v", r)
	}
}

// A refused request with tokens contradicts itself, and the ledger refuses to store it.
func TestRefusedWithTokensIsRefused(t *testing.T) {
	s := openTemp(t)
	if _, err := s.Append([]Record{rec("1", "a", OutcomeRefused, 0, 5, t0)}); err == nil {
		t.Fatal("a refused request carrying tokens was stored")
	}
}

// A ledger at another schema version is refused rather than read.
func TestOpenRefusesOtherVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO schema_migrations VALUES (2, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "schema version 2") {
		t.Fatalf("got %v", err)
	}
}

// A batch whose commit landed and still reported failure is retried, and the ledger holds it once.
// The metrics hook also sees it once, because it runs only on the attempt that succeeded.
func TestRecorderRetryAfterAmbiguousCommit(t *testing.T) {
	s := openTemp(t)
	var mu sync.Mutex
	written := 0
	r := &Recorder{store: s, ch: make(chan Record, 8), onWritten: func(Record) { mu.Lock(); written++; mu.Unlock() }}
	calls := 0
	r.append = func(b []Record) (int, error) {
		calls++
		n, err := s.Append(b)
		if calls == 1 && err == nil {
			return n, errors.New("disk I/O error reported after the commit")
		}
		return n, err
	}
	r.wg.Add(1)
	go r.run()
	r.Submit(rec("1", "a", OutcomeCompleted, 512, 128, t0))
	r.Close()
	if got := totals(t, s)["a@10"]; got.Requests != 1 || got.OutputTokens != 128 {
		t.Fatalf("after the retry: %+v", got)
	}
	if written != 1 || r.Lost() != 0 {
		t.Fatalf("written %d, lost %d; want 1 and 0", written, r.Lost())
	}
}

// A record that cannot be queued is counted lost, not silently dropped.
func TestRecorderCountsDropped(t *testing.T) {
	r := &Recorder{ch: make(chan Record)}
	if r.Submit(rec("1", "a", OutcomeCompleted, 1, 1, t0)) {
		t.Fatal("a full queue took the record")
	}
	if r.Lost() != 1 {
		t.Fatalf("lost %d, want 1", r.Lost())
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
	p, err := LoadPrices(write("ok.json", `{"models":{"m":{"inputUSDPerMillion":1,"outputUSDPerMillion":2,"source":"s"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := p.Cost("m", 1_000_000, 500_000); !ok || c != 2 {
		t.Fatalf("cost %v %v, want 2", c, ok)
	}
	if _, ok := p.Cost("other", 1, 1); ok {
		t.Fatal("an unpriced model was priced")
	}
	for name, body := range map[string]string{
		"nosource.json": `{"models":{"m":{"inputUSDPerMillion":1,"outputUSDPerMillion":2}}}`,
		"typo.json":     `{"models":{"m":{"inputUSDPerMilion":1,"outputUSDPerMillion":2,"source":"s"}}}`,
		"neg.json":      `{"models":{"m":{"inputUSDPerMillion":-1,"outputUSDPerMillion":2,"source":"s"}}}`,
		"empty.json":    `{"models":{}}`,
		"noprice.json":  `{"models":{"m":{"source":"s"}}}`,
		"nullin.json":   `{"models":{"m":{"inputUSDPerMillion":null,"outputUSDPerMillion":2,"source":"s"}}}`,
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

// A bound past what Unix nanoseconds hold is refused rather than wrapped into a window that selects nothing.
// Mutation that turns this red: drop the range check in Handler.
func TestHandlerRefusesOutOfRangeBounds(t *testing.T) {
	s := openTemp(t)
	for _, q := range []string{"to=2300-01-01T00:00:00Z", "from=1900-01-01T00:00:00Z"} {
		rr := httptest.NewRecorder()
		Handler(s, nil, func() int64 { return 0 }).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage?"+q, nil))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d, want 400", q, rr.Code)
		}
	}
}

// A writer stuck on the store does not hold the exit, and both the batch it holds and the queue behind it are counted
// lost.
// Mutation that turns this red: wait for Close without a bound.
func TestRecorderCloseWithinIsBounded(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	r := &Recorder{ch: make(chan Record, 8), append: func([]Record) (int, error) { <-block; return 0, nil }}
	r.wg.Add(1)
	go r.run()
	r.Submit(rec("1", "a", OutcomeCompleted, 1, 1, t0))
	time.Sleep(50 * time.Millisecond)
	r.Submit(rec("2", "a", OutcomeCompleted, 1, 1, t0))
	start := time.Now()
	if r.CloseWithin(100 * time.Millisecond) {
		t.Fatal("a blocked writer reported finishing")
	}
	if waited := time.Since(start); waited > time.Second {
		t.Fatalf("CloseWithin waited %s", waited)
	}
	if r.Lost() != 2 {
		t.Fatalf("lost %d, want 2: one in the unconfirmed batch and one queued", r.Lost())
	}
}
