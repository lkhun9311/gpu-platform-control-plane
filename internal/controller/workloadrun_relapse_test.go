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
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// relapseRun drives one run over a NodeHealth whose phase the steps set, and returns the run when the window has closed.
func relapseRun(t *testing.T, steps []string) *platformv1.WorkloadRun {
	t.Helper()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := &platformv1.NodeHealth{Name: "n1", UID: "nh-uid"}
	node.Status.Phase = "Ready"
	run := &platformv1.WorkloadRun{
		Name: "run", Namespace: "default", Generation: 1,
		Spec: platformv1.WorkloadRunSpec{
			Scenario: "DegradedNode", Target: platformv1.WorkloadRunTarget{Kind: "NodeHealth", Name: "n1"},
			ObservationWindowSeconds: 60, RecoversWithinSeconds: 30,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, run).
		WithStatusSubresource(&platformv1.WorkloadRun{}, &platformv1.NodeHealth{}).Build()
	now := time.Unix(1_700_000_000, 0)
	r := &WorkloadRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return now }}
	key := types.NamespacedName{Name: "run", Namespace: "default"}
	// One step every 5s, and the last named phase holds until the window closes at 60s.
	for i := range 13 {
		if i > 0 {
			now = now.Add(5 * time.Second)
		}
		var n platformv1.NodeHealth
		if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, &n); err != nil {
			t.Fatal(err)
		}
		n.Status.Phase = steps[min(i, len(steps)-1)]
		if err := c.Status().Update(ctx, &n); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	var got platformv1.WorkloadRun
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != platformv1.WorkloadRunComplete {
		t.Fatalf("the run did not complete: %s %s", got.Status.Phase, got.Status.Reason)
	}
	return &got
}

// A target that returns in time and fails again keeps the verdict its first return earned, with the second failure
// recorded beside it.
// Mutation that must turn this red: stop setting relapsedAtSeconds in record, or drop it from the reason.
func TestARelapseIsRecordedBesideTheVerdictItDoesNotChange(t *testing.T) {
	// Down at 5s, back at 10s, down again from 15s to the end of the window.
	got := relapseRun(t, []string{"Ready", "Quarantine", "Ready", "Quarantine"})
	if got.Status.Verdict != platformv1.VerdictRecovered || got.Status.RecoveredAtSeconds == nil || *got.Status.RecoveredAtSeconds != 10 {
		t.Fatalf("verdict %s recoveredAt %v: the definition of Recovered is the first return to health inside the deadline, and it changed",
			got.Status.Verdict, got.Status.RecoveredAtSeconds)
	}
	if at := got.Status.RelapsedAtSeconds; at == nil || *at != 15 {
		t.Fatalf("relapsedAtSeconds = %v, want 15: the target was down again from 15s to the end and the status does not say so", at)
	}
	if !strings.Contains(got.Status.Reason, "observed Ready at 10s, within the declared 30s") ||
		!strings.Contains(got.Status.Reason, "observed unhealthy again at 15s") {
		t.Fatalf("reason = %q, want the recovery and the relapse both named", got.Status.Reason)
	}

	// Only the first relapse is kept, as only the first recovery is.
	got = relapseRun(t, []string{"Ready", "Quarantine", "Ready", "Quarantine", "Ready", "Quarantine"})
	if at := got.Status.RelapsedAtSeconds; at == nil || *at != 15 {
		t.Fatalf("relapsedAtSeconds = %v after two relapses, want the first at 15", at)
	}
}

// A recovery that holds says nothing about a relapse.
func TestARecoveryThatHoldsRecordsNoRelapse(t *testing.T) {
	got := relapseRun(t, []string{"Ready", "Quarantine", "Ready"})
	if got.Status.Verdict != platformv1.VerdictRecovered || got.Status.RelapsedAtSeconds != nil ||
		got.Status.Reason != "observed Ready at 10s, within the declared 30s" {
		t.Fatalf("verdict %s relapsedAt %v reason %q", got.Status.Verdict, got.Status.RelapsedAtSeconds, got.Status.Reason)
	}
	// A failure that never comes back is not a relapse either: there was no recovery to fall from.
	got = relapseRun(t, []string{"Ready", "Quarantine"})
	if got.Status.Verdict != platformv1.VerdictNotRecovered || got.Status.RelapsedAtSeconds != nil {
		t.Fatalf("verdict %s relapsedAt %v", got.Status.Verdict, got.Status.RelapsedAtSeconds)
	}
}

// The relapse is read from the trail, so it is the trail's first one whenever the field came to exist, and a sample
// from after the window is not one.
// Mutation that must turn this red: return the last unhealthy observation, or drop the window bound.
func TestTheRelapseIsTheTrailsFirstInsideTheWindow(t *testing.T) {
	obs := func(at int32, healthy bool) platformv1.WorkloadRunObservation {
		state := "Quarantine"
		if healthy {
			state = "Ready"
		}
		return platformv1.WorkloadRunObservation{ElapsedSeconds: at, State: state, Healthy: healthy}
	}
	run := &platformv1.WorkloadRun{Spec: platformv1.WorkloadRunSpec{ObservationWindowSeconds: 62, RecoversWithinSeconds: 30}}
	run.Status.RecoveredAtSeconds = new(int32(10))
	// A run observed by a controller without the field: recovered at 10s, down at 15s, back at 20s, down at 40s.
	run.Status.ObservedUnhealthy = true
	run.Status.Observations = []platformv1.WorkloadRunObservation{obs(0, true), obs(5, false), obs(10, true), obs(15, false), obs(20, true), obs(40, false), obs(45, true)}
	if at := firstRelapse(run); at == nil || *at != 15 {
		t.Fatalf("relapse = %v, want the trail's first at 15", at)
	}
	// The next sample names it even when the target is healthy by then and never fails again.
	(&WorkloadRunReconciler{}).record(run, time.Time{}, "Ready", true)
	if at := run.Status.RelapsedAtSeconds; at == nil || *at != 15 {
		t.Fatalf("relapsedAtSeconds = %v after a healthy sample over a trail that holds a relapse at 15", at)
	}
	// The failure before the recovery is what was recovered from, not a relapse.
	run.Status.Observations = []platformv1.WorkloadRunObservation{obs(0, true), obs(5, false), obs(10, true)}
	if at := firstRelapse(run); at != nil {
		t.Fatalf("relapse = %d for a recovery that held", *at)
	}
	// The closing poll of a 62s window lands at 65s, and a failure first seen there is outside the window.
	run.Status.Observations = append(run.Status.Observations, obs(65, false))
	if at := firstRelapse(run); at != nil {
		t.Fatalf("relapse = %d, from a sample after the %ds window", *at, run.Spec.ObservationWindowSeconds)
	}
	run.Status.RecoveredAtSeconds = nil
	if at := firstRelapse(run); at != nil {
		t.Fatalf("relapse = %d without a recovery", *at)
	}
}
