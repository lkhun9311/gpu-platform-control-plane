package controller

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

func renderEngineWith(t *testing.T, liveness bool, infd *platformv1.InferenceDeployment, onto *appsv1.Deployment) corev1.Container {
	t.Helper()
	(&InferenceDeploymentReconciler{EngineLivenessProbe: liveness}).mutateDeployment(infd, onto, "", engineCache{})
	return onto.Spec.Template.Spec.Containers[0]
}

// Off, an engine is rendered as it always was, and the flag adds the probe and changes nothing else.
// Mutation that turns this red: render the probe whatever the flag says.
func TestTheLivenessProbeIsRenderedOnlyWhenAskedFor(t *testing.T) {
	infd := experimentalInfD(platformv1.AsyncSchedulingDisabled)
	dep := &appsv1.Deployment{}
	off := renderEngineWith(t, false, infd, dep)
	if off.LivenessProbe != nil {
		t.Fatalf("the default rendering has a liveness probe: %v", off.LivenessProbe)
	}
	on := renderEngineWith(t, true, infd, dep)
	if on.LivenessProbe == nil {
		t.Fatal("the flag rendered no liveness probe")
	}
	// Turning the flag off takes the probe away again from the Deployment it was written to.
	again := renderEngineWith(t, false, infd, dep)
	if again.LivenessProbe != nil {
		t.Fatal("the probe stayed after the flag was turned off")
	}
	on.LivenessProbe = nil
	if !equality.Semantic.DeepEqual(on, off) {
		t.Fatalf("the flag changed more than the probe:\n%v\n%v", on, off)
	}
}

// A late engine leaves the Service before anything restarts it, and a loading one is not probed at all.
// Mutation that turns this red: give the liveness probe the readiness probe's own period and timeout.
func TestTheLivenessProbeGivesUpLaterThanReadiness(t *testing.T) {
	c := renderEngineWith(t, true, experimentalInfD(platformv1.AsyncSchedulingDisabled), &appsv1.Deployment{})
	live, ready, startup := c.LivenessProbe.DeepCopy(), c.ReadinessProbe.DeepCopy(), c.StartupProbe
	writeProbeDefaults(live)
	writeProbeDefaults(ready)
	if startup == nil {
		t.Fatal("without a startup probe the liveness probe would run during the model's load")
	}
	if !equality.Semantic.DeepEqual(live.ProbeHandler, ready.ProbeHandler) {
		t.Fatalf("liveness asks %v and readiness %v", live.ProbeHandler, ready.ProbeHandler)
	}
	// An engine freezes somewhere inside a period, so giving up takes one period more or less.
	soonest := func(p *corev1.Probe) int32 { return (p.FailureThreshold-1)*p.PeriodSeconds + p.TimeoutSeconds }
	latest := func(p *corev1.Probe) int32 { return soonest(p) + p.PeriodSeconds }
	if soonest(live) != 25 || latest(live) != 35 || latest(ready) != 16 {
		t.Fatalf("liveness gives up after %d to %d s and readiness by %d s, want 25 to 35 and 16", soonest(live), latest(live), latest(ready))
	}
	if live.TimeoutSeconds <= ready.TimeoutSeconds || soonest(live) <= latest(ready) {
		t.Fatal("liveness must allow a later answer than readiness and give up after it")
	}
}
