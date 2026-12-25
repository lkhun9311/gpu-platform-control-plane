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

// A version 2 file is upgraded in place and keeps its rows, which then read as rows with no trace.
// Mutation that turns this red: refuse version 2 instead of upgrading it.
func TestOpenUpgradesAVersionTwoLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, rec("old", "t", OutcomeCompleted, 5, 6, t0))
	// The version 2 file is made from a version 3 one by taking the column and the version row back out.
	if _, err := s.db.Exec(`ALTER TABLE usage_records DROP COLUMN trace_id; DELETE FROM schema_migrations WHERE version = 3; INSERT INTO schema_migrations VALUES (2, 1)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatalf("a version 2 ledger was not upgraded: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var have int
	if err := s.db.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&have); err != nil || have != schemaVersion {
		t.Fatalf("version after upgrade %d (%v)", have, err)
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
