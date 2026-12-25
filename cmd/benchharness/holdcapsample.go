package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// holdcap-sample is the hold-cap study's sampler, and it runs inside the collector Pod rather than on the operator's
// machine.
// On 2026-12-12 the shell sampler's per-tick reads went from the operator's machine through the API server.
// There 78 of 1,153 gateway-mode reads, each a kubectl exec, failed for their whole 4 s window, and the get reads took
// up to 21 s, which voided 7 of the 15 complete cells with no fault in the platform being measured.
// Inside the cluster each read is a short call to the API server or to the gateway's Pod address.
// The samples take the collector's clock, which is also the clock of the replay rows they are compared against.
// The operator copies the files once, after the cell, with its checksum-verified copy.

// sampleReaders are the four things one tick reads; each returns the fields the sample keeps, or an error.
type sampleReaders struct {
	Engine  func(context.Context) (uid, restarts string, err error)
	Gateway func(context.Context) (uid, restarts string, err error)
	Status  func(context.Context) (mode, observedGeneration, generation string, err error)
	Modes   func(context.Context) (backend, process string, err error)
}

// holdcapSample is one line of samples.jsonl; every value but the time is a string, as the shell sampler wrote it.
type holdcapSample struct {
	T                                                int64
	StatusMode, StatusObservedGeneration, Generation string
	BackendMode, ProcessMode                         string
	EngineUID, EngineRestarts                        string
	GatewayUID, GatewayRestarts                      string
}

// line prints the sample in the shell sampler's format, Python's json.dumps with its default separators.
// So an archive read by grep or by the scorers looks the same on either side of the change.
func (s holdcapSample) line() string {
	// Each string value is marshalled whole, quotes included, and joined to its key without a format template.
	// So no value is ever placed between quotes the template wrote, which static analysis cannot tell from an unescaped one.
	pairs := []struct{ key, val string }{
		{"statusMode", s.StatusMode}, {"statusObservedGeneration", s.StatusObservedGeneration}, {"generation", s.Generation},
		{"backendMode", s.BackendMode}, {"processMode", s.ProcessMode}, {"engineUID", s.EngineUID},
		{"engineRestarts", s.EngineRestarts}, {"gatewayUID", s.GatewayUID}, {"gatewayRestarts", s.GatewayRestarts},
	}
	var b strings.Builder
	b.WriteString("{\"t\": " + strconv.FormatInt(s.T, 10))
	for _, p := range pairs {
		k, _ := json.Marshal(p.key)
		v, _ := json.Marshal(p.val)
		b.WriteString(", " + string(k) + ": " + string(v))
	}
	b.WriteString("}")
	return b.String()
}

// readTiming is one row of sampler-reads.tsv: which read, how long it took and whether it failed.
type readTiming struct {
	label string
	ms    int64
	rc    int
}

// bounded runs read with a deadline of bound and returns by then even if read ignores its context.
// A read that outlives its bound is a failed read, written as unreadable.
// So a hang shows in the sample, never as a gap the scorer would have to explain.
func bounded[T any](ctx context.Context, bound time.Duration, read func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := read(ctx)
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// pair adapts a two-field read to bounded's single result.
func pair(f func(context.Context) (string, string, error)) func(context.Context) ([2]string, error) {
	return retried(func(c context.Context) ([2]string, error) {
		a, b, err := f(c)
		return [2]string{a, b}, err
	})
}

// retryPause is the wait between two attempts of one read inside its bound.
const retryPause = 500 * time.Millisecond

// retried repeats a failed read until it answers or its context ends, and returns the last error then.
// A single transient API error was written as an unreadable sample, and an unreadable sample voids the cell, so one
// refused call could void a whole replay that the next call, a moment later, would have read.
// The read's bound still ends the retries, so a tick keeps its interval and a persistent failure stays unreadable.
func retried[T any](read func(context.Context) (T, error)) func(context.Context) (T, error) {
	return func(ctx context.Context) (T, error) {
		for {
			v, err := read(ctx)
			if err == nil || ctx.Err() != nil {
				return v, err
			}
			select {
			case <-ctx.Done():
				return v, err
			case <-time.After(retryPause):
			}
		}
	}
}

// failEvery wraps each reader so its every n-th call fails before reaching the API, and returns how many failed so.
// Only the kind rehearsal sets it (--fail-every), so the retries above are exercised against a real API server; a
// registered run never passes the flag.
func failEvery(r sampleReaders, n int) (sampleReaders, func() int64) {
	var mu sync.Mutex
	calls := map[string]int{}
	var injected int64
	fail := func(name string) bool {
		mu.Lock()
		defer mu.Unlock()
		calls[name]++
		if calls[name]%n == 0 {
			injected++
			return true
		}
		return false
	}
	errInjected := errors.New("injected read failure (rehearsal)")
	engine, gateway, status, modes := r.Engine, r.Gateway, r.Status, r.Modes
	return sampleReaders{
		Engine: func(c context.Context) (string, string, error) {
			if fail("engine") {
				return "", "", errInjected
			}
			return engine(c)
		},
		Gateway: func(c context.Context) (string, string, error) {
			if fail("gateway") {
				return "", "", errInjected
			}
			return gateway(c)
		},
		Status: func(c context.Context) (string, string, string, error) {
			if fail("status") {
				return "", "", "", errInjected
			}
			return status(c)
		},
		Modes: func(c context.Context) (string, string, error) {
			if fail("modes") {
				return "", "", errInjected
			}
			return modes(c)
		},
	}, func() int64 {
		mu.Lock()
		defer mu.Unlock()
		return injected
	}
}

// samplerReady makes one tick's four reads and fails naming each it could not make.
// The runner calls it before the replay, so an RBAC or connectivity failure is found before the replay is bought,
// not after it, when every sample would already be unreadable.
func samplerReady(ctx context.Context, r sampleReaders, bound time.Duration) error {
	_, timings := sampleTick(ctx, r, time.Now().UnixNano(), bound)
	var failed []string
	for _, x := range timings {
		if x.rc != 0 {
			failed = append(failed, x.label)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("holdcap-sample: unreadable before the replay: %s", strings.Join(failed, ", "))
	}
	return nil
}

// sampleTick runs the four reads at once, each within bound, and returns the sample stamped t with their timings.
// A failed read leaves "-" in its fields, as the shell sampler wrote one.
// The registration counts such a sample against validity, so a failure is never hidden by dropping its sample.
func sampleTick(ctx context.Context, r sampleReaders, t int64, bound time.Duration) (holdcapSample, []readTiming) {
	s := holdcapSample{T: t, StatusMode: "-", StatusObservedGeneration: "-", Generation: "-", BackendMode: "-",
		ProcessMode: "-", EngineUID: "-", EngineRestarts: "-", GatewayUID: "-", GatewayRestarts: "-"}
	timings := make([]readTiming, 4)
	var mu sync.Mutex
	var wg sync.WaitGroup
	run := func(i int, label string, read func() error) {
		wg.Go(func() {
			t0 := time.Now()
			rc := 0
			if err := read(); err != nil {
				rc = 1
			}
			timings[i] = readTiming{label: label, ms: time.Since(t0).Milliseconds(), rc: rc}
		})
	}
	run(0, "engine-pod", func() error {
		v, err := bounded(ctx, bound, pair(r.Engine))
		if err == nil {
			mu.Lock()
			s.EngineUID, s.EngineRestarts = v[0], v[1]
			mu.Unlock()
		}
		return err
	})
	run(1, "gateway-pod", func() error {
		v, err := bounded(ctx, bound, pair(r.Gateway))
		if err == nil {
			mu.Lock()
			s.GatewayUID, s.GatewayRestarts = v[0], v[1]
			mu.Unlock()
		}
		return err
	})
	run(2, "admission-status", func() error {
		v, err := bounded(ctx, bound, retried(func(c context.Context) ([3]string, error) {
			a, b, d, err := r.Status(c)
			return [3]string{a, b, d}, err
		}))
		if err == nil {
			mu.Lock()
			s.StatusMode, s.StatusObservedGeneration, s.Generation = v[0], v[1], v[2]
			mu.Unlock()
		}
		return err
	})
	run(3, "gateway-modes", func() error {
		v, err := bounded(ctx, bound, pair(r.Modes))
		if err == nil {
			mu.Lock()
			s.BackendMode, s.ProcessMode = v[0], v[1]
			mu.Unlock()
		}
		return err
	})
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	return s, timings
}

// samplerLoop is the loop's timing and its two ways to end; now and sleep are the clock, replaced in tests.
type samplerLoop struct {
	interval, bound time.Duration
	until           time.Time
	stopped         func() bool
	now             func() time.Time
	sleep           func(time.Duration)
	onTick          func()
}

// runHoldcapSampler writes one sample and four timing rows per tick until the replay has ended or until passes.
// It returns how many samples it wrote.
// The tick after the replay's end is still taken, because the scorer's gap rule counts the replay's end as an edge.
// The next tick starts interval after this one began, not after it ended, and at least 1 s after it ended.
func runHoldcapSampler(ctx context.Context, r sampleReaders, l samplerLoop, out, reads io.Writer) (int, error) {
	n := 0
	for {
		last := l.stopped() || !l.now().Before(l.until)
		t := l.now()
		s, timings := sampleTick(ctx, r, t.UnixNano(), l.bound)
		if _, err := io.WriteString(out, s.line()+"\n"); err != nil {
			return n, err
		}
		n++
		for _, x := range timings {
			if _, err := fmt.Fprintf(reads, "%d\t%s\t%d\t%d\n", t.UnixNano(), x.label, x.ms, x.rc); err != nil {
				return n, err
			}
		}
		if l.onTick != nil {
			l.onTick()
		}
		if last || ctx.Err() != nil {
			return n, nil
		}
		l.sleep(max(l.interval-l.now().Sub(t), time.Second))
	}
}

// liveOne returns the UID and first container's restart count of the one Pod neither being deleted nor finished.
// This is the shell sampler's live_one rule; none or more than one is a failed read.
func liveOne(pods []corev1.Pod) (string, string, error) {
	var live []corev1.Pod
	for _, p := range pods {
		if p.DeletionTimestamp == nil && p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			live = append(live, p)
		}
	}
	if len(live) != 1 {
		return "", "", fmt.Errorf("%d live Pods, want 1", len(live))
	}
	restarts := int32(0)
	if cs := live[0].Status.ContainerStatuses; len(cs) > 0 {
		restarts = cs[0].RestartCount
	}
	return string(live[0].UID), strconv.Itoa(int(restarts)), nil
}

var (
	backendModeLine = regexp.MustCompile(`^gpuaas_gateway_backend_admission_mode\{([^}]*)\}\s+1(\.0)?\s*$`)
	processModeLine = regexp.MustCompile(`^gpuaas_gateway_admission_mode_active\{mode="([^"]+)"\}\s+1(\.0)?\s*$`)
)

// parseGatewayModes reads the backend mode of namespace/name and the process mode from a /metrics page.
// Either it does not find is "-", as the shell sampler's parser printed.
func parseGatewayModes(body, namespace, name string) (string, string) {
	backend, process := "-", "-"
	for line := range strings.SplitSeq(body, "\n") {
		if m := backendModeLine.FindStringSubmatch(line); m != nil {
			labels := map[string]string{}
			for kv := range strings.SplitSeq(m[1], ",") {
				if k, v, ok := strings.Cut(kv, "="); ok {
					labels[k] = strings.Trim(v, `"`)
				}
			}
			if labels["namespace"] == namespace && labels["name"] == name && labels["mode"] != "" {
				backend = labels["mode"]
			}
		}
		if m := processModeLine.FindStringSubmatch(line); m != nil {
			process = m[1]
		}
	}
	return backend, process
}

var inferenceDeployments = schema.GroupVersionResource{Group: "platform.lkhun9311.github.io", Version: "v1", Resource: "inferencedeployments"}

// inClusterReaders reads with the collector's ServiceAccount and the gateway's Pod address.
func inClusterReaders(serveNS, deployment, gatewayNS, metricsURL string) (sampleReaders, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return sampleReaders{}, err
	}
	pods, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return sampleReaders{}, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return sampleReaders{}, err
	}
	podRead := func(ns, selector string) func(context.Context) (string, string, error) {
		return func(ctx context.Context) (string, string, error) {
			l, err := pods.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
			if err != nil {
				return "", "", err
			}
			return liveOne(l.Items)
		}
	}
	client := &http.Client{}
	return sampleReaders{
		Engine:  podRead(serveNS, "app.kubernetes.io/instance="+deployment),
		Gateway: podRead(gatewayNS, "app.kubernetes.io/component=gateway"),
		Status: func(ctx context.Context) (string, string, string, error) {
			u, err := dyn.Resource(inferenceDeployments).Namespace(serveNS).Get(ctx, deployment, metav1.GetOptions{})
			if err != nil {
				return "", "", "", err
			}
			return statusFields(u)
		},
		// The read retries within its bound, as the shell sampler's modes_read did within its 4 s.
		Modes: func(ctx context.Context) (string, string, error) {
			for {
				if b, p, err := gatewayModes(ctx, client, metricsURL, serveNS, deployment); err == nil {
					return b, p, nil
				}
				select {
				case <-ctx.Done():
					return "", "", ctx.Err()
				case <-time.After(500 * time.Millisecond):
				}
			}
		},
	}, nil
}

// statusFields returns the admission mode, its observed generation and the object's generation, "-" for any absent.
func statusFields(u *unstructured.Unstructured) (string, string, string, error) {
	mode, _, _ := unstructured.NestedString(u.Object, "status", "admission", "mode")
	if mode == "" {
		mode = "-"
	}
	observed := "-"
	if v, ok, _ := unstructured.NestedInt64(u.Object, "status", "admission", "observedGeneration"); ok {
		observed = strconv.FormatInt(v, 10)
	}
	return mode, observed, strconv.FormatInt(u.GetGeneration(), 10), nil
}

// gatewayModes reads the gateway's /metrics once; a page without both modes is a failed read, because the gateway always serves both.
func gatewayModes(ctx context.Context, client *http.Client, url, namespace, name string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("gateway metrics: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", err
	}
	b, p := parseGatewayModes(string(body), namespace, name)
	if b == "-" || p == "-" {
		return "", "", fmt.Errorf("gateway metrics: a mode series is missing (backend %s, process %s)", b, p)
	}
	return b, p, nil
}

// holdcapSampleCmd is "benchharness holdcap-sample".
// It ends when the replay's exit file appears or at --until and writes --done last.
// The operator never has to stop it, so no exec through the API server is on the sampler's path at all.
func holdcapSampleCmd(args []string) error {
	fs := flag.NewFlagSet("holdcap-sample", flag.ContinueOnError)
	serveNS := fs.String("serve-ns", "", "namespace of the InferenceDeployment and its engine Pod")
	deployment := fs.String("deployment", "", "the InferenceDeployment's name")
	gatewayNS := fs.String("gateway-ns", "", "namespace of the gateway Pod")
	metricsURL := fs.String("gateway-metrics", "", "the gateway's /metrics URL")
	out := fs.String("out", "", "samples file, one JSON line per tick")
	reads := fs.String("reads", "", "per-read timings, tab separated")
	stopFile := fs.String("stop-file", "", "the replay's exit-status file; its appearance ends sampling after one more tick")
	done := fs.String("done", "", "written last, with the sample count, once sampling has ended")
	until := fs.Int64("until", 0, "unix seconds at which sampling ends even if the replay has not")
	interval := fs.Duration("interval", 5*time.Second, "time from one tick's start to the next")
	bound := fs.Duration("read-timeout", 4*time.Second, "bound on each read")
	every := fs.Int("fail-every", 0, "rehearsal only: fail every n-th call of each read before it reaches the API")
	check := fs.Bool("check", false, "make one tick's reads, fail naming any that cannot be made, and write nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *check {
		for name, v := range map[string]string{"serve-ns": *serveNS, "deployment": *deployment,
			"gateway-ns": *gatewayNS, "gateway-metrics": *metricsURL} {
			if v == "" {
				return fmt.Errorf("holdcap-sample: --%s is required", name)
			}
		}
		r, err := inClusterReaders(*serveNS, *deployment, *gatewayNS, *metricsURL)
		if err != nil {
			return err
		}
		return samplerReady(context.Background(), r, *bound)
	}
	for name, v := range map[string]string{"serve-ns": *serveNS, "deployment": *deployment, "gateway-ns": *gatewayNS,
		"gateway-metrics": *metricsURL, "out": *out, "reads": *reads, "stop-file": *stopFile, "done": *done} {
		if v == "" {
			return fmt.Errorf("holdcap-sample: --%s is required", name)
		}
	}
	if *until <= 0 {
		return errors.New("holdcap-sample: --until is required")
	}
	r, err := inClusterReaders(*serveNS, *deployment, *gatewayNS, *metricsURL)
	if err != nil {
		return err
	}
	injected := func() int64 { return 0 }
	if *every > 0 {
		r, injected = failEvery(r, *every)
	}
	o, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = o.Close() }()
	rd, err := os.OpenFile(*reads, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = rd.Close() }()
	if _, err := io.WriteString(rd, "tick_unix_ns\tread\telapsed_ms\texit\n"); err != nil {
		return err
	}
	n, err := runHoldcapSampler(context.Background(), r, samplerLoop{
		interval: *interval, bound: *bound, until: time.Unix(*until, 0),
		stopped: func() bool { _, err := os.Stat(*stopFile); return err == nil },
		now:     time.Now, sleep: time.Sleep,
	}, o, rd)
	if err != nil {
		return err
	}
	if *every > 0 {
		// The rehearsal reads this line from sampler.err to show the failures were injected and not merely enabled.
		fmt.Fprintf(os.Stderr, "holdcap-sample: injected %d read failures, every %d-th call of each read\n", injected(), *every)
	}
	if err := o.Sync(); err != nil {
		return err
	}
	if err := rd.Sync(); err != nil {
		return err
	}
	return os.WriteFile(*done, []byte(strconv.Itoa(n)+"\n"), 0o644)
}
