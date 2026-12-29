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
	"sync"
	"time"
)

// maxBatch bounds how many records one transaction writes.
const maxBatch = 256

// appendAttempts is how many times a failed batch is written before the queue's policy decides what becomes of it:
// the memory queue counts its records lost, the spool keeps them and tries again.
const appendAttempts = 3

// maxRetryWait caps the back-off between attempts at a batch the spool keeps, so a store that comes back is used soon.
const maxRetryWait = 5 * time.Second

// errQueueFull is returned for a record the memory queue has no room for.
var errQueueFull = errors.New("usage queue is full")

// queue carries records from Submit to the writer.
type queue interface {
	// put hands a record over without waiting for the writer.
	// It calls visible once the writer could take the record, before the writer can, and never on a refusal.
	put(r Record, visible func()) error
	// take blocks until it has records, and returns up to most of them with a mark for done.
	// It returns no records once the queue is closed and empty.
	take(most int) ([]Record, any)
	// done tells the queue every record up to mark is settled, so it may forget them.
	done(mark any)
	// durable is true when a record put survives the process, so one not settled at exit is deferred, not lost.
	durable() bool
	// close stops put; take still returns what is left.
	close()
	// release frees what the queue holds once the writer has stopped.
	release()
}

// memQueue is the in-memory queue: a record still in it when the process dies is gone.
type memQueue chan Record

func (q memQueue) put(r Record, visible func()) error {
	// The writer can take the record as soon as the send succeeds, so it is counted first and a refusal undoes nothing
	// the recorder cannot see: Submit settles a counted record that the channel then refused.
	visible()
	select {
	case q <- r:
		return nil
	default:
		return errQueueFull
	}
}

func (q memQueue) take(most int) ([]Record, any) {
	rec, ok := <-q
	if !ok {
		return nil, nil
	}
	batch := []Record{rec}
	for len(batch) < most {
		select {
		case more, ok := <-q:
			if !ok {
				return batch, nil
			}
			batch = append(batch, more)
		default:
			return batch, nil
		}
	}
	return batch, nil
}

func (memQueue) done(any)      {}
func (memQueue) durable() bool { return false }
func (q memQueue) close()      { close(q) }
func (memQueue) release()      {}

// Recorder appends records to the store from one goroutine of its own.
//
// The request handler only hands a record over.
// Writing it in the handler would put a disk sync between the engine's last token and the end of the client's
// response, since a deferred write runs before net/http finishes the stream.
// With the memory queue, a record still queued when the process dies is lost, and nothing can count it.
// With the spool, a queued record is in a file the next start reads back.
// A record is then lost only when it never reached the spool, the schema refuses it, or its frame is damaged on disk,
// and Lost counts each of those.
// This is usage metering, not a billing record.
type Recorder struct {
	q       queue
	wg      sync.WaitGroup
	closing sync.Once
	// mu orders Submit against the close of the queue.
	mu     sync.RWMutex
	closed bool
	// acct guards the accounting below, so each record is settled exactly once: written, skipped as already present,
	// lost, or deferred to the next start.
	acct sync.Mutex
	// pending is how many records the writer can take that are not settled yet.
	// A record is counted here when the queue makes it visible to the writer, not when Submit starts, so the writer
	// never settles a record before it is counted, and a bounded close that gives up never counts one still being
	// appended: Submit settles that one itself when its outcome is known.
	pending int64
	lost    int64
	// deferred is how many records were left in the spool at exit, for the next start to write.
	deferred int64
	// abandoned is set when a bounded close gave up on the writer and settled every pending record.
	// Whatever the writer does afterwards is not counted again.
	abandoned bool
	// onWritten sees every record the store inserted, so the metrics count exactly what the ledger holds.
	onWritten func(Record)
	// onError sees each failed write, so the operator hears of it.
	onError func(error)
	// append is the store's Append, replaceable in tests.
	append func([]Record) ([]bool, error)
	// sleep waits between attempts, replaceable in tests.
	sleep func(time.Duration)
	// now is the clock Submit stamps EndedAt with and Watermark reads, replaceable in tests.
	now func() time.Time
	// unsettled holds the EndedAt of every record Submit registered that is not yet written or counted lost, by entry
	// id, so Watermark can stay below the oldest of them.
	// An entry id may be submitted twice, so each id keeps a list.
	unsettled map[string][]time.Time
	// unknownAge counts records whose EndedAt this process never registered: those a previous process left in the
	// spool, until the writer settles them.
	// A frame the writer cannot read back is never untracked either, so its registered EndedAt stays in unsettled.
	unknownAge int64
	// reported is the latest watermark handed out, as a wall-clock time, so a stamp after a backward clock step is not
	// placed below it.
	// It starts at the floor the ledger file kept, so the same holds across a restart.
	reported time.Time
	// floorUnknown is set when that floor could not be read, and then no watermark is reported.
	floorUnknown bool
	// lossRecorded is how much of lost is in the file as loss rows; while lost is ahead of it, Watermark stays put.
	lossRecorded int64
	// runBegun is set once the start recorded any unclean exit before it and marked the file as held, so only then may a
	// clean end clear the marker; a start that failed leaves the marker, and with it the earlier loss, to the next one.
	runBegun bool
	// latestEnd is the latest EndedAt this process registered or settled, so a loss row can cover every record it may
	// have lost even when the clock has since stepped back below that record's end.
	// A record recovered from the spool counts once it is settled, since its end is not known before it is read.
	latestEnd time.Time
	// lossMu holds one RecordLosses from its read of lost to its raise of lossRecorded, across the file write.
	lossMu sync.Mutex
}

// NewRecorder starts the writer over an in-memory queue; buffer is how many records may wait for it.
func NewRecorder(store *Store, buffer int, onWritten func(Record), onError func(error)) *Recorder {
	r := newRecorder(store.Append, buffer, onWritten, onError)
	r.startAtFloor(store)
	r.start()
	return r
}

// NewSpooledRecorder starts the writer over sp, writing first every record a previous process left in it.
// A damaged segment tail found at open is counted lost here, so the count is in the process that found it.
func NewSpooledRecorder(store *Store, sp *Spool, onWritten func(Record), onError func(error)) *Recorder {
	r := newSpooledRecorder(store.Append, sp, onWritten, onError)
	r.startAtFloor(store)
	r.start()
	return r
}

func newRecorder(appendFn func([]Record) ([]bool, error), buffer int, onWritten func(Record), onError func(error)) *Recorder {
	return &Recorder{q: make(memQueue, buffer), onWritten: onWritten, onError: onError, append: appendFn,
		sleep: time.Sleep, now: time.Now, unsettled: map[string][]time.Time{}}
}

func newSpooledRecorder(appendFn func([]Record) ([]bool, error), sp *Spool, onWritten func(Record),
	onError func(error)) *Recorder {
	r := &Recorder{q: sp, onWritten: onWritten, onError: onError, append: appendFn, sleep: time.Sleep,
		now: time.Now, unsettled: map[string][]time.Time{}, pending: sp.Recovered(), lost: sp.Torn(),
		unknownAge: sp.Recovered()}
	sp.attach(func(n int64, err error) {
		if onError != nil {
			onError(err)
		}
		// The damaged frames cannot be named, so their records stay registered and hold the watermark below them.
		r.settle(n, n, nil, nil)
	}, onError)
	return r
}

// startAtFloor sets the stamp floor to the highest watermark the ledger file has advertised, before any record is taken.
// A previous process may have advertised a time this process's clock has not reached, and a reader keeps that mark.
// A floor that cannot be read leaves the recorder unable to vouch for a watermark at all, rather than guessing one.
func (r *Recorder) startAtFloor(store *Store) {
	floor, err := store.WatermarkFloor(context.Background())
	if err != nil {
		r.floorUnknown = true
		if r.onError != nil {
			r.onError(err)
		}
		return
	}
	r.reported = floor
	// A file a previous process still held when it died gets its loss row now, before this process vouches for anything.
	if err := store.beginRun(context.Background(), floor, time.Now()); err != nil {
		r.floorUnknown = true
		if r.onError != nil {
			r.onError(err)
		}
		return
	}
	r.runBegun = true
}

func (r *Recorder) start() {
	r.wg.Add(1)
	go r.run()
}

// Submit queues a record and reports whether it was taken.
//
// A record with no EndedAt is stamped here, under the same lock that registers it for Watermark.
// Stamping it earlier, in the handler, would leave a moment in which the record has an end time and is not yet
// registered, and a watermark read then would pass it.
// A caller that sets EndedAt itself owns that moment.
//
// A queue with no room drops the record and counts it lost rather than holding the request.
// The ledger then reports fewer requests than were served, and Lost is published beside every total so that
// shortfall is visible rather than silent.
func (r *Recorder) Submit(rec Record) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	r.acct.Lock()
	if r.closed || r.abandoned {
		r.lost++
		r.acct.Unlock()
		return false
	}
	if rec.EndedAt.IsZero() {
		rec.EndedAt = r.stamp()
	}
	r.track(rec)
	r.acct.Unlock()
	counted := false
	err := r.q.put(rec, func() {
		r.acct.Lock()
		defer r.acct.Unlock()
		counted = true
		if r.abandoned {
			// The close already settled what was pending, so this record is settled now, by what the queue keeps.
			r.deferOrLose(1)
			r.untrack(rec)
			return
		}
		r.pending++
	})
	if err == nil {
		return true
	}
	// The failure is settled before the lock is released, so a close that gives up meanwhile cannot count it as kept.
	r.acct.Lock()
	r.untrack(rec)
	switch {
	case !counted:
		r.lost++
	case !r.abandoned:
		r.pending--
		r.lost++
	}
	r.acct.Unlock()
	// A full queue is reported by the lost count alone, since it can repeat for every request of a burst.
	if r.onError != nil && !errors.Is(err, errQueueFull) && !errors.Is(err, ErrSpoolFull) {
		r.onError(err)
	}
	return false
}

// settle accounts for n pending records, of which lost were lost and written were inserted.
// The rest were already in the ledger, which a retry after an ambiguous commit or a resubmission can leave.
// done names the settled records, so Watermark stops holding below them; nil when they cannot be named.
// After a bounded close gave up, every pending record has been counted lost already, so nothing more is counted.
func (r *Recorder) settle(n, lost int64, done, written []Record) {
	r.acct.Lock()
	defer r.acct.Unlock()
	for _, rec := range done {
		r.untrack(rec)
	}
	if r.abandoned {
		return
	}
	r.pending -= n
	r.lost += lost
	if r.onWritten != nil {
		for _, rec := range written {
			r.onWritten(rec)
		}
	}
}

// Lost is how many records this process failed to write.
func (r *Recorder) Lost() int64 {
	r.acct.Lock()
	defer r.acct.Unlock()
	return r.lost
}

// AddLost counts records lost before they reached the recorder, such as requests still running at shutdown.
func (r *Recorder) AddLost(n int64) {
	r.acct.Lock()
	r.lost += n
	r.acct.Unlock()
}

// Deferred is how many records were left in the spool at exit for the next start to write; they are not lost.
func (r *Recorder) Deferred() int64 {
	r.acct.Lock()
	defer r.acct.Unlock()
	return r.deferred
}

// Close stops taking records and returns once every queued one has been written, counted lost, or, with the spool,
// left in it for the next start.
func (r *Recorder) Close() {
	r.closing.Do(func() {
		r.mu.Lock()
		r.acct.Lock()
		r.closed = true
		r.acct.Unlock()
		r.q.close()
		r.mu.Unlock()
	})
	r.wg.Wait()
}

// CloseContext is Close bounded by ctx, and reports false when the writer had not finished by then.
// The Pod is killed soon after shutdown, so a writer stuck on a locked database must not hold the exit past it.
// The records not yet settled, queued or in the batch being written, are settled once, before it returns: lost with
// the memory queue, deferred with the spool, whose file still holds them.
// Taking a context rather than a duration lets the caller spend one shutdown deadline across every step of exit.
func (r *Recorder) CloseContext(ctx context.Context) bool {
	done := make(chan struct{})
	go func() {
		r.Close()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		// A writer that finished as the deadline passed is not abandoned.
		select {
		case <-done:
			return true
		default:
		}
		r.acct.Lock()
		defer r.acct.Unlock()
		// The writer may have finished in the same instant; then nothing is pending and nothing is counted.
		r.abandoned = true
		r.deferOrLosePending()
		return false
	}
}

// deferOrLosePending settles every pending record by what the queue can still give the next start.
// It must be called with acct held.
func (r *Recorder) deferOrLosePending() {
	r.deferOrLose(r.pending)
	r.pending = 0
}

// deferOrLose counts n records deferred when the queue keeps them across a restart, and lost when it does not.
// It must be called with acct held.
func (r *Recorder) deferOrLose(n int64) {
	if r.q.durable() {
		r.deferred += n
	} else {
		r.lost += n
	}
}

func (r *Recorder) run() {
	defer r.wg.Done()
	defer r.q.release()
	// The writer stops with records unsettled when the store kept failing during exit, or when the spool could not be
	// read at exit; either way they stay in the spool for the next start.
	defer func() {
		r.acct.Lock()
		if !r.abandoned && r.pending > 0 {
			r.deferOrLosePending()
		}
		r.acct.Unlock()
	}()
	for {
		batch, mark := r.q.take(maxBatch)
		if len(batch) == 0 {
			return
		}
		if !r.write(batch) {
			return
		}
		r.q.done(mark)
	}
}

// isClosed reports whether Close has begun.
func (r *Recorder) isClosed() bool {
	r.acct.Lock()
	defer r.acct.Unlock()
	return r.closed
}

// write appends one batch, retrying a failure, and settles every record in it exactly once.
// It returns false only for a batch it left unsettled in a durable queue, which the caller defers.
//
// A record the store refuses for its own content is taken out and counted lost, and the rest is written again at once.
// Retrying it would roll the whole batch back every time, and the good records with it.
// After a commit whose outcome is unknown, a record that attempt inserted and the retry finds present is the
// attempt's own, so it is counted written; a record no attempt inserted was there before, and is not counted again.
// A batch that fails appendAttempts times is counted lost from the memory queue, which cannot keep it.
// The spool keeps it, so it is tried again until it is written, or until exit, which leaves it for the next start.
func (r *Recorder) write(batch []Record) bool {
	mayHaveLanded := map[string]bool{}
	for attempt := 0; len(batch) > 0; {
		inserted, err := r.append(batch)
		if err == nil {
			var written []Record
			for i, rec := range batch {
				if inserted[i] || mayHaveLanded[rec.EntryID] {
					written = append(written, rec)
				}
			}
			r.settle(int64(len(batch)), 0, batch, written)
			return true
		}
		if r.onError != nil {
			r.onError(err)
		}
		if re, ok := errors.AsType[*RecordError](err); ok && re.Permanent && re.Index < len(batch) {
			r.settle(1, 1, batch[re.Index:re.Index+1], nil)
			batch = append(batch[:re.Index:re.Index], batch[re.Index+1:]...)
			continue
		}
		if errors.Is(err, ErrCommitUnknown) {
			for i, rec := range batch {
				if i < len(inserted) && inserted[i] {
					mayHaveLanded[rec.EntryID] = true
				}
			}
		}
		attempt++
		if attempt >= appendAttempts {
			if !r.q.durable() {
				r.settle(int64(len(batch)), int64(len(batch)), batch, nil)
				return true
			}
			if r.isClosed() {
				return false
			}
		}
		r.sleep(min(time.Duration(attempt)*100*time.Millisecond, maxRetryWait))
	}
	return true
}

// stamp is the clock reading Submit gives a record, never below a watermark already reported.
// A wall clock stepped back would otherwise end a new record before a time the reader was told is complete.
// It must be called with acct held.
func (r *Recorder) stamp() time.Time {
	t := r.clock()
	if t.Round(0).Before(r.reported) {
		return r.reported
	}
	return t
}

// clock reads now, or the system clock for a recorder built without one.
func (r *Recorder) clock() time.Time {
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

// track registers rec as not yet settled.
// It must be called with acct held.
func (r *Recorder) track(rec Record) {
	if r.unsettled == nil {
		r.unsettled = map[string][]time.Time{}
	}
	r.unsettled[rec.EntryID] = append(r.unsettled[rec.EntryID], rec.EndedAt)
	r.sawEnd(rec)
}

// sawEnd raises latestEnd to the end of rec.
// It must be called with acct held.
func (r *Recorder) sawEnd(rec Record) {
	// Round(0) drops the monotonic reading, so the comparison here and the loss bound are by wall-clock time.
	if end := rec.EndedAt.Round(0); end.After(r.latestEnd) {
		r.latestEnd = end
	}
}

// untrack forgets one registration of rec, or, for a record this process never registered, one of unknown age.
// It must be called with acct held.
func (r *Recorder) untrack(rec Record) {
	ends := r.unsettled[rec.EntryID]
	for i, e := range ends {
		if e.Equal(rec.EndedAt) {
			if len(ends) == 1 {
				delete(r.unsettled, rec.EntryID)
			} else {
				r.unsettled[rec.EntryID] = append(ends[:i:i], ends[i+1:]...)
			}
			return
		}
	}
	// Its end is first known here, in the same hold of the lock that counts it lost, so a loss row can cover it.
	r.sawEnd(rec)
	if r.unknownAge > 0 {
		r.unknownAge--
	}
}

// Watermark is a time before which every record this recorder was given has been written to the store or counted
// lost, and reports false when it cannot give one.
//
// It is the earlier of now and the oldest EndedAt still unsettled.
// A record Submit stamps after this call ends at or after the time returned, because the stamp and the registration
// happen under the lock this reads under, and the stamp never goes below a watermark already reported.
// So a reader that takes the watermark before reading the store to its end has every row that ended before it, apart
// from those counted lost, which the lost-records count reports.
// There is none while records of unknown age remain from a previous process, and none once Close has begun, because
// what is left then belongs to the next start.
// Requests still being served are not covered and need not be: their records are stamped when they end, after now.
func (r *Recorder) Watermark() (time.Time, bool) {
	r.acct.Lock()
	defer r.acct.Unlock()
	if r.closed || r.abandoned || r.unknownAge > 0 || r.floorUnknown {
		return time.Time{}, false
	}
	if r.lost > r.lossRecorded {
		// A lost record ended at or after the last watermark sent, and moving past it before its loss row is in the file
		// would vouch for a span that is missing a row.
		if r.reported.IsZero() {
			return time.Time{}, false
		}
		return r.reported, true
	}
	w := r.clock().Round(0)
	if w.Before(r.reported) {
		w = r.reported
	}
	for _, ends := range r.unsettled {
		for _, e := range ends {
			if e.Before(w) {
				w = e.Round(0)
			}
		}
	}
	if w.After(r.reported) {
		r.reported = w
	}
	return w, true
}
