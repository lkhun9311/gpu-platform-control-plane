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
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The reader opens a file read-only and refuses anything a gateway did not leave behind, and leaves it as it was.
// Mutation that turns this red: open with Open, or drop the table checks from checkReadable.
func TestOpenForReadRefusesWhatIsNotALedgerAndLeavesItAlone(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.db")
	db, err := sql.Open("sqlite", "file:"+other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE notes (body TEXT)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	// A closed WAL-mode file is the case where even a read-only open leaves -wal and -shm behind.
	walMode := filepath.Join(dir, "wal.db")
	db, err = sql.Open("sqlite", "file:"+walMode)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{`PRAGMA journal_mode=WAL`, `CREATE TABLE notes (body TEXT)`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	if _, err := os.Stat(walMode + "-wal"); err == nil {
		t.Fatal("the WAL-mode fixture was not closed cleanly")
	}
	text := filepath.Join(dir, "text.db")
	if err := os.WriteFile(text, []byte("not a database\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{empty, other, walMode, text, dir} {
		before, _ := os.ReadFile(path)
		if s, err := OpenForRead(path); err == nil {
			_ = s.Close()
			t.Fatalf("%s was opened as a usage ledger", filepath.Base(path))
		}
		after, _ := os.ReadFile(path)
		if !bytes.Equal(before, after) {
			t.Fatalf("%s changed under a refused read", filepath.Base(path))
		}
		// A rollback journal would mean SQLite wrote to the file.
		// A read-only open of a WAL-mode file may create an empty -wal and a -shm beside it, which is the documented
		// price of not opening immutable, so those are allowed for the WAL-mode fixture alone, and the -wal must be
		// empty.
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			fi, err := os.Stat(path + suffix)
			if err != nil {
				continue
			}
			if path != walMode || suffix == "-journal" || (suffix == "-wal" && fi.Size() != 0) {
				t.Fatalf("%s%s was created with %d bytes", filepath.Base(path), suffix, fi.Size())
			}
		}
	}
	if _, err := OpenForRead(filepath.Join(dir, "absent.db")); err == nil {
		t.Fatal("an absent file was opened")
	}
	if _, err := os.Stat(filepath.Join(dir, "absent.db")); err == nil {
		t.Fatal("the refusal created the file it refused")
	}
}

// A file with the version table at the right version and no records table is not a ledger, though every later
// check would pass it.
// Mutation that turns this red: drop the table checks from checkReadable.
func TestOpenForReadRefusesALedgerWithoutItsRecordsTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE usage_records`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if r, err := OpenForRead(path); err == nil {
		_ = r.Close()
		t.Fatal("a file without usage_records was opened as a ledger")
	}
}

// Mutation that turns this red: drop the schema version comparison.
func TestOpenForReadRefusesAnotherSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE schema_migrations SET version = 3`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if r, err := OpenForRead(path); err == nil {
		_ = r.Close()
		t.Fatal("a ledger at schema version 3 was read")
	}
}

// A ledger the gateway opened and wrote nothing to is read, and named, although it holds no row.
// Mutation that turns this red: take the invoice's ledger list from the rows instead of from what was read.
func TestAnEmptyLedgerIsStillNamed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id := w.ID()
	_ = w.Close()
	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	in, err := ReadStore(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	inv, err := BuildInvoice(in, "acme", invFrom, invTo)
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.Ledgers) != 1 || inv.Ledgers[0] != id {
		t.Fatalf("ledgers %v, want the empty ledger %s", inv.Ledgers, id)
	}
	rec, err := Reconcile(in, mustParse(t, scrape), ReconcileOptions{Tenant: "nobody"})
	if err != nil {
		t.Fatal(err)
	}
	if rec.LedgerID != id {
		t.Fatalf("the reconciliation names ledger %q, want %s", rec.LedgerID, id)
	}
}

// The golden page is the gateway's real wire format, so the field list the reader demands is the one it writes.
func TestReadExportAcceptsTheGoldenPage(t *testing.T) {
	f, err := os.Open(exportGolden)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	in, err := ReadExport(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Rows) != 2 || len(in.IDs) != 1 {
		t.Fatalf("read %d rows from %v", len(in.Rows), in.IDs)
	}
}

// Mutation that turns this red: skip requireFields, or let any field be null.
func TestReadExportRefusesMissingAndNullFields(t *testing.T) {
	golden, err := os.ReadFile(exportGolden)
	if err != nil {
		t.Fatal(err)
	}
	var page map[string]any
	if err := json.Unmarshal(golden, &page); err != nil {
		t.Fatal(err)
	}
	encode := func(p map[string]any) string {
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	clone := func() map[string]any {
		var c map[string]any
		_ = json.Unmarshal(golden, &c)
		return c
	}
	recordEdit := func(edit func(map[string]any)) string {
		c := clone()
		edit(c["records"].([]any)[0].(map[string]any))
		return encode(c)
	}
	refused := map[string]string{
		"only a ledger id":        `{"ledgerId":"L"}`,
		"records null":            `{"ledgerId":"L","maxSeq":0,"records":null}`,
		"maxSeq missing":          `{"ledgerId":"L","records":[]}`,
		"outputTokens missing":    recordEdit(func(r map[string]any) { delete(r, "outputTokens") }),
		"outputTokens null":       recordEdit(func(r map[string]any) { r["outputTokens"] = nil }),
		"costUSD missing":         recordEdit(func(r map[string]any) { delete(r, "costUSD") }),
		"tenant null":             recordEdit(func(r map[string]any) { r["tenant"] = nil }),
		"seq above the maxSeq":    recordEdit(func(r map[string]any) { r["seq"] = 3 }),
		"an unknown record field": recordEdit(func(r map[string]any) { r["region"] = "x" }),
	}
	for name, body := range refused {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadExport(strings.NewReader(body)); err == nil {
				t.Fatalf("accepted: %s", body)
			}
		})
	}
	accepted := map[string]string{
		"an empty page with explicit fields": `{"ledgerId":"L","maxSeq":0,"records":[]}`,
		"a null cost on an unpriced record": recordEdit(func(r map[string]any) {
			r["costUSD"], r["priceSource"] = nil, ""
		}),
	}
	for name, body := range accepted {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadExport(strings.NewReader(body)); err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

// Mutation that turns this red: drop any one of these checks from newLedgerRow.
func TestNewLedgerRowMirrorsTheRestOfTheSchema(t *testing.T) {
	long := strings.Repeat("x", MaxIDBytes+1)
	tests := map[string]func(*ExportedRecord){
		"status below 100":          func(r *ExportedRecord) { r.Status = 99 },
		"status above 599":          func(r *ExportedRecord) { r.Status = 600 },
		"cut short without a cause": func(r *ExportedRecord) { r.Outcome = OutcomeCutShort },
		"a cause on completed":      func(r *ExportedRecord) { r.CutShort = "client_gone" },
		"tenant too long":           func(r *ExportedRecord) { r.Tenant = long },
		"model too long":            func(r *ExportedRecord) { r.Model = long },
		"request id too long":       func(r *ExportedRecord) { r.RequestID = long },
		"seq zero":                  func(r *ExportedRecord) { r.Seq = 0 },
		"seq negative":              func(r *ExportedRecord) { r.Seq = -4 },
		"started at the epoch": func(r *ExportedRecord) {
			r.StartedAt = time.Unix(0, 0).UTC().Format(time.RFC3339Nano)
		},
		"ended past 2262": func(r *ExportedRecord) { r.EndedAt = "2300-01-01T00:00:00Z" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := newLedgerRow("L1", invRec(1, "a", mutate)); err == nil {
				t.Fatal("the row was accepted")
			}
		})
	}
	// The bounds themselves are allowed, as the schema allows them.
	edge := invRec(1, "a", func(r *ExportedRecord) {
		r.Tenant = strings.Repeat("é", MaxIDBytes)
		r.Model = strings.Repeat("m", MaxIDBytes)
		r.Status = 599
	})
	if _, err := newLedgerRow("L1", edge); err != nil {
		t.Fatalf("a row at the schema's bounds was refused: %v", err)
	}
}

// A model name is the caller's, so it may carry a tab, a newline or a terminal escape.
// Mutation that turns this red: print l.Model in the table without cell.
func TestInvoiceTextEscapesWhatWouldBreakTheTable(t *testing.T) {
	evil := "m\tFAKE\n\x1b[2Jx"
	in := invRows(t, invRec(1, "a", func(r *ExportedRecord) { r.Model = evil; r.Tenant = "ac me" }))
	inv, err := BuildInvoice(in, "ac me", invFrom, invTo)
	if err != nil {
		t.Fatal(err)
	}
	text, err := inv.Text()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"\x1b", "FAKE\n", "m\tFAKE"} {
		if strings.Contains(string(text), bad) {
			t.Fatalf("the table carries %q raw:\n%s", bad, text)
		}
	}
	if !strings.Contains(string(text), `"m\tFAKE\n\x1b[2Jx"`) || !strings.Contains(string(text), `tenant   "ac me"`) {
		t.Fatalf("the escaped values are not shown:\n%s", text)
	}
	js, err := inv.JSON()
	if err != nil {
		t.Fatal(err)
	}
	var back Invoice
	if err := json.Unmarshal(js, &back); err != nil {
		t.Fatal(err)
	}
	if back.Lines[0].Model != evil {
		t.Fatalf("the JSON changed the model to %q", back.Lines[0].Model)
	}
	if cell("-") == "-" {
		t.Fatal("a value that reads - is shown as the empty marker")
	}
}

// Mutation that turns this red: look for duplicates only in the selected rows.
func TestReconcileFindsADuplicateOutsideTheSelection(t *testing.T) {
	in := invRows(t, append(recRecords(), invRec(9, "a", func(r *ExportedRecord) { r.CostUSD = new(0.1) }))...)
	got, err := Reconcile(in, mustParse(t, scrape), ReconcileOptions{ThroughSeq: new(int64(3))})
	if err != nil {
		t.Fatal(err)
	}
	if got.Pass || len(got.Findings) != 1 || got.Findings[0].Kind != findingDuplicate {
		t.Fatalf("want exactly the duplicate finding:\n%s", got.Text())
	}
}

// An idle interval is AfterSeq equal to ThroughSeq: no row, so the counters' increase must be zero.
// Mutation that turns this red: treat an equal ThroughSeq as no upper bound.
func TestReconcileAnIdleInterval(t *testing.T) {
	in := invRows(t, recRecords()...)
	zero := CounterSnapshot{Requests: map[string]float64{}, Tokens: map[string]float64{}, Cost: map[string]float64{}}
	idle := ReconcileOptions{AfterSeq: 3, ThroughSeq: new(int64(3))}
	got, err := Reconcile(in, zero, idle)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Pass || got.Rows != 0 {
		t.Fatalf("an idle interval with no increase did not pass:\n%s", got.Text())
	}
	busy := zero
	busy.Requests = map[string]float64{joinKey("acme", "m1", OutcomeCompleted, AccuracyEngineFinal): 1}
	if got, _ := Reconcile(in, busy, idle); got.Pass {
		t.Fatal("an idle interval in which the counters rose passed")
	}
	// An explicit 0 upper bound is a bound, not an absent one.
	if got, _ := Reconcile(in, zero, ReconcileOptions{ThroughSeq: new(int64(0))}); !got.Pass || got.Rows != 0 {
		t.Fatalf("ThroughSeq 0 selected rows:\n%s", got.Text())
	}
	if _, err := Reconcile(in, zero, ReconcileOptions{AfterSeq: 3, ThroughSeq: new(int64(2))}); err == nil {
		t.Fatal("a ThroughSeq below AfterSeq was accepted")
	}
}
