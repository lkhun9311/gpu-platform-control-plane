package gateway

import (
	"context"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

func drainLedger(t *testing.T, onWritten func(usage.Record)) *UsageLedger {
	t.Helper()
	store, err := usage.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	l := &UsageLedger{Store: store, Recorder: usage.NewRecorder(store, 4, onWritten, nil)}
	t.Cleanup(func() { l.Recorder.Close(); _ = store.Close() })
	return l
}

func drainFor(l *UsageLedger, d time.Duration) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	return l.Drain(ctx)
}

// Exit waits for a request still in its handler, and reports it when it never finishes.
// Mutation that turns this red: never count a started trace as in flight, so Drain returns at once with nothing to report.
func TestUsageDrainWaitsForInflightRequests(t *testing.T) {
	l := drainLedger(t, nil)
	s := &Server{usage: l}
	ut, _ := s.startUsage(httptest.NewRecorder())
	go func() {
		time.Sleep(20 * time.Millisecond)
		ut.finish()
	}()
	if n := drainFor(l, 2*time.Second); n != 0 {
		t.Fatalf("Drain reported %d unfinished after the handler finished, want 0", n)
	}
}

// A request Drain gave up on is counted lost once: when its handler returns afterwards it submits nothing, so it is
// neither written nor counted lost a second time.
// Mutation that turns this red: let finish submit a trace Drain already counted.
func TestUsageDrainCountsAnAbandonedRequestOnce(t *testing.T) {
	var written int
	l := drainLedger(t, func(usage.Record) { written++ })
	s := &Server{usage: l}
	ut, _ := s.startUsage(httptest.NewRecorder())
	ut.tenant("t")
	ut.model("m")
	if n := drainFor(l, 20*time.Millisecond); n != 1 {
		t.Fatalf("Drain reported %d unfinished, want 1", n)
	}
	ut.finish()
	l.Recorder.Close()
	if written != 0 || l.Recorder.Lost() != 1 {
		t.Fatalf("written %d, lost %d; want the one request counted once, as lost", written, l.Recorder.Lost())
	}
}
