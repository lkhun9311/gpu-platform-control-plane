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
	"encoding/json"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// attached attaches sp and releases it when the test ends, so its fsync loop and files do not outlive the test.
func attached(t *testing.T, sp *Spool, onCorrupt func(int64, error)) *Spool {
	t.Helper()
	sp.attach(onCorrupt, nil)
	t.Cleanup(func() { sp.close(); sp.release() })
	return sp
}

// oldFrame is a frame in the first spool format: a bare JSON payload with the request id and model as strings.
func oldFrame(t *testing.T, r Record) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"entryId": r.EntryID, "requestId": r.RequestID, "tenant": r.Tenant,
		"model": "gpt-4", "status": r.Status, "outcome": r.Outcome, "cutShort": r.CutShort, "accuracy": r.Accuracy,
		"inputTokens": r.InputTokens, "outputTokens": r.OutputTokens, "contentEvents": r.ContentEvents,
		"costUSD": r.CostUSD, "priceSource": r.PriceSource, "startedAt": r.StartedAt.UnixNano(),
		"endedAt": r.EndedAt.UnixNano()})
	if err != nil {
		t.Fatal(err)
	}
	frame := make([]byte, frameHeader+len(payload))
	binary.LittleEndian.PutUint32(frame[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[4:8], crc32.Checksum(payload, castagnoli))
	copy(frame[frameHeader:], payload)
	return frame
}

// A spool holding frames of another format is refused at open, naming the segment, rather than decoded as this
// format: its fields would read as something else, or fail and be counted lost, and neither is what was served.
// Mutation that turns this red: skip the format check at open.
func TestSpoolRefusesFramesOfAnotherFormat(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, segmentPrefix+"00000000000000000001"+segmentSuffix)
	if err := os.WriteFile(path, oldFrame(t, recN(0)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := OpenSpool(dir, 1<<20, time.Hour)
	if err == nil || !strings.Contains(err.Error(), filepath.Base(path)) || !strings.Contains(err.Error(), "format") {
		t.Fatalf("opened a spool of the old format: %v", err)
	}
}

// A roll while the fsync loop is syncing the active segment neither closes that segment's handle under the sync nor
// leaves its frames unsynced.
// Mutation that turns this red: let seal close a segment's handle while a sync of it is in flight.
func TestSpoolRollDuringAnFsyncKeepsTheSyncHonest(t *testing.T) {
	sp, err := OpenSpool(t.TempDir(), 1<<20, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	sp.segBytes = 1
	first := segmentPrefix + "00000000000000000001"
	inSync, unblock := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var results []error
	var blocked atomic.Bool
	sp.fsync = func(f *os.File) error {
		if strings.Contains(f.Name(), first) && blocked.CompareAndSwap(false, true) {
			close(inSync)
			<-unblock
		}
		err := f.Sync()
		if strings.Contains(f.Name(), first) {
			mu.Lock()
			results = append(results, err)
			mu.Unlock()
		}
		return err
	}
	attached(t, sp, nil)
	release := releaseSync(t, unblock)
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, "the fsync loop to sync the first segment", inSync)
	if err := sp.put(fixedN(1), nil); err != nil {
		t.Fatal(err)
	}
	release()
	waitFor(t, "the first segment synced", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(results) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	for _, err := range results {
		if err != nil {
			t.Fatalf("a sync of the first segment returned %v: its handle was closed under it", err)
		}
	}
}

// A sync of the active segment that fails after a roll sealed it is retried on that segment, not on the new active
// one, and its handle stays open until the retry succeeds.
// Mutation that turns this red: mark the active segment, not the one that failed, for the next pass.
func TestSpoolRetriesAFailedSyncOfARolledSegment(t *testing.T) {
	sp, err := OpenSpool(t.TempDir(), 1<<20, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	sp.segBytes = 1
	first := segmentPrefix + "00000000000000000001"
	inSync, unblock := make(chan struct{}), make(chan struct{})
	var calls, synced atomic.Int64
	sp.fsync = func(f *os.File) error {
		if !strings.Contains(f.Name(), first) {
			return f.Sync()
		}
		if calls.Add(1) == 1 {
			close(inSync)
			<-unblock
			return errors.New("input/output error")
		}
		err := f.Sync()
		if err == nil {
			synced.Add(1)
		}
		return err
	}
	attached(t, sp, nil)
	release := releaseSync(t, unblock)
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, "the fsync loop to sync the first segment", inSync)
	// The roll seals the first segment while its sync is in flight.
	if err := sp.put(fixedN(1), nil); err != nil {
		t.Fatal(err)
	}
	release()
	waitFor(t, "the first segment synced after its failed sync", func() bool { return synced.Load() > 0 })
}

// releaseSync returns a function that unblocks a held fsync once, and also runs it at cleanup.
// Call it after attached: cleanups run last first, so a test that fails while the sync is held unblocks it before
// the spool's release waits for the fsync loop.
func releaseSync(t *testing.T, unblock chan struct{}) func() {
	t.Helper()
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(release)
	return release
}

// waitClosed fails the test when ch is not closed within the same bound waitFor uses, rather than hanging.
func waitClosed(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// After an unclean restart whose checkpoint covers a segment that fills the bound, the next record is taken: the
// settled segment is pruned before the bound refuses anything.
// Mutation that turns this red: refuse on the bound without pruning settled segments first.
func TestSpoolPrunesSettledSegmentsBeforeRefusing(t *testing.T) {
	dir := t.TempDir()
	frame, err := encodeFrame(fixedN(0))
	if err != nil {
		t.Fatal(err)
	}
	bound := int64(3 * len(frame))
	sp := openSpool(t, dir, bound)
	sp.attach(nil, nil)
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
	sp.close()
	// The process dies here, without release, so the settled segment is still on disk.
	again := attached(t, openSpool(t, dir, bound), nil)
	if err := again.put(fixedN(3), nil); err != nil {
		t.Fatalf("a restart with every frame settled refused a record: %v", err)
	}
}

// A segment the reader found shorter than what was written is retired before the loss is reported, so a record
// submitted while the loss is published goes to a fresh segment and is read, rather than written behind the reader
// where it can only be counted lost.
// Mutation that turns this red: seal the damaged segment after reporting the loss, or not at all.
func TestSpoolRetiresADamagedActiveSegment(t *testing.T) {
	dir := t.TempDir()
	var sp *Spool
	var reports, lost atomic.Int64
	var sealedAtReport atomic.Bool
	putErr := make(chan error, 1)
	sp = attached(t, openSpool(t, dir, 1<<20), func(n int64, _ error) {
		lost.Add(n)
		if reports.Add(1) > 1 {
			return
		}
		// The loss is being published now: a Submit at this moment must not land in the damaged segment.
		sp.mu.Lock()
		sealedAtReport.Store(sp.segs[0].sealed)
		sp.mu.Unlock()
		putErr <- sp.put(fixedN(5), nil)
	})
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
	got := make(chan []Record, 1)
	go func() {
		recs, _ := sp.take(256)
		got <- recs
	}()
	select {
	case recs = <-got:
	case <-time.After(5 * time.Second):
		sp.close()
		recs = <-got
	}
	if !sealedAtReport.Load() {
		t.Fatal("the damaged segment was still open for appends while its loss was reported")
	}
	if err := <-putErr; err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].EntryID != fixedN(5).EntryID {
		t.Fatalf("after the damage took %v, want the record submitted while the loss was reported", recs)
	}
	if lost.Load() != 3 {
		t.Fatalf("lost %d, want only the 3 frames the truncation took", lost.Load())
	}
}

// truncatedAfterOne writes three records, settles the first, and cuts the segment to cut bytes past that first frame,
// so the next read finds the other two missing.
func truncatedAfterOne(t *testing.T, sp *Spool, dir string, cut int) {
	t.Helper()
	for i := range 3 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	recs, mark := sp.take(1)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	frame, _ := encodeFrame(fixedN(0))
	if err := os.Truncate(segmentFiles(t, dir)[0], int64(len(frame)+cut)); err != nil {
		t.Fatal(err)
	}
}

// background takes one batch from sp in its own goroutine, as the writer does.
// The join it returns closes the spool and waits for that goroutine, and also runs at cleanup.
// Call it after attached: cleanups run last first, so the reader is joined before release empties the segments.
func background(t *testing.T, sp *Spool) (<-chan []Record, func()) {
	t.Helper()
	got := make(chan []Record, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		recs, _ := sp.take(256)
		got <- recs
	}()
	join := func() {
		sp.close()
		<-joined
	}
	t.Cleanup(join)
	return got, join
}

// crash leaves sp as a killed process would: nothing appends, no fsync loop runs, no handle is open, and every file
// stays on disk.
// Join any reader first, because this closes the handles it reads through.
func crash(sp *Spool) {
	sp.close()
	<-sp.syncDone
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for _, seg := range sp.segs {
		if seg.r != nil {
			_ = seg.r.Close()
			seg.r = nil
		}
		if seg.w != nil {
			_ = seg.w.Close()
			seg.w = nil
		}
	}
}

// A damaged tail that fills the bound is settled once it is counted lost, so the next record is taken rather than
// refused until a restart.
// Mutation that turns this red: pass over a damaged tail without settling it.
func TestSpoolSettlesADamagedTailThatFillsTheBound(t *testing.T) {
	dir := t.TempDir()
	frame, _ := encodeFrame(fixedN(0))
	lost := &lossCounter{}
	// The bound fits exactly the three frames of the segment about to be damaged.
	sp := attached(t, openSpool(t, dir, int64(3*len(frame))), lost.hook)
	truncatedAfterOne(t, sp, dir, 0)
	got, _ := background(t, sp)
	waitFor(t, "the damage counted", func() bool { return lost.get() == 2 })
	waitFor(t, "a record taken after the damaged tail", func() bool { return sp.put(fixedN(3), nil) == nil })
	select {
	case recs := <-got:
		if len(recs) != 1 || recs[0].EntryID != fixedN(3).EntryID {
			t.Fatalf("after the damage took %v, want the record submitted after it", recs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the record submitted after the damage was never read")
	}
}

// A restart after a damaged tail was settled takes nothing back from that segment and counts no new loss, whether the
// cut left the frames before it whole or part of a frame after them.
// Mutation that turns both red: let done keep a mark at the end of a sealed segment rather than naming the next one.
func TestSpoolRestartTakesNothingBackFromASettledDamagedTail(t *testing.T) {
	for _, tc := range []struct {
		name string
		cut  int
	}{{"at a frame boundary", 0}, {"inside a frame", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			lost := &lossCounter{}
			sp := openSpool(t, dir, 1<<20)
			sp.attach(lost.hook, nil)
			// Registered before background, so it runs after the reader is joined.
			t.Cleanup(func() { crash(sp) })
			truncatedAfterOne(t, sp, dir, tc.cut)
			_, join := background(t, sp)
			// Settling the first record wrote a checkpoint just past it; settling the damaged tail replaces that one.
			frame, _ := encodeFrame(fixedN(0))
			waitFor(t, "the damaged tail settled on disk", func() bool {
				cp, ok, _, err := readCheckpoint(dir)
				return lost.get() == 2 && err == nil && ok && (cp.num != 1 || cp.off != int64(len(frame)))
			})
			// The process dies here, without release.
			join()
			crash(sp)
			if lost.get() != 2 {
				t.Fatalf("lost %d before the restart, want the 2 records the cut took", lost.get())
			}
			again := openSpool(t, dir, 1<<20)
			t.Cleanup(func() { again.attach(nil, nil); again.close(); again.release() })
			if again.Recovered() != 0 || again.Torn() != 0 {
				t.Fatalf("recovered %d, torn %d; want nothing taken back and no loss counted twice", again.Recovered(),
					again.Torn())
			}
		})
	}
}

// A segment shortened before the reader saw the damage, then appended to at its new end, holds records no one has
// counted; the restart counts them when they are torn and takes them back when they are whole, wherever the
// checkpoint lies, including exactly at the end of the appended frames.
// Mutations that turn this red: count no torn record when the checkpoint lies past the bytes after the last whole
// frame ("part of a frame left"); take nothing back when the checkpoint lies past the last whole frame ("whole frames
// left"); trust a checkpoint offset that falls on a frame boundary without checking the frame that ends there (the
// two "end at the checkpoint" cases).
func TestSpoolRestartKeepsARecordAppendedToAShortenedSegment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cut       func(frame int) int64
		appends   int
		torn      int64
		recovered int64
	}{
		{"part of a frame left", func(int) int64 { return 1 }, 1, 1, 0},
		{"whole frames left", func(frame int) int64 { return int64(frame) }, 1, 0, 2},
		{"a frame ends at the checkpoint", func(frame int) int64 { return int64(2 * frame) }, 1, 0, 3},
		{"two frames end at the checkpoint", func(frame int) int64 { return int64(frame) }, 2, 0, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sp := openSpool(t, dir, 1<<20)
			sp.attach(nil, nil)
			t.Cleanup(func() { crash(sp) })
			for i := range 3 {
				if err := sp.put(fixedN(i), nil); err != nil {
					t.Fatal(err)
				}
			}
			// All three are settled, so the checkpoint lies at the end of what was written.
			recs, mark := sp.take(256)
			if len(recs) != 3 {
				t.Fatalf("took %d, want 3", len(recs))
			}
			sp.done(mark)
			frame, _ := encodeFrame(fixedN(0))
			if err := os.Truncate(segmentFiles(t, dir)[0], tc.cut(len(frame))); err != nil {
				t.Fatal(err)
			}
			// The appends land at the shortened end, and the process dies before the reader meets the damage.
			for i := range tc.appends {
				if err := sp.put(fixedN(3+i), nil); err != nil {
					t.Fatal(err)
				}
			}
			crash(sp)
			again := openSpool(t, dir, 1<<20)
			t.Cleanup(func() { again.close(); again.release() })
			again.attach(nil, nil)
			if again.Torn() != tc.torn || again.Recovered() != tc.recovered {
				t.Fatalf("torn %d, recovered %d; want %d and %d, so the record appended after the cut is not lost uncounted",
					again.Torn(), again.Recovered(), tc.torn, tc.recovered)
			}
			if tc.recovered == 0 {
				return
			}
			recs, _ = again.take(256)
			last := fixedN(3 + tc.appends - 1).EntryID
			if len(recs) == 0 || recs[len(recs)-1].EntryID != last {
				t.Fatalf("took %v back, want the records appended after the cut among them", recs)
			}
		})
	}
}

// appendingReader reads like the file it wraps, but appends records through the spool right after its first read, so
// they land between the read that finds the segment short and the seal.
// Every later read fails, so the writer reads nothing more until the test crashes the spool.
type appendingReader struct {
	segmentReader
	sp    *Spool
	recs  []Record
	calls atomic.Int64
	err   chan error
}

func (r *appendingReader) ReadAt(p []byte, off int64) (int, error) {
	if r.calls.Add(1) > 1 {
		return 0, errors.New("the test stopped reading here")
	}
	n, err := r.segmentReader.ReadAt(p, off)
	for _, rec := range r.recs {
		if perr := r.sp.put(rec, nil); perr != nil {
			r.err <- perr
			return n, err
		}
	}
	r.err <- nil
	return n, err
}

// Records that slip into a short segment before it is sealed, and end exactly where the reader's view of it ended,
// are taken back at the restart, though the writer settled up to that offset as damage.
// The damage-only mark ends at no frame the writer read, so its offset alone proves nothing.
// Mutation that turns this red: trust a checkpoint offset that falls on a frame boundary without a frame the writer
// read ending there.
func TestSpoolRestartKeepsRecordsThatSlippedInBeforeTheSeal(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	appended := make(chan error, 1)
	sp.attach(nil, nil)
	t.Cleanup(func() { crash(sp) })
	for i := range 3 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	frame, _ := encodeFrame(fixedN(0))
	// The first record is settled through a plain read; the appending reader takes over for the next one.
	recs, mark := sp.take(1)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	sp.mu.Lock()
	_ = sp.segs[0].r.Close()
	sp.segs[0].r = nil
	sp.mu.Unlock()
	// A failed read drops its handle and the retry opens the file again, so only the first open may read: a second read
	// would meet the records that slipped in, count them lost and settle past them, which is not the crash this tests.
	var opens atomic.Int64
	sp.openRead = func(path string) (segmentReader, error) {
		if opens.Add(1) > 1 {
			return nil, errors.New("the test stopped reading here")
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		return &appendingReader{segmentReader: f, sp: sp, recs: []Record{fixedN(3), fixedN(4)}, err: appended}, nil
	}
	// The other two are cut off, so the next read finds the segment short; the two records appended then end where
	// the reader's view of the segment ended.
	if err := os.Truncate(segmentFiles(t, dir)[0], int64(len(frame))); err != nil {
		t.Fatal(err)
	}
	_, join := background(t, sp)
	if err := <-appended; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the damage settled on disk", func() bool {
		cp, ok, _, err := readCheckpoint(dir)
		return err == nil && ok && cp.num == 1 && cp.off == int64(3*len(frame))
	})
	join()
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
		t.Fatalf("recovered %d, torn %d, took back %v; want both records that slipped in before the seal",
			again.Recovered(), again.Torn(), got)
	}
}

// A frame torn by a crash after a checkpoint at the last whole frame is a new loss, and the restart counts it, though
// the checkpoint lies at the end of the whole frames.
// Mutation that turns this red: count no torn record when the checkpoint lies at or past the last whole frame.
func TestSpoolCountsATornAppendAfterTheCheckpoint(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	sp.attach(nil, nil)
	t.Cleanup(func() { crash(sp) })
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	recs, mark := sp.take(256)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	crash(sp)
	// The process died halfway through appending the next frame.
	frame, _ := encodeFrame(fixedN(1))
	f, err := os.OpenFile(segmentFiles(t, dir)[0], os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(frame[:len(frame)/2])
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	again := openSpool(t, dir, 1<<20)
	t.Cleanup(func() { again.attach(nil, nil); again.close(); again.release() })
	if again.Torn() != 1 || again.Recovered() != 0 {
		t.Fatalf("torn %d, recovered %d; want the torn append counted and the settled frame not taken back",
			again.Torn(), again.Recovered())
	}
}

// appendRaw appends payload as a frame whose CRC matches, as if put had written it, so a test can store a frame
// that does not decode.
func appendRaw(t *testing.T, sp *Spool, payload []byte) int {
	t.Helper()
	frame := make([]byte, frameHeader+len(payload))
	binary.LittleEndian.PutUint32(frame[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[4:8], crc32.Checksum(payload, castagnoli))
	copy(frame[frameHeader:], payload)
	sp.mu.Lock()
	defer sp.mu.Unlock()
	a := sp.active()
	if _, err := a.w.Write(frame); err != nil {
		t.Fatal(err)
	}
	a.size += int64(len(frame))
	a.frames++
	sp.total += int64(len(frame))
	return len(frame)
}

// A read that finds its segment short seals it before reporting any loss, including an undecodable frame met before
// the damage, so no Submit lands behind the reader while a loss is being published.
// Mutation that turns this red: report an undecodable frame as it is decoded, before the seal.
func TestSpoolSealsAShortSegmentBeforeReportingAnUndecodableFrame(t *testing.T) {
	dir := t.TempDir()
	var sp *Spool
	var calls atomic.Int64
	var openAtReport atomic.Bool
	sp = attached(t, openSpool(t, dir, 1<<20), func(int64, error) {
		calls.Add(1)
		sp.mu.Lock()
		if !sp.segs[0].sealed {
			openAtReport.Store(true)
		}
		sp.mu.Unlock()
	})
	raw := appendRaw(t, sp, []byte{spoolFormat, 'x'})
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	// Cutting one byte into the record leaves the undecodable frame whole, so one read both finds the file short and
	// decodes that frame.
	if err := os.Truncate(segmentFiles(t, dir)[0], int64(raw+1)); err != nil {
		t.Fatal(err)
	}
	_, join := background(t, sp)
	waitFor(t, "both losses reported", func() bool { return calls.Load() == 2 })
	join()
	if openAtReport.Load() {
		t.Fatal("a loss was reported while the short segment still took appends")
	}
}

// A settled segment's read handle is closed before the segment is deleted, so a volume that refuses to delete an
// open file still lets the bound be reclaimed.
// Mutation that turns this red: delete the segment before closing its read handle.
func TestSpoolClosesASettledSegmentBeforeDeletingIt(t *testing.T) {
	dir := t.TempDir()
	// Every record is fsynced at once, so no append handle waits for the fsync loop.
	sp, err := OpenSpool(dir, 1<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	sp.segBytes = 1
	// The spool deletes with mu held, so the segments can be read here.
	sp.remove = func(path string) error {
		for _, seg := range sp.segs {
			if seg.path == path && (seg.r != nil || seg.w != nil) {
				return errors.New("device or resource busy")
			}
		}
		return os.Remove(path)
	}
	attached(t, sp, nil)
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	recs, mark := sp.take(256)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	// The roll seals the settled first segment and deletes it.
	if err := sp.put(fixedN(1), nil); err != nil {
		t.Fatal(err)
	}
	if files := segmentFiles(t, dir); len(files) != 1 {
		t.Fatalf("%d segment files on disk, want the settled one deleted: %v", len(files), files)
	}
}

// Closing the spool syncs what was written since the last pass without waiting for the writer, so a writer stuck on
// the store through the exit deadline does not leave accepted frames unsynced.
// Mutation that turns this red: stop the fsync loop without a final pass.
func TestSpoolCloseSyncsWithoutTheWriter(t *testing.T) {
	sp, err := OpenSpool(t.TempDir(), 1<<20, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var synced atomic.Int64
	sp.fsync = func(f *os.File) error {
		if strings.Contains(f.Name(), segmentPrefix) {
			synced.Add(1)
		}
		return f.Sync()
	}
	sp.attach(nil, nil)
	t.Cleanup(sp.release)
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	sp.close()
	<-sp.syncDone
	if synced.Load() == 0 {
		t.Fatal("close left the appended frame unsynced until the writer releases the spool")
	}
}

// A checkpoint whose contents do not verify deletes nothing: the restart replays every segment left, as with no
// checkpoint, and says why.
// Mutation that turns this red: trust a checkpoint that parses without checking its checksum.
func TestSpoolDistrustsADamagedCheckpoint(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, 1<<20)
	sp.segBytes = 1
	sp.attach(nil, nil)
	for i := range 3 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	// The first segment holds one frame and is sealed; settling it writes a checkpoint naming the start of segment 2.
	recs, mark := sp.take(256)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	sp.close()
	path := filepath.Join(dir, checkpointName)
	b, err := os.ReadFile(path)
	if err != nil || b[0] != '2' {
		t.Fatalf("checkpoint %q, %v; want one naming segment 2", b, err)
	}
	// A flipped digit makes it name segment 9, past every segment on disk.
	b[0] = '9'
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Segment 1 was settled and deleted; segments 2 and 3 hold one unsettled record each.
	again := openSpool(t, dir, 1<<20)
	if again.Recovered() != 2 || again.CheckpointProblem() == nil {
		t.Fatalf("recovered %d, problem %v after a damaged checkpoint; want both unsettled records and the problem named",
			again.Recovered(), again.CheckpointProblem())
	}
}

// A checkpoint that exists and cannot be read stops the open, rather than being read as absent and replaying rows
// retention may have deleted.
// Mutation that turns this red: treat every checkpoint read error as no checkpoint.
func TestSpoolRefusesAnUnreadableCheckpoint(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, checkpointName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSpool(dir, 1<<20, time.Hour); err == nil {
		t.Fatal("opened a spool whose checkpoint cannot be read")
	}
}

// An append that fails while the exit deadline passes is counted lost, never deferred, however long reporting the
// failure takes.
// Mutation that turns this red: settle a failed append after releasing the accounting lock.
func TestSpoolCountsAFailedAppendAtExitAsLost(t *testing.T) {
	sp := openSpool(t, t.TempDir(), 1<<20)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r := newSpooledRecorder(func(b []Record) ([]bool, error) { return make([]bool, len(b)), nil }, sp, nil,
		func(error) {
			once.Do(func() {
				close(entered)
				<-release
			})
		})
	r.start()
	t.Cleanup(r.Close)
	// A closed append handle makes the next write fail.
	sp.mu.Lock()
	_ = sp.active().w.Close()
	sp.mu.Unlock()
	submitted := make(chan bool)
	go func() { submitted <- r.Submit(recN(0)) }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if r.CloseContext(ctx) {
		t.Fatal("the close finished while a Submit held the queue")
	}
	close(release)
	if <-submitted {
		t.Fatal("a failed append reported success")
	}
	if r.Lost() != 1 || r.Deferred() != 0 {
		t.Fatalf("lost %d, deferred %d; want the failed append counted lost", r.Lost(), r.Deferred())
	}
}

// Every submitted record is settled exactly once however the exit deadline falls among concurrent Submits: written,
// lost or deferred, and no count ever goes negative.
// It is a broad check and pins no single mutation: counting a record only after put returns passed it five runs in a
// row, because the writer almost never settles a record first.
// TestRecorderCountsARecordBeforeTheWriterCanSettleIt forces that order instead.
func TestSpoolSettlesEverySubmitOnceAcrossAnAbandonedClose(t *testing.T) {
	for round := range 20 {
		sp := openSpool(t, t.TempDir(), 1<<20)
		var written atomic.Int64
		r := newSpooledRecorder(func(b []Record) ([]bool, error) { return trueSlice(len(b)), nil }, sp,
			func(Record) { written.Add(1) }, nil)
		r.start()
		var wg sync.WaitGroup
		var submitted atomic.Int64
		for g := range 8 {
			wg.Go(func() {
				for i := range 50 {
					rc := recN(i)
					rc.EntryID = rc.EntryID + "-" + string(rune('a'+g))
					r.Submit(rc)
					submitted.Add(1)
				}
			})
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(round)*50*time.Microsecond)
		r.CloseContext(ctx)
		cancel()
		wg.Wait()
		r.Close()
		lost, deferred := r.Lost(), r.Deferred()
		if lost < 0 || deferred < 0 || written.Load()+lost+deferred != submitted.Load() {
			t.Fatalf("round %d: written %d + lost %d + deferred %d != submitted %d", round, written.Load(), lost,
				deferred, submitted.Load())
		}
	}
}

// handoffQueue hands each record to the writer inside put and returns only once the writer has settled it.
// The spool allows that order, a writer settling a record before put returns, but almost never shows it.
type handoffQueue struct {
	recs    chan Record
	settled chan struct{}
	// afterSettle runs inside put once the writer has settled the record, while Submit still holds it.
	afterSettle func()
}

func (q *handoffQueue) put(r Record, visible func()) error {
	visible()
	q.recs <- r
	<-q.settled
	q.afterSettle()
	return nil
}

func (q *handoffQueue) take(int) ([]Record, any) {
	r, ok := <-q.recs
	if !ok {
		return nil, nil
	}
	return []Record{r}, nil
}

func (*handoffQueue) done(any)      {}
func (*handoffQueue) durable() bool { return true }
func (q *handoffQueue) close()      { close(q.recs) }
func (*handoffQueue) release()      {}

// A record the writer settles before Submit returns was counted before the writer could take it, so a close that
// gives up at that moment publishes no negative count.
// Mutation that turns this red: count a record pending only after put returns.
func TestRecorderCountsARecordBeforeTheWriterCanSettleIt(t *testing.T) {
	q := &handoffQueue{recs: make(chan Record), settled: make(chan struct{}, 1)}
	r := &Recorder{q: q, sleep: time.Sleep,
		append:    func(b []Record) ([]bool, error) { return trueSlice(len(b)), nil },
		onWritten: func(Record) { q.settled <- struct{}{} }}
	var lost, deferred int64
	q.afterSettle = func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// Submit is still running, so this close gives up and publishes its report now.
		if r.CloseContext(ctx) {
			t.Error("the close finished while a Submit was still running")
		}
		lost, deferred = r.Lost(), r.Deferred()
	}
	r.start()
	if !r.Submit(recN(0)) {
		t.Fatal("the record was refused")
	}
	r.Close()
	if lost != 0 || deferred != 0 {
		t.Fatalf("a close giving up after the record was written reported lost %d, deferred %d; want 0 and 0", lost,
			deferred)
	}
}

func trueSlice(n int) []bool {
	b := make([]bool, n)
	for i := range b {
		b[i] = true
	}
	return b
}

// staleReader is a handle whose reads fail for good, as one on a remounted volume does.
type staleReader struct{ *os.File }

func (staleReader) ReadAt([]byte, int64) (int, error) { return 0, errors.New("stale file handle") }

// A handle whose reads keep failing is dropped, and the retry reads through a fresh one.
// Mutation that turns this red: keep the failed read handle cached.
func TestSpoolReopensASegmentAfterAFailedRead(t *testing.T) {
	sp := openSpool(t, t.TempDir(), 1<<20)
	var opens atomic.Int64
	sp.openRead = func(path string) (segmentReader, error) {
		f, err := os.Open(path)
		if err != nil || opens.Add(1) > 1 {
			return f, err
		}
		return staleReader{f}, nil
	}
	attached(t, sp, nil)
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	got := make(chan int, 1)
	go func() {
		recs, _ := sp.take(256)
		got <- len(recs)
	}()
	select {
	case n := <-got:
		if n != 1 {
			t.Fatalf("took %d, want 1", n)
		}
	case <-time.After(5 * time.Second):
		sp.close()
		t.Fatal("the reader kept retrying the stale handle")
	}
}

// busyRemove refuses to delete the files whose base names are in busy, as a volume that holds them open would, and
// deletes the rest.
type busyRemove struct {
	mu   sync.Mutex
	busy map[string]bool
}

func (b *busyRemove) remove(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.busy[filepath.Base(path)] {
		return errors.New("device or resource busy")
	}
	return os.Remove(path)
}

func (b *busyRemove) release(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.busy, name)
}

// ioErrors collects what the spool reports through its I/O error hook.
type ioErrors struct {
	mu   sync.Mutex
	errs []error
}

func (e *ioErrors) hook(err error) { e.mu.Lock(); e.errs = append(e.errs, err); e.mu.Unlock() }

func (e *ioErrors) naming(name string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, err := range e.errs {
		if strings.Contains(err.Error(), name) {
			return true
		}
	}
	return false
}

// A settled segment that cannot be deleted neither stops the next start nor is replayed by it: the start reports it,
// keeps its bytes in the bound, reads past it, and deletes it once the volume lets go.
// Mutation that turns this red: refuse to open when a settled segment below the checkpoint cannot be deleted.
func TestSpoolStartsPastASettledSegmentItCannotDelete(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Base(segmentPrefix + "00000000000000000001" + segmentSuffix)
	busy := &busyRemove{busy: map[string]bool{first: true}}
	sp := openSpool(t, dir, 1<<20)
	sp.segBytes = 1
	sp.remove = busy.remove
	sp.attach(nil, nil)
	t.Cleanup(func() { crash(sp) })
	// The second record rolls to a second segment, so the first is sealed and settled to its end by the first batch.
	for i := range 2 {
		if err := sp.put(fixedN(i), nil); err != nil {
			t.Fatal(err)
		}
	}
	recs, mark := sp.take(256)
	if len(recs) != 1 {
		t.Fatalf("took %d, want 1", len(recs))
	}
	sp.done(mark)
	crash(sp)
	again, err := openSpoolWith(dir, 1<<20, time.Hour, busy.remove)
	if err != nil {
		t.Fatalf("a settled segment that could not be deleted stopped the start: %v", err)
	}
	t.Cleanup(func() { again.close(); again.release() })
	reported := &ioErrors{}
	again.attach(nil, reported.hook)
	frame, _ := encodeFrame(fixedN(0))
	if !reported.naming(first) || again.Recovered() != 1 || again.Torn() != 0 || again.total != int64(2*len(frame)) {
		t.Fatalf("reported %v, recovered %d, torn %d, bound counts %d; want the failed delete named, only the "+
			"unsettled record taken back and both files' %d bytes in the bound", reported.errs, again.Recovered(),
			again.Torn(), again.total, 2*len(frame))
	}
	type batch struct {
		recs []Record
		mark any
	}
	got := make(chan batch, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		recs, mark := again.take(256)
		got <- batch{recs, mark}
	}()
	t.Cleanup(func() { again.close(); <-joined })
	select {
	case b := <-got:
		recs, mark = b.recs, b.mark
	case <-time.After(5 * time.Second):
		t.Fatal("the reader never reached the unsettled record")
	}
	if len(recs) != 1 || recs[0].EntryID != fixedN(1).EntryID {
		t.Fatalf("took %v, want only the unsettled record, not the settled one again", recs)
	}
	busy.release(first)
	again.done(mark)
	for _, f := range segmentFiles(t, dir) {
		if filepath.Base(f) == first {
			t.Fatal("the settled segment was still on disk once the volume let it go")
		}
	}
}

// A segment with nothing whole in it that cannot be deleted does not stop the start either: the torn tail is counted,
// the file is kept as an empty segment, and records after it are read.
// Mutation that turns this red: refuse to open when an empty segment cannot be deleted.
func TestSpoolStartsPastAnEmptySegmentItCannotDelete(t *testing.T) {
	dir := t.TempDir()
	first := segmentPrefix + "00000000000000000001" + segmentSuffix
	if err := os.WriteFile(filepath.Join(dir, first), []byte{1, 2, 3}, 0o600); err != nil {
		t.Fatal(err)
	}
	busy := &busyRemove{busy: map[string]bool{first: true}}
	sp, err := openSpoolWith(dir, 1<<20, time.Hour, busy.remove)
	if err != nil {
		t.Fatalf("an empty segment that could not be deleted stopped the start: %v", err)
	}
	t.Cleanup(func() { sp.close(); sp.release() })
	reported := &ioErrors{}
	sp.attach(nil, reported.hook)
	if !reported.naming(first) || sp.Torn() != 1 || sp.Recovered() != 0 {
		t.Fatalf("reported %v, torn %d, recovered %d; want the failed delete named and the torn tail counted",
			reported.errs, sp.Torn(), sp.Recovered())
	}
	if err := sp.put(fixedN(0), nil); err != nil {
		t.Fatal(err)
	}
	recs, _ := sp.take(256)
	if len(recs) != 1 || recs[0].EntryID != fixedN(0).EntryID {
		t.Fatalf("took %v, want the record put after the start", recs)
	}
}
