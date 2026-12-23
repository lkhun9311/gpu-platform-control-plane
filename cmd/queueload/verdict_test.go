package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeAPI answers the discovery a controller-runtime client needs and the two creates queueload makes.
// jobStatus is the status every MLTrainingJob create gets.
func fakeAPI(t *testing.T, jobStatus int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case p == "/api":
			_, _ = fmt.Fprint(w, `{"kind":"APIVersions","versions":["v1"]}`)
		case p == "/apis":
			_, _ = fmt.Fprint(w, `{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"platform.gpu-mlops.io","versions":[{"groupVersion":"platform.gpu-mlops.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"platform.gpu-mlops.io/v1","version":"v1"}}]}`)
		case p == "/api/v1":
			_, _ = fmt.Fprint(w, `{"kind":"APIResourceList","groupVersion":"v1","resources":[{"name":"namespaces","namespaced":false,"kind":"Namespace","verbs":["create","delete","get"]}]}`)
		case strings.HasPrefix(p, "/apis/") && strings.Count(p, "/") == 3:
			gv := strings.TrimPrefix(p, "/apis/")
			_, _ = fmt.Fprintf(w, `{"kind":"APIResourceList","groupVersion":%q,"resources":[{"name":"mltrainingjobs","namespaced":true,"kind":"MLTrainingJob","verbs":["create"]}]}`, gv)
		case strings.HasSuffix(p, "/mltrainingjobs") && r.Method == http.MethodPost:
			if jobStatus != http.StatusCreated {
				w.WriteHeader(jobStatus)
				_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":%d,"message":"refused by the fake"}`, jobStatus)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{}`)
		case p == "/api/v1/namespaces" && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"x"}}`)
		default:
			_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
		}
	}))
}

func kubeconfigFor(t *testing.T, server string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	cfg := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: %s\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\nusers:\n- name: u\n  user: {}\ncurrent-context: c\n", server)
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
}

const idle = "workqueue_depth{name=\"mltrainingjob\"} 0\nworkqueue_adds_total{name=\"mltrainingjob\"} 7\ncontroller_runtime_reconcile_total{controller=\"mltrainingjob\",result=\"success\"} 7\n"

// runAgainst runs the tool against a fake API server and a fake metrics endpoint and returns its record.
func runAgainst(t *testing.T, jobStatus int, every time.Duration, metrics http.HandlerFunc) (record, error) {
	t.Helper()
	api := fakeAPI(t, jobStatus)
	t.Cleanup(api.Close)
	kubeconfigFor(t, api.URL)
	srv := httptest.NewServer(metrics)
	t.Cleanup(srv.Close)
	metricsClient = srv.Client()
	out := filepath.Join(t.TempDir(), "rec.json")
	err := run("queue-load", "team-a", srv.URL, out, 50, 8, every)
	var rec record
	b, readErr := os.ReadFile(out)
	if readErr != nil {
		t.Fatalf("the run left no record: %v (run error: %v)", readErr, err)
	}
	if jsonErr := json.Unmarshal(b, &rec); jsonErr != nil {
		t.Fatal(jsonErr)
	}
	return rec, err
}

// A run whose creates were refused applied no load, so an empty queue says nothing about the operator.
// Mutation that turns it red: drop the failed-create case from the verdict switch.
func TestRefusedCreatesLeaveNoVerdict(t *testing.T) {
	rec, err := runAgainst(t, http.StatusForbidden, 20*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, idle) })
	if err == nil || !strings.Contains(err.Error(), "50 of 50 creates failed") {
		t.Errorf("run error %v, want a refusal naming the 50 failed creates", err)
	}
	if rec.FailedCreates != 50 || !strings.HasPrefix(rec.Verdict, "not judged: ") {
		t.Errorf("failedCreates=%d verdict=%q, want 50 and no verdict about the operator", rec.FailedCreates, rec.Verdict)
	}
}

// The endpoint answers the steady-state read and then nothing until the burst is over.
// A peak of zero is then a peak over no reading of the burst.
// Mutation that turns it red: drop the sampledBetween case from the verdict switch.
func TestABurstNoSampleSawLeavesNoVerdict(t *testing.T) {
	var reads atomic.Int64
	start := time.Now()
	rec, err := runAgainst(t, http.StatusCreated, 20*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) > 1 && time.Since(start) < 1500*time.Millisecond {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, idle)
	})
	if err == nil || !strings.Contains(err.Error(), "not observed during the burst") {
		t.Errorf("run error %v, want a refusal saying the burst was not observed", err)
	}
	if rec.FailedSampleReads == 0 || !strings.HasPrefix(rec.Verdict, "not judged: ") {
		t.Errorf("failedSampleReads=%d verdict=%q, want the failed reads counted and no verdict", rec.FailedSampleReads, rec.Verdict)
	}
}

// The fake queue is busy for a known time, retires one reconcile per millisecond while busy and none after.
// Mutation that turns it red: stamp the drain at the last confirming read, or divide the whole run's reconciles by it.
func TestDrainEndsAtTheFirstEmptyReadAndTheRateHasOneWindow(t *testing.T) {
	const quietFor = 100 * time.Millisecond
	const busyFor = 300 * time.Millisecond
	const every = 200 * time.Millisecond
	var first atomic.Int64
	rec, err := runAgainst(t, http.StatusCreated, every, func(w http.ResponseWriter, _ *http.Request) {
		now := time.Now()
		if first.CompareAndSwap(0, now.UnixNano()) {
			_, _ = fmt.Fprint(w, idle)
			return
		}
		// The queue is still empty at the sampler's first read, so the samples hold the empty reading the backlog rose from.
		since := now.Sub(time.Unix(0, first.Load())) - quietFor
		depth, done := 50, 7+int(since/time.Millisecond)
		switch {
		case since < 0:
			depth, done = 0, 7
		case since >= busyFor:
			depth, done = 0, 7+int(busyFor/time.Millisecond)
		}
		_, _ = fmt.Fprintf(w, "workqueue_depth{name=\"mltrainingjob\"} %d\nworkqueue_adds_total{name=\"mltrainingjob\"} 57\n"+
			"controller_runtime_reconcile_total{controller=\"mltrainingjob\"} %d\n", depth, done)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Four confirming reads follow the first empty one, so the old stamp was at least four intervals later than this bound.
	if rec.DrainMs == nil || *rec.DrainMs > float64((quietFor+busyFor+2*every)/time.Millisecond) {
		t.Errorf("drainMs %v for a queue that was busy %s and read every %s", rec.DrainMs, busyFor, every)
	}
	if rec.ReconcilesPerSec != nil {
		t.Errorf("reconcilesPerSec %v is still written; it has no single window", *rec.ReconcilesPerSec)
	}
	if rec.BacklogReconciles == nil || rec.BacklogMs == nil || rec.BacklogReconcilesPerSec == nil {
		t.Fatalf("the record carries no backlog window: %+v", rec)
	}
	if *rec.BacklogReconciles != int(busyFor/time.Millisecond) {
		t.Errorf("backlog reconciles %d, want the %d the fake retired while busy", *rec.BacklogReconciles, busyFor/time.Millisecond)
	}
	if want := float64(*rec.BacklogReconciles) / (*rec.BacklogMs / 1000); *rec.BacklogReconcilesPerSec != want {
		t.Errorf("backlog rate %v is not its own reconciles over its own window (%v)", *rec.BacklogReconcilesPerSec, want)
	}
}

// A backlog that is back at the read after the drain means the queue had not drained.
// Mutation that turns it red: use only the reconcile counter of that read.
func TestABacklogAfterTheConfirmedDrainLeavesNoVerdict(t *testing.T) {
	// The tool's first read, then the sampler's, then the one after the drain, which is the first to come after five empty ones.
	var reads, emptyRun atomic.Int64
	rec, err := runAgainst(t, http.StatusCreated, 20*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		n := reads.Add(1)
		depth := 0
		// Busy long enough that the creates are over when the empty reads begin.
		if n > 1 && n < 30 {
			depth = 50
		} else if n >= 30 && emptyRun.Add(1) > drainConfirmReads {
			depth = 9
		}
		_, _ = fmt.Fprintf(w, "workqueue_depth{name=\"mltrainingjob\"} %d\nworkqueue_adds_total{name=\"mltrainingjob\"} 57\n"+
			"controller_runtime_reconcile_total{controller=\"mltrainingjob\"} %d\n", depth, n)
	})
	if err == nil || !strings.Contains(rec.Verdict, "not judged: the read after the confirmed drain saw 9 item(s)") {
		t.Errorf("verdict %q, err %v", rec.Verdict, err)
	}
	if rec.DrainMs != nil || rec.BacklogMs != nil {
		t.Errorf("a drain of %v and a window of %v are still published", rec.DrainMs, rec.BacklogMs)
	}
}

// The committed record is the only published run, so its corrected figures are pinned to its own samples.
func TestTheCommittedRecordsBacklogWindow(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "ex", "queue-load.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	n, ms, ok := backlog(rec.Samples)
	if !ok || n != 1807 || ms != 10960 {
		t.Errorf("backlog = %d reconciles over %d ms (ok=%t), want 1807 over 10960", n, ms, ok)
	}
	// Judged again from its own samples, the published verdict must stand as written.
	published := rec.Verdict
	if why := rec.judge(600, 0, int64(rec.CreateMs)); why != "" || rec.Verdict != published {
		t.Errorf("rejudged verdict %q (not judged: %q), published %q", rec.Verdict, why, published)
	}
	if rec.BacklogReconcilesPerSec == nil || math.Abs(*rec.BacklogReconcilesPerSec-164.87) > 0.01 {
		t.Errorf("backlog rate %v, want 164.87", rec.BacklogReconcilesPerSec)
	}
}

func TestBacklogRefusesSamplesThatDoNotBracketOne(t *testing.T) {
	at := func(ms int64, depth, done int) sample { return sample{AtMs: ms, Depth: depth, Done: done} }
	for name, samples := range map[string][]sample{
		"the depth never rose":          {at(0, 0, 1), at(200, 0, 2)},
		"the depth was up at the start": {at(0, 5, 1), at(200, 0, 9)},
		"the depth never came back":     {at(0, 0, 1), at(200, 5, 2)},
	} {
		if n, ms, ok := backlog(samples); ok {
			t.Errorf("%s: a rate window of %d reconciles over %d ms was reported", name, n, ms)
		}
	}
	if n, ms, ok := backlog([]sample{at(0, 0, 90), at(200, 5, 3), at(400, 0, 95)}); ok {
		t.Errorf("a counter that fell inside the window still gave %d reconciles over %d ms", n, ms)
	}
	// A read sent before the creates began says nothing about the burst, even when its answer arrived inside it.
	if sampledBetween([]sample{{SentMs: 5, AtMs: 40}}, 10, 60) {
		t.Error("a read sent before the window was taken as a read of it")
	}
	// An answer that arrived after the creates may have been read after the queue had drained.
	if sampledBetween([]sample{{SentMs: 20, AtMs: 80}}, 10, 60) {
		t.Error("a read answered after the window was taken as a read of it")
	}
	if !sampledBetween([]sample{{SentMs: 20, AtMs: 50}}, 10, 60) {
		t.Error("a read sent and answered inside the window was not taken as a read of it")
	}
	if _, ok := achievedInterval([]sample{at(0, 0, 1)}); ok {
		t.Error("one sample was given an achieved interval")
	}
}

// An answer that drops the series parses as zeros, and a zero depth must not pass for an empty queue.
// Mutation that turns it red: read with readMetrics in the sampler and the drain loop.
func TestAnAnswerWithoutTheSeriesIsNotAnEmptyQueue(t *testing.T) {
	var reads atomic.Int64
	start := time.Now()
	rec, err := runAgainst(t, http.StatusCreated, 20*time.Millisecond, func(w http.ResponseWriter, _ *http.Request) {
		if reads.Add(1) > 1 && time.Since(start) < 1500*time.Millisecond {
			_, _ = fmt.Fprint(w, "process_cpu_seconds_total 1\n")
			return
		}
		_, _ = fmt.Fprint(w, idle)
	})
	if err == nil || !strings.Contains(err.Error(), "not observed during the burst") {
		t.Errorf("run error %v, want a refusal saying the burst was not observed", err)
	}
	if rec.FailedSampleReads == 0 {
		t.Error("the answers without the series were counted as samples")
	}
}
