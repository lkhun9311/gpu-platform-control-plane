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

package controller

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The series the autoscaler reads are the ones the gateway's KV-aware guard reads (internal/gateway/kvguard.go), so the two never disagree on what an engine's pressure is.
const (
	engineMetricUsage   = "vllm:kv_cache_usage_perc"
	engineMetricUsageV0 = "vllm:gpu_cache_usage_perc"
	engineMetricWaiting = "vllm:num_requests_waiting"
)

const (
	// autoscaleInterval is how often one InferenceDeployment's engines are read.
	// Status writes and Deployment events also reconcile, so readings are rate-limited to this rather than taken on every reconcile.
	autoscaleInterval = 5 * time.Second

	// autoscaleTolerance is how far a signal may sit from its target before it asks for a different count, as in the HPA.
	// Without it a KV-cache usage of 81% against a target of 80% on two engines would ask for a third.
	autoscaleTolerance = 0.1

	// engineReadTimeout bounds one engine's /metrics read, so one hung engine delays a decision by at most this.
	engineReadTimeout = 2 * time.Second

	// maxEngineMetricsBytes bounds a /metrics body, as the gateway's scraper does.
	maxEngineMetricsBytes = 1 << 20

	// surgeDrainSeconds is how long an engine a surge replaces keeps serving after it leaves the Service's endpoints.
	// It is half the autoscaler's default, which is sized for long streams, because a release's own traffic is not.
	// The time it must cover is the endpoint's removal reaching every node's proxy, which this repository has not measured.
	surgeDrainSeconds = 30

	// drainShutdownSeconds is the time left after the drain for the engine's own shutdown.
	drainShutdownSeconds = 30

	// engineShutdownSeconds is how much of that time a vLLM engine may spend finishing its streams.
	// The rest is for the process to go away, because the kubelet kills it at the end of the grace period.
	engineShutdownSeconds = drainShutdownSeconds - 5

	// drainAnnotation marks a pod template whose drain this controller rendered, so removing autoscaling can undo it.
	drainAnnotation = "platform.lkhun9311.github.io/drain-seconds"

	// defaultGraceSeconds is the API server's default terminationGracePeriodSeconds, restored when the drain is removed.
	defaultGraceSeconds = 30
)

// The ScalingActive reasons.
const (
	reasonSignalsRead        = "SignalsRead"
	reasonMetricsUnavailable = "MetricsUnavailable"
)

// EngineSample is one engine's reading.
type EngineSample struct {
	// Waiting is the engine's waiting-queue depth.
	Waiting float64
	// KVCacheUsage is the engine's KV-cache usage fraction, in [0,1].
	KVCacheUsage float64
}

// EngineSignalReader reads one engine's autoscaling signals.
type EngineSignalReader interface {
	Read(ctx context.Context, pod *corev1.Pod, port int32) (EngineSample, error)
}

// httpEngineSignalReader reads an engine's own /metrics on its serving port.
type httpEngineSignalReader struct {
	client *http.Client
}

// errEngineRedirect refuses a redirect from an engine's /metrics.
// The engine runs tenant code, so following its Location would send the manager's own requests wherever a tenant points them.
// The gateway's scraper refuses redirects for the same reason (internal/gateway/kvguard.go).
var errEngineRedirect = errors.New("engine metrics: redirects are not followed")

var defaultEngineSignalReader EngineSignalReader = httpEngineSignalReader{client: &http.Client{
	Timeout:       engineReadTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return errEngineRedirect },
}}

func (h httpEngineSignalReader) Read(ctx context.Context, pod *corev1.Pod, port int32) (EngineSample, error) {
	url := "http://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(int(port))) + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return EngineSample{}, err
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return EngineSample{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return EngineSample{}, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return parseEngineSample(io.LimitReader(resp.Body, maxEngineMetricsBytes))
}

// maxAutoscaleSeriesBytes bounds the lines of one exposition that are kept and parsed.
// An engine exports a few lines of them for each model it serves.
const maxAutoscaleSeriesBytes = 16 << 10

// autoscaleSeries returns the lines of a Prometheus text exposition that belong to the series the autoscaler reads.
//
// The engines are tenant code and many of them are read at once, so a whole exposition parsed into metric families for
// each would let a few tenants use up the manager's memory.
// Lines are read through one small buffer and the rest of the exposition is dropped as it arrives.
func autoscaleSeries(r io.Reader) ([]byte, error) {
	br := bufio.NewReaderSize(r, 4<<10)
	var kept []byte
	for {
		// The start of a line, and all of it when it fits the buffer.
		line, err := br.ReadSlice('\n')
		wanted := isAutoscaleSeries(line)
		for {
			if wanted {
				if len(kept)+len(line) > maxAutoscaleSeriesBytes {
					return nil, fmt.Errorf("engine metrics: more than %d bytes of autoscaling series", maxAutoscaleSeriesBytes)
				}
				kept = append(kept, line...)
			}
			if !errors.Is(err, bufio.ErrBufferFull) {
				break
			}
			line, err = br.ReadSlice('\n')
		}
		if errors.Is(err, io.EOF) {
			// An exposition ends with a line end, so anything else was cut, and what was cut may be a series.
			if len(line) > 0 {
				return nil, errors.New("engine metrics: the exposition ends inside a line")
			}
			return kept, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read engine metrics: %w", err)
		}
	}
}

// isAutoscaleSeries reports whether a line is a sample, a TYPE or a HELP of a series the autoscaler reads.
func isAutoscaleSeries(line []byte) bool {
	fields := bytes.Fields(line)
	if len(fields) >= 3 && string(fields[0]) == "#" {
		return slices.Contains([]string{engineMetricUsage, engineMetricUsageV0, engineMetricWaiting}, string(fields[2]))
	}
	if len(fields) == 0 {
		return false
	}
	name, _, _ := bytes.Cut(fields[0], []byte("{"))
	return slices.Contains([]string{engineMetricUsage, engineMetricUsageV0, engineMetricWaiting}, string(name))
}

// parseEngineSample reads the two series from a Prometheus text exposition.
// A missing or malformed series is an error, because the caller holds the replicas on an error and would otherwise read it as zero load.
func parseEngineSample(r io.Reader) (EngineSample, error) {
	wanted, err := autoscaleSeries(r)
	if err != nil {
		return EngineSample{}, err
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	mfs, err := parser.TextToMetricFamilies(bytes.NewReader(wanted))
	if err != nil {
		return EngineSample{}, fmt.Errorf("parse engine metrics: %w", err)
	}
	usageFamily := mfs[engineMetricUsage]
	if usageFamily == nil || len(usageFamily.GetMetric()) == 0 {
		usageFamily = mfs[engineMetricUsageV0]
	}
	usage, err := engineGauges(usageFamily, engineMetricUsage)
	if err != nil {
		return EngineSample{}, err
	}
	waiting, err := engineGauges(mfs[engineMetricWaiting], engineMetricWaiting)
	if err != nil {
		return EngineSample{}, err
	}
	// One engine may export a series per model, so usage takes the fullest and waiting adds them, as the gateway does.
	var s EngineSample
	for _, v := range usage {
		if v < 0 || v > 1 {
			return EngineSample{}, fmt.Errorf("engine metrics: KV-cache usage %v out of [0,1]", v)
		}
		s.KVCacheUsage = math.Max(s.KVCacheUsage, v)
	}
	for _, v := range waiting {
		if v < 0 {
			return EngineSample{}, fmt.Errorf("engine metrics: waiting %v is negative", v)
		}
		s.Waiting += v
	}
	return s, nil
}

// engineGauges returns every finite value of a gauge family, or an error when it is absent or not a gauge.
func engineGauges(mf *dto.MetricFamily, name string) ([]float64, error) {
	if mf == nil || len(mf.GetMetric()) == 0 {
		return nil, fmt.Errorf("engine metrics: missing %s", name)
	}
	if mf.GetType() != dto.MetricType_GAUGE {
		return nil, fmt.Errorf("engine metrics: %s is not a gauge", name)
	}
	values := make([]float64, 0, len(mf.GetMetric()))
	for _, m := range mf.GetMetric() {
		g := m.GetGauge()
		if g == nil || math.IsNaN(g.GetValue()) || math.IsInf(g.GetValue(), 0) {
			return nil, fmt.Errorf("engine metrics: %s has a missing or non-finite value", name)
		}
		values = append(values, g.GetValue())
	}
	return values, nil
}

// autoscaleReading is the signals summed over every ready engine of one deployment.
type autoscaleReading struct {
	engines int32
	waiting float64
	kvMean  float64
}

// readEngines reads every ready engine of the Deployment.
// It fails if any one of them cannot be read, because a mean over the engines that answered would describe a deployment that does not exist.
func (r *InferenceDeploymentReconciler) readEngines(ctx context.Context, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) (autoscaleReading, error) {
	reader := r.apiReader()
	// Only ReplicaSets the Deployment controls count, so a Pod that merely carries the instance label cannot feed the decision.
	var sets appsv1.ReplicaSetList
	if err := reader.List(ctx, &sets, client.InNamespace(infd.Namespace), client.MatchingLabels{instanceLabel: infd.Name}); err != nil {
		return autoscaleReading{}, fmt.Errorf("list replicasets: %w", err)
	}
	owned := map[types.UID]bool{}
	for i := range sets.Items {
		if ref := metav1.GetControllerOf(&sets.Items[i]); ref != nil && ref.UID == dep.UID {
			owned[sets.Items[i].UID] = true
		}
	}
	var pods corev1.PodList
	if err := reader.List(ctx, &pods, client.InNamespace(infd.Namespace), client.MatchingLabels{instanceLabel: infd.Name}); err != nil {
		return autoscaleReading{}, fmt.Errorf("list pods: %w", err)
	}
	signals := r.Signals
	if signals == nil {
		signals = defaultEngineSignalReader
	}
	var ready []*corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		ref := metav1.GetControllerOf(pod)
		// A terminating engine is draining and no longer receives requests, so its queue says nothing about the replicas needed.
		if ref == nil || !owned[ref.UID] || pod.DeletionTimestamp != nil || !podReady(pod) || pod.Status.PodIP == "" {
			continue
		}
		ready = append(ready, pod)
	}
	// The engines are read side by side and under the caller's deadline, so the time one deployment can take does not
	// grow with its replica count.
	// One failure voids the reading, so it also ends the reads still out, and it is the error reported.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	samples := make([]EngineSample, len(ready))
	var failed sync.Once
	var readErr error
	slots := make(chan struct{}, engineReadParallelism)
	var wg sync.WaitGroup
	for i, pod := range ready {
		slots <- struct{}{}
		if ctx.Err() != nil {
			<-slots
			break
		}
		wg.Go(func() {
			defer func() { <-slots }()
			s, err := signals.Read(ctx, pod, engineMetricsPort(infd, pod))
			if err != nil {
				failed.Do(func() {
					readErr = fmt.Errorf("read engine %s: %w", pod.Name, err)
					cancel()
				})
				return
			}
			samples[i] = s
		})
	}
	wg.Wait()
	if readErr != nil {
		return autoscaleReading{}, readErr
	}
	// The deadline can end between two engines without any read failing.
	if err := ctx.Err(); err != nil {
		return autoscaleReading{}, fmt.Errorf("read engines: %w", err)
	}
	var rd autoscaleReading
	var kvSum float64
	for i := range ready {
		rd.engines++
		rd.waiting += samples[i].Waiting
		kvSum += samples[i].KVCacheUsage
	}
	if rd.engines == 0 {
		return autoscaleReading{}, errors.New("no ready engine to read")
	}
	rd.kvMean = kvSum / float64(rd.engines)
	return rd, nil
}

// autoscaleDecision is the replica count to write and the status that explains it.
type autoscaleDecision struct {
	replicas  int32
	status    platformv1.InferenceAutoscalingStatus
	condition metav1.Condition
}

// autoscaleBounds returns the spec's bounds with the API server's defaults filled in, for objects that never passed through it.
func autoscaleBounds(as *platformv1.InferenceAutoscaling) (minR, maxR, waitTarget, kvTarget int32, up, down time.Duration) {
	minR, maxR = max(as.MinReplicas, 1), max(as.MaxReplicas, 1)
	minR = min(minR, maxR)
	waitTarget, kvTarget = as.TargetWaitingPerReplica, as.TargetKVCacheUsagePercent
	if waitTarget <= 0 {
		waitTarget = 2
	}
	if kvTarget <= 0 {
		kvTarget = 80
	}
	up, down = 15*time.Second, 5*time.Minute
	if as.ScaleUpCooldown != nil {
		up = as.ScaleUpCooldown.Duration
	}
	if as.ScaleDownCooldown != nil {
		down = as.ScaleDownCooldown.Duration
	}
	return minR, maxR, waitTarget, kvTarget, up, down
}

// recommend is the engine count a signal asks for: the engines read scaled by how far the signal is from its target.
func recommend(engines int32, ratio float64) int32 {
	if math.Abs(ratio-1) <= autoscaleTolerance {
		return engines
	}
	return saturatingInt32(math.Ceil(float64(engines) * ratio))
}

// saturatingInt32 converts without wrapping.
// A finite gauge an engine reports can be any size, and a wrapped conversion would turn extreme overload into a negative count that the clamp then reads as minReplicas.
func saturatingInt32(v float64) int32 {
	if v >= math.MaxInt32 {
		return math.MaxInt32
	}
	if v <= 0 {
		return 0
	}
	return int32(v)
}

// decideReplicas chooses the replicas from the current count, the previous status, and a reading or its error.
// It is pure, so every rule below is tested without a cluster.
func decideReplicas(as *platformv1.InferenceAutoscaling, prev *platformv1.InferenceAutoscalingStatus, current int32, rd autoscaleReading, readErr error, now time.Time, generation int64) autoscaleDecision {
	minR, maxR, waitTarget, kvTarget, upCooldown, downCooldown := autoscaleBounds(as)
	st := platformv1.InferenceAutoscalingStatus{}
	if prev != nil {
		st.LastScaleTime = prev.LastScaleTime
		st.ScaleDownSince, st.ScaleDownTo = prev.ScaleDownSince, prev.ScaleDownTo
	}
	cond := func(status metav1.ConditionStatus, reason, msg string) metav1.Condition {
		return metav1.Condition{Type: platformv1.ConditionScalingActive, Status: status, Reason: reason, Message: msg, ObservedGeneration: generation}
	}
	clearPending := func() { st.ScaleDownSince, st.ScaleDownTo = nil, 0 }
	scaled := func(n int32) {
		t := metav1.NewTime(now)
		st.LastScaleTime = &t
		clearPending()
		st.DesiredReplicas = n
	}
	sinceScale := func() time.Duration {
		if st.LastScaleTime == nil {
			return time.Duration(math.MaxInt64)
		}
		return now.Sub(st.LastScaleTime.Time)
	}

	// Bounds are not a signal, so a count outside them is corrected whether or not the engines can be read.
	// The condition still says whether the engines were read, because ScalingActive True promises a reading.
	if bounded := min(max(current, minR), maxR); bounded != current {
		scaled(bounded)
		c := cond(metav1.ConditionTrue, reasonSignalsRead, "replicas moved into [minReplicas, maxReplicas]")
		if readErr != nil {
			c = cond(metav1.ConditionFalse, reasonMetricsUnavailable, "replicas moved into [minReplicas, maxReplicas]; "+readErr.Error())
		}
		return autoscaleDecision{replicas: bounded, status: st, condition: c}
	}
	// Fail safe: an unreadable engine is not an idle one, so the count stays and no scale-down keeps counting toward its cooldown.
	if readErr != nil {
		clearPending()
		st.DesiredReplicas = current
		return autoscaleDecision{replicas: current, status: st, condition: cond(metav1.ConditionFalse, reasonMetricsUnavailable, "holding replicas: "+readErr.Error())}
	}

	st.ReadEngines = rd.engines
	st.WaitingRequests = saturatingInt32(math.Round(rd.waiting))
	st.KVCacheUsagePercent = int32(math.Ceil(rd.kvMean * 100))
	queueRatio := rd.waiting / float64(rd.engines) / float64(waitTarget)
	kvRatio := rd.kvMean * 100 / float64(kvTarget)
	desired := min(max(recommend(rd.engines, queueRatio), recommend(rd.engines, kvRatio), minR), maxR)
	st.DesiredReplicas = desired
	active := func(msg string) autoscaleDecision {
		return autoscaleDecision{replicas: current, status: st, condition: cond(metav1.ConditionTrue, reasonSignalsRead, msg)}
	}

	switch {
	case desired > current:
		clearPending()
		if sinceScale() < upCooldown {
			return active("scale-up waiting for scaleUpCooldown")
		}
		scaled(desired)
		return autoscaleDecision{replicas: desired, status: st, condition: cond(metav1.ConditionTrue, reasonSignalsRead, "scaled up")}
	case desired < current && rd.engines < current:
		// Engines still starting read as absent, so a mean over the ready ones would remove capacity that is about to arrive.
		clearPending()
		return active("scale-down waiting for every replica to be ready")
	case desired < current:
		if st.ScaleDownSince == nil {
			t := metav1.NewTime(now)
			st.ScaleDownSince, st.ScaleDownTo = &t, desired
		} else {
			st.ScaleDownTo = max(st.ScaleDownTo, desired)
		}
		if now.Sub(st.ScaleDownSince.Time) < downCooldown || sinceScale() < downCooldown {
			return active("scale-down waiting for scaleDownCooldown")
		}
		to := st.ScaleDownTo
		scaled(to)
		return autoscaleDecision{replicas: to, status: st, condition: cond(metav1.ConditionTrue, reasonSignalsRead, "scaled down")}
	default:
		clearPending()
		return active("at the replicas the signals ask for")
	}
}

// drainSeconds is how long a removed engine keeps serving before it is signalled, and zero when none is rendered.
// An autoscaled engine drains for its drainSeconds, and a surging engine that is not autoscaled for surgeDrainSeconds.
// A server without an engine drains for surgeDrainSeconds too, because its Deployment keeps the apiserver's default RollingUpdate, which is a surge.
func drainSeconds(infd *platformv1.InferenceDeployment) int32 {
	switch as := infd.Spec.Autoscaling; {
	case as != nil:
		if as.DrainSeconds <= 0 {
			return 60
		}
		return as.DrainSeconds
	case infd.Spec.Engine != nil && engineStrategy(infd).Type == appsv1.RollingUpdateDeploymentStrategyType:
		return surgeDrainSeconds
	case infd.Spec.Engine == nil:
		// The model-release rehearsal found this gap: 2 of 42 stable requests failed with 502 while a one-replica server rolled.
		// Without a preStop hook the old Pod was signalled as soon as the new one was Ready.
		// Its process exited at once, while the Service could still send it requests.
		return surgeDrainSeconds
	}
	return 0
}

// applyDrain renders the drain onto the pod template, or removes one it rendered before.
// The preStop sleep keeps a removed engine serving the streams it holds while the Service stops sending it new ones.
func applyDrain(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) {
	tmpl := &dep.Spec.Template
	drain := drainSeconds(infd)
	if drain == 0 {
		if _, rendered := tmpl.Annotations[drainAnnotation]; rendered {
			delete(tmpl.Annotations, drainAnnotation)
			tmpl.Spec.TerminationGracePeriodSeconds = new(int64(defaultGraceSeconds))
			for i := range tmpl.Spec.Containers {
				tmpl.Spec.Containers[i].Lifecycle = nil
			}
		}
		return
	}
	if tmpl.Annotations == nil {
		tmpl.Annotations = map[string]string{}
	}
	tmpl.Annotations[drainAnnotation] = strconv.Itoa(int(drain))
	tmpl.Spec.TerminationGracePeriodSeconds = new(int64(drain) + drainShutdownSeconds)
	for i := range tmpl.Spec.Containers {
		tmpl.Spec.Containers[i].Lifecycle = &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: int64(drain)}}}
	}
}

// autoscaleDue reports whether this deployment's engines are due for a reading, and records the reading if so.
func (r *InferenceDeploymentReconciler) autoscaleDue(key types.NamespacedName, now time.Time) (bool, time.Duration) {
	r.autoscaleMu.Lock()
	defer r.autoscaleMu.Unlock()
	if r.lastAutoscale == nil {
		r.lastAutoscale = map[types.NamespacedName]time.Time{}
	}
	if last, ok := r.lastAutoscale[key]; ok && now.Sub(last) < autoscaleInterval {
		return false, autoscaleInterval - now.Sub(last)
	}
	r.lastAutoscale[key] = now
	return true, autoscaleInterval
}

func (r *InferenceDeploymentReconciler) forgetAutoscale(key types.NamespacedName) {
	if r.reads != nil {
		r.reads.forget(key)
	}
	r.autoscaleMu.Lock()
	defer r.autoscaleMu.Unlock()
	delete(r.lastAutoscale, key)
}

// forgetLastAutoscale makes the deployment due again without dropping a reading it has in flight.
func (r *InferenceDeploymentReconciler) forgetLastAutoscale(key types.NamespacedName) {
	r.autoscaleMu.Lock()
	defer r.autoscaleMu.Unlock()
	delete(r.lastAutoscale, key)
}

func (r *InferenceDeploymentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}
