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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The spool tests stand in for a killed process by abandoning a recorder without Close.
// Its frames are already in the files, as they are in the page cache of a process that was killed, so a new spool
// opened on the same directory sees what a restarted gateway would.

// counter is an onWritten hook that can be read while the writer runs.
type counter struct{ n atomic.Int64 }

func (c *counter) hook(Record) { c.n.Add(1) }

func openSpool(t *testing.T, dir string, maxBytes int64) *Spool {
	t.Helper()
	sp, err := OpenSpool(dir, maxBytes, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

// spooled starts a recorder over a spool in dir, with an append the test controls and no back-off.
func spooled(t *testing.T, dir string, maxBytes int64, appendFn func([]Record) ([]bool, error)) (*Recorder, *Spool,
	*counter) {
	t.Helper()
	sp := openSpool(t, dir, maxBytes)
	c := &counter{}
	r := newSpooledRecorder(appendFn, sp, c.hook, nil)
	r.sleep = func(time.Duration) {}
	r.start()
	return r, sp, c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// exported pages the ledger the way the Control API reads it, and returns every row by entry id with the max seq.
func exported(t *testing.T, s *Store) (map[string]ExportedRecord, []string, int64) {
	t.Helper()
	rows := map[string]ExportedRecord{}
	var order []string
	var cursor, maxSeq int64
	for {
		page, err := s.After(context.Background(), cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		maxSeq = page.MaxSeq
		if len(page.Records) == 0 {
			return rows, order, maxSeq
		}
		for _, r := range page.Records {
			if _, dup := rows[r.EntryID]; dup {
				t.Fatalf("entry %s exported twice", r.EntryID)
			}
			rows[r.EntryID] = r
			order = append(order, r.EntryID)
			cursor = r.Seq
		}
	}
}

func segmentFiles(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, segmentPrefix+"*"+segmentSuffix))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// recN is a distinct record whose cost and times do not round-trip through a careless encoding.
func recN(i int) Record {
	r := priced(rec(fmt.Sprintf("e%03d", i), "a", OutcomeCompleted, int64(10+i), int64(20+i), t0), 0.1+0.2+float64(i))
	r.StartedAt = t0.Add(time.Duration(i)*time.Second + 123456789)
	r.EndedAt = r.StartedAt.Add(987654321)
	return r
}

// fixedN is recN with one cost, so every frame has the same length and a test can reason in frames.
func fixedN(i int) Record {
	return priced(recN(i), 0.5)
}

// A process killed mid-flush loses nothing the spool took: on restart, the records written before the kill insert
// nothing, the batch that committed but was never acknowledged inserts nothing, and the rest are written once each.
// Mutations that turn this red: let OpenSpool skip the segments it finds (nothing is replayed), or mark a batch done
// before it is written (the unacknowledged and unwritten records are forgotten).
func TestSpoolRecoversWhatAKilledProcessLeft(t *testing.T) {
	dir, store := t.TempDir(), openTemp(t)
	forever := make(chan struct{})
	var calls atomic.Int64
	r1, sp1, c1 := spooled(t, dir, 1<<20, func(b []Record) ([]bool, error) {
		ins, err := store.Append(b)
		if calls.Add(1) == 2 {
			// The second batch is in the ledger and the process dies before the writer hears so.
			<-forever
		}
		return ins, err
	})
	// The simulated dead process is let go after the test, so its goroutines and files do not outlive the test.
	t.Cleanup(func() { close(forever); r1.Close() })
	// One frame per segment, so a batch marked done too early would have its segment deleted under it.
	sp1.segBytes = 1
	r1.Submit(recN(0))
	waitFor(t, "the first record", func() bool { return c1.n.Load() == 1 })
	for i := 1; i < 4; i++ {
		r1.Submit(recN(i))
	}
	waitFor(t, "the second batch to land", func() bool { return calls.Load() == 2 })
	for i := 4; i < 6; i++ {
		r1.Submit(recN(i))
	}
	before, _, maxBefore := exported(t, store)
	landed := len(before)
	if landed < 2 || landed > 4 {
		t.Fatalf("%d records landed before the kill; the test needs the first and part of the rest", landed)
	}

	r2, sp2, c2 := spooled(t, dir, 1<<20, store.Append)
	if sp2.Recovered() != int64(6-1) {
		t.Fatalf("recovered %d records, want the 5 the killed process had not settled", sp2.Recovered())
	}
	r2.Close()
	rows, _, maxAfter := exported(t, store)
	if len(rows) != 6 {
		t.Fatalf("ledger holds %d records, want 6, each once", len(rows))
	}
	if got := c2.n.Load(); got != int64(6-landed) {
		t.Fatalf("the restarted process counted %d written, want %d: only what it inserted", got, 6-landed)
	}
	if maxAfter-maxBefore != int64(6-landed) {
		t.Fatalf("the export grew by %d rows, want %d", maxAfter-maxBefore, 6-landed)
	}
	if r2.Lost() != 0 || r2.Deferred() != 0 {
		t.Fatalf("lost %d, deferred %d; want 0 and 0", r2.Lost(), r2.Deferred())
	}
	if files := segmentFiles(t, dir); len(files) != 0 {
		t.Fatalf("a clean close left %v", files)
	}
}

// Replaying a spool whose every record already landed inserts zero rows, so the export, and the Control API that
// reads it, see nothing new; and a replayed record has exactly the content of the original, so a copy that did reach
// a reader twice is a duplicate, not a conflict.
// Mutations that turn this red: encode the times in microseconds, or round the cost through float32.
func TestSpoolReplayInsertsNothingAndKeepsContent(t *testing.T) {
	dir, store := t.TempDir(), openTemp(t)
	forever := make(chan struct{})
	var landed atomic.Int64
	r1, _, _ := spooled(t, dir, 1<<20, func(b []Record) ([]bool, error) {
		ins, err := store.Append(b)
		landed.Add(int64(len(b)))
		<-forever
		return ins, err
	})
	t.Cleanup(func() { close(forever); r1.Close() })
	want := map[string]Record{}
	r1.Submit(recN(0))
	waitFor(t, "the batch to land", func() bool { return landed.Load() == 1 })
	want[recN(0).EntryID] = recN(0)
	rows, _, maxBefore := exported(t, store)

	// The same file replayed into the same ledger: every entry id is present already.
	r2, sp2, c2 := spooled(t, dir, 1<<20, store.Append)
	r2.Close()
	if sp2.Recovered() != 1 || c2.n.Load() != 0 {
		t.Fatalf("recovered %d, written %d; want 1 recovered and nothing inserted", sp2.Recovered(), c2.n.Load())
	}
	after, _, maxAfter := exported(t, store)
	if maxAfter != maxBefore || len(after) != len(rows) {
		t.Fatalf("replay moved max seq %d -> %d and rows %d -> %d; want no new row", maxBefore, maxAfter, len(rows),
			len(after))
	}

	// The same frames replayed into a fresh ledger, as when the SQLite file was replaced: the content must match.
	dir2 := t.TempDir()
	sp := openSpool(t, dir2, 1<<20)
	sp.attach(nil, nil)
	for i := range 5 {
		want[recN(i).EntryID] = recN(i)
		if err := sp.put(recN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	sp.close()
	fresh := openTemp(t)
	r3, _, _ := spooled(t, dir2, 1<<20, fresh.Append)
	r3.Close()
	got, _, _ := exported(t, fresh)
	for id, w := range want {
		g, ok := got[id]
		if !ok {
			t.Fatalf("entry %s was not replayed", id)
		}
		if g.CostUSD == nil || *g.CostUSD != *w.CostUSD || g.StartedAt != w.StartedAt.UTC().Format(time.RFC3339Nano) ||
			g.EndedAt != w.EndedAt.UTC().Format(time.RFC3339Nano) || g.InputTokens != w.InputTokens ||
			g.OutputTokens != w.OutputTokens || g.RequestID != w.RequestID || g.PriceSource != w.PriceSource {
			t.Fatalf("entry %s replayed as %+v, want the content of %+v", id, g, w)
		}
	}
}

// writeSpool fills a spool in dir with n records and leaves it as a killed process would.
func writeSpool(t *testing.T, dir string, n int) {
	t.Helper()
	sp := openSpool(t, dir, 1<<20)
	sp.attach(nil, nil)
	for i := range n {
		if err := sp.put(recN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	sp.close()
}

// A final frame torn by a crash is cut off and counted lost once, and the whole frames before it are written.
// A second restart finds nothing torn, because the cut was made on disk.
// Mutations that turn this red: skip the CRC check (the damaged frame is read as a record), skip the truncate (the
// second restart counts it again), or do not count Torn as lost.
func TestSpoolCutsATornFinalRecord(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, path string){
		"half a frame appended": func(t *testing.T, path string) {
			frame, err := encodeFrame(recN(9))
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(frame[:len(frame)/2]); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		},
		"last payload byte flipped": func(t *testing.T, path string) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			b[len(b)-2] ^= 0x01
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeSpool(t, dir, 3)
			files := segmentFiles(t, dir)
			damage(t, files[len(files)-1])
			store := openTemp(t)
			// The writer is held at its first batch, so nothing is settled and no segment is deleted under the reopen below.
			hold := make(chan struct{})
			r, sp, c := spooled(t, dir, 1<<20, func(b []Record) ([]bool, error) {
				<-hold
				return store.Append(b)
			})
			wantWhole := int64(3)
			if name == "last payload byte flipped" {
				wantWhole = 2
			}
			if sp.Recovered() != wantWhole || sp.Torn() != 1 || r.Lost() != 1 {
				t.Fatalf("recovered %d, torn %d, lost %d; want %d, 1, 1", sp.Recovered(), sp.Torn(), r.Lost(), wantWhole)
			}
			// A second restart before anything was written finds the same whole frames and nothing torn.
			sp2 := openSpool(t, dir, 1<<20)
			if sp2.Torn() != 0 || sp2.Recovered() != wantWhole {
				t.Fatalf("a second restart found %d torn and %d whole, want 0 and %d: the first cut must be on disk",
					sp2.Torn(), sp2.Recovered(), wantWhole)
			}
			close(hold)
			r.Close()
			if c.n.Load() != wantWhole {
				t.Fatalf("wrote %d, want %d", c.n.Load(), wantWhole)
			}
		})
	}
}

// A full spool refuses the record and counts it lost, and every record is accounted for: written or lost, none
// dropped silently.
// The bound holds on disk: the live segments never exceed it.
// Mutation that turns this red: drop the byte bound in put.
func TestSpoolFullCountsEveryRefusal(t *testing.T) {
	dir := t.TempDir()
	frame, err := encodeFrame(fixedN(0))
	if err != nil {
		t.Fatal(err)
	}
	maxBytes := int64(len(frame))*5 + int64(len(frame))/2
	block := make(chan struct{})
	store := openTemp(t)
	r, sp, c := spooled(t, dir, maxBytes, func(b []Record) ([]bool, error) {
		<-block
		return store.Append(b)
	})
	var taken, refused int64
	for i := range 20 {
		if r.Submit(fixedN(i)) {
			taken++
		} else {
			refused++
		}
	}
	if taken != 5 || refused != 15 || r.Lost() != 15 {
		t.Fatalf("taken %d, refused %d, lost %d; want 5, 15, 15", taken, refused, r.Lost())
	}
	var onDisk int64
	for _, f := range segmentFiles(t, dir) {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		onDisk += fi.Size()
	}
	if onDisk > maxBytes {
		t.Fatalf("%d bytes on disk past the %d-byte bound", onDisk, maxBytes)
	}
	close(block)
	r.Close()
	if c.n.Load()+r.Lost() != 20 || c.n.Load() != 5 || sp.total != 0 {
		t.Fatalf("written %d, lost %d, spool bytes %d; want 5 + 15 = 20 and an empty spool", c.n.Load(), r.Lost(),
			sp.total)
	}
}

// With the spool, a batch the store keeps refusing is tried again rather than counted lost, and it is written once
// the store comes back.
// Mutation that turns this red: count a spooled batch lost after appendAttempts like the memory queue does.
func TestSpoolRetriesAFailingStoreInsteadOfLosing(t *testing.T) {
	store := openTemp(t)
	var calls atomic.Int64
	r, _, c := spooled(t, t.TempDir(), 1<<20, func(b []Record) ([]bool, error) {
		if calls.Add(1) <= 2*appendAttempts {
			return nil, errors.New("database is locked")
		}
		return store.Append(b)
	})
	r.Submit(recN(0))
	waitFor(t, "the record to be written", func() bool { return c.n.Load() == 1 })
	r.Close()
	if r.Lost() != 0 || calls.Load() != 2*appendAttempts+1 {
		t.Fatalf("lost %d after %d attempts; want 0 lost and %d attempts", r.Lost(), calls.Load(), 2*appendAttempts+1)
	}
}

// Records the writer could not write by exit stay in the spool, are reported deferred rather than lost, and are
// written by the next start; the bounded close does the same with records a stuck writer had not reached.
// Mutations that turn this red: count pending records lost at exit whatever the queue, or delete the segments at
// release though frames in them were never settled.
func TestSpoolDefersWhatExitCouldNotWrite(t *testing.T) {
	t.Run("store failing through exit", func(t *testing.T) {
		dir := t.TempDir()
		r, _, _ := spooled(t, dir, 1<<20, func([]Record) ([]bool, error) { return nil, errors.New("disk I/O error") })
		for i := range 3 {
			r.Submit(recN(i))
		}
		r.Close()
		if r.Lost() != 0 || r.Deferred() != 3 {
			t.Fatalf("lost %d, deferred %d; want 0 and 3", r.Lost(), r.Deferred())
		}
		store := openTemp(t)
		r2, _, c2 := spooled(t, dir, 1<<20, store.Append)
		r2.Close()
		if c2.n.Load() != 3 {
			t.Fatalf("the next start wrote %d, want 3", c2.n.Load())
		}
	})
	t.Run("writer stuck past the exit deadline", func(t *testing.T) {
		dir := t.TempDir()
		block := make(chan struct{})
		defer close(block)
		r, _, _ := spooled(t, dir, 1<<20, func([]Record) ([]bool, error) {
			<-block
			return nil, errors.New("database is locked")
		})
		for i := range 3 {
			r.Submit(recN(i))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if r.CloseContext(ctx) {
			t.Fatal("a stuck writer reported finishing")
		}
		if r.Lost() != 0 || r.Deferred() != 3 {
			t.Fatalf("lost %d, deferred %d; want 0 and 3", r.Lost(), r.Deferred())
		}
		sp2 := openSpool(t, dir, 1<<20)
		if sp2.Recovered() != 3 {
			t.Fatalf("the next start found %d, want 3", sp2.Recovered())
		}
	})
}

// Records reach the ledger in the order they were submitted, across segment rolls and across a restart, and a
// settled segment is deleted while the writer runs, so the spool does not grow with what it already wrote.
// Mutations that turn this red: stop sorting the segment numbers found at open, or never delete a settled segment.
func TestSpoolKeepsOrderAcrossSegmentsAndDeletesSettledOnes(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	sp.segBytes = 200
	sp.attach(nil, nil)
	for i := range 12 {
		if err := sp.put(recN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	sp.close()
	if n := len(segmentFiles(t, dir)); n < 3 {
		t.Fatalf("%d segments; the test needs several", n)
	}
	store := openTemp(t)
	sp2 := openSpool(t, dir, 1<<20)
	sp2.segBytes = 200
	r := newSpooledRecorder(store.Append, sp2, nil, nil)
	r.start()
	for i := 12; i < 30; i++ {
		r.Submit(recN(i))
		if i == 20 {
			waitFor(t, "the backlog to drain", func() bool {
				sp2.mu.Lock()
				defer sp2.mu.Unlock()
				return sp2.committed.num == sp2.active().num && sp2.committed.off == sp2.active().size
			})
			if n := len(segmentFiles(t, dir)); n > 1 {
				t.Fatalf("%d segments left after the writer settled them all, want only the active one", n)
			}
		}
	}
	r.Close()
	_, order, _ := exported(t, store)
	for i, id := range order {
		if want := recN(i).EntryID; id != want {
			t.Fatalf("seq %d holds %s, want %s: records left submit order", i+1, id, want)
		}
	}
	if len(order) != 30 {
		t.Fatalf("%d rows, want 30", len(order))
	}
}

// Damage the writer meets while reading is counted as every record it hides, not as one.
// Mutation that turns this red: count a damaged region as a single lost record.
func TestSpoolCountsEveryRecordDamageHides(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	var lost int64
	var mu sync.Mutex
	sp.attach(func(n int64, _ error) { mu.Lock(); lost += n; mu.Unlock() }, nil)
	for i := range 5 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	frame, err := encodeFrame(fixedN(0))
	if err != nil {
		t.Fatal(err)
	}
	// Flip a payload byte of the third frame; every frame is the same length, so its offset is known.
	path := segmentFiles(t, dir)[0]
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[2*len(frame)+frameHeader+3] ^= 0x01
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	sp.close()
	var read int
	for {
		recs, _ := sp.take(256)
		if recs == nil {
			break
		}
		read += len(recs)
	}
	if read != 2 || lost != 3 {
		t.Fatalf("read %d, lost %d; want the 2 frames before the damage read and the 3 it hides counted", read, lost)
	}
}

// BenchmarkSubmit measures what the request path pays to hand one record over: the memory queue, the spool with the
// default interval fsync, and the spool fsyncing every record.
// The writer drains to a no-op store, so only Submit and the queue are measured, not SQLite.
// Run it with TMPDIR on the disk the spool would use: on tmpfs an fsync returns at once and measures nothing.
func BenchmarkSubmit(b *testing.B) {
	inserted := func(batch []Record) ([]bool, error) { return make([]bool, len(batch)), nil }
	for _, tc := range []struct {
		name string
		mk   func(b *testing.B) *Recorder
	}{
		{"memory", func(*testing.B) *Recorder {
			r := newRecorder(inserted, 1<<20, nil, nil)
			r.start()
			return r
		}},
		{"spool-fsync-1s", func(b *testing.B) *Recorder {
			sp, err := OpenSpool(b.TempDir(), 1<<30, time.Second)
			if err != nil {
				b.Fatal(err)
			}
			r := newSpooledRecorder(inserted, sp, nil, nil)
			r.start()
			return r
		}},
		{"spool-fsync-each", func(b *testing.B) *Recorder {
			sp, err := OpenSpool(b.TempDir(), 1<<30, 0)
			if err != nil {
				b.Fatal(err)
			}
			r := newSpooledRecorder(inserted, sp, nil, nil)
			r.start()
			return r
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := tc.mk(b)
			rec := recN(1)
			var refused float64
			b.ResetTimer()
			for b.Loop() {
				if !r.Submit(rec) {
					refused++
				}
			}
			b.StopTimer()
			// A refusal is cheaper than a hand-over, so the share refused is reported beside the time it skews.
			b.ReportMetric(refused/float64(b.N), "refused/op")
			r.Close()
		})
	}
}

// BenchmarkSubmitParallel is BenchmarkSubmit's spool with the default fsync interval, submitted from every CPU at
// once, because handlers submit concurrently and every append takes the spool's one mutex.
func BenchmarkSubmitParallel(b *testing.B) {
	sp, err := OpenSpool(b.TempDir(), 1<<30, time.Second)
	if err != nil {
		b.Fatal(err)
	}
	r := newSpooledRecorder(func(batch []Record) ([]bool, error) { return make([]bool, len(batch)), nil }, sp, nil, nil)
	r.start()
	var refused atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rec := recN(1)
		for pb.Next() {
			if !r.Submit(rec) {
				refused.Add(1)
			}
		}
	})
	b.StopTimer()
	b.ReportMetric(float64(refused.Load())/float64(b.N), "refused/op")
	r.Close()
}
