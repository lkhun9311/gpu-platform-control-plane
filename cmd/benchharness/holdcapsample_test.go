package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// fixedReaders answers every read at once, as an in-cluster read on a healthy API server does.
func fixedReaders() sampleReaders {
	return sampleReaders{
		Engine:  func(context.Context) (string, string, error) { return "engine-uid", "0", nil },
		Gateway: func(context.Context) (string, string, error) { return "gateway-uid", "1", nil },
		Status:  func(context.Context) (string, string, string, error) { return "HoldCap", "3", "3", nil },
		Modes:   func(context.Context) (string, string, error) { return "hold-cap", "off", nil },
	}
}

// The scorers read the line the shell sampler wrote, so the keys, their order and the values as strings stay the same.
func TestHoldcapSampleLineIsTheShellSamplersFormat(t *testing.T) {
	s, timings := sampleTick(context.Background(), fixedReaders(), 1797081213800114579, time.Second)
	want := `{"t": 1797081213800114579, "statusMode": "HoldCap", "statusObservedGeneration": "3", "generation": "3", ` +
		`"backendMode": "hold-cap", "processMode": "off", "engineUID": "engine-uid", "engineRestarts": "0", ` +
		`"gatewayUID": "gateway-uid", "gatewayRestarts": "1"}`
	if got := s.line(); got != want {
		t.Fatalf("sample line\n got %s\nwant %s", got, want)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(s.line()), &parsed); err != nil {
		t.Fatalf("the line is not JSON: %v", err)
	}
	if len(timings) != 4 {
		t.Fatalf("a tick records %d reads, want 4", len(timings))
	}
	labels := map[string]bool{}
	for _, r := range timings {
		labels[r.label] = true
		if r.rc != 0 {
			t.Errorf("read %s recorded exit %d on success", r.label, r.rc)
		}
	}
	for _, l := range []string{"engine-pod", "gateway-pod", "admission-status", "gateway-modes"} {
		if !labels[l] {
			t.Errorf("no timing row for %s", l)
		}
	}
}

// A failed read is written as the unreadable value the shell sampler wrote, and its row carries exit 1.
func TestHoldcapSampleFailedReadIsUnreadableNotDropped(t *testing.T) {
	r := fixedReaders()
	r.Modes = func(context.Context) (string, string, error) { return "", "", errors.New("connection refused") }
	r.Status = func(context.Context) (string, string, string, error) { return "", "", "", errors.New("timeout") }
	s, timings := sampleTick(context.Background(), r, 1, time.Second)
	if s.BackendMode != "-" || s.ProcessMode != "-" || s.StatusMode != "-" || s.Generation != "-" {
		t.Fatalf("failed reads were not written as '-': %+v", s)
	}
	if s.EngineUID != "engine-uid" {
		t.Fatalf("a failed read changed another read's value: %+v", s)
	}
	failed := 0
	for _, x := range timings {
		if x.rc != 0 {
			failed++
		}
	}
	if failed != 2 {
		t.Fatalf("%d reads recorded as failed, want 2: %+v", failed, timings)
	}
}

// A read that ignores its context still cannot hold the tick past its bound.
func TestHoldcapSampleHungReadIsBounded(t *testing.T) {
	r := fixedReaders()
	r.Engine = func(context.Context) (string, string, error) {
		time.Sleep(5 * time.Second)
		return "late", "0", nil
	}
	start := time.Now()
	s, _ := sampleTick(context.Background(), r, 1, 200*time.Millisecond)
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("a hung read held the tick for %s against a 200 ms bound", el)
	}
	if s.EngineUID != "-" {
		t.Fatalf("a read past its bound was recorded as %q, not unreadable", s.EngineUID)
	}
}

func pod(name string, phase corev1.PodPhase, deleting bool, restarts int32) corev1.Pod {
	p := corev1.Pod{}
	p.Name, p.UID = name, types.UID("uid-"+name)
	p.Status.Phase = phase
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{RestartCount: restarts}}
	if deleting {
		now := metav1.Now()
		p.DeletionTimestamp = &now
	}
	return p
}

// live_one's rule: exactly one Pod that is neither being deleted nor finished, else the read fails.
func TestHoldcapLiveOne(t *testing.T) {
	uid, restarts, err := liveOne([]corev1.Pod{
		pod("old", corev1.PodRunning, true, 0), pod("done", corev1.PodSucceeded, false, 0), pod("new", corev1.PodRunning, false, 2),
	})
	if err != nil || uid != "uid-new" || restarts != "2" {
		t.Fatalf("liveOne = %q %q %v, want the one live Pod", uid, restarts, err)
	}
	if _, _, err := liveOne([]corev1.Pod{pod("a", corev1.PodRunning, false, 0), pod("b", corev1.PodPending, false, 0)}); err == nil {
		t.Fatal("two live Pods were read as one")
	}
	if _, _, err := liveOne(nil); err == nil {
		t.Fatal("no Pod was read as one")
	}
}

// The gateway's two mode series, read for the study's own deployment only.
func TestHoldcapGatewayModes(t *testing.T) {
	body := strings.Join([]string{
		`# HELP gpuaas_gateway_backend_admission_mode x`,
		`gpuaas_gateway_backend_admission_mode{mode="gateway",name="other",namespace="serve-a"} 1`,
		`gpuaas_gateway_backend_admission_mode{mode="hold-cap",name="qwen25-3b-holdcap",namespace="serve-a"} 1`,
		`gpuaas_gateway_backend_admission_mode{mode="gateway",name="qwen25-3b-holdcap",namespace="serve-a"} 0`,
		`gpuaas_gateway_admission_mode_active{mode="off"} 1`,
		`gpuaas_gateway_admission_mode_active{mode="on"} 0`,
	}, "\n")
	b, p := parseGatewayModes(body, "serve-a", "qwen25-3b-holdcap")
	if b != "hold-cap" || p != "off" {
		t.Fatalf("modes = %q %q, want hold-cap off", b, p)
	}
	if b, p := parseGatewayModes("", "serve-a", "x"); b != "-" || p != "-" {
		t.Fatalf("an empty page gave %q %q", b, p)
	}
}

// A page that lacks either series is a failed read, so the caller retries it instead of voiding a paid cell.
func TestHoldcapGatewayModesRefusesHalfAPage(t *testing.T) {
	const backend = `gpuaas_gateway_backend_admission_mode{mode="hold-cap",name="d",namespace="serve-a"} 1`
	const process = `gpuaas_gateway_admission_mode_active{mode="off"} 1`
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"both":         {backend + "\n" + process, true},
		"process only": {process, false},
		"backend only": {backend, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, tc.body) }))
		b, p, err := gatewayModes(context.Background(), srv.Client(), srv.URL, "serve-a", "d")
		srv.Close()
		if (err == nil) != tc.ok {
			t.Errorf("%s: modes %q %q, err %v, want ok %v", name, b, p, err, tc.ok)
		}
	}
}

// fakeClock moves only when the loop sleeps, so cadence is checked without waiting.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time        { return c.t }
func (c *fakeClock) sleep(d time.Duration) { c.t = c.t.Add(d) }

// The loop ticks every interval from each tick's start, takes one more tick after the replay ends, and stops.
func TestHoldcapSamplerLoopStopsAfterOneFinalTick(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	ticks := 0
	stopAfter := 3
	var out, reads strings.Builder
	n, err := runHoldcapSampler(context.Background(), fixedReaders(), samplerLoop{
		interval: 5 * time.Second, bound: time.Second, until: time.Unix(5000, 0),
		stopped: func() bool { return ticks >= stopAfter },
		now:     clk.now, sleep: clk.sleep,
		onTick: func() { ticks++ },
	}, &out, &reads)
	if err != nil {
		t.Fatal(err)
	}
	if n != stopAfter+1 {
		t.Fatalf("%d samples, want %d: the replay's end must still be followed by one sample", n, stopAfter+1)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	var prev int64
	for i, l := range lines {
		var s struct{ T int64 }
		if err := json.Unmarshal([]byte(l), &s); err != nil {
			t.Fatal(err)
		}
		if i > 0 && s.T-prev != int64(5*time.Second) {
			t.Fatalf("interval %d ns between samples %d and %d, want 5 s", s.T-prev, i-1, i)
		}
		prev = s.T
	}
	if got := strings.Count(reads.String(), "\n"); got != 4*n {
		t.Fatalf("%d timing rows for %d ticks", got, n)
	}
}

// Without the replay's end, the loop still stops at its own deadline, so nothing is left running in the collector.
func TestHoldcapSamplerLoopStopsAtItsDeadline(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	var out, reads strings.Builder
	n, err := runHoldcapSampler(context.Background(), fixedReaders(), samplerLoop{
		interval: 5 * time.Second, bound: time.Second, until: time.Unix(1020, 0),
		stopped: func() bool { return false }, now: clk.now, sleep: clk.sleep,
	}, &out, &reads)
	if err != nil {
		t.Fatal(err)
	}
	if n < 4 || n > 6 {
		t.Fatalf("%d samples in a 20 s window at 5 s", n)
	}
}

// A slow tick is not added to the interval: a tick that takes 2 s is followed by the next 5 s after it began.
// In sequence the shell sampler's reads plus a flat sleep put one interval at 15.2 s on 2026-12-08.
func TestHoldcapSamplerSlowTickKeepsTheInterval(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	ticks := 0
	var out, reads strings.Builder
	_, err := runHoldcapSampler(context.Background(), fixedReaders(), samplerLoop{
		interval: 5 * time.Second, bound: time.Second, until: time.Unix(5000, 0),
		stopped: func() bool { return ticks >= 3 }, now: clk.now, sleep: clk.sleep,
		onTick: func() { ticks++; clk.sleep(2 * time.Second) },
	}, &out, &reads)
	if err != nil {
		t.Fatal(err)
	}
	var prev int64
	for i, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var s struct{ T int64 }
		if err := json.Unmarshal([]byte(l), &s); err != nil {
			t.Fatal(err)
		}
		if i > 0 && s.T-prev != int64(5*time.Second) {
			t.Fatalf("interval %s after a 2 s tick, want 5 s", time.Duration(s.T-prev))
		}
		prev = s.T
	}
}

// A transient API error inside the read's bound is retried, not written as an unreadable sample that voids the cell
// (the 2026-12-13 cold review, P2-5: Pod-list and status reads made a single call).
func TestHoldcapSampleTransientReadErrorIsRetriedWithinItsBound(t *testing.T) {
	r := fixedReaders()
	calls := map[string]int{}
	var mu sync.Mutex
	flaky := func(label string) func() error {
		return func() error {
			mu.Lock()
			defer mu.Unlock()
			calls[label]++
			if calls[label] <= 2 {
				return errors.New("the server is currently unable to handle the request")
			}
			return nil
		}
	}
	engine, gateway, status := flaky("engine"), flaky("gateway"), flaky("status")
	r.Engine = func(context.Context) (string, string, error) { return "engine-uid", "0", engine() }
	r.Gateway = func(context.Context) (string, string, error) { return "gateway-uid", "1", gateway() }
	r.Status = func(context.Context) (string, string, string, error) { return "HoldCap", "3", "3", status() }
	s, timings := sampleTick(context.Background(), r, 1, 4*time.Second)
	if s.EngineUID != "engine-uid" || s.GatewayUID != "gateway-uid" || s.StatusMode != "HoldCap" {
		t.Fatalf("a read that failed twice and then answered within its bound was recorded unreadable: %+v", s)
	}
	for _, x := range timings {
		if x.rc != 0 {
			t.Errorf("read %s recorded exit %d although it answered within its bound", x.label, x.rc)
		}
	}
}

// The readiness check names every read the sampler cannot make, before a replay is bought on top of it.
func TestHoldcapSamplerReadinessNamesTheUnreadableReads(t *testing.T) {
	if err := samplerReady(context.Background(), fixedReaders(), time.Second); err != nil {
		t.Fatalf("readers that all answer failed the readiness check: %v", err)
	}
	r := fixedReaders()
	r.Gateway = func(context.Context) (string, string, error) {
		return "", "", errors.New(`pods is forbidden: User cannot list resource "pods"`)
	}
	err := samplerReady(context.Background(), r, 600*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "gateway-pod") || strings.Contains(err.Error(), "engine-pod") {
		t.Fatalf("readiness with an unreadable gateway gave %v, want an error naming gateway-pod alone", err)
	}
}

// The kind rehearsal makes every n-th call of each read fail, so the in-cluster retries are exercised against a real
// API server; with them the samples stay readable, and the count of injected failures is reported.
func TestHoldcapSampleInjectedReadFailuresAreRetried(t *testing.T) {
	r, injected := failEvery(fixedReaders(), 2)
	for i := range 4 {
		s, timings := sampleTick(context.Background(), r, int64(i), 3*time.Second)
		if s.EngineUID == "-" || s.GatewayUID == "-" || s.StatusMode == "-" || s.BackendMode == "-" {
			t.Fatalf("tick %d: an injected failure was not retried: %+v", i, s)
		}
		for _, x := range timings {
			if x.rc != 0 {
				t.Fatalf("tick %d: read %s failed despite its retry", i, x.label)
			}
		}
	}
	if got := injected(); got < 8 {
		t.Fatalf("%d failures injected over four ticks of four reads at every second call, want at least 8", got)
	}
}
