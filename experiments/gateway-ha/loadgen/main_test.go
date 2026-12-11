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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
	if rc := run([]string{"-url", srv.URL, "-model", "m", "-rates", "50", "-step", "100ms", "-out", out}, io.Discard, io.Discard); rc != 0 {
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
	if rc := run([]string{"-url", srv.URL, "-model", "m", "-rates", "100,200", "-step", "500ms", "-out", out}, io.Discard, io.Discard); rc != 0 {
		t.Fatalf("exit %d", rc)
	}
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("took %s; a closed loop would take 150 x 300ms", el)
	}
	rows := readRows(t, out)
	if len(rows) != 150 {
		t.Fatalf("%d rows, want 150", len(rows))
	}
	for _, r := range rows {
		if r.LagMs > 50 {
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
	if err := json.Unmarshal(b, &meta); err != nil || meta.StepsRun != 2 || meta.RowsWritten != 150 || meta.RowsExpected != 150 {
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
	slo := []string{"-stop-error-rate", "0.001", "-stop-ttft-p99-ms", "30", "-stop-lag-p99-ms", "20"}
	healthy := sseServer(0, nil)
	defer healthy.Close()
	if m := rampMeta(t, healthy.URL, slo...); m.StepsRun != 3 || m.StoppedWhy != "" {
		t.Fatalf("a healthy target stopped: %+v", m)
	}
	slow := sseServer(60*time.Millisecond, nil)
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
