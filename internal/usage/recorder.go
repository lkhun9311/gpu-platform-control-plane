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

// appendAttempts is how many times a failed batch is written before its records are counted lost.
const appendAttempts = 3

// Recorder appends records to the store from one goroutine of its own.
//
// The request handler only hands a record over.
// Writing it in the handler would put a disk sync between the engine's last token and the end of the client's
// response, since a deferred write runs before net/http finishes the stream.
// The price of that is that a record still queued when the process dies is lost, and Lost says how many were.
// This is best-effort usage telemetry, not a billing record, and the queue is not durable on purpose.
type Recorder struct {
	ch      chan Record
	wg      sync.WaitGroup
	closing sync.Once
	// mu orders Submit against the close of ch.
	mu     sync.RWMutex
	closed bool
	// acct guards the accounting below, so each record is settled exactly once: written, skipped as already present,
	// or lost.
	acct sync.Mutex
	// pending is how many records Submit took that are not settled yet.
	pending int64
	lost    int64
	// abandoned is set when a bounded close gave up on the writer and counted every pending record lost.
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
}

// NewRecorder starts the writer; buffer is how many records may wait for it.
func NewRecorder(store *Store, buffer int, onWritten func(Record), onError func(error)) *Recorder {
	r := newRecorder(store.Append, buffer, onWritten, onError)
	r.start()
	return r
}

func newRecorder(appendFn func([]Record) ([]bool, error), buffer int, onWritten func(Record), onError func(error)) *Recorder {
	return &Recorder{ch: make(chan Record, buffer), onWritten: onWritten, onError: onError, append: appendFn,
		sleep: time.Sleep}
}

func (r *Recorder) start() {
	r.wg.Add(1)
	go r.run()
}

// Submit queues a record and reports whether it was taken.
//
// A full queue drops the record and counts it lost rather than holding the request.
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
	r.pending++
	r.acct.Unlock()
	select {
	case r.ch <- rec:
		return true
	default:
		r.settle(1, 1, nil)
		return false
	}
}

// settle accounts for n pending records, of which lost were lost and written were inserted.
// The rest were already in the ledger, which a retry after an ambiguous commit or a resubmission can leave.
// After a bounded close gave up, every pending record has been counted lost already, so nothing more is counted.
func (r *Recorder) settle(n, lost int64, written []Record) {
	r.acct.Lock()
	defer r.acct.Unlock()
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

// Close stops taking records and returns once every queued one has been written or counted lost.
func (r *Recorder) Close() {
	r.closing.Do(func() {
		r.mu.Lock()
		r.acct.Lock()
		r.closed = true
		r.acct.Unlock()
		close(r.ch)
		r.mu.Unlock()
	})
	r.wg.Wait()
}

// CloseContext is Close bounded by ctx, and reports false when the writer had not finished by then.
// The Pod is killed soon after shutdown, so a writer stuck on a locked database must not hold the exit past it.
// The records not yet settled, queued or in the batch being written, are counted lost once, before it returns.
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
		r.lost += r.pending
		r.pending = 0
		return false
	}
}

func (r *Recorder) run() {
	defer r.wg.Done()
	for rec := range r.ch {
		batch := []Record{rec}
	drain:
		for len(batch) < maxBatch {
			select {
			case more, ok := <-r.ch:
				if !ok {
					break drain
				}
				batch = append(batch, more)
			default:
				break drain
			}
		}
		r.write(batch)
	}
}

// write appends one batch, retrying a failure, and settles every record in it exactly once.
//
// A record the store refuses for its own content is taken out and counted lost, and the rest is written again at once.
// Retrying it would roll the whole batch back every time, and the good records with it.
// After a commit whose outcome is unknown, a record that attempt inserted and the retry finds present is the
// attempt's own, so it is counted written; a record no attempt inserted was there before, and is not counted again.
func (r *Recorder) write(batch []Record) {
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
			r.settle(int64(len(batch)), 0, written)
			return
		}
		if r.onError != nil {
			r.onError(err)
		}
		if re, ok := errors.AsType[*RecordError](err); ok && re.Permanent && re.Index < len(batch) {
			r.settle(1, 1, nil)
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
			r.settle(int64(len(batch)), int64(len(batch)), nil)
			return
		}
		r.sleep(time.Duration(attempt) * 100 * time.Millisecond)
	}
}
