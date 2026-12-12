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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// A record the writer has not committed holds the watermark at or below its end time, and once it is committed the
// watermark passes it.
// This is the late-arrival case: a reader that pages the ledger while the record waits must not be told that
// everything ending before now is in the file.
// Mutation that turns this red: report the time of the read as the watermark whatever is still queued.
func TestWatermarkStaysBelowARecordTheWriterHasNotCommitted(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	var mu sync.Mutex
	var taken []Record
	r, _ := testRecorder(func(b []Record) ([]bool, error) {
		mu.Lock()
		taken = append(taken, b...)
		mu.Unlock()
		<-release
		return make([]bool, len(b)), nil
	})
	// The writer is let go before Close on every way out, so a failing assertion does not leave Close waiting on it.
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }); r.Close() })

	first := rec("late-1", "t", OutcomeCompleted, 1, 1, time.Time{})
	if !r.Submit(first) {
		t.Fatal("the recorder refused the first record")
	}
	waitFor(t, "the writer to take the first record", func() bool { mu.Lock(); defer mu.Unlock(); return len(taken) == 1 })
	// The second waits in the queue behind the batch being written.
	if !r.Submit(rec("late-2", "t", OutcomeCompleted, 1, 1, time.Time{})) {
		t.Fatal("the recorder refused the second record")
	}
	mu.Lock()
	ended := taken[0].EndedAt
	mu.Unlock()
	if ended.IsZero() {
		t.Fatal("Submit left EndedAt unset; the recorder must stamp it when it registers the record")
	}
	time.Sleep(5 * time.Millisecond)

	w, ok := r.Watermark()
	if !ok {
		t.Fatal("no watermark while the recorder runs")
	}
	if w.After(ended) {
		t.Fatalf("watermark %v is past %v, the end of a record not yet in the ledger", w, ended)
	}

	releaseOnce.Do(func() { close(release) })
	waitFor(t, "both records to settle", func() bool {
		w, ok := r.Watermark()
		mu.Lock()
		defer mu.Unlock()
		return ok && len(taken) == 2 && w.After(taken[1].EndedAt)
	})
}

// Records a previous process left in the spool have end times this process never saw, so no watermark is reported
// until every one of them is settled.
// Mutation that turns this red: ignore the recovered count, and the watermark is the time of the read at once.
func TestWatermarkIsAbsentUntilRecoveredRecordsSettle(t *testing.T) {
	dir := t.TempDir()
	forever := make(chan struct{})
	r1, _, _ := spooled(t, dir, 1<<20, func(b []Record) ([]bool, error) { <-forever; return make([]bool, len(b)), nil })
	t.Cleanup(func() { close(forever); r1.Close() })
	r1.Submit(recN(0))
	r1.Submit(recN(1))

	release := make(chan struct{})
	var once sync.Once
	r2, sp2, c2 := spooled(t, dir, 1<<20, func(b []Record) ([]bool, error) {
		<-release
		return make([]bool, len(b)), nil
	})
	t.Cleanup(func() { once.Do(func() { close(release) }); r2.Close() })
	if sp2.Recovered() == 0 {
		t.Fatal("the second spool recovered nothing; the test needs records left by the first")
	}
	if _, ok := r2.Watermark(); ok {
		t.Fatal("a watermark was reported while records of unknown age were still in the spool")
	}
	once.Do(func() { close(release) })
	waitFor(t, "the recovered records to settle", func() bool {
		_, ok := r2.Watermark()
		return ok
	})
	_ = c2
}

// The export page carries the watermark read before its snapshot, and omits it when the recorder cannot give one.
// Mutation that turns this red: drop the watermark from ExportPage.
func TestExportPageCarriesTheWatermark(t *testing.T) {
	s := openTemp(t)
	mustAppend(t, s, rec("1", "t", OutcomeCompleted, 1, 1, t0))
	for _, c := range []struct {
		ok   bool
		want any
	}{{true, t0.Add(time.Minute).Format(time.RFC3339Nano)}, {false, nil}} {
		wm := func() (time.Time, bool) { return t0.Add(time.Minute), c.ok }
		rr := httptest.NewRecorder()
		ExportHandler(s, wm).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?after=0&limit=10", nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rr.Code, rr.Body)
		}
		var got map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got["watermark"] != c.want {
			t.Fatalf("watermark %v, want %v", got["watermark"], c.want)
		}
	}
}

// exportedWatermark serves one export page with wm and returns the watermark it advertised.
func exportedWatermark(t *testing.T, s *Store, wm func() (time.Time, bool)) time.Time {
	t.Helper()
	rr := httptest.NewRecorder()
	ExportHandler(s, wm).ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/usage/records?after=0&limit=10", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var page ExportPage
	if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Watermark == nil {
		t.Fatal("the page advertised no watermark")
	}
	w, err := time.Parse(time.RFC3339Nano, *page.Watermark)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// A gateway restarted with its clock behind a watermark it already advertised must not stamp a record below it.
// The control API keeps the larger mark, so such a record would end before a time a reader was told is complete, and
// an invoice finalized on that mark would miss it.
// Mutation that turns this red: start the recorder without the floor the ledger file kept, or stop keeping it there.
func TestARestartWithTheClockBehindNeverStampsBelowAnAdvertisedWatermark(t *testing.T) {
	s := openTemp(t)
	ahead := t0.Add(time.Hour)
	r1 := NewRecorder(s, 8, nil, nil)
	// The writer never reads the clock, so replacing it before the first Submit races with nothing.
	r1.now = func() time.Time { return ahead }
	advertised := exportedWatermark(t, s, r1.Watermark)
	if !advertised.Equal(ahead) {
		t.Fatalf("the first process advertised %v, want %v", advertised, ahead)
	}
	r1.Close()

	r2 := NewRecorder(s, 8, nil, nil)
	r2.now = func() time.Time { return t0 }
	after := rec("after-restart", "t", OutcomeCompleted, 1, 1, time.Time{})
	// rec derives StartedAt from the end it is given, so a record left for the recorder to stamp needs its own.
	after.StartedAt = t0.Add(-time.Minute)
	if !r2.Submit(after) {
		t.Fatal("the restarted recorder refused the record")
	}
	r2.Close()

	page, err := s.After(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("the ledger holds %d records, want 1", len(page.Records))
	}
	ended, err := time.Parse(time.RFC3339Nano, page.Records[0].EndedAt)
	if err != nil {
		t.Fatal(err)
	}
	if ended.Before(advertised) {
		t.Fatalf("a record stamped after the restart ended at %v, below the watermark %v already advertised", ended, advertised)
	}
}
