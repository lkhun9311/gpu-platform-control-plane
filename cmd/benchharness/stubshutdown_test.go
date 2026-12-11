package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A stream in flight when the stub is signalled finishes, and the stub stops accepting afterwards.
// The model-release rehearsal saw the stub's process end on SIGTERM with its open responses cut.
// Mutation that turns this red: make serveUntilSignalled call srv.Close instead of srv.Shutdown.
func TestStubFinishesAnOpenStreamWhenSignalled(t *testing.T) {
	var p stubProfile
	if err := p.applyModelPath("stub://profile?tokens=3&ttft-ms=400&itl-ms=0"); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: stubMux(p, newStubStats()), ReadHeaderTimeout: 5 * time.Second}
	ctx, signal := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntilSignalled(ctx, srv, ln, 5*time.Second) }()

	type result struct {
		status int
		body   string
		err    error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := http.Post("http://"+ln.Addr().String()+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"messages":[{"content":"hi"}],"stream":true}`))
		if err != nil {
			got <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		got <- result{status: resp.StatusCode, body: string(b), err: err}
	}()
	// The signal lands inside the 400 ms before the first token, so the response is open but nothing is written yet.
	time.Sleep(150 * time.Millisecond)
	signal()

	r := <-got
	if r.err != nil || r.status != http.StatusOK || !strings.Contains(r.body, "[DONE]") {
		t.Fatalf("the open stream did not finish: status %d, err %v, body %q", r.status, r.err, r.body)
	}
	if err := <-done; err != nil {
		t.Fatalf("shutdown returned %v", err)
	}
	if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = c.Close()
		t.Fatal("the stub still accepted a connection after it shut down")
	}
}

// A response that never ends does not hold the stub past its grace, so the kubelet's kill is never what stops it.
func TestStubShutdownIsBoundedByItsGrace(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	entered := make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
	}), ReadHeaderTimeout: 5 * time.Second}
	ctx, signal := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serveUntilSignalled(ctx, srv, ln, 200*time.Millisecond) }()
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered
	signal()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown returned %v, want the grace's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown outlived its grace")
	}
}
