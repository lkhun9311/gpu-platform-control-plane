package gateway

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// Exit waits for a request still in its handler, and reports it when it never finishes.
// Mutation that turns this red: never count a started trace as in flight, so Drain returns at once with nothing to report.
func TestUsageDrainWaitsForInflightRequests(t *testing.T) {
	store, err := usage.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	l := &UsageLedger{Store: store, Recorder: usage.NewRecorder(store, 4, nil, nil)}
	defer l.Recorder.Close()
	s := &Server{usage: l}
	ut, _ := s.startUsage(httptest.NewRecorder())
	if n := l.Drain(50 * time.Millisecond); n != 1 {
		t.Fatalf("Drain reported %d unfinished, want 1", n)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		ut.finish()
	}()
	if n := l.Drain(2 * time.Second); n != 0 {
		t.Fatalf("Drain reported %d unfinished after the handler finished, want 0", n)
	}
}
