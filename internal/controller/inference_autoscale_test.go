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
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// testScaling is the lab's policy: up to 4 engines, 2 waiting per engine, 80% KV cache, a 60-second scale-down window.
func testScaling() *platformv1.InferenceAutoscaling {
	return &platformv1.InferenceAutoscaling{
		MinReplicas: 1, MaxReplicas: 4, TargetWaitingPerReplica: 2, TargetKVCacheUsagePercent: 80,
		ScaleUpCooldown:   &metav1.Duration{Duration: 15 * time.Second},
		ScaleDownCooldown: &metav1.Duration{Duration: 60 * time.Second},
		DrainSeconds:      30,
	}
}

var t0 = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

func TestAutoscaleScalesUpWhenTheQueueCrossesItsTarget(t *testing.T) {
	// One engine with six waiting against a target of two asks for three.
	d := decideReplicas(testScaling(), nil, 1, autoscaleReading{engines: 1, waiting: 6, kvMean: 0.5}, nil, t0, 1)
	if d.replicas != 3 {
		t.Fatalf("replicas = %d, want 3", d.replicas)
	}
	if d.status.LastScaleTime == nil || !d.status.LastScaleTime.Time.Equal(t0) {
		t.Fatalf("lastScaleTime = %v, want %v", d.status.LastScaleTime, t0)
	}
	// The ceiling holds whatever the queue asks for.
	d = decideReplicas(testScaling(), nil, 1, autoscaleReading{engines: 1, waiting: 100}, nil, t0, 1)
	if d.replicas != 4 {
		t.Fatalf("replicas = %d, want maxReplicas 4", d.replicas)
	}
}

// The fail-safe rule: a reading that failed must not count as zero load, or an outage of the metrics would remove engines under load.
func TestAutoscaleHoldsTheReplicasWhenTheEnginesCannotBeRead(t *testing.T) {
	since := metav1.NewTime(t0.Add(-10 * time.Minute))
	prev := &platformv1.InferenceAutoscalingStatus{ScaleDownSince: &since, ScaleDownTo: 1}
	d := decideReplicas(testScaling(), prev, 3, autoscaleReading{}, errors.New("connection refused"), t0, 1)
	if d.replicas != 3 {
		t.Fatalf("replicas = %d, want the 3 it had", d.replicas)
	}
	if d.condition.Status != metav1.ConditionFalse || d.condition.Reason != reasonMetricsUnavailable {
		t.Fatalf("condition = %s/%s, want False/%s", d.condition.Status, d.condition.Reason, reasonMetricsUnavailable)
	}
	if !strings.Contains(d.condition.Message, "connection refused") {
		t.Fatalf("condition message %q does not say why", d.condition.Message)
	}
	// A pending scale-down whose window had already passed must restart after the outage rather than fire on the first good reading.
	if d.status.ScaleDownSince != nil {
		t.Fatalf("scaleDownSince = %v, want it cleared by the failed reading", d.status.ScaleDownSince)
	}
}

func TestAutoscaleScalesDownOnlyAfterTheCooldownAndToTheHighestCountAskedFor(t *testing.T) {
	as := testScaling()
	last := metav1.NewTime(t0.Add(-time.Hour))
	prev := &platformv1.InferenceAutoscalingStatus{LastScaleTime: &last}
	idle := autoscaleReading{engines: 3, waiting: 0, kvMean: 0}
	half := autoscaleReading{engines: 3, waiting: 0, kvMean: 0.5}

	d := decideReplicas(as, prev, 3, idle, nil, t0, 1)
	if d.replicas != 3 || d.status.ScaleDownSince == nil || d.status.ScaleDownTo != 1 {
		t.Fatalf("first quiet reading: replicas %d since %v to %d, want 3 pending toward 1", d.replicas, d.status.ScaleDownSince, d.status.ScaleDownTo)
	}
	// Half the KV cache on three engines asks for two, which raises the floor of the pending scale-down.
	d = decideReplicas(as, &d.status, 3, half, nil, t0.Add(30*time.Second), 1)
	if d.replicas != 3 || d.status.ScaleDownTo != 2 {
		t.Fatalf("second reading: replicas %d to %d, want 3 pending toward 2", d.replicas, d.status.ScaleDownTo)
	}
	d = decideReplicas(as, &d.status, 3, idle, nil, t0.Add(59*time.Second), 1)
	if d.replicas != 3 {
		t.Fatalf("before the cooldown: replicas %d, want 3", d.replicas)
	}
	d = decideReplicas(as, &d.status, 3, idle, nil, t0.Add(60*time.Second), 1)
	if d.replicas != 2 {
		t.Fatalf("after the cooldown: replicas %d, want 2, the highest count asked for in the window", d.replicas)
	}
	if d.status.ScaleDownSince != nil {
		t.Fatalf("scaleDownSince = %v, want it cleared by the scale", d.status.ScaleDownSince)
	}
}

func TestAutoscaleRestartsTheScaleDownWindowWhenOneReadingAsksForTheCurrentCount(t *testing.T) {
	as := testScaling()
	d := decideReplicas(as, nil, 2, autoscaleReading{engines: 2}, nil, t0, 1)
	d = decideReplicas(as, &d.status, 2, autoscaleReading{engines: 2, kvMean: 0.8}, nil, t0.Add(30*time.Second), 1)
	if d.status.ScaleDownSince != nil {
		t.Fatalf("a reading at the current count left the window open since %v", d.status.ScaleDownSince)
	}
	d = decideReplicas(as, &d.status, 2, autoscaleReading{engines: 2}, nil, t0.Add(61*time.Second), 1)
	if d.replicas != 2 {
		t.Fatalf("replicas %d, want 2: the window restarted 31 seconds ago", d.replicas)
	}
}

// Running streams fill the KV cache while the queue is empty, and removing their engine is what the drain exists to soften, not to invite.
func TestAutoscaleKeepsEnginesWhoseKVCacheIsInUseWhileTheQueueIsEmpty(t *testing.T) {
	d := decideReplicas(testScaling(), nil, 3, autoscaleReading{engines: 3, waiting: 0, kvMean: 0.78}, nil, t0, 1)
	if d.replicas != 3 || d.status.ScaleDownSince != nil {
		t.Fatalf("replicas %d pending %v, want 3 with nothing pending", d.replicas, d.status.ScaleDownSince)
	}
}

func TestAutoscaleDoesNotScaleDownWhileEnginesAreStarting(t *testing.T) {
	d := decideReplicas(testScaling(), nil, 4, autoscaleReading{engines: 2, waiting: 0, kvMean: 0}, nil, t0, 1)
	if d.replicas != 4 || d.status.ScaleDownSince != nil {
		t.Fatalf("replicas %d pending %v, want 4 with nothing pending", d.replicas, d.status.ScaleDownSince)
	}
}

func TestAutoscaleWaitsForTheScaleUpCooldown(t *testing.T) {
	last := metav1.NewTime(t0.Add(-10 * time.Second))
	prev := &platformv1.InferenceAutoscalingStatus{LastScaleTime: &last}
	busy := autoscaleReading{engines: 2, waiting: 8}
	d := decideReplicas(testScaling(), prev, 2, busy, nil, t0, 1)
	if d.replicas != 2 {
		t.Fatalf("replicas %d, want 2 within the 15-second cooldown", d.replicas)
	}
	d = decideReplicas(testScaling(), prev, 2, busy, nil, t0.Add(5*time.Second), 1)
	if d.replicas != 4 {
		t.Fatalf("replicas %d, want 4 once the cooldown passed", d.replicas)
	}
}

func TestAutoscaleIgnoresASignalWithinTheTolerance(t *testing.T) {
	// 81% against 80% on two engines would otherwise ask for a third.
	d := decideReplicas(testScaling(), nil, 2, autoscaleReading{engines: 2, kvMean: 0.81}, nil, t0, 1)
	if d.replicas != 2 {
		t.Fatalf("replicas %d, want 2", d.replicas)
	}
}

func TestAutoscaleMovesACountOutsideTheBoundsEvenWithoutSignals(t *testing.T) {
	d := decideReplicas(testScaling(), nil, 9, autoscaleReading{}, errors.New("down"), t0, 1)
	if d.replicas != 4 {
		t.Fatalf("replicas %d, want maxReplicas 4", d.replicas)
	}
	// The clamp needs no reading, but the condition must not claim one was taken (codex review).
	if d.condition.Status != metav1.ConditionFalse || d.condition.Reason != reasonMetricsUnavailable {
		t.Fatalf("condition = %s/%s, want False/%s", d.condition.Status, d.condition.Reason, reasonMetricsUnavailable)
	}
}

func TestParseEngineSample(t *testing.T) {
	good := `# TYPE vllm:num_requests_waiting gauge
vllm:num_requests_waiting{model_name="a"} 3
vllm:num_requests_waiting{model_name="b"} 2
# TYPE vllm:kv_cache_usage_perc gauge
vllm:kv_cache_usage_perc{model_name="a"} 0.25
vllm:kv_cache_usage_perc{model_name="b"} 0.75
`
	s, err := parseEngineSample(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	if s.Waiting != 5 || s.KVCacheUsage != 0.75 {
		t.Fatalf("sample = %+v, want waiting 5 and the fullest usage 0.75", s)
	}
	v0 := "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 1\n# TYPE vllm:gpu_cache_usage_perc gauge\nvllm:gpu_cache_usage_perc 0.5\n"
	if s, err := parseEngineSample(strings.NewReader(v0)); err != nil || s.KVCacheUsage != 0.5 {
		t.Fatalf("the pre-rename usage series: %+v, %v", s, err)
	}
	for name, body := range map[string]string{
		"no waiting":     "# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 0.5\n",
		"no usage":       "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 1\n",
		"usage above 1":  "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 1\n# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 1.5\n",
		"waiting is NaN": "# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting NaN\n# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 0.5\n",
	} {
		if _, err := parseEngineSample(strings.NewReader(body)); err == nil {
			t.Errorf("%s: parsed without error, and the caller would have scaled on it", name)
		}
	}
}

// An engine is used because a Recreate engine is the one kind of deployment left with no drain once autoscaling goes.
func TestDrainIsRenderedWithinTheGPUPodGraceCapAndRemovedWithAutoscaling(t *testing.T) {
	infd := engineInfD(platformv1.AdmissionModeOff)
	infd.Spec.Autoscaling = testScaling()
	infd.Spec.Autoscaling.DrainSeconds = 90
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server"}}
	applyDrain(infd, dep)
	grace := *dep.Spec.Template.Spec.TerminationGracePeriodSeconds
	// The CRD's maximum drain must still render a Pod the GPU Pod webhook admits.
	if grace != 120 || grace > 120 {
		t.Fatalf("grace = %d, want 120, the webhook's cap", grace)
	}
	pre := dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop
	if pre == nil || pre.Sleep == nil || pre.Sleep.Seconds != 90 {
		t.Fatalf("preStop = %+v, want a 90-second sleep", pre)
	}

	infd.Spec.Autoscaling = nil
	applyDrain(infd, dep)
	if dep.Spec.Template.Spec.Containers[0].Lifecycle != nil || *dep.Spec.Template.Spec.TerminationGracePeriodSeconds != defaultGraceSeconds {
		t.Fatalf("the drain outlived autoscaling: %+v", dep.Spec.Template.Spec)
	}
	if _, ok := dep.Spec.Template.Annotations[drainAnnotation]; ok {
		t.Fatal("the drain annotation outlived autoscaling")
	}
}

// The preStop sleep ends in SIGTERM, and vLLM aborts every running stream at once then unless --shutdown-timeout is set.
// So the time the grace period leaves after the drain protected nothing until the engine was told to use it.
// An engine that never drains keeps the arguments it was measured with.
// Mutation that turns this red: render no --shutdown-timeout, one as long as the grace period leaves, or one for every engine.
func TestADrainingEngineFinishesItsStreamsBeforeTheKubeletKillsIt(t *testing.T) {
	timeout := func(infd *platformv1.InferenceDeployment) (int, bool) {
		for _, a := range vllmArgs(infd, vllmProfiles[platformv1.VLLMProfileV0271A10G]) {
			if v, ok := strings.CutPrefix(a, "--shutdown-timeout="); ok {
				n, err := strconv.Atoi(v)
				if err != nil {
					t.Fatal(err)
				}
				return n, true
			}
		}
		return 0, false
	}
	scaled := engineInfD(platformv1.AdmissionModeOff)
	scaled.Spec.Autoscaling = testScaling()
	surging := engineInfD(platformv1.AdmissionModeOff)
	surging.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
	for name, infd := range map[string]*platformv1.InferenceDeployment{"autoscaled": scaled, "surging": surging} {
		dep := &appsv1.Deployment{}
		dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server"}}
		applyDrain(infd, dep)
		left := int(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds) - int(dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds)
		if n, ok := timeout(infd); !ok || n <= 0 || n >= left {
			t.Errorf("%s: --shutdown-timeout = %d (rendered %v), want some of the %d s the grace period leaves after the drain", name, n, ok, left)
		}
	}
	if n, ok := timeout(engineInfD(platformv1.AdmissionModeOff)); ok {
		t.Errorf("an engine that does not drain renders --shutdown-timeout=%d, which it was not measured with", n)
	}
}

// A finite but enormous gauge must scale up to the ceiling, not wrap negative and fall to the floor (codex review).
func TestAutoscaleSaturatesAnEnormousSignalAtTheCeiling(t *testing.T) {
	d := decideReplicas(testScaling(), nil, 2, autoscaleReading{engines: 2, waiting: 1e15}, nil, t0, 1)
	if d.replicas != 4 {
		t.Fatalf("replicas = %d, want maxReplicas 4", d.replicas)
	}
	if d.status.WaitingRequests <= 0 {
		t.Fatalf("waitingRequests = %d, want it saturated, not wrapped", d.status.WaitingRequests)
	}
}

// An engine runs tenant code, so a redirect from its /metrics must not be followed with the manager's identity (codex review).
func TestEngineReaderRefusesARedirect(t *testing.T) {
	followed := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed = true
		_, _ = w.Write([]byte("# TYPE vllm:num_requests_waiting gauge\nvllm:num_requests_waiting 0\n" +
			"# TYPE vllm:kv_cache_usage_perc gauge\nvllm:kv_cache_usage_perc 0\n"))
	}))
	defer target.Close()
	engine := httptest.NewServer(http.RedirectHandler(target.URL+"/metrics", http.StatusFound))
	defer engine.Close()
	u, err := url.Parse(engine.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{Status: corev1.PodStatus{PodIP: u.Hostname()}}
	if _, err := defaultEngineSignalReader.Read(context.Background(), pod, int32(port)); err == nil {
		t.Fatal("a redirecting engine was read as a signal")
	}
	if followed {
		t.Fatal("the redirect was followed")
	}
}

// A server without an engine rolls with the apiserver's default RollingUpdate, so it drains like a surging engine.
// The model-release rehearsal saw 2 of 42 stable requests fail with 502 while such a server rolled with no drain.
// Mutation that turns this red: drop the case for a server without an engine from applyDrain.
func TestDrainIsRenderedForAServerWithoutAnEngine(t *testing.T) {
	infd := &platformv1.InferenceDeployment{Spec: platformv1.InferenceDeploymentSpec{
		Model: platformv1.InferenceModel{Name: "stub-chat", StorageURI: "stub://profile/stub-chat/r1"},
		Image: "benchharness:model-release", Replicas: 1, Port: 8090}}
	dep := &appsv1.Deployment{}
	(&InferenceDeploymentReconciler{}).mutateDeployment(infd, dep, "", engineCache{})
	if dep.Spec.Strategy.Type != "" {
		t.Fatalf("strategy = %q, want the apiserver's default, which this drain is sized for", dep.Spec.Strategy.Type)
	}
	pre := dep.Spec.Template.Spec.Containers[0].Lifecycle
	if pre == nil || pre.PreStop == nil || pre.PreStop.Sleep == nil || pre.PreStop.Sleep.Seconds != surgeDrainSeconds {
		t.Fatalf("lifecycle = %+v, want a %d-second preStop sleep", pre, surgeDrainSeconds)
	}
	// The grace must outlast the sleep, or the kubelet kills the server before its own shutdown starts.
	if g := *dep.Spec.Template.Spec.TerminationGracePeriodSeconds; g != surgeDrainSeconds+drainShutdownSeconds {
		t.Fatalf("grace = %d, want %d", g, surgeDrainSeconds+drainShutdownSeconds)
	}
	if dep.Spec.Template.Annotations[drainAnnotation] != strconv.Itoa(surgeDrainSeconds) {
		t.Fatalf("drain annotation = %q", dep.Spec.Template.Annotations[drainAnnotation])
	}

	// Autoscaling's own drain replaces it, and removing autoscaling brings it back rather than leaving none.
	infd.Spec.Autoscaling = testScaling()
	infd.Spec.Autoscaling.DrainSeconds = 45
	applyDrain(infd, dep)
	if s := dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds; s != 45 {
		t.Fatalf("sleep under autoscaling = %d, want 45", s)
	}
	infd.Spec.Autoscaling = nil
	applyDrain(infd, dep)
	if s := dep.Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds; s != surgeDrainSeconds {
		t.Fatalf("sleep after autoscaling = %d, want %d", s, surgeDrainSeconds)
	}
}

// A surging engine that is not autoscaled drains too, or the engine a surge replaces is signalled while the Service may still send it requests.
// Mutation that turns this red: drop the surge case from applyDrain, or render it for Recreate as well.
func TestDrainIsRenderedForASurgeAndNotForRecreate(t *testing.T) {
	infd := engineInfD(platformv1.AdmissionModeOff)
	infd.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server"}}
	applyDrain(infd, dep)
	pre := dep.Spec.Template.Spec.Containers[0].Lifecycle
	if pre == nil || pre.PreStop == nil || pre.PreStop.Sleep == nil || pre.PreStop.Sleep.Seconds != surgeDrainSeconds {
		t.Fatalf("lifecycle = %+v, want a %d-second preStop sleep", pre, surgeDrainSeconds)
	}
	if g := *dep.Spec.Template.Spec.TerminationGracePeriodSeconds; g != surgeDrainSeconds+drainShutdownSeconds || g > 120 {
		t.Fatalf("grace = %d, want %d within the webhook's 120", g, surgeDrainSeconds+drainShutdownSeconds)
	}
	infd.Spec.Engine.Rollout = platformv1.EngineRolloutRecreate
	applyDrain(infd, dep)
	if dep.Spec.Template.Spec.Containers[0].Lifecycle != nil {
		t.Fatal("the drain outlived the surge")
	}
	// HoldCap renders Recreate whatever rollout says, so it must not drain either.
	held := engineInfD(platformv1.AdmissionModeHoldCap)
	held.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
	dep = &appsv1.Deployment{}
	dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server"}}
	applyDrain(held, dep)
	if dep.Spec.Template.Spec.Containers[0].Lifecycle != nil {
		t.Fatal("a HoldCap engine rendered Recreate was given a surge's drain")
	}
}
