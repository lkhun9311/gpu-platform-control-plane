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

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const frame = "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n"

func readRows(t *testing.T, path string) []Row {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []Row
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r Row
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("row %q: %v", sc.Text(), err)
		}
		out = append(out, r)
	}
	return out
}

// Every way a response can end maps to one outcome, and only a clean [DONE] stream is completed.
// Mutation that turns this red: call a 200 completed without checking for [DONE] or an error frame.
func TestOutcomes(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch n.Add(1) % 5 {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, frame+"data: [DONE]\n\n")
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"inflight_limited","message":"x"}}`)
		case 3:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_unavailable","message":"x"}}`)
		case 4:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, frame+`data: {"error":{"code":"inflight_lease_lost","message":"cut"}}`+"\n\n")
		case 0:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, frame)
		}
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "rows.jsonl")
	args := []string{"-url", srv.URL, "-model", "m", "-rates", "50", "-step", "100ms", "-out", out}
	if rc := run(args, io.Discard, io.Discard); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	rows := readRows(t, out)
	if len(rows) != 5 {
		t.Fatalf("%d rows, want 5", len(rows))
	}
	got := map[string]string{}
	for _, r := range rows {
		got[r.Outcome] += r.Code + ";"
		if r.Outcome == outcomeCompleted && (r.TTFTMs < 0 || r.TTFBMs < 0 || !r.Done) {
			t.Errorf("a completed row lacks its stamps: %+v", r)
		}
	}
	want := map[string]string{
		outcomeCompleted: ";",
		outcomeLimited:   "inflight_limited;",
		outcome5xx:       "rate_limit_unavailable;",
		outcomeStreamCut: "inflight_lease_lost;;",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("outcome %s: codes %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

// A slow target must not slow the sender: every scheduled request is sent close to its instant.
// Mutation that turns this red: wait for each response before sending the next.
func TestOpenLoopDoesNotWaitForAnswers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frame+"data: [DONE]\n\n")
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "rows.jsonl")
	start := time.Now()
	args := []string{"-url", srv.URL, "-model", "m", "-rates", "100,200", "-step", "500ms", "-out", out}
	if rc := run(args, io.Discard, io.Discard); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	// Both limits leave room for a busy machine and are far below what waiting for an answer would cost.
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("took %s; a closed loop would take 150 x 300ms", el)
	}
	rows := readRows(t, out)
	if len(rows) != 150 {
		t.Fatalf("%d rows, want 150", len(rows))
	}
	for _, r := range rows {
		if r.LagMs > 200 {
			t.Errorf("row %d/%d sent %.1f ms late", r.Step, r.Seq, r.LagMs)
		}
		if r.Outcome != outcomeCompleted {
			t.Errorf("row %d/%d: %s", r.Step, r.Seq, r.Outcome)
		}
	}
	var meta Meta
	b, err := os.ReadFile(filepath.Join(filepath.Dir(out), "rows.meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &meta); err != nil ||
		meta.StepsRun != 2 || meta.RowsWritten != 150 || meta.RowsExpected != 150 {
		t.Fatalf("meta %+v, err %v", meta, err)
	}
}

// The collapse rule stops the ramp after a step that mostly failed, and says so in the metadata.
func TestCollapseStopsTheRamp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "rows.jsonl")
	if rc := run([]string{"-url", srv.URL, "-model", "m", "-rates", "20,40,80", "-step", "200ms",
		"-stop-below-completed", "0.5", "-out", out}, io.Discard, io.Discard); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	var meta Meta
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(out), "rows.meta.json"))
	_ = json.Unmarshal(b, &meta)
	if meta.StepsRun != 1 || meta.StoppedWhy == "" || len(readRows(t, out)) != 4 {
		t.Fatalf("meta %+v", meta)
	}
}

// The runner stamps drill events with -now, so it must print this clock in the rows' unit and nothing else.
func TestNowPrintsTheWallClockInMilliseconds(t *testing.T) {
	var out, errOut bytes.Buffer
	before := unixMs(time.Now())
	if rc := run([]string{"-now"}, &out, &errOut); rc != 0 {
		t.Fatalf("-now exited %d: %s", rc, errOut.String())
	}
	after := unixMs(time.Now())
	got, err := strconv.ParseFloat(strings.TrimSpace(out.String()), 64)
	if err != nil {
		t.Fatalf("-now printed %q, not one number: %v", out.String(), err)
	}
	if got < before || got > after {
		t.Fatalf("-now printed %.3f, outside [%.3f, %.3f]", got, before, after)
	}
}

// sseServer answers every request with one content frame after delay and then [DONE], or a 503 while failing says so.
func sseServer(delay time.Duration, failing func() bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failing != nil && failing() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		time.Sleep(delay)
		_, _ = io.WriteString(w, frame+"data: [DONE]\n\n")
	}))
}

func rampMeta(t *testing.T, srvURL string, extra ...string) Meta {
	t.Helper()
	out := filepath.Join(t.TempDir(), "rows.jsonl")
	args := append([]string{"-url", srvURL, "-model", "m", "-rates", "40,80,120", "-step", "400ms", "-out", out}, extra...)
	if rc := run(args, io.Discard, io.Discard); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	var meta Meta
	b, err := os.ReadFile(filepath.Join(filepath.Dir(out), "rows.meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	if len(readRows(t, out)) != meta.RowsWritten || meta.RowsWritten != meta.RowsExpected {
		t.Fatalf("rows %d, meta %+v", len(readRows(t, out)), meta)
	}
	return meta
}

// The SLO stop rules end the ramp after the first step that breaks one, and only then.
// Mutations that turn this red: compare the TTFT or the error rate the wrong way, or never stop on them.
func TestSLOStopsTheRamp(t *testing.T) {
	// Far above what a busy host adds, so that only the target's own delay stops the ramp.
	slo := []string{"-stop-error-rate", "0.001", "-stop-ttft-p99-ms", "1000", "-stop-lag-p99-ms", "1000"}
	healthy := sseServer(0, nil)
	defer healthy.Close()
	if m := rampMeta(t, healthy.URL, slo...); m.StepsRun != 3 || m.StoppedWhy != "" {
		t.Fatalf("a healthy target stopped: %+v", m)
	}
	slow := sseServer(1500*time.Millisecond, nil)
	defer slow.Close()
	if m := rampMeta(t, slow.URL, slo...); m.StepsRun != 1 || !strings.Contains(m.StoppedWhy, "TTFT p99") {
		t.Fatalf("a slow first frame did not stop the ramp: %+v", m)
	}
	failing := sseServer(0, func() bool { return true })
	defer failing.Close()
	if m := rampMeta(t, failing.URL, slo...); m.StepsRun != 1 || !strings.Contains(m.StoppedWhy, "error rate") {
		t.Fatalf("errors did not stop the ramp: %+v", m)
	}
}

// Errors inside a step's warm-up are not what stops it, as the scorer does not score them.
// Mutation that turns this red: tally every row of the step.
func TestSLOStopIgnoresTheWarmup(t *testing.T) {
	start := time.Now()
	early := sseServer(0, func() bool { return time.Since(start) < 150*time.Millisecond })
	defer early.Close()
	if m := rampMeta(t, early.URL, "-stop-error-rate", "0.001", "-warmup", "250ms"); m.StepsRun != 3 {
		t.Fatalf("errors inside the warm-up stopped the ramp: %+v", m)
	}
	start = time.Now()
	if m := rampMeta(t, early.URL, "-stop-error-rate", "0.001"); m.StepsRun != 1 {
		t.Fatalf("without a warm-up the same errors did not stop it: %+v", m)
	}
}

// failSecondWrite is a connection whose second write fails before any byte leaves, the case in which Go's transport
// may resend a request on a new connection.
type failSecondWrite struct {
	net.Conn
	writes *atomic.Int32
}

func (c failSecondWrite) Write(b []byte) (int, error) {
	if c.writes.Add(1) == 2 {
		return 0, errors.New("write refused before any byte")
	}
	return c.Conn.Write(b)
}

// A request whose write to a reused connection fails is a failed request, never a silent resend on a new one.
// Mutation that turns this red: leave the request's GetBody in place.
func TestTheTransportNeverReplaysARequest(t *testing.T) {
	srv := sseServer(0, nil)
	defer srv.Close()
	var dials, writes atomic.Int32
	d := &net.Dialer{}
	client := newClient(4, false, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return failSecondWrite{Conn: c, writes: &writes}, nil
	})
	body := []byte(`{"model":"m","stream":true}`)
	first := send(context.Background(), client, srv.URL, "", body, 5*time.Second, false)
	if first.Outcome != outcomeCompleted || first.Attempts != 1 {
		t.Fatalf("first request %+v", first.Row)
	}
	second := send(context.Background(), client, srv.URL, "", body, 5*time.Second, false)
	if second.Outcome != outcomeTransport || second.ErrPhase != "request" || dials.Load() != 1 || second.Attempts != 1 {
		t.Fatalf("second request %+v after %d dial(s); a replay would complete it on a second connection",
			second.Row, dials.Load())
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// A dial that times out is a timeout in the dial phase, whichever deadline was nearer.
// Mutation that turns this red: classify without the net.Error timeout contract.
func TestADialTimeoutIsATimeout(t *testing.T) {
	client := newClient(4, false, func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: timeoutErr{}}
	})
	r := send(context.Background(), client, "http://192.0.2.1:9/v1", "", []byte(`{}`), 30*time.Second, false)
	if r.Outcome != outcomeTimeout || r.ErrPhase != "dial" {
		t.Fatalf("a dial i/o timeout was classified %q in phase %q", r.Outcome, r.ErrPhase)
	}
}

// Any error frame fails the request, whatever its message, and so does a malformed frame or a stream with no content.
// So does a [DONE] that is not a whole, closed, final event.
// Mutations that turn this red: decide success from the error's message text, or count [DONE] on its line alone.
func TestTheStreamOracleRefusesEveryBrokenShape(t *testing.T) {
	const content = `data: {"choices":[{"delta":{"content":"x"}}]}` + "\n\n"
	const done = "data: [DONE]\n\n"
	for name, body := range map[string]string{
		"error with no message":  content + `data: {"error":{"code":"boom"}}` + "\n\n" + done,
		"error with empty text":  content + `data: {"error":{"message":""}}` + "\n\n" + done,
		"malformed frame":        content + "data: {not json\n\n" + done,
		"done with no content":   done,
		"content without [DONE]": content,
		"[DONE] never closed":    content + "data: [DONE]\n",
		"[DONE] cut mid-line":    content + "data: [DONE]",
		"content after [DONE]":   content + done + content,
	} {
		st, err := readStream(strings.NewReader(body), func() {})
		if err != nil || st.complete() {
			t.Errorf("%s: read as complete (%+v, %v)", name, st, err)
		}
	}
	st, err := readStream(strings.NewReader(frame+frame+"data: [DONE]\n\n"), func() {})
	if err != nil || !st.complete() || st.frames != 2 {
		t.Errorf("a clean stream was not complete: %+v, %v", st, err)
	}
}

// With -fresh-conns every request dials its own connection, so a Service can spread them over every replica.
// Mutation that turns this red: ignore the flag and keep connections alive.
func TestFreshConnsDialsPerRequest(t *testing.T) {
	srv := sseServer(0, nil)
	defer srv.Close()
	var dials atomic.Int32
	d := &net.Dialer{}
	client := newClient(4, true, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return d.DialContext(ctx, network, addr)
	})
	body := []byte(`{"model":"m","stream":true}`)
	for range 3 {
		r := send(context.Background(), client, srv.URL, "", body, 5*time.Second, false)
		if r.Outcome != outcomeCompleted || r.Reused {
			t.Fatalf("request %+v", r.Row)
		}
	}
	if dials.Load() != 3 {
		t.Fatalf("%d dials for 3 requests", dials.Load())
	}
}

// A probe reads a plain 200 as completed and, like a chat request, is never resent after a reused connection fails.
// Mutation that turns this red: send the probe without a body, which Go's transport may resend on a new connection.
func TestAProbeCompletesOnAPlain200AndIsNeverReplayed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	var dials, writes atomic.Int32
	d := &net.Dialer{}
	client := newClient(4, false, func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return failSecondWrite{Conn: c, writes: &writes}, nil
	})
	body := []byte(`{"model":"probe"}`)
	first := send(context.Background(), client, srv.URL, "", body, 5*time.Second, true)
	if first.Outcome != outcomeCompleted || first.Status != http.StatusOK {
		t.Fatalf("a plain 200 was classified %+v", first.Row)
	}
	second := send(context.Background(), client, srv.URL, "", body, 5*time.Second, true)
	if second.Outcome != outcomeTransport || dials.Load() != 1 || second.Attempts != 1 {
		t.Fatalf("second probe %+v after %d dial(s); a replay would complete it on a second connection",
			second.Row, dials.Load())
	}
}

// ignore_eos reaches the request body only when asked, so runs made without the flag send the body they always sent.
// Mutation that turns this red: set ignore_eos whatever the flag says.
func TestIgnoreEOSIsSentOnlyWhenAsked(t *testing.T) {
	for _, want := range []bool{false, true} {
		var mu sync.Mutex
		var bodies []map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			mu.Lock()
			bodies = append(bodies, b)
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		args := []string{"-url", srv.URL, "-model", "m", "-rates", "20", "-step", "100ms",
			"-out", filepath.Join(t.TempDir(), "r.jsonl")}
		if want {
			args = append(args, "-ignore-eos")
		}
		if rc := run(args, io.Discard, io.Discard); rc != 0 {
			t.Fatalf("exit %d", rc)
		}
		srv.Close()
		mu.Lock()
		if len(bodies) == 0 {
			t.Fatal("no request reached the server")
		}
		for _, b := range bodies {
			if got, ok := b["ignore_eos"]; ok != want || (want && got != true) {
				t.Fatalf("with -ignore-eos %v the body carried ignore_eos %v (present %v)", want, got, ok)
			}
		}
		mu.Unlock()
	}
}
