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
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// exportPage serves one page of the recorder's export handler and decodes it.
func exportPage(t *testing.T, s *Store, r *Recorder) ExportPage {
	t.Helper()
	rr := httptest.NewRecorder()
	RecorderExportHandler(s, r).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?after=0&limit=10", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var page ExportPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func parseRFC(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// A process killed in place leaves its ledger file without a clean end, and whatever it held in memory, queued records
// and requests in flight, is gone with no row and no count.
// The next start must say so in the file, from the highest watermark the dead process advertised, because every record
// it lost ended at or after that time.
// Mutation that turns this red: skip the open-run check at start, and the page carries no loss.
func TestAStartAfterAnUncleanExitRecordsALossFromTheFloor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r1 := NewRecorder(s1, 8, nil, nil)
	p1 := exportPage(t, s1, r1)
	if p1.Watermark == nil {
		t.Fatal("the first process advertised no watermark")
	}
	floor := parseRFC(t, *p1.Watermark)
	if len(p1.Losses) != 0 {
		t.Fatalf("a fresh file reports losses %+v", p1.Losses)
	}
	// The process dies here: the writer stops, but EndRun never runs.
	r1.Close()
	_ = s1.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	before := time.Now()
	r2 := NewRecorder(s2, 8, nil, nil)
	t.Cleanup(r2.Close)
	p2 := exportPage(t, s2, r2)
	if len(p2.Losses) != 1 {
		t.Fatalf("losses %+v, want exactly one for the unclean exit", p2.Losses)
	}
	l := p2.Losses[0]
	if from := parseRFC(t, l.From); !from.Equal(floor) {
		t.Fatalf("loss starts at %v, want the dead process's last watermark %v", from, floor)
	}
	if to := parseRFC(t, l.To); to.Before(before) {
		t.Fatalf("loss ends at %v, before this start at %v", to, before)
	}
	if l.Records != -1 {
		t.Fatalf("loss records %d, want -1 for a count nobody knows", l.Records)
	}
}

// A process that closes its ledger cleanly leaves no loss for the next start to report.
// Mutation that turns this red: never clear the open-run marker, and every restart reads as a crash.
func TestACleanExitLeavesNoLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r1 := NewRecorder(s1, 8, nil, nil)
	exportPage(t, s1, r1)
	r1.Close()
	if err := r1.EndRun(context.Background(), s1); err != nil {
		t.Fatal(err)
	}
	_ = s1.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	r2 := NewRecorder(s2, 8, nil, nil)
	t.Cleanup(r2.Close)
	if p := exportPage(t, s2, r2); len(p.Losses) != 0 {
		t.Fatalf("losses %+v after a clean exit", p.Losses)
	}
}

// A record counted lost in a live process ended at or after the last advertised watermark, and the watermark's own
// definition ("in this file or counted lost") would let it pass that record silently.
// So the watermark stays where it was until a loss row covering it is in the file, and the page that first carries
// a later watermark also carries that row.
// Mutation that turns this red: let Watermark advance while a loss is unrecorded.
func TestALostRecordHoldsTheWatermarkUntilItsLossIsInTheFile(t *testing.T) {
	s := openTemp(t)
	r := NewRecorder(s, 8, nil, nil)
	t.Cleanup(r.Close)
	held := parseRFC(t, *exportPage(t, s, r).Watermark)
	// A request cut by the shutdown deadline, or a full queue: served, and never written.
	r.AddLost(1)
	time.Sleep(5 * time.Millisecond)
	w, ok := r.Watermark()
	if !ok {
		t.Fatal("no watermark while the recorder runs")
	}
	if w.After(held) {
		t.Fatalf("watermark moved to %v past %v while a lost record was not yet recorded", w, held)
	}
	p := exportPage(t, s, r)
	if len(p.Losses) != 1 || p.Losses[0].Records != 1 || !parseRFC(t, p.Losses[0].From).Equal(held) {
		t.Fatalf("losses %+v, want one of 1 record from %v", p.Losses, held)
	}
	time.Sleep(5 * time.Millisecond)
	if after := parseRFC(t, *exportPage(t, s, r).Watermark); !after.After(held) {
		t.Fatalf("watermark %v did not move past %v once the loss was recorded", after, held)
	}
}

// A clean exit after a loss nobody exported still writes the loss, so the next process does not hide it.
// Mutation that turns this red: clear the marker in EndRun without recording what is pending.
func TestEndRunRecordsALossNotYetExported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r1 := NewRecorder(s1, 8, nil, nil)
	exportPage(t, s1, r1)
	r1.AddLost(2)
	r1.Close()
	if err := r1.EndRun(context.Background(), s1); err != nil {
		t.Fatal(err)
	}
	_ = s1.Close()

	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	r2 := NewRecorder(s2, 8, nil, nil)
	t.Cleanup(r2.Close)
	p := exportPage(t, s2, r2)
	if len(p.Losses) != 1 || p.Losses[0].Records != 2 {
		t.Fatalf("losses %+v, want one of 2 records", p.Losses)
	}
}

// Each way a live process counts a record lost holds the watermark, not only the exit deadline's: a full queue and a
// batch whose writes all failed reach the same count by other paths.
// Mutation that turns this red: hold the watermark only in AddLost.
func TestEveryCountedLossHoldsTheWatermark(t *testing.T) {
	for _, tc := range []struct {
		name string
		// lose makes the recorder count at least one record lost, and is given a hook to release a blocked writer.
		lose func(t *testing.T) *Recorder
	}{
		{name: "full queue", lose: func(t *testing.T) *Recorder {
			block := make(chan struct{})
			r, _ := testRecorder(func(b []Record) ([]bool, error) { <-block; return make([]bool, len(b)), nil })
			t.Cleanup(func() { close(block); r.Close() })
			r.Watermark()
			// The blocked writer holds one batch and the queue eight more, so submitting ends in a loss.
			// How many the batch took depends on how fast the writer drained the queue, so no fixed number is sure to lose one.
			for i := 0; r.Lost() == 0 && i < 100_000; i++ {
				r.Submit(recN(i))
			}
			return r
		}},
		{name: "batch failed every attempt", lose: func(t *testing.T) *Recorder {
			r, _ := testRecorder(func(b []Record) ([]bool, error) { return nil, errors.New("disk full") })
			t.Cleanup(r.Close)
			r.Watermark()
			r.Submit(recN(0))
			waitFor(t, "the failed batch to be counted lost", func() bool { return r.Lost() > 0 })
			return r
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.lose(t)
			if r.Lost() == 0 {
				t.Fatal("the setup lost nothing, so the test shows nothing")
			}
			r.acct.Lock()
			held := r.reported
			r.acct.Unlock()
			time.Sleep(5 * time.Millisecond)
			if w, ok := r.Watermark(); ok && w.After(held) {
				t.Fatalf("watermark moved to %v past %v while %d lost records had no loss row", w, held, r.Lost())
			}
		})
	}
}

// A loss row that cannot be written leaves the watermark where it was and fails the page, so the failure is seen by
// the reader rather than only by a watermark that stops moving.
// The file still reads, as on a disk that refuses writes, so only the loss write fails.
// Mutation that turns this red: serve the page when recording the losses failed.
func TestAnUnwritableLossFailsThePageAndHoldsTheWatermark(t *testing.T) {
	s := openTemp(t)
	r := NewRecorder(s, 8, nil, nil)
	t.Cleanup(r.Close)
	held := parseRFC(t, *exportPage(t, s, r).Watermark)
	if _, err := s.db.Exec(`CREATE TRIGGER refuse_loss BEFORE INSERT ON ledger_losses BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	r.AddLost(1)
	rr := httptest.NewRecorder()
	RecorderExportHandler(s, r).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?after=0&limit=10", nil))
	if rr.Code == http.StatusOK {
		t.Fatalf("a page was served although its loss row could not be written: %s", rr.Body)
	}
	time.Sleep(5 * time.Millisecond)
	if w, ok := r.Watermark(); ok && w.After(held) {
		t.Fatalf("watermark moved to %v past %v with the loss unrecorded", w, held)
	}
}

// Two exports that overlap must write a counted loss once, and must not count it as recorded twice.
// Counting it twice would leave the recorder believing a later loss is already in the file, and the watermark would
// pass that loss with no row for it.
// Another connection holds the file's write lock while both exports start, so both have read the count before either
// can write, which is the overlap; without the lock each export could finish before the next began.
// Mutation that turns this red: let RecordLosses read, write and add without holding one lock across the three.
func TestOverlappingExportsRecordEachLossOnce(t *testing.T) {
	s := openTemp(t)
	r := NewRecorder(s, 8, nil, nil)
	t.Cleanup(r.Close)
	ctx := context.Background()
	hold, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	r.AddLost(1)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := r.RecordLosses(ctx, s); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := hold.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	_ = hold.Close()
	wg.Wait()
	ls, err := losses(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	r.acct.Lock()
	lost, recorded := r.lost, r.lossRecorded
	r.acct.Unlock()
	if len(ls) != 1 || ls[0].Records != 1 || recorded != lost {
		t.Fatalf("one loss gave %d rows %+v, and %d of %d are counted recorded", len(ls), ls, recorded, lost)
	}
}

// A clock stepped back behind the watermark already handed out must still give a loss that ends after it starts.
// The control API refuses an interval that ends before it starts, and the refused row would hold the source's mark
// forever, so every later window of that gateway would stay incomplete.
// Mutation that turns this red: end the loss at the raw clock reading, or a nanosecond after its start.
func TestALossAfterABackwardClockStepEndsAfterItStarts(t *testing.T) {
	ctx := context.Background()
	floor := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	behind := floor.Add(-time.Hour)

	s := openTemp(t)
	if err := s.beginRun(ctx, floor, behind); err != nil {
		t.Fatal(err)
	}
	if err := s.beginRun(ctx, floor, behind); err != nil {
		t.Fatal(err)
	}
	r := NewRecorder(s, 8, nil, nil)
	t.Cleanup(r.Close)
	r.acct.Lock()
	r.reported = floor
	r.acct.Unlock()
	r.now = func() time.Time { return behind }
	r.AddLost(1)
	if err := r.RecordLosses(ctx, s); err != nil {
		t.Fatal(err)
	}
	ls, err := losses(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) < 2 {
		t.Fatalf("want the unclean-exit loss and the counted loss, got %+v", ls)
	}
	for _, l := range ls {
		// The control API keeps microseconds, so a span shorter than one would arrive empty.
		if parseRFC(t, l.To).Sub(parseRFC(t, l.From)) < time.Microsecond {
			t.Errorf("loss %d (%s) ends at %s, less than a microsecond after its start %s", l.ID, l.Reason, l.To, l.From)
		}
	}
}

// A record stamped before the clock stepped back, and lost after, ended later than the clock now reads.
// Its loss must still cover its end time, or the watermark passes that time, once the clock catches up, with no gap
// over the missing record.
// Mutation that turns this red: end a counted loss at the current clock without the latest end time the recorder gave.
func TestALossCoversARecordStampedBeforeTheClockSteppedBack(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	r, _ := testRecorder(func(b []Record) ([]bool, error) { return nil, errors.New("disk full") })
	t.Cleanup(r.Close)
	reported := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	stamped := reported.Add(5 * time.Minute)
	var clock atomic.Int64
	clock.Store(stamped.UnixNano())
	r.acct.Lock()
	r.reported = reported
	r.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	r.acct.Unlock()
	rec := recN(0)
	rec.EndedAt = time.Time{}
	r.Submit(rec)
	waitFor(t, "the failed batch to be counted lost", func() bool { return r.Lost() > 0 })
	clock.Store(reported.Add(-time.Minute).UnixNano())
	if err := r.RecordLosses(ctx, s); err != nil {
		t.Fatal(err)
	}
	ls, err := losses(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 1 || !parseRFC(t, ls[0].To).After(stamped) {
		t.Fatalf("a record that ended at %v was lost, and the loss rows are %+v", stamped, ls)
	}
}

// A record a previous process left in the spool may have ended after this process's clock, when the clock stepped back
// across the restart.
// When the store refuses it, its loss must still cover its end time, or a window over that time reads as complete.
// Mutation that turns this red: do not raise the latest end time for a record this process never registered.
func TestALossCoversARecoveredRecordThatEndedAfterTheClock(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	dir := t.TempDir()
	writeSpool(t, dir, 1)
	ended := recN(0).EndedAt
	sp := openSpool(t, dir, 1<<20)
	r := newSpooledRecorder(func([]Record) ([]bool, error) {
		return nil, &RecordError{Permanent: true, Err: errors.New("constraint failed")}
	}, sp, nil, nil)
	r.reported = ended.Add(-5 * time.Minute)
	r.now = func() time.Time { return ended.Add(-time.Minute) }
	r.start()
	t.Cleanup(r.Close)
	waitFor(t, "the refused record to be counted lost", func() bool { return r.Lost() > 0 })
	if err := r.RecordLosses(ctx, s); err != nil {
		t.Fatal(err)
	}
	ls, err := losses(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	if len(ls) != 1 || parseRFC(t, ls[0].From).After(ended) || !parseRFC(t, ls[0].To).After(ended) {
		t.Fatalf("a recovered record that ended at %v was lost, and the loss rows are %+v", ended, ls)
	}
}

// The latest end time is kept as a wall-clock time.
// A time read from the system clock also carries a monotonic reading, and two such times compare by it, which keeps
// running forward through a backward step of the wall clock; a loss bounded that way would end before a record it
// covers.
// Mutation that turns this red: keep the stamp as Submit read it.
func TestTheLatestEndIsKeptWithoutAMonotonicReading(t *testing.T) {
	r, _ := testRecorder(func(b []Record) ([]bool, error) { return make([]bool, len(b)), nil })
	t.Cleanup(r.Close)
	rec := recN(0)
	rec.EndedAt = time.Time{}
	r.Submit(rec)
	r.acct.Lock()
	latest := r.latestEnd
	r.acct.Unlock()
	if latest.IsZero() || latest != latest.Round(0) {
		t.Fatalf("the latest end %v is zero or carries a monotonic reading", latest)
	}
}

// The control API keeps a loss's bounds and a row's end time to the microsecond, rounding to the nearest, so a loss
// that ends within the same microsecond as a record it covers would end, once stored, where that record ends, and a
// window starting there would hold the record and not overlap the loss.
// Mutation that turns this red: end the loss at the later of the clock and the latest end, unrounded.
func TestALossStillCoversItsRecordAtMicrosecondPrecision(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	r, _ := testRecorder(func(b []Record) ([]bool, error) { return nil, errors.New("disk full") })
	t.Cleanup(r.Close)
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(base.Add(600 * time.Nanosecond).UnixNano())
	r.acct.Lock()
	r.reported = base
	r.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	r.acct.Unlock()
	rec := recN(0)
	rec.EndedAt = time.Time{}
	r.Submit(rec)
	waitFor(t, "the failed batch to be counted lost", func() bool { return r.Lost() > 0 })
	clock.Store(base.Add(900 * time.Nanosecond).UnixNano())
	if err := r.RecordLosses(ctx, s); err != nil {
		t.Fatal(err)
	}
	ls, err := losses(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	stored := base.Add(600 * time.Nanosecond).Round(time.Microsecond)
	if len(ls) != 1 || !parseRFC(t, ls[0].To).Round(time.Microsecond).After(stored) {
		t.Fatalf("a record stored as ending at %v was lost, and the loss rows are %+v", stored, ls)
	}
}

// A start that could not record the previous process's unclean exit must leave that exit's marker for the next start.
// Clearing it at this process's clean end would erase the only evidence of the loss, and the next start would
// advertise a watermark over it.
// Mutation that turns this red: clear the marker at the end of a run whose start failed.
func TestAFailedRecoveryKeepsTheMarkerThroughACleanEnd(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	floor := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	if err := s.beginRun(ctx, floor, floor.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER refuse_loss BEFORE INSERT ON ledger_losses BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	r := NewRecorder(s, 8, nil, nil)
	r.Close()
	if _, ok := r.Watermark(); ok {
		t.Fatal("a recorder whose start failed vouched for a watermark")
	}
	if err := r.EndRun(ctx, s); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := s.db.QueryRow(`SELECT count(*) FROM open_run`).Scan(&open); err != nil {
		t.Fatal(err)
	}
	if open != 1 {
		t.Fatalf("the unclean exit's marker is gone after a run whose start could not record it (%d markers)", open)
	}
}

// A ledger written before the loss tables existed is at the same schema version, so OpenForRead accepts it.
// The invoice and reconcile commands read only its records, as they always did, so its lack of loss tables must not
// stop them, and the read must not add the tables either.
// Mutation that turns this red: have ReadStore read through After, which queries ledger_losses and ledger_created.
func TestReadStoreReadsALedgerOlderThanTheLossTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	w, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append([]Record{storedRecord("a")}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ledger_losses", "ledger_created", "open_run"} {
		if _, err := w.db.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()
	r, err := OpenForRead(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	in, err := ReadStore(context.Background(), r, nil)
	if err != nil || len(in.Rows) != 1 {
		t.Fatalf("read %d rows, %v; a ledger without loss tables must still be readable", len(in.Rows), err)
	}
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name = 'ledger_losses'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("the read left %d ledger_losses tables (%v)", n, err)
	}
}
