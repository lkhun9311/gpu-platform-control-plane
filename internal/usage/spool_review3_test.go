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
	"os"
	"path/filepath"
	"testing"
)

// A segment cut to its first frame and then appended to can put a record the writer read at the checkpoint's offset
// while the records before it were never read: the reader resumed at its old offset, past them.
// The restart takes those records back, because the digest covers every byte the writer read before the offset and
// not only the frame that ends there.
// Mutation that turns this red: check only the digest of the frame that ends at the checkpoint's offset.
func TestSpoolRestartKeepsRecordsTheReaderSkippedOverAShortenedPrefix(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	sp.attach(nil, nil)
	t.Cleanup(func() { crash(sp) })
	for i := range 3 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	recs, mark := sp.take(256)
	if len(recs) != 3 {
		t.Fatalf("took %d, want 3", len(recs))
	}
	sp.done(mark)
	frame, _ := encodeFrame(fixedN(0))
	if err := os.Truncate(segmentFiles(t, dir)[0], int64(len(frame))); err != nil {
		t.Fatal(err)
	}
	// The three appends land at the shortened end, so the third ends where the reader resumes reading.
	for i := 3; i < 6; i++ {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	recs, mark = sp.take(256)
	if len(recs) != 1 || recs[0].EntryID != fixedN(5).EntryID {
		t.Fatalf("took %v, want only the record ending at the reader's old offset", recs)
	}
	sp.done(mark)
	// The process dies before the next read meets the damage and counts the two records it skipped.
	crash(sp)
	again := openSpool(t, dir, 1<<20)
	t.Cleanup(func() { again.close(); again.release() })
	again.attach(nil, nil)
	got := map[string]bool{}
	if again.Recovered() > 0 {
		recs, _ := again.take(256)
		for _, r := range recs {
			got[r.EntryID] = true
		}
	}
	if !got[fixedN(3).EntryID] || !got[fixedN(4).EntryID] {
		t.Fatalf("recovered %d, torn %d, took back %v; want the two records the reader skipped over",
			again.Recovered(), again.Torn(), got)
	}
}

// A settled segment that cannot be deleted does not stop later settled segments from being deleted, so a bound that
// fits the records the writer has not settled keeps taking records; the undeletable file's bytes stay in the bound,
// and the reader never goes back to it.
// Mutations that turn this red: stop pruning at the first segment that cannot be deleted; send a reader whose segment
// was deleted back to the oldest segment left rather than the one after its own.
func TestSpoolPrunesPastASettledSegmentItCannotDelete(t *testing.T) {
	dir := t.TempDir()
	first := segmentPrefix + "00000000000000000001" + segmentSuffix
	busy := &busyRemove{busy: map[string]bool{first: true}}
	frame, _ := encodeFrame(fixedN(0))
	sp, err := openSpoolWith(dir, int64(3*len(frame)), 0, busy.remove)
	if err != nil {
		t.Fatal(err)
	}
	sp.segBytes = 1
	attached(t, sp, nil)
	// One record per segment: each put after the first rolls.
	next := 0
	settleOne := func() {
		t.Helper()
		if err := sp.put(fixedN(next), nil); err != nil {
			t.Fatalf("record %d refused with every earlier record settled: %v", next, err)
		}
		recs, mark := sp.take(256)
		if len(recs) != 1 || recs[0].EntryID != fixedN(next).EntryID {
			t.Fatalf("took %v, want only record %d", recs, next)
		}
		sp.done(mark)
		next++
	}
	for range 6 {
		settleOne()
	}
	sp.mu.Lock()
	total := sp.total
	sp.mu.Unlock()
	if _, err := os.Stat(filepath.Join(dir, first)); err != nil {
		t.Fatalf("the undeletable segment is gone: %v", err)
	}
	// The undeletable first segment and the active one, which holds the last record, are all that is left.
	if total != int64(2*len(frame)) {
		t.Fatalf("the bound counts %d bytes, want %d: the undeletable file and the active segment", total, 2*len(frame))
	}
}
