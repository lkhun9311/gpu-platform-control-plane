package gateway

import (
	"net/http"
	"sync"
	"time"
)

// clientWriteCut bounds the write to the client once the gateway has decided to end a response.
//
// The API server has no write timeout, because one would cut every generation longer than it.
// So a write to a client that keeps its connection open and does not read waits for as long as the client likes.
// Cancelling the attempt does not end that wait, because the handler is in the write and not in the upstream read.
// The request's reservations, its in-flight slot and its usage record are released only when the handler returns.
// This sets a write deadline at the moment the response is ended, so the handler returns then too.
//
// A stream that is being read is never touched by it.
// Nothing here runs until the idle bound has expired or the in-flight lease was lost, and a client that reads, however
// slowly, keeps completing writes and so keeps the idle bound from expiring.
type clientWriteCut struct {
	mu sync.Mutex
	rc *http.ResponseController
	// writing counts writes and flushes to the client that have started and not returned.
	writing int
	// applied records that a deadline was set, and stopped that the proxy stage is over.
	applied, stopped bool
}

func newClientWriteCut(w http.ResponseWriter) *clientWriteCut {
	return &clientWriteCut{rc: http.NewResponseController(w)}
}

// enter and leave bracket one write or flush to the client.
// A nil cut is one no response uses, as in a test that builds the tail writer alone.
func (c *clientWriteCut) enter() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.writing++
	c.mu.Unlock()
}

func (c *clientWriteCut) leave() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.writing--
	c.mu.Unlock()
}

// cut ends a write that is in progress and bounds any that follows.
//
// A write in progress is ended at once, because the response is over and its client has not taken the bytes.
// With none in progress the deadline is the closing error event's own, so that event can still be sent.
// HTTP/2 resets the stream as soon as a deadline in the past is set, so an immediate deadline there would take the
// closing event from a client that is reading.
// The later deadline still bounds a write that starts after this call with bytes the proxy had already read.
//
// A writer without deadlines, such as a test recorder, is left as it is.
// After stop it does nothing, because the connection may by then be serving another request.
func (c *clientWriteCut) cut() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	at := time.Now()
	if c.writing == 0 {
		at = at.Add(errorEventWriteTimeout)
	}
	if c.rc.SetWriteDeadline(at) == nil {
		c.applied = true
	}
}

// stop ends the watch for good; a cut that fires later changes nothing.
func (c *clientWriteCut) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
}

// settle stops the watch once the proxy stage has returned, and takes the deadline back from a response that ran to
// its end.
// Such a response is not aborted, so its connection is kept for the client's next request, and a deadline left on it
// would fail that request's answer.
// A response that was cut keeps the deadline, and its connection or stream is closed by the abort.
func (c *clientWriteCut) settle(cause string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped = true
	if c.applied && cause == "" {
		_ = c.rc.SetWriteDeadline(time.Time{})
		c.applied = false
	}
}
