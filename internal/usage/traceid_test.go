package usage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

const testTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"

// A record's trace id survives the ledger and the export, which is the path the control API copies it along.
// Mutation that turns this red: drop trace_id from the export's SELECT.
func TestTraceIDRoundTripsThroughTheExport(t *testing.T) {
	s := openTemp(t)
	withTrace := rec("1", "t", OutcomeCompleted, 3, 4, t0)
	withTrace.TraceID = testTraceID
	mustAppend(t, s, withTrace, rec("2", "t", OutcomeCompleted, 3, 4, t0))
	page, err := s.After(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 2 || page.Records[0].TraceID != testTraceID || page.Records[1].TraceID != "" {
		t.Fatalf("exported trace ids %+v", page.Records)
	}
}

// The schema refuses a trace id that is not 32 lower-case hex digits, so no copy of the ledger can hold one Jaeger cannot look up.
func TestSchemaRefusesAMalformedTraceID(t *testing.T) {
	s := openTemp(t)
	for _, bad := range []string{"4BF92F3577B34DA6A3CE929D0E0E4736", "4bf92f3577b34da6", testTraceID + "00", "zzf92f3577b34da6a3ce929d0e0e4736"} {
		r := rec("x", "t", OutcomeCompleted, 1, 1, t0)
		r.TraceID = bad
		if _, err := s.Append([]Record{r}); err == nil {
			t.Fatalf("trace id %q was stored", bad)
		}
	}
}

// ledgerWithoutTraceID writes a ledger as a build before the trace id column left it, holding one row.
func ledgerWithoutTraceID(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, rec("old", "t", OutcomeCompleted, 5, 6, t0))
	if _, err := s.db.Exec(`ALTER TABLE usage_records DROP COLUMN trace_id`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	return path
}

// A file without the trace id column gains it in place and keeps its rows, which then read as rows with no trace.
// Its version stays 2, so a gateway rolled back to a build without the column still opens it.
// Mutation that turns this red: write version 3 when the column is added.
func TestOpenAddsTheTraceIDColumnWithoutChangingTheVersion(t *testing.T) {
	path := ledgerWithoutTraceID(t)
	s, err := Open(path)
	if err != nil {
		t.Fatalf("a ledger without the trace id column was not extended: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var have int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&have); err != nil || have != 2 {
		t.Fatalf("version after adding the column %d (%v)", have, err)
	}
	page, err := s.After(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 || page.Records[0].EntryID != "old" || page.Records[0].TraceID != "" {
		t.Fatalf("upgraded rows %+v", page.Records)
	}
	upgraded := rec("new", "t", OutcomeCompleted, 1, 1, t0)
	upgraded.TraceID = testTraceID
	mustAppend(t, s, upgraded)
	bad := rec("bad", "t", OutcomeCompleted, 1, 1, t0)
	bad.TraceID = "nothex"
	if _, err := s.Append([]Record{bad}); err == nil || !strings.Contains(err.Error(), "CHECK") {
		t.Fatalf("the upgraded column lost its check: %v", err)
	}
	// A build without the column inserts by column name and leaves trace_id out, which the default fills.
	if _, err := s.db.Exec(`INSERT INTO usage_records (entry_id, request_id, tenant, model, status, outcome, cut_short,
		accuracy, input_tokens, output_tokens, content_events, cost_usd, price_source,
		started_at_unix_nanos, ended_at_unix_nanos)
		SELECT 'rolled-back', request_id, tenant, model, status, outcome, cut_short,
		accuracy, input_tokens, output_tokens, content_events, cost_usd, price_source,
		started_at_unix_nanos, ended_at_unix_nanos FROM usage_records WHERE entry_id = 'old'`); err != nil {
		t.Fatalf("an insert without the trace id column was refused: %v", err)
	}
}

// The invoice and reconcile commands read an archived ledger without the column, and its rows carry no trace.
// Mutation that turns this red: select trace_id whatever the file holds, or refuse any version but the newest.
func TestOpenForReadReadsALedgerWithoutTheTraceIDColumn(t *testing.T) {
	path := ledgerWithoutTraceID(t)
	s, err := OpenForRead(path)
	if err != nil {
		t.Fatalf("an archived ledger without the trace id column was refused: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	page, err := s.After(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 || page.Records[0].EntryID != "old" || page.Records[0].TraceID != "" {
		t.Fatalf("archived rows %+v", page.Records)
	}
}

// A file an earlier build of this change marked version 3 is opened by both paths, since its rows are the same.
// Mutation that turns this red: accept only version 2.
func TestAFileMarkedVersionThreeStillOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO schema_migrations VALUES (3, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err = Open(path); err != nil {
		t.Fatalf("Open refused a file marked version 3: %v", err)
	}
	_ = s.Close()
	if s, err = OpenForRead(path); err != nil {
		t.Fatalf("OpenForRead refused a file marked version 3: %v", err)
	}
	_ = s.Close()
}

// A spool frame carries the trace id, and a frame written before the field existed reads back as no trace.
func TestSpoolFrameCarriesTheTraceID(t *testing.T) {
	r := rec("1", "t", OutcomeCompleted, 1, 1, t0)
	r.TraceID = testTraceID
	frame, err := encodeFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodePayload(frame[frameHeader:])
	if err != nil || got.TraceID != testTraceID {
		t.Fatalf("decoded %+v (%v)", got, err)
	}
	old := append([]byte{spoolFormat}, []byte(`{"entryId":"1","tenant":"t","status":200,"outcome":"completed","accuracy":"engine_final","startedAt":1,"endedAt":2}`)...)
	got, err = decodePayload(old)
	if err != nil || got.TraceID != "" {
		t.Fatalf("an old frame decoded as %+v (%v)", got, err)
	}
}
