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
	"sync"
	"sync/atomic"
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
type Recorder struct {
	store   *Store
	ch      chan Record
	wg      sync.WaitGroup
	closing sync.Once
	mu      sync.RWMutex
	closed  bool
	lost    atomic.Int64
	// writing is the size of the batch the writer holds and has not confirmed, which a bounded close must count too.
	writing atomic.Int64
	// onWritten sees every record the store accepted as new, so the metrics count exactly what the ledger holds.
	onWritten func(Record)
	// onError sees each failed write, so the operator hears of it.
	onError func(error)
	// append is the store's Append, replaceable in tests.
	append func([]Record) (int, error)
}

// NewRecorder starts the writer; buffer is how many records may wait for it.
func NewRecorder(store *Store, buffer int, onWritten func(Record), onError func(error)) *Recorder {
	r := &Recorder{store: store, ch: make(chan Record, buffer), onWritten: onWritten, onError: onError, append: store.Append}
	r.wg.Add(1)
	go r.run()
	return r
}

// Submit queues a record and reports whether it was taken.
//
// A full queue drops the record and counts it lost rather than holding the request.
// The ledger then reports fewer tokens than were served, and Lost is published beside every total so that shortfall
// is visible rather than silent.
func (r *Recorder) Submit(rec Record) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		r.lost.Add(1)
		return false
	}
	select {
	case r.ch <- rec:
		return true
	default:
		r.lost.Add(1)
		return false
	}
}

// Lost is how many records this process failed to write.
func (r *Recorder) Lost() int64 { return r.lost.Load() }

// AddLost counts records lost before they reached the recorder, such as requests still running at shutdown.
func (r *Recorder) AddLost(n int64) { r.lost.Add(n) }

// Close stops taking records and returns once every queued one has been written or counted lost.
func (r *Recorder) Close() {
	r.closing.Do(func() {
		r.mu.Lock()
		r.closed = true
		close(r.ch)
		r.mu.Unlock()
	})
	r.wg.Wait()
}

// CloseWithin is Close bounded by d, and reports false when the writer had not finished by then.
// The Pod is killed soon after shutdown, so a writer stuck on a locked database must not hold the exit past it.
// The records still queued, and the batch being written that has not been confirmed, are counted lost before it
// returns, so the exit can say how many may be missing.
func (r *Recorder) CloseWithin(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		r.Close()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		r.lost.Add(int64(len(r.ch)) + r.writing.Load())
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
		r.writing.Store(int64(len(batch)))
		r.write(batch)
		r.writing.Store(0)
	}
}

// write appends one batch, retrying a failure; the store skips an entry already present, so a retry after a commit
// that did land adds nothing.
func (r *Recorder) write(batch []Record) {
	var err error
	for attempt := range appendAttempts {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
		}
		if _, err = r.append(batch); err == nil {
			if r.onWritten != nil {
				for _, rec := range batch {
					r.onWritten(rec)
				}
			}
			return
		}
		if r.onError != nil {
			r.onError(err)
		}
	}
	r.lost.Add(int64(len(batch)))
}
