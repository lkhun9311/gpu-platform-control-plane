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

// Command queueload fills a namespace with MLTrainingJobs and watches the operator's workqueue drain.
//
// It exists because the previous attempt at this measurement did not measure it.
// That harness created objects with `kubectl apply` in batches and reached 75 objects per second, while
// the operator absorbed 143 reconciles per second — so the queue never had anything in it and the
// recorded peak depth was zero.
// A load test whose load is below the system's service rate measures the load generator.
//
// Two things are different here.
//
// The client is concurrent and in-process: no per-object process start, no repeated TLS handshake, one
// client reused across workers.
// That is what makes it possible to offer work faster than the operator retires it.
//
// The queue depth is read from the operator's own /metrics endpoint at an interval the caller sets, rather
// than from Prometheus.
// Prometheus scrapes on its own schedule — 15s here — so sampling it every 5s reports the same scraped
// value three times and cannot see a spike that opens and closes between scrapes.
// Reading the endpoint directly makes the sampling interval the caller's to choose, and the harness records
// what it actually achieved so a peak is never quoted at a resolution it did not have.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

var scheme = runtime.NewScheme()

// bearer authenticates to the metrics endpoint, and metricsClient reads it.
//
// main replaces metricsClient with the one metricsClientFor builds for --metrics.
// The default verifies certificates, so nothing reaches an endpoint unverified without passing that guard.
var (
	bearer        string
	metricsClient = &http.Client{Timeout: 3 * time.Second}

	// lookupIP resolves "localhost", and tests replace it.
	lookupIP = net.LookupIP
)

// metricsClientFor returns a client that skips certificate checks, and refuses any URL that is not loopback.
//
// The operator serves metrics over TLS with a self-signed certificate and requires a token bound to the
// metrics-reader role, so a measurement client either carries the CA and a token or it reads nothing.
// Skipping verification is acceptable only for a localhost port-forward the operator of this harness created.
// A remote URL would send the request, and the bearer token, over TLS that checks nobody.
// So the host must be a loopback IP or "localhost" resolving only to loopback.
// Redirects are refused and every dialed peer is checked, so the connection cannot leave loopback later.
func metricsClientFor(raw string) (*http.Client, error) {
	loopback, err := isLoopbackURL(raw)
	if err != nil {
		return nil, fmt.Errorf("--metrics %q: %w", raw, err)
	}
	if !loopback {
		return nil, fmt.Errorf("--metrics %q is not a loopback address; certificate checks are off, so only a localhost port-forward is accepted", raw)
	}
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	return &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			return fmt.Errorf("metrics endpoint redirected to %s; not followed with certificate checks off", req.URL.Redacted())
		},
		Transport: &http.Transport{
			// Proxy is left nil, so no environment proxy carries the request off loopback.
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := dialer.DialContext(ctx, network, addr)
				if err != nil {
					return nil, err
				}
				if err := requireLoopbackPeer(conn.RemoteAddr()); err != nil {
					_ = conn.Close()
					return nil, err
				}
				return conn, nil
			},
			// The value is the loopback check's result, which is always true here.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: loopback}, //nolint:gosec // loopback only, see above
		},
	}, nil
}

// isLoopbackURL reports whether raw names a loopback host.
//
// Any other name is refused without a lookup, because DNS can answer differently when the client dials.
func isLoopbackURL(raw string) (bool, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return false, err
	}
	host := u.Hostname()
	if host == "" {
		return false, fmt.Errorf("no host")
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback(), nil
	}
	if !strings.EqualFold(host, "localhost") {
		return false, nil
	}
	ips, err := lookupIP(host)
	if err != nil {
		return false, fmt.Errorf("resolve localhost: %w", err)
	}
	if len(ips) == 0 {
		return false, fmt.Errorf("localhost resolved to nothing")
	}
	for _, ip := range ips {
		if !ip.IsLoopback() {
			return false, nil
		}
	}
	return true, nil
}

// requireLoopbackPeer refuses a connection whose remote end is not loopback.
func requireLoopbackPeer(addr net.Addr) error {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || !tcp.IP.IsLoopback() {
		return fmt.Errorf("metrics endpoint dialed %v, which is not loopback", addr)
	}
	return nil
}

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(platformv1.AddToScheme(scheme))
}

// drainConfirmReads is how many consecutive empty reads call the queue drained.
const drainConfirmReads = 5

// sample is one reading of the operator's own counters.
type sample struct {
	// SentMs is when the read was sent and AtMs when its answer had been read.
	// The counters are the operator's at some instant between the two.
	SentMs int64 `json:"sentAtMs"`
	AtMs   int64 `json:"atMs"`
	Depth  int   `json:"depth"`
	Adds   int   `json:"adds"`
	Done   int   `json:"reconciles"`
}

// record is what this run leaves behind.
type record struct {
	Objects       int      `json:"objects"`
	Concurrency   int      `json:"concurrency"`
	CreateMs      float64  `json:"createMs"`
	CreatesPerSec float64  `json:"createsPerSec"`
	DrainMs       *float64 `json:"drainMs"`
	Reconciles    int      `json:"reconciles"`
	// ReconcilesPerSec is read from older records and no longer written.
	// It divided every reconcile of the run by a drain time that began after the creates and ended after the confirming reads.
	ReconcilesPerSec *float64 `json:"reconcilesPerSec"`
	// The backlog window runs from the last empty sample before the depth rose to the first empty sample after it fell for good.
	// The reconciles and the time are both taken between those two samples, so the rate has one window.
	BacklogMs               *float64 `json:"backlogMs"`
	BacklogReconciles       *int     `json:"backlogReconciles"`
	BacklogReconcilesPerSec *float64 `json:"backlogReconcilesPerSec"`
	FailedCreates           int      `json:"failedCreates"`
	FailedSampleReads       int      `json:"failedSampleReads"`
	PeakDepth               int      `json:"peakQueueDepth"`
	SampleIntervalMs        float64  `json:"requestedSampleIntervalMs"`
	AchievedIntervalMs      float64  `json:"achievedSampleIntervalMs"`
	Samples                 []sample `json:"samples"`
	Verdict                 string   `json:"verdict"`
	Caveat                  string   `json:"caveat"`
}

// backlog returns the reconciles and the milliseconds between the two empty samples that bracket the backlog.
//
// It reports false when the samples do not bracket one: the depth never rose, was already up at the first sample, or never came back to zero.
// It also reports false when the reconcile counter fell inside the window.
// A rate over any other window would pair reconciles with time they did not happen in.
func backlog(samples []sample) (reconciles int, ms int64, ok bool) {
	first, last := -1, -1
	for i, s := range samples {
		if s.Depth > 0 {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 1 || last+1 >= len(samples) {
		return 0, 0, false
	}
	from, to := samples[first-1], samples[last+1]
	if to.AtMs <= from.AtMs {
		return 0, 0, false
	}
	// A counter that fell is an operator that restarted, and a difference across the reset counts nothing.
	for i := first; i <= last+1; i++ {
		if samples[i].Done < samples[i-1].Done {
			return 0, 0, false
		}
	}
	return to.Done - from.Done, to.AtMs - from.AtMs, true
}

// achievedInterval is the mean gap between the samples that were read, and false when fewer than two were.
// A failed read leaves no sample, so it lengthens the gap it fell in.
func achievedInterval(samples []sample) (float64, bool) {
	if len(samples) < 2 {
		return 0, false
	}
	return float64(samples[len(samples)-1].AtMs-samples[0].AtMs) / float64(len(samples)-1), true
}

// sampledBetween reports whether any read was sent and answered inside the window, both ends included.
// A read that crosses either edge may carry counters from outside the window.
func sampledBetween(samples []sample, fromMs, toMs int64) bool {
	for _, s := range samples {
		if s.SentMs >= fromMs && s.AtMs <= toMs {
			return true
		}
	}
	return false
}

func main() {
	var (
		ns          = flag.String("namespace", "queue-load", "namespace to fill")
		count       = flag.Int("count", 600, "MLTrainingJobs to create")
		concurrency = flag.Int("concurrency", 32, "concurrent creators")
		metricsURL  = flag.String("metrics", "https://localhost:18443/metrics", "the operator's metrics endpoint")
		tokenFile   = flag.String("token-file", "", "bearer token for the metrics endpoint; controller-runtime serves it over TLS behind authn/authz, so a plain GET is 401")
		sampleEvery = flag.Duration("sample", 200*time.Millisecond, "how often to read the metrics endpoint")
		out         = flag.String("out", "./ex/queue-load.json", "where to write the record")
		queue       = flag.String("queue", "team-a", "spec.queue on each job")
	)
	flag.Parse()

	// Checked before the token is read, so a refused URL never has a token to send.
	c, err := metricsClientFor(*metricsURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ABORT: %v\n", err)
		os.Exit(1)
	}
	metricsClient = c

	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ABORT: read token: %v\n", err)
			os.Exit(1)
		}
		bearer = strings.TrimSpace(string(b))
	}
	if err := run(*ns, *queue, *metricsURL, *out, *count, *concurrency, *sampleEvery); err != nil {
		fmt.Fprintf(os.Stderr, "ABORT: %v\n", err)
		os.Exit(1)
	}
}

func run(ns, queue, metricsURL, out string, count, concurrency int, sampleEvery time.Duration) error {
	ctx := context.Background()
	c, err := client.New(ctrl.GetConfigOrDie(), client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("build client: %w", err)
	}

	// The steady state is checked before anything is created, because a queue that is already backed up makes
	// the drain time meaningless and a peak that includes somebody else's work is not this run's peak.
	before, err := readMetrics(metricsURL)
	if err != nil {
		return fmt.Errorf("read %s: %w", metricsURL, err)
	}
	// Refused here, before anything is created, because every later number is derived from these series.
	//
	// The endpoint answering 200 says only that something is serving metrics.
	// If the three families this tool reads are absent -- renamed, relabelled, or a different process's
	// registry -- the run completes and reports that the operator was never the bottleneck, which is a
	// claim about the operator made without reading it.
	if missing := before.missingSeries(); len(missing) > 0 {
		return fmt.Errorf("%s served no %s: this run would measure nothing and report that the queue stayed empty",
			metricsURL, strings.Join(missing, ", "))
	}
	if before.Depth != 0 {
		return fmt.Errorf("the workqueue already holds %d items; this run could not attribute a peak to itself",
			before.Depth)
	}
	fmt.Printf("  steady state: depth=%d reconciles=%d\n", before.Depth, before.Done)

	if err := ensureNamespace(ctx, c, ns); err != nil {
		return err
	}
	defer func() {
		_ = c.Delete(ctx, &corev1.Namespace{Name: ns})
		fmt.Printf("\n  removing the load\n")
	}()

	// Sampling starts BEFORE the first create, so the rise is captured and not only the fall.
	stop := make(chan struct{})
	var samples []sample
	var peak int
	var failedReads int
	// The run of empty reads that confirms the drain is counted on the recorded samples, so no recorded backlog can lie after the time it gives.
	var mu sync.Mutex
	var createsDone bool
	var empty int
	var firstEmpty time.Time
	drained := make(chan struct{})
	var wgSample sync.WaitGroup
	wgSample.Add(1)
	t0 := time.Now()
	go func() {
		defer wgSample.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			// Read before the request is sent, so an answer to a read from before the last create confirms nothing.
			mu.Lock()
			confirming := createsDone
			mu.Unlock()
			sent := time.Since(t0).Milliseconds()
			m, err := readQueue(metricsURL)
			mu.Lock()
			if err == nil {
				s := sample{SentMs: sent, AtMs: time.Since(t0).Milliseconds(), Depth: m.Depth, Adds: m.Adds, Done: m.Done}
				samples = append(samples, s)
				if m.Depth > peak {
					peak = m.Depth
				}
				if m.Depth > 0 || !confirming {
					empty = 0
				} else {
					if empty == 0 {
						firstEmpty = time.Now()
					}
					empty++
				}
			} else {
				// A read that failed saw nothing, and the record says how many did so a gap in the samples has a cause.
				failedReads++
				// It also confirms nothing, and a requeue burst could hide behind it, so the run of empty reads starts again.
				empty = 0
			}
			// The sampler itself ends on the confirming read, so no later read can record a backlog after the drain it gave.
			done := empty >= drainConfirmReads
			mu.Unlock()
			if done {
				close(drained)
				return
			}
			time.Sleep(sampleEvery)
		}
	}()

	// Create concurrently.
	// This is the whole difference from the previous harness.
	fmt.Printf("  creating %d MLTrainingJobs with %d concurrent writers\n", count, concurrency)
	createStart := time.Now()
	createFromMs := createStart.Sub(t0).Milliseconds()
	var created, failed atomic.Int64
	work := make(chan int, count)
	for i := 1; i <= count; i++ {
		work <- i
	}
	close(work)
	var wg sync.WaitGroup
	for range concurrency {
		wg.Go(func() {
			for i := range work {
				job := &platformv1.MLTrainingJob{
					Name: fmt.Sprintf("load-%d", i), Namespace: ns,
					Spec: platformv1.MLTrainingJobSpec{
						Queue: queue, Image: "busybox:1.36", Command: []string{"sh", "-c", "sleep 1"},
						GPUCount: 1, Parallelism: 1, Completions: 1,
					},
				}
				// A job that already existed was not created by this run, so it counts against the load like any other failure.
				if err := c.Create(ctx, job); err != nil {
					failed.Add(1)
					continue
				}
				created.Add(1)
			}
		})
	}
	wg.Wait()
	createMs := float64(time.Since(createStart).Microseconds()) / 1000.0
	createToMs := time.Since(t0).Milliseconds()
	fmt.Printf("  created %d (failed %d) in %.1fms = %.1f/sec\n",
		created.Load(), failed.Load(), createMs, float64(created.Load())/(createMs/1000.0))

	// Wait for the queue to empty, requiring several consecutive empty reads: one can land between two bursts
	// of requeues and call a queue drained that is not.
	// The drain is stamped at the first read of the confirming run, because the queue was already empty then and the later reads only confirm it.
	drainStart := time.Now()
	mu.Lock()
	// An empty read from before the last create says nothing about the drain.
	createsDone = true
	mu.Unlock()
	var drainMs *float64
	select {
	case <-drained:
		d := float64(firstEmpty.Sub(drainStart).Microseconds()) / 1000.0
		drainMs = &d
	case <-time.After(10 * time.Minute):
	}
	close(stop)
	wgSample.Wait()

	// A failed final read leaves the total unknown, and the record is still written because its samples are the evidence for whatever is refused.
	after, afterErr := readQueue(metricsURL)
	reconciles := 0
	if afterErr == nil {
		reconciles = after.Done - before.Done
	}

	rec := record{
		Objects: int(created.Load()), Concurrency: concurrency,
		CreateMs: createMs, CreatesPerSec: float64(created.Load()) / (createMs / 1000.0),
		DrainMs: drainMs, Reconciles: reconciles, PeakDepth: peak,
		SampleIntervalMs: float64(sampleEvery.Microseconds()) / 1000.0,
		Samples:          samples, FailedCreates: int(failed.Load()), FailedSampleReads: failedReads,
	}
	notJudged := rec.judge(count, createFromMs, createToMs)
	if afterErr != nil {
		notJudged = fmt.Sprintf("the read after the drain failed, so the run's reconcile total is unknown: %v", afterErr)
		rec.Verdict = "not judged: " + notJudged
	} else if drainMs != nil && after.Depth > 0 {
		// The backlog came back after the reads that confirmed the drain, so neither the drain nor the window it closes stands.
		rec.DrainMs, rec.BacklogMs, rec.BacklogReconciles, rec.BacklogReconcilesPerSec = nil, nil, nil, nil
		notJudged = fmt.Sprintf("the read after the confirmed drain saw %d item(s) in the queue again", after.Depth)
		rec.Verdict = "not judged: " + notJudged
	}

	fmt.Printf("\n  peak queue depth   %d\n  drain              %s\n  reconciles         %d\n  sampling           %.0fms achieved, %d read(s) failed\n  %s\n",
		peak, msOrNever(rec.DrainMs), reconciles, rec.AchievedIntervalMs, failedReads, rec.Verdict)

	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", out, err)
	}
	fmt.Printf("  record written to %s\n", out)
	// The record is kept either way, since its samples are the evidence for the refusal.
	if notJudged != "" {
		return fmt.Errorf("no verdict: %s", notJudged)
	}
	return nil
}

// judge fills the derived figures, the verdict and the caveat from what the run read.
// It returns why no verdict was reached, or the empty string when one was.
func (rec *record) judge(count int, createFromMs, createToMs int64) string {
	samples, peak := rec.Samples, rec.PeakDepth
	achieved, haveInterval := achievedInterval(samples)
	rec.AchievedIntervalMs = achieved
	if n, ms, ok := backlog(samples); ok {
		window, rate := float64(ms), float64(n)/(float64(ms)/1000.0)
		rec.BacklogMs, rec.BacklogReconciles, rec.BacklogReconcilesPerSec = &window, &n, &rate
	}
	// A verdict is a claim about the operator under the load this run meant to apply.
	// When the load was not applied, or the queue was not read while it arrived, the run has nothing to base one on.
	var notJudged string
	switch {
	case rec.FailedCreates > 0:
		notJudged = fmt.Sprintf("%d of %d creates failed, so the load this run meant to apply was not applied", rec.FailedCreates, count)
	case peak == 0 && !sampledBetween(samples, createFromMs, createToMs):
		notJudged = fmt.Sprintf("no metrics read succeeded while the creates ran (%d read(s) failed in the run), "+
			"so the queue was not observed during the burst", rec.FailedSampleReads)
	}
	switch {
	case notJudged != "":
		rec.Verdict = "not judged: " + notJudged
	case peak == 0:
		rec.Verdict = "the queue never held anything: this run measured the client, not the operator"
	default:
		rec.Verdict = fmt.Sprintf("the queue backed up to %d items, so the operator was the bottleneck", peak)
	}
	if haveInterval {
		rec.Caveat = fmt.Sprintf(
			"peak depth is a lower bound at a %.0fms achieved sampling interval; a spike opening and closing "+
				"between two reads is invisible", achieved)
	} else {
		rec.Caveat = fmt.Sprintf("%d sample(s) were read, so there is no achieved sampling interval and the peak depth is not a bound", len(samples))
	}

	return notJudged
}

func msOrNever(v *float64) string {
	if v == nil {
		return "never emptied"
	}
	return fmt.Sprintf("%.1fms", *v)
}

func ensureNamespace(ctx context.Context, c client.Client, ns string) error {
	err := c.Create(ctx, &corev1.Namespace{Name: ns})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create namespace %s: %w", ns, err)
	}
	return nil
}

// metrics is the subset of the operator's exposition this harness reads.
type metrics struct {
	Depth int
	Adds  int
	Done  int
	// Saw* records that the series was PRESENT, which is a different fact from its value being zero.
	//
	// A queue that is genuinely empty and an endpoint that never mentioned the queue both leave Depth at 0.
	// Only the first is a measurement.
	SawDepth bool
	SawAdds  bool
	SawDone  bool
}

// readMetrics parses controller-runtime's workqueue series for the mltrainingjob controller.
//
// Parsed by hand rather than with a Prometheus client library because the three series wanted are simple
// gauges and counters, and the alternative is a dependency that would arrive with its own registry.
// readQueue is readMetrics for a read that will be used as evidence about the queue.
// An answer without the series this tool reads parses as zeros, and a zero depth would then pass for an empty queue.
func readQueue(endpoint string) (metrics, error) {
	m, err := readMetrics(endpoint)
	if err != nil {
		return metrics{}, err
	}
	if missing := m.missingSeries(); len(missing) > 0 {
		return metrics{}, fmt.Errorf("%s served no %s", endpoint, strings.Join(missing, ", "))
	}
	return m, nil
}

func readMetrics(endpoint string) (metrics, error) {
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return metrics{}, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := metricsClient.Do(req)
	if err != nil {
		return metrics{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return metrics{}, fmt.Errorf("status %d", resp.StatusCode)
	}
	var m metrics
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		// The two families label the same controller differently: workqueue series carry name=, and
		// controller-runtime's reconcile counter carries controller=.
		// The first version of this filter required name= on all three and reported zero reconciles
		// while draining six hundred items — a number obviously wrong, which is the only reason it was
		// caught before being written down.
		switch {
		case strings.HasPrefix(line, "workqueue_depth") && strings.Contains(line, `name="mltrainingjob"`):
			v, ok := intValue(line)
			if !ok {
				return metrics{}, fmt.Errorf("workqueue_depth sample could not be parsed: %q", line)
			}
			m.Depth += v
			m.SawDepth = true
		case strings.HasPrefix(line, "workqueue_adds_total") && strings.Contains(line, `name="mltrainingjob"`):
			v, ok := intValue(line)
			if !ok {
				return metrics{}, fmt.Errorf("workqueue_adds_total sample could not be parsed: %q", line)
			}
			m.Adds += v
			m.SawAdds = true
		case strings.HasPrefix(line, "controller_runtime_reconcile_total") &&
			strings.Contains(line, `controller="mltrainingjob"`):
			v, ok := intValue(line)
			if !ok {
				return metrics{}, fmt.Errorf("controller_runtime_reconcile_total sample could not be parsed: %q", line)
			}
			m.Done += v
			m.SawDone = true
		}
	}
	return m, sc.Err()
}

// missingSeries names the series that never appeared, so "nothing happened" can be told from "nothing was read".
//
// Every number this tool prints is derived from these three families.
// When none of them appears -- a renamed metric, a different controller name, an endpoint that serves someone
// else's registry -- every field stays at its zero value and the run reports `the queue never held anything:
// this run measured the client, not the operator`.
// That sentence is a finding.
// Produced by an unread endpoint it is a fabrication, and the only reason the last instance of this was
// caught is that "reconciles 0 while draining six hundred items" was obviously wrong (see the label note
// above).
// A plausible zero would not have been.
func (m metrics) missingSeries() []string {
	var missing []string
	if !m.SawDepth {
		missing = append(missing, `workqueue_depth{name="mltrainingjob"}`)
	}
	if !m.SawAdds {
		missing = append(missing, `workqueue_adds_total{name="mltrainingjob"}`)
	}
	if !m.SawDone {
		missing = append(missing, `controller_runtime_reconcile_total{controller="mltrainingjob"}`)
	}
	return missing
}

// intValue parses a Prometheus sample's value, and says when it could not.
//
// It used to return 0 on both failure paths.
// A malformed sample and a genuine zero then produced the same number, and zero is the most believable
// reading this tool can print: the verdict for an empty queue is "the operator was never the bottleneck".
// A parse that silently becomes a measurement is the shape this repository keeps finding, so the failure
// is now returned rather than rounded off.
func intValue(line string) (int, bool) {
	_, after, ok := strings.CutLast(line, " ")
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(after), 64)
	if err != nil {
		return 0, false
	}
	return int(f), true
}
