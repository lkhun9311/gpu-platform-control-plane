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
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// drain takes from sp until it is closed and empty, or fails the test when that takes longer than a few seconds,
// which is how a reader that stopped advancing shows.
func drain(t *testing.T, sp *Spool) []Record {
	t.Helper()
	done := make(chan []Record, 1)
	go func() {
		var all []Record
		for {
			recs, mark := sp.take(256)
			if recs == nil {
				done <- all
				return
			}
			all = append(all, recs...)
			sp.done(mark)
		}
	}()
	select {
	case all := <-done:
		return all
	case <-time.After(3 * time.Second):
		t.Fatal("the reader stopped advancing")
		return nil
	}
}

// lossCounter is an onCorrupt hook.
type lossCounter struct {
	mu sync.Mutex
	n  int64
}

func (c *lossCounter) hook(n int64, _ error) { c.mu.Lock(); c.n += n; c.mu.Unlock() }

func (c *lossCounter) get() int64 { c.mu.Lock(); defer c.mu.Unlock(); return c.n }

// A spool bounded below the roll size takes records for as long as its writer keeps up: the settled frames of the
// active segment are reclaimed before an append is refused.
// Mutation that turns this red: refuse on the byte bound without trying to reclaim the active segment.
func TestSpoolReclaimsASettledActiveSegmentBeforeRefusing(t *testing.T) {
	frame, err := encodeFrame(fixedN(0))
	if err != nil {
		t.Fatal(err)
	}
	sp := attached(t, openSpool(t, t.TempDir(), int64(len(frame))+10), nil)
	for i := range 5 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatalf("record %d refused after the writer settled every earlier one: %v", i, err)
		}
		recs, mark := sp.take(256)
		if len(recs) != 1 {
			t.Fatalf("took %d, want 1", len(recs))
		}
		sp.done(mark)
	}
}

// A frame whose length was damaged to claim more bytes than its segment holds is damage, not a frame still being
// written: the reader counts what it hides and moves on instead of reading the same offset forever.
// Mutation that turns this red: treat a short frame at the segment's written end like one at a read-chunk boundary.
func TestSpoolPassesADamagedLengthAtTheSegmentEnd(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	lost := &lossCounter{}
	sp.attach(lost.hook, nil)
	for i := range 3 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	frame, _ := encodeFrame(fixedN(0))
	path := segmentFiles(t, dir)[0]
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(b[2*len(frame):], uint32(len(frame)+100))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	sp.close()
	if got := drain(t, sp); len(got) != 2 || lost.get() != 1 {
		t.Fatalf("read %d, lost %d; want the 2 whole frames read and the damaged one counted", len(got), lost.get())
	}
}

// A segment found shorter than the spool wrote is read only as far as it goes: bytes a previous read left in the
// reader's buffer are never decoded as records of this offset.
// Mutation that turns this red: decode the whole buffer whatever ReadAt returned.
func TestSpoolDecodesOnlyTheBytesItRead(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	lost := &lossCounter{}
	sp.attach(lost.hook, nil)
	for i := range 5 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	recs, mark := sp.take(2)
	if len(recs) != 2 {
		t.Fatalf("took %d, want 2", len(recs))
	}
	sp.done(mark)
	frame, _ := encodeFrame(fixedN(0))
	if err := os.Truncate(segmentFiles(t, dir)[0], int64(2*len(frame))); err != nil {
		t.Fatal(err)
	}
	sp.close()
	rest := drain(t, sp)
	for _, r := range rest {
		if r.EntryID == fixedN(0).EntryID || r.EntryID == fixedN(1).EntryID {
			t.Fatalf("read %s again from bytes the file no longer holds", r.EntryID)
		}
	}
	if len(rest) != 0 || lost.get() != 3 {
		t.Fatalf("read %d more, lost %d; want none read and the 3 cut off counted", len(rest), lost.get())
	}
}

// Closing a spool whose fsync loop ticks often never races the loop against the segments being removed.
// Mutation that turns this red: release the segments without waiting for the fsync loop to stop.
func TestSpoolCloseDoesNotRaceTheFsyncLoop(t *testing.T) {
	store := openTemp(t)
	for range 2000 {
		sp, err := OpenSpool(t.TempDir(), 1<<20, time.Microsecond)
		if err != nil {
			t.Fatal(err)
		}
		r := newSpooledRecorder(store.Append, sp, nil, nil)
		r.start()
		r.Submit(recN(0))
		r.Close()
	}
}

// A record still being appended when the exit deadline passes is settled by how its append ends: deferred when the
// frame reached the file, lost when it did not, and never reported as deferred before that is known.
// Mutation that turns this red: count a record pending when Submit starts, before the queue holds it.
func TestSpoolCountsAnAppendInFlightAtExitByItsOutcome(t *testing.T) {
	dir := t.TempDir()
	block := make(chan struct{})
	r, sp, _ := spooled(t, dir, 1<<20, func(b []Record) ([]bool, error) { <-block; return make([]bool, len(b)), nil })
	// The close the deadline gave up on is still running; it is joined before the directory is removed.
	t.Cleanup(func() { close(block); r.Close() })
	sp.mu.Lock()
	// A failure while the append is held would otherwise leave that close waiting on it forever.
	held := true
	t.Cleanup(func() {
		if held {
			sp.mu.Unlock()
		}
	})
	submitted := make(chan bool)
	go func() { submitted <- r.Submit(recN(0)) }()
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if r.CloseContext(ctx) {
		t.Fatal("the close finished while a Submit held the queue")
	}
	if r.Deferred() != 0 || r.Lost() != 0 {
		t.Fatalf("deferred %d, lost %d before the append ended; want 0 and 0", r.Deferred(), r.Lost())
	}
	held = false
	sp.mu.Unlock()
	if !<-submitted {
		t.Fatal("the append was refused")
	}
	if r.Deferred() != 1 || r.Lost() != 0 {
		t.Fatalf("deferred %d, lost %d after the frame reached the file; want 1 and 0", r.Deferred(), r.Lost())
	}
}

// A record the writer settled is not replayed by an unclean restart, even after retention deleted its row: replay
// would insert it again under a new seq and count it a second time.
// Mutation that turns this red: ignore the settled position at open and replay every frame.
func TestSpoolDoesNotReplayWhatRetentionPruned(t *testing.T) {
	dir, store := t.TempDir(), openTemp(t)
	r1, sp1, c1 := spooled(t, dir, 1<<20, store.Append)
	t.Cleanup(r1.Close)
	old := t0.Add(-90 * 24 * time.Hour)
	r1.Submit(rec("old-1", "a", OutcomeCompleted, 1, 1, old))
	r1.Submit(rec("old-2", "a", OutcomeCompleted, 1, 1, old))
	// The checkpoint on disk is what the next start reads, and done writes it after publishing the mark in memory.
	waitFor(t, "both written and the checkpoint on disk", func() bool {
		sp1.mu.Lock()
		a := sp1.active()
		num, size := a.num, a.size
		sp1.mu.Unlock()
		cp, ok, _, err := readCheckpoint(dir)
		return c1.n.Load() == 2 && err == nil && ok && cp.num == num && cp.off == size
	})
	if n, err := store.Prune(context.Background(), t0); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want old-1 deleted and old-2 kept as the newest row", n, err)
	}
	_, _, maxBefore := exported(t, store)
	r2, sp2, c2 := spooled(t, dir, 1<<20, store.Append)
	r2.Close()
	_, _, maxAfter := exported(t, store)
	if sp2.Recovered() != 0 || c2.n.Load() != 0 || maxAfter != maxBefore {
		t.Fatalf("recovered %d, wrote %d, max seq %d -> %d; want nothing replayed", sp2.Recovered(), c2.n.Load(),
			maxBefore, maxAfter)
	}
}

// A request id the caller sent as bytes that are not UTF-8 reaches the ledger as those bytes, as it does through
// the memory queue, rather than rewritten by the spool's encoding.
// Mutation that turns this red: encode the request id as a JSON string.
func TestSpoolKeepsRequestIDBytes(t *testing.T) {
	store := openTemp(t)
	r, _, _ := spooled(t, t.TempDir(), 1<<20, store.Append)
	rc := recN(0)
	rc.RequestID = "req-\xff\xfe-" + string(make([]byte, 0))
	r.Submit(rc)
	r.Close()
	var got []byte
	if err := store.db.QueryRow(`SELECT CAST(request_id AS BLOB) FROM usage_records WHERE entry_id = ?`,
		rc.EntryID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if string(got) != rc.RequestID {
		t.Fatalf("stored request id %q, want %q", got, rc.RequestID)
	}
}

// A segment that cannot be opened for a while is read once it can be: an I/O error says nothing about its frames, so
// none is counted lost, and at exit the records stay in the spool for the next start.
// Mutation that turns this red: treat a failed open like damage, counting the segment's frames lost and moving on.
func TestSpoolRetriesASegmentItCannotOpen(t *testing.T) {
	t.Run("recovers while running", func(t *testing.T) {
		store := openTemp(t)
		sp := openSpool(t, t.TempDir(), 1<<20)
		var fails atomic.Int64
		sp.openRead = func(path string) (segmentReader, error) {
			if fails.Add(1) <= 2 {
				return nil, errors.New("too many open files")
			}
			return os.Open(path)
		}
		c := &counter{}
		r := newSpooledRecorder(store.Append, sp, c.hook, nil)
		r.start()
		for i := range 3 {
			r.Submit(recN(i))
		}
		waitFor(t, "every record written", func() bool { return c.n.Load() == 3 })
		r.Close()
		if r.Lost() != 0 || fails.Load() < 3 {
			t.Fatalf("lost %d after %d opens; want 0 lost and the open retried", r.Lost(), fails.Load())
		}
	})
	t.Run("still failing at exit", func(t *testing.T) {
		dir := t.TempDir()
		sp := openSpool(t, dir, 1<<20)
		sp.openRead = func(string) (segmentReader, error) { return nil, errors.New("too many open files") }
		r := newSpooledRecorder(func(b []Record) ([]bool, error) { return make([]bool, len(b)), nil }, sp, nil, nil)
		r.start()
		for i := range 3 {
			r.Submit(recN(i))
		}
		r.Close()
		if r.Lost() != 0 || r.Deferred() != 3 {
			t.Fatalf("lost %d, deferred %d; want 0 and 3", r.Lost(), r.Deferred())
		}
		if again := openSpool(t, dir, 1<<20); again.Recovered() != 3 {
			t.Fatalf("the next start found %d, want 3", again.Recovered())
		}
	})
}

// A settled segment whose file could not be deleted still counts against the bound, so the bound stays a bound on
// disk, and it is deleted on a later pass.
// Mutation that turns this red: take the segment's bytes off the bound before the delete succeeded.
func TestSpoolKeepsAnUndeletedSegmentInTheBound(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	sp.segBytes = 1
	var failing atomic.Bool
	failing.Store(true)
	sp.remove = func(path string) error {
		if failing.Load() && strings.Contains(path, segmentPrefix) {
			return errors.New("read-only file system")
		}
		return os.Remove(path)
	}
	attached(t, sp, nil)
	onDisk := func() int64 {
		var n int64
		for _, f := range segmentFiles(t, dir) {
			fi, err := os.Stat(f)
			if err != nil {
				t.Fatal(err)
			}
			n += fi.Size()
		}
		return n
	}
	for i := range 4 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
		recs, mark := sp.take(256)
		if len(recs) != 1 {
			t.Fatalf("took %d, want 1", len(recs))
		}
		sp.done(mark)
	}
	sp.mu.Lock()
	total := sp.total
	sp.mu.Unlock()
	if disk := onDisk(); total != disk {
		t.Fatalf("the bound counts %d bytes while %d are on disk", total, disk)
	}
	failing.Store(false)
	if err := sp.put(fixedN(4), nil); err != nil {
		t.Fatal(err)
	}
	recs, mark := sp.take(256)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	if n := len(segmentFiles(t, dir)); n != 1 {
		t.Fatalf("%d segments after deletes work again, want only the active one", n)
	}
}

// With the fsync interval, a Submit that rolls a segment does not fsync anything; the fsync loop syncs the sealed
// segments and the directory later, and with every record fsynced each Submit does.
// Mutation that turns this red: fsync the sealed segment inside the roll.
func TestSpoolRollDoesNotFsyncOnTheRequestPath(t *testing.T) {
	for _, tc := range []struct {
		name      string
		every     time.Duration
		wantOnPut func(n int64) bool
	}{
		{"interval", time.Hour, func(n int64) bool { return n == 0 }},
		{"every record", 0, func(n int64) bool { return n >= 5 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp, err := OpenSpool(t.TempDir(), 1<<20, tc.every)
			if err != nil {
				t.Fatal(err)
			}
			sp.segBytes = 1
			var syncs atomic.Int64
			sp.fsync = func(f *os.File) error { syncs.Add(1); return f.Sync() }
			sp.attach(nil, nil)
			for i := range 5 {
				if err := sp.put(fixedN(i), nil); err != nil {
					t.Fatal(err)
				}
			}
			if n := syncs.Load(); !tc.wantOnPut(n) {
				t.Fatalf("%d fsyncs on the request path", n)
			}
			if tc.every == 0 {
				return
			}
			sp.close()
			sp.release()
			// Four sealed segments, the active one and the directory.
			if n := syncs.Load(); n < 6 {
				t.Fatalf("%d fsyncs after release, want the sealed segments, the active one and the directory", n)
			}
		})
	}
}

// An interval fsync that fails is tried again on the next tick even when nothing new is written.
// Mutation that turns this red: leave the active segment marked clean after its fsync failed.
func TestSpoolRetriesAFailedIntervalFsync(t *testing.T) {
	sp, err := OpenSpool(t.TempDir(), 1<<20, 5*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var calls, synced atomic.Int64
	sp.fsync = func(f *os.File) error {
		if !strings.Contains(f.Name(), segmentPrefix) {
			return f.Sync()
		}
		if calls.Add(1) == 1 {
			return errors.New("input/output error")
		}
		synced.Add(1)
		return f.Sync()
	}
	sp.attach(nil, nil)
	defer func() { sp.close(); sp.release() }()
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the failed fsync to be retried", func() bool { return synced.Load() > 0 })
}

// release waits for the fsync loop to stop before it touches the segments, so the loop never runs against segments
// release has removed.
// Mutation that turns this red: release without waiting for the fsync loop.
func TestSpoolReleaseWaitsForTheFsyncLoop(t *testing.T) {
	sp, err := OpenSpool(t.TempDir(), 1<<20, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	inSync, unblock := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	sp.fsync = func(f *os.File) error {
		if first.CompareAndSwap(false, true) {
			close(inSync)
			<-unblock
		}
		return f.Sync()
	}
	sp.attach(nil, nil)
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	<-inSync
	sp.close()
	recs, mark := sp.take(256)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	released := make(chan struct{})
	go func() { sp.release(); close(released) }()
	select {
	case <-released:
		t.Fatal("release ran while the fsync loop was still inside a pass")
	case <-time.After(50 * time.Millisecond):
	}
	close(unblock)
	<-released
}
