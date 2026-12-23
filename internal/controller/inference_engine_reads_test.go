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
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// heldSignals answers each engine only when released, or when the read's context ends, as a slow engine would.
type heldSignals struct {
	release  chan struct{}
	sample   EngineSample
	inFlight atomic.Int32
	peak     atomic.Int32
}

func (h *heldSignals) Read(ctx context.Context, _ *corev1.Pod, _ int32) (EngineSample, error) {
	n := h.inFlight.Add(1)
	defer h.inFlight.Add(-1)
	for {
		if p := h.peak.Load(); n <= p || h.peak.CompareAndSwap(p, n) {
			break
		}
	}
	select {
	case <-h.release:
		return h.sample, nil
	case <-ctx.Done():
		return EngineSample{}, ctx.Err()
	}
}

func engineReadsScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

// autoscaledWithEngines is an autoscaled deployment that has reconciled once, with engines ready Pods under its Deployment.
func autoscaledWithEngines(t *testing.T, c client.Client, r *InferenceDeploymentReconciler, key types.NamespacedName, engines int) {
	t.Helper()
	ctx := context.Background()
	infd := &platformv1.InferenceDeployment{
		Name: key.Name, Namespace: key.Namespace,
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
			Image: "example/server:1", Replicas: 1, Port: 8080,
			Autoscaling: &platformv1.InferenceAutoscaling{MinReplicas: 1, MaxReplicas: 64},
		},
	}
	if err := c.Create(ctx, infd); err != nil {
		t.Fatal(err)
	}
	// The finalizer, then the Deployment.
	for range 2 {
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	// The second reconcile may have started a reading of a Deployment without Pods.
	// It ends and is dropped here, so the first reading and the first event a test sees belong to the engines created below.
	if r.reads != nil {
		idle := func() bool {
			r.reads.mu.Lock()
			defer r.reads.mu.Unlock()
			return !r.reads.inFlight[key]
		}
		for deadline := time.Now().Add(10 * time.Second); !idle(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the reading the setup started never finished")
			}
		}
		if _, ok := r.reads.take(key); ok {
			<-r.reads.events
		}
	}
	var dep appsv1.Deployment
	if err := c.Get(ctx, key, &dep); err != nil {
		t.Fatalf("the Deployment was not rendered: %v", err)
	}
	// The fake client assigns no UID, and ownership below is read by UID.
	dep.UID = types.UID("dep-" + key.String())
	if err := c.Update(ctx, &dep); err != nil {
		t.Fatal(err)
	}
	rs := &appsv1.ReplicaSet{
		Name: key.Name + "-rs", Namespace: key.Namespace, UID: types.UID("rs-" + key.String()), Labels: map[string]string{instanceLabel: key.Name},
	}
	if err := controllerutil.SetControllerReference(&dep, rs, c.Scheme()); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	for i := range engines {
		pod := &corev1.Pod{
			Name: fmt.Sprintf("%s-%d", key.Name, i), Namespace: key.Namespace, Labels: map[string]string{instanceLabel: key.Name},
			Status: corev1.PodStatus{PodIP: "::1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
		if err := controllerutil.SetControllerReference(rs, pod, c.Scheme()); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
}

// A reconcile must come back at once however long the engines take, and collect the reading when it has finished.
// Mutation that must turn this red: read the engines inside Reconcile when r.reads is set.
func TestAReconcileDoesNotWaitForItsEngines(t *testing.T) {
	ctx := context.Background()
	scheme := engineReadsScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	signals := &heldSignals{release: make(chan struct{}), sample: EngineSample{Waiting: 7, KVCacheUsage: 0.9}}
	var mu sync.Mutex
	clock := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme, Signals: signals, Now: now, reads: newEngineReads()}
	key := types.NamespacedName{Namespace: "team-a", Name: "slow"}
	autoscaledWithEngines(t, c, r, key, 1)
	// drain waits for the reading of the engines above to finish.
	drain := func() {
		t.Helper()
		select {
		case <-r.reads.events:
		case <-time.After(5 * time.Second):
			t.Fatal("no reading finished")
		}
	}
	mu.Lock()
	clock = clock.Add(autoscaleInterval)
	mu.Unlock()

	started := time.Now()
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > time.Second {
		t.Fatalf("the reconcile took %s while its engine had not answered", took)
	}
	var dep appsv1.Deployment
	if err := c.Get(ctx, key, &dep); err != nil {
		t.Fatal(err)
	}
	if *dep.Spec.Replicas != 1 {
		t.Fatalf("replicas = %d before any engine answered", *dep.Spec.Replicas)
	}

	close(signals.release)
	drain()
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, &dep); err != nil {
		t.Fatal(err)
	}
	if *dep.Spec.Replicas != 4 {
		t.Fatalf("replicas = %d after the reading finished, want the 4 that seven waiting on one engine asks for", *dep.Spec.Replicas)
	}
	var infd platformv1.InferenceDeployment
	if err := c.Get(ctx, key, &infd); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(infd.Status.Conditions, platformv1.ConditionScalingActive); cond == nil || cond.Reason != reasonSignalsRead {
		t.Fatalf("ScalingActive = %+v, want %s", cond, reasonSignalsRead)
	}
}

// One namespace's slow engines take that namespace's reading slots and nobody else's.
// Mutation that must turn this red: drop the per-namespace bound from engineReads.start.
func TestSlowEnginesOfOneNamespaceLeaveTheOthersTheirReadings(t *testing.T) {
	reads := newEngineReads()
	release := make(chan struct{})
	defer close(release)
	held := func(ctx context.Context) (autoscaleReading, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return autoscaleReading{}, ctx.Err()
	}
	started := 0
	for i := range 20 {
		if reads.start(types.NamespacedName{Namespace: "slow", Name: fmt.Sprintf("d%d", i)}, "", 1, time.Now, held) {
			started++
		}
	}
	if started != maxEngineReadsPerNamespace {
		t.Fatalf("%d of one namespace's 20 readings run at once, want %d", started, maxEngineReadsPerNamespace)
	}
	if !reads.start(types.NamespacedName{Namespace: "other", Name: "d"}, "", 1, time.Now, held) {
		t.Fatal("another namespace found no slot while one namespace's readings were held")
	}
	// A deployment that already has a reading in flight is not given a second.
	if !reads.start(types.NamespacedName{Namespace: "slow", Name: "d0"}, "", 1, time.Now, func(context.Context) (autoscaleReading, error) {
		t.Error("a second reading was started for a deployment that has one in flight")
		return autoscaleReading{}, nil
	}) {
		t.Fatal("a deployment with a reading in flight was told it has none")
	}
}

// One deployment's reading takes as long as its slowest engines, not as long as all of them together, and ends at its deadline.
// Mutation that must turn this red: read the engines one after another in readEngines.
func TestOneDeploymentsEnginesAreReadSideBySideAndUnderADeadline(t *testing.T) {
	scheme := engineReadsScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	signals := &heldSignals{release: make(chan struct{})}
	r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme, Signals: signals}
	key := types.NamespacedName{Namespace: "team-a", Name: "wide"}
	close(signals.release)
	autoscaledWithEngines(t, c, r, key, 64)
	var infd platformv1.InferenceDeployment
	var dep appsv1.Deployment
	if err := c.Get(context.Background(), key, &infd); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), key, &dep); err != nil {
		t.Fatal(err)
	}

	// Engines that never answer: the reading ends when its deadline does, with an error that holds the replicas.
	signals.release = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := r.readEngines(ctx, &infd, &dep)
	if took := time.Since(started); err == nil || took > 2*time.Second {
		t.Fatalf("64 silent engines: err %v after %s, want an error at the 300ms deadline", err, took)
	}
	// Read one after another the peak would be 1, whatever the constant says.
	if peak := signals.peak.Load(); peak <= 1 || peak != engineReadParallelism {
		t.Fatalf("at most %d engines were read at once, want %d", peak, engineReadParallelism)
	}
}

// failFirst fails the engine named in bad at once and holds every other engine until its context ends.
type failFirst struct{ bad string }

func (f failFirst) Read(ctx context.Context, pod *corev1.Pod, _ int32) (EngineSample, error) {
	if pod.Name == f.bad {
		return EngineSample{}, fmt.Errorf("connection refused")
	}
	<-ctx.Done()
	return EngineSample{}, ctx.Err()
}

// One failed engine voids the reading, so the reading ends there and names that engine, not the ones it cancelled.
// Mutation that must turn this red: drop the cancel from the first failure in readEngines.
func TestAFailedEngineEndsItsDeploymentsReading(t *testing.T) {
	scheme := engineReadsScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme, Signals: &fakeSignals{sample: EngineSample{}}}
	key := types.NamespacedName{Namespace: "team-a", Name: "mixed"}
	autoscaledWithEngines(t, c, r, key, 8)
	var infd platformv1.InferenceDeployment
	var dep appsv1.Deployment
	if err := c.Get(context.Background(), key, &infd); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(context.Background(), key, &dep); err != nil {
		t.Fatal(err)
	}
	r.Signals = failFirst{bad: "mixed-5"}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := time.Now()
	_, err := r.readEngines(ctx, &infd, &dep)
	if took := time.Since(started); took > time.Second {
		t.Fatalf("the reading went on for %s after one engine had failed", took)
	}
	if err == nil || err.Error() != "read engine mixed-5: connection refused" {
		t.Fatalf("err = %v, want the engine that failed", err)
	}
}

// A count outside the bounds is moved without a reading, and a reading of an earlier spec is not applied to this one.
// Mutation that must turn this red: return no decision whenever no reading was collected, or drop the generation check.
func TestBoundsAndSpecChangesDoNotWaitForOrTrustAnEarlierReading(t *testing.T) {
	ctx := context.Background()
	scheme := engineReadsScheme(t)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	signals := &heldSignals{release: make(chan struct{}), sample: EngineSample{Waiting: 70, KVCacheUsage: 0.9}}
	var mu sync.Mutex
	clock := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func() { mu.Lock(); clock = clock.Add(autoscaleInterval); mu.Unlock() }
	r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme, Signals: signals, Now: now, reads: newEngineReads()}
	key := types.NamespacedName{Namespace: "team-a", Name: "bounded"}
	autoscaledWithEngines(t, c, r, key, 1)
	reconcileOnce := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	replicas := func() int32 {
		t.Helper()
		var dep appsv1.Deployment
		if err := c.Get(ctx, key, &dep); err != nil {
			t.Fatal(err)
		}
		return *dep.Spec.Replicas
	}
	// Someone scales the Deployment past the ceiling while every reading slot of the namespace is taken.
	var dep appsv1.Deployment
	if err := c.Get(ctx, key, &dep); err != nil {
		t.Fatal(err)
	}
	dep.Spec.Replicas = new(int32(9))
	if err := c.Update(ctx, &dep); err != nil {
		t.Fatal(err)
	}
	var infd platformv1.InferenceDeployment
	if err := c.Get(ctx, key, &infd); err != nil {
		t.Fatal(err)
	}
	infd.Spec.Autoscaling.MaxReplicas = 3
	infd.Generation = 2
	if err := c.Update(ctx, &infd); err != nil {
		t.Fatal(err)
	}
	hold := make(chan struct{})
	for i := range maxEngineReadsPerNamespace {
		r.reads.start(types.NamespacedName{Namespace: key.Namespace, Name: fmt.Sprintf("other-%d", i)}, "", 1, now,
			func(context.Context) (autoscaleReading, error) { <-hold; return autoscaleReading{}, nil })
	}
	advance()
	reconcileOnce()
	if got := replicas(); got != 3 {
		t.Fatalf("replicas = %d with no reading slot free, want the ceiling of 3 applied at once", got)
	}
	close(hold)

	// A reading starts at generation 2, the spec changes to generation 3 while it is out, and it comes back.
	for range maxEngineReadsPerNamespace {
		<-r.reads.events
	}
	advance()
	reconcileOnce()
	if err := c.Get(ctx, key, &infd); err != nil {
		t.Fatal(err)
	}
	infd.Spec.Autoscaling.MaxReplicas = 64
	infd.Generation = 3
	if err := c.Update(ctx, &infd); err != nil {
		t.Fatal(err)
	}
	// Past the scale-up cooldown, so only the generation stands between this reading and a scale-up.
	for range 4 {
		advance()
	}
	close(signals.release)
	select {
	case <-r.reads.events:
	case <-time.After(5 * time.Second):
		t.Fatal("no reading finished")
	}
	reconcileOnce()
	if got := replicas(); got != 3 {
		t.Fatalf("replicas = %d: a reading taken for the previous spec was applied to this one", got)
	}
}

// Many engines are read at once and they are tenant code, so what one exposition can make the manager hold is bounded.
// Mutation that must turn this red: keep every line, or drop the bound on what is kept.
func TestOnlyTheAutoscalingSeriesOfAnExpositionAreKept(t *testing.T) {
	wanted := "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 3\n# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc{model_name=\"a\"} 0.5\n"
	long := "other_total{pad=\"" + strings.Repeat("x", 10_000) + "\"} 1\n"
	kept, err := autoscaleSeries(strings.NewReader(long + wanted + strings.Repeat("other_total 1\n", 10_000)))
	if err != nil || string(kept) != wanted {
		t.Fatalf("kept %d bytes, err %v, want only the %d bytes of the two series", len(kept), err, len(wanted))
	}
	if _, err := autoscaleSeries(strings.NewReader(strings.Repeat("vllm:num_requests_waiting 1\n", 10_000))); err == nil {
		t.Error("an exposition of nothing but the wanted series was kept without a bound")
	}
	if _, err := autoscaleSeries(strings.NewReader(wanted + "other_tot")); err == nil {
		t.Error("an exposition cut inside a line was read as whole")
	}
}
