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
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// Paging by cursor returns every row once, in insert order, and a duplicate append adds no row to page.
func TestAfterPagesEveryRowOnce(t *testing.T) {
	s := openTemp(t)
	for i := range 7 {
		mustAppend(t, s, rec(string(rune('a'+i)), "t", OutcomeCompleted, 1, 2, t0.Add(time.Duration(-i)*time.Minute)))
	}
	mustAppend(t, s, rec("a", "t", OutcomeCompleted, 1, 2, t0))
	var seen []string
	cursor := int64(0)
	for {
		page, err := s.After(context.Background(), cursor, 3)
		if err != nil {
			t.Fatal(err)
		}
		if page.MaxSeq != 7 {
			t.Fatalf("maxSeq %d, want 7", page.MaxSeq)
		}
		if len(page.Records) == 0 {
			break
		}
		for _, r := range page.Records {
			if r.Seq <= cursor {
				t.Fatalf("seq %d did not advance past cursor %d", r.Seq, cursor)
			}
			cursor = r.Seq
			seen = append(seen, r.EntryID)
		}
	}
	if got := len(seen); got != 7 || seen[0] != "a" || seen[6] != "g" {
		t.Fatalf("paged %v, want a..g once each", seen)
	}
}

// A prune that would empty the file keeps its newest row, so the next row is numbered past every Seq a reader saw.
// Mutation that turns this red: drop the MAX(rowid) guard from Prune, and the new row is numbered 1 again.
func TestPruneNeverLetsSeqGoBackwards(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, rec("1", "t", OutcomeCompleted, 1, 1, t0), rec("2", "t", OutcomeCompleted, 1, 1, t0))
	n, err := s.Prune(context.Background(), t0.Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want 1, the newest row kept", n, err)
	}
	mustAppend(t, s, rec("3", "t", OutcomeCompleted, 1, 1, t0.Add(2*time.Hour)))
	page, err := s.After(context.Background(), 2, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 || page.Records[0].EntryID != "3" || page.Records[0].Seq != 3 {
		t.Fatalf("a reader at seq 2 got %+v, want entry 3 at seq 3", page.Records)
	}
}

// The identity survives a reopen and differs between files, which is what lets a reader tell a renumbered file apart.
func TestLedgerIdentityIsStablePerFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	a, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	id := a.ID()
	_ = a.Close()
	b, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if id == "" || b.ID() != id {
		t.Fatalf("identity %q after reopen, was %q", b.ID(), id)
	}
	if other := openTemp(t); other.ID() == id {
		t.Fatal("two files share one identity")
	}
}

func TestExportHandlerRefusesBadBounds(t *testing.T) {
	s := openTemp(t)
	for _, q := range []string{"after=-1", "after=x", "limit=0", "limit=5001", "limit=x"} {
		rr := httptest.NewRecorder()
		ExportHandler(s, noWatermark).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?"+q, nil))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", q, rr.Code)
		}
	}
}

func TestExportHandlerServesCostAndTimes(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, priced(rec("1", "t", OutcomeCompleted, 10, 20, t0), 0.5), rec("2", "t", OutcomeRefused, 0, 0, t0))
	rr := httptest.NewRecorder()
	ExportHandler(s, noWatermark).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?after=0&limit=10", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var page ExportPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.LedgerID != s.ID() || len(page.Records) != 2 {
		t.Fatalf("page %+v", page)
	}
	first, second := page.Records[0], page.Records[1]
	if first.CostUSD == nil || *first.CostUSD != 0.5 || first.InputTokens != 10 || first.EndedAt != t0.Format(time.RFC3339Nano) {
		t.Fatalf("first record %+v", first)
	}
	if second.CostUSD != nil || second.Outcome != OutcomeRefused {
		t.Fatalf("second record %+v", second)
	}
}

// exportGolden is the export's wire format, shared with the control API, which reads it with types of its own.
// The control API's GatewayExportContractTest reads the same file, so a field renamed on either side fails a test.
const exportGolden = "testdata/export-page.json"

// goldenLedgerID stands in for the ledger id, which is minted per file and so cannot be pinned.
const goldenLedgerID = "LEDGER_ID"

// goldenCreatedAt stands in for the file's creation time, a valid instant so the control API can parse the golden.
const goldenCreatedAt = "2026-12-02T09:00:00Z"

// The test above decodes into the type the handler encodes, so a renamed JSON tag passes it.
// This one compares the handler's bytes with a file no Go type produced, so a renamed, added or dropped field fails.
// Run with UPDATE_EXPORT_GOLDEN=1 to rewrite the golden after an intended change, which the control API must follow.
func TestExportWireFormatMatchesGolden(t *testing.T) {
	s := openTemp(t)
	// One priced engine record and one cut-short estimated one, so every field holds a value that is not its zero.
	// The engine record carries a trace id and the estimated one none, so the golden pins the field and its omission.
	traced := priced(rec("1", "t", OutcomeCompleted, 10, 20, t0), 0.5)
	traced.TraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	// It carries a cached input count too, and the estimated one, whose engine reported nothing, does not.
	hit := int64(6)
	traced.CachedInputTokens = &hit
	mustAppend(t, s, traced, rec("2", "t", OutcomeCutShort, 0, 7, t0))
	// One loss row, so the control API's reader of the losses is pinned by the same file.
	if err := s.recordLoss(context.Background(), t0, t0.Add(30*time.Second), 3, lossCounted); err != nil {
		t.Fatal(err)
	}
	// A fixed watermark, so the field is in the golden and the control API's reader of it is pinned too.
	wm := func() (time.Time, bool) { return t0.Add(time.Minute), true }
	rr := httptest.NewRecorder()
	ExportHandler(s, wm).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?after=0&limit=10", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	// Only a ledgerId under its own name is replaced, so a renamed key still differs from the golden.
	if _, ok := got["ledgerId"]; ok {
		got["ledgerId"] = goldenLedgerID
	}
	// The creation time is the time of the test's open, so it too is replaced, under its own name only.
	if _, ok := got["createdAt"]; ok {
		got["createdAt"] = goldenCreatedAt
	}
	if os.Getenv("UPDATE_EXPORT_GOLDEN") != "" {
		b, err := json.MarshalIndent(got, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exportGolden, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(exportGolden)
	if err != nil {
		t.Fatal(err)
	}
	var want any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(any(got), want) {
		b, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("the export no longer matches %s, which the control API reads; it wrote:\n%s", exportGolden, b)
	}
}

// noWatermark is a recorder that cannot vouch for anything, for tests about the rows rather than the watermark.
func noWatermark() (time.Time, bool) { return time.Time{}, false }

// A row an earlier gateway wrote is in the file as it was, so the export gives its name in a form a reader can store.
// Mutation that turns this red: drop StorableModel from After.
func TestExportGivesAStoredModelNameInAFormAReaderCanStore(t *testing.T) {
	for in, want := range map[string]string{
		"plain":     "plain",
		"tab\tkept": "tab\tkept",
		"a\x00b":    "a�b",
		"é\x00":     "é�",
	} {
		if got := StorableModel(in); got != want {
			t.Errorf("StorableModel(%q) = %q, want %q", in, got, want)
		}
	}
	if got := StorableModel(strings.Repeat("\x00", MaxIDBytes)); len(got) > MaxIDBytes || !utf8.ValidString(got) {
		t.Errorf("a replaced name is %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	s := openTemp(t)
	stored := rec("a", "t", OutcomeCompleted, 1, 2, t0)
	stored.Model = "a\x00b"
	mustAppend(t, s, stored)
	page, err := s.After(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 || page.Records[0].Model != "a\uFFFDb" {
		t.Errorf("the export gave %+v, want one row of model %q", page.Records, "a\uFFFDb")
	}
}
