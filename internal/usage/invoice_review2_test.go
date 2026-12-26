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
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// storedRecord is a valid record for writing to a real store.
func storedRecord(id string) Record {
	t := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	c := 0.5
	return Record{EntryID: id, RequestID: "rid-" + id, Tenant: "acme", Model: "m", Status: 200,
		Outcome: OutcomeCompleted, Accuracy: AccuracyEngineFinal, InputTokens: 1, OutputTokens: 2, CostUSD: &c,
		PriceSource: "s", StartedAt: t, EndedAt: t}
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// The gateway stores a request id's bytes as they came, and its export encoder turns each invalid byte into U+FFFD,
// three bytes, so a stored id at the 256-byte bound arrives longer than 256 bytes.
// The fixture goes through the store and the real export handler, so the widening is the encoder's own.
// Mutation that turns this red: compare len(RequestID) with MaxIDBytes again.
func TestAnExportedRequestIDAtTheByteBoundIsRead(t *testing.T) {
	s := openTemp(t)
	rec := storedRecord("a")
	rec.RequestID = "r" + strings.Repeat("\xff", MaxIDBytes-1)
	if _, err := s.Append([]Record{rec}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	ExportHandler(s, noWatermark).ServeHTTP(w, httptest.NewRequest("GET", "/usage/records", nil))
	if w.Code != 200 {
		t.Fatalf("export answered %d: %s", w.Code, w.Body.String())
	}
	in, err := ReadExport(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("the gateway's own export was refused: %v", err)
	}
	if got := len(in.Rows[0].RequestID); got <= MaxIDBytes {
		t.Fatalf("the exported id is %d bytes, so this fixture does not exercise the widening", got)
	}
	if _, err := ReadStore(context.Background(), s, nil); err != nil {
		t.Fatalf("the same ledger read directly was refused: %v", err)
	}
	// A value too long even if every U+FFFD had been one byte is still refused.
	long := invRec(1, "b", func(r *ExportedRecord) { r.RequestID = strings.Repeat("x", MaxIDBytes+1) })
	if _, err := newLedgerRow("L1", long); err == nil {
		t.Fatal("a request id of 257 valid bytes was accepted")
	}
}

// SQLite's length() of a TEXT value stops at the first NUL, and the schema bounds the tenant by it.
// Mutation that turns this red: count the whole string with utf8.RuneCountInString.
func TestTenantLengthIsCountedAsSQLiteCountsIt(t *testing.T) {
	if _, err := newLedgerRow("L1", invRec(1, "a", func(r *ExportedRecord) { r.Tenant = "\x00acme" })); err == nil {
		t.Fatal("a tenant SQLite counts as empty was accepted")
	}
	s := openTemp(t)
	rec := storedRecord("a")
	rec.Tenant = "acme\x00" + strings.Repeat("x", 2*MaxIDBytes)
	if _, err := s.Append([]Record{rec}); err != nil {
		t.Fatalf("the schema refused the fixture, so it does not show what SQLite counts: %v", err)
	}
	in, err := ReadStore(context.Background(), s, nil)
	if err != nil {
		t.Fatalf("a tenant the schema accepted was refused on read: %v", err)
	}
	if in.Rows[0].Tenant != rec.Tenant {
		t.Fatalf("the tenant came back as %q", in.Rows[0].Tenant)
	}
}

// The path is a file name, not a URI: "?", "#" and "%" in it must name the file and must not drop mode=ro.
// A decoy ledger sits at the name an unescaped "?" would cut the path to.
// Mutation that turns this red: build the DSN as "file:"+path+"?mode=ro".
func TestOpenForReadOpensExactlyTheNamedFile(t *testing.T) {
	dir := t.TempDir()
	mk := func(name string) string {
		w, err := Open(filepath.Join(dir, "tmp.db"))
		if err != nil {
			t.Fatal(err)
		}
		id := w.ID()
		_ = w.Close()
		if err := os.Rename(filepath.Join(dir, "tmp.db"), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	decoy := mk("led")
	names := []string{"led#x.db", "led%3F.db"}
	// Windows forbids "?" in a file name, so that case exists only elsewhere.
	if runtime.GOOS != "windows" {
		names = append(names, "led?mode=rwc.db")
	}
	for _, name := range names {
		want := mk(name)
		if want == decoy {
			t.Fatal("two ledgers share an identity")
		}
		before := dirEntries(t, dir)
		r, err := OpenForRead(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got := r.ID()
		_ = r.Close()
		if got != want {
			t.Fatalf("%s opened ledger %s, want %s", name, got, want)
		}
		// The only files a read-only open may add are the WAL sidecars of the file it was asked for.
		for _, e := range dirEntries(t, dir) {
			if !slices.Contains(before, e) && e != name+"-wal" && e != name+"-shm" {
				t.Fatalf("reading %s created %s", name, e)
			}
		}
	}
}

// A ledger the gateway closed is in WAL mode with no -wal beside it.
// Reading it may create an empty -wal and a -shm, the documented price of never opening immutable, but must leave the
// ledger's own bytes and every other file as they were.
// The connection itself must refuse a write, since ReadStore only queries and a writable connection would leave the
// bytes alone too.
// Mutation that turns this red: open with mode=rw, which lets SQLite write the file.
func TestReadingAClosedWALLedgerLeavesItsBytesAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append([]Record{storedRecord("a")}); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	before := dirEntries(t, dir)
	main, _ := os.ReadFile(path)
	if slices.Contains(before, "usage.db-wal") {
		t.Fatalf("the closed fixture still has a -wal: %v", before)
	}
	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	in, err := ReadStore(context.Background(), r, nil)
	if err != nil || len(in.Rows) != 1 {
		_ = r.Close()
		t.Fatalf("read %d rows, %v", len(in.Rows), err)
	}
	_, werr := r.db.Exec(`CREATE TABLE written_by_reader (a INTEGER)`)
	_ = r.Close()
	if werr == nil || !strings.Contains(strings.ToLower(werr.Error()), "readonly") {
		t.Fatalf("a write through the reader's connection returned %v, want SQLite's read-only refusal", werr)
	}
	for _, name := range dirEntries(t, dir) {
		if !slices.Contains(before, name) && name != "usage.db-wal" && name != "usage.db-shm" {
			t.Fatalf("reading created %s", name)
		}
	}
	if fi, err := os.Stat(path + "-wal"); err == nil && fi.Size() != 0 {
		t.Fatalf("reading wrote %d bytes of log", fi.Size())
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(main, again) {
		t.Fatal("reading changed the ledger file")
	}
}

// A ledger a writer still holds keeps rows in its -wal, and the reader must see them, also through a symlink, whose
// directory holds no -wal.
// Mutation that turns this red: open immutable, which reads the main file alone.
func TestReadingALiveLedgerSeesTheRowsInItsLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if _, err := w.Append([]Record{storedRecord("a"), storedRecord("b")}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("the writer has no -wal with rows in it (%v), so this fixture shows nothing", err)
	}
	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	in, err := ReadStore(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(in.Rows) != 2 {
		t.Fatalf("read %d rows of a live ledger, want the 2 in its log", len(in.Rows))
	}
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	rl, err := OpenForRead(link)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rl.Close() }()
	viaLink, err := ReadStore(context.Background(), rl, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(viaLink.Rows) != 2 {
		t.Fatalf("read %d rows of a live ledger through a symlink, want 2", len(viaLink.Rows))
	}
}

// The struct decode matches member names without regard to case and keeps the last of two, so only exact, single
// names may reach it.
// Mutation that turns this red: check members with a map decode again, which keeps the last duplicate silently.
func TestReadExportRefusesNoncanonicalAndDuplicateMembers(t *testing.T) {
	golden, err := os.ReadFile(exportGolden)
	if err != nil {
		t.Fatal(err)
	}
	g := strings.TrimSpace(string(golden))
	page := strings.TrimSuffix(g, "}")
	refused := map[string]string{
		"Records after records": page + `, "Records": []}`,
		"records twice":         page + `, "records": []}`,
		"OutputTokens after outputTokens": strings.Replace(g, `"outputTokens": 20,`,
			`"outputTokens": 20, "OutputTokens": 0,`, 1),
		"outputTokens twice":       strings.Replace(g, `"outputTokens": 20,`, `"outputTokens": 20, "outputTokens": 0,`, 1),
		"a capitalised page field": strings.Replace(g, `"ledgerId"`, `"LedgerId"`, 1),
	}
	for name, body := range refused {
		t.Run(name, func(t *testing.T) {
			if body == g {
				t.Fatal("the fixture edit did not apply")
			}
			if _, err := ReadExport(strings.NewReader(body)); err == nil {
				t.Fatalf("accepted:\n%s", body)
			}
		})
	}
}

// Go's JSON encoder leaves U+202E as it is, so a series key quoted as JSON can still reorder a terminal line.
// Mutation that turns this red: print the series key as it is in the text report.
func TestReconcileTextEscapesNonprintingRunes(t *testing.T) {
	rlo := "m\u202e1"
	in := invRows(t, invRec(1, "e\u202eid", func(r *ExportedRecord) { r.Model = rlo }),
		invRec(2, "e\u202eid", func(r *ExportedRecord) { r.Model = rlo }))
	got, err := Reconcile(in, mustParse(t, scrape), ReconcileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	text := string(got.Text())
	if strings.ContainsRune(text, '\u202e') {
		t.Fatalf("the text report carries U+202E raw:\n%s", text)
	}
	if !strings.Contains(text, "\"m\\u202e1\"") || !strings.Contains(text, "\"e\\u202eid\"") {
		t.Fatalf("the escaped values are not shown:\n%s", text)
	}
}

// Mutation that turns this red: accept any single gauge as the process start time.
func TestParseCountersRefusesAProcessStartThatIsNoTime(t *testing.T) {
	for name, line := range map[string]string{
		"infinite": "process_start_time_seconds +Inf",
		"NaN":      "process_start_time_seconds NaN",
		"zero":     "process_start_time_seconds 0",
		"negative": "process_start_time_seconds -5",
		"labelled": `process_start_time_seconds{pid="1"} 1.7e+09`,
	} {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(scrape, "process_start_time_seconds 1.7e+09", line, 1)
			if body == scrape {
				t.Fatal("the fixture edit did not apply")
			}
			if _, err := ParseCounters(strings.NewReader(body)); err == nil {
				t.Fatalf("accepted %s", line)
			}
		})
	}
}

// "link/.." names the parent of the link's target, which a lexical clean of the path would take for the link's own
// directory, where a decoy ledger waits.
// Mutation that turns this red: take filepath.Abs of the path as given instead of resolving symlinks first.
func TestOpenForReadResolvesSymlinksBeforeCleaningThePath(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	mk := func(path string) string {
		w, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = w.Close() }()
		return w.ID()
	}
	want := mk(filepath.Join(realDir, "x.db"))
	decoy := mk(filepath.Join(base, "x.db"))
	if err := os.Symlink(filepath.Join(realDir, "sub"), filepath.Join(base, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	r, err := OpenForRead(filepath.Join(base, "link") + string(filepath.Separator) + ".." +
		string(filepath.Separator) + "x.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if got := r.ID(); got != want {
		t.Fatalf("opened ledger %s, want %s (the decoy is %s)", got, want, decoy)
	}
}

// The gateway decodes the model from the request's JSON before it cuts it, so a stored model is valid UTF-8 and an
// exported one is its exact bytes; only the request id may have been widened by the export.
// Mutation that turns this red: apply the U+FFFD allowance to the model too.
func TestOnlyAnExportedRequestIDGetsTheReplacementAllowance(t *testing.T) {
	golden, err := os.ReadFile(exportGolden)
	if err != nil {
		t.Fatal(err)
	}
	fffd := strings.Repeat("\uFFFD", 100)
	body := strings.Replace(string(golden), `"model": "m",`, `"model": "`+fffd+`",`, 1)
	if body == string(golden) {
		t.Fatal("the fixture edit did not apply")
	}
	if _, err := ReadExport(strings.NewReader(body)); err == nil {
		t.Fatal("an exported model of 300 bytes was read as a stored one of 100")
	}
	// A request id read from the file itself is its stored bytes, so no allowance applies there either.
	// Mutation that turns this red: treat every row as exported.
	wide := invRec(1, "a", func(r *ExportedRecord) { r.RequestID = strings.Repeat("\uFFFD", 100) })
	if _, err := newLedgerRow("L1", wide); err == nil {
		t.Fatal("a 300-byte request id read from the file was accepted")
	}
}

// A relative link read from a directory entered through a symlink resolves where the link lives, not against the
// shell's logical working directory, beside which a decoy ledger waits.
// Mutation that turns this red: resolve the relative path first and take filepath.Abs of the result.
func TestOpenForReadResolvesARelativeLinkFromTheRealDirectory(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "real", "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	mk := func(path string) string {
		w, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = w.Close() }()
		return w.ID()
	}
	want := mk(filepath.Join(base, "real", "usage.db"))
	decoy := mk(filepath.Join(base, "usage.db"))
	view := filepath.Join(base, "view")
	if err := os.Symlink(sub, view); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "usage.db"), filepath.Join(sub, "link.db")); err != nil {
		t.Fatal(err)
	}
	// t.Chdir also sets PWD to the logical path, so os.Getwd reports the view and not the real directory.
	t.Chdir(view)
	r, err := OpenForRead("link.db")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if got := r.ID(); got != want {
		t.Fatalf("opened ledger %s, want %s (the decoy is %s)", got, want, decoy)
	}
}
