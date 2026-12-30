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

// windowRun drives one run over a NodeHealth, one step every 5s, and returns the run after the last step.
func windowRun(t *testing.T, window, deadline int32, steps []string) *platformv1.WorkloadRun {
	t.Helper()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := &platformv1.NodeHealth{Name: "n1", UID: "nh-uid"}
	node.Status.Phase = steps[0]
	run := &platformv1.WorkloadRun{
		Name: "run", Namespace: "default", Generation: 1,
		Spec: platformv1.WorkloadRunSpec{
			Scenario: "DegradedNode", Target: platformv1.WorkloadRunTarget{Kind: "NodeHealth", Name: "n1"},
			ObservationWindowSeconds: window, RecoversWithinSeconds: deadline,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node, run).
		WithStatusSubresource(&platformv1.WorkloadRun{}, &platformv1.NodeHealth{}).Build()
	now := time.Unix(1_700_000_000, 0)
	r := &WorkloadRunReconciler{Client: c, Scheme: scheme, Now: func() time.Time { return now }}
	key := types.NamespacedName{Name: "run", Namespace: "default"}
	for i, phase := range steps {
		if i > 0 {
			now = now.Add(5 * time.Second)
		}
		var n platformv1.NodeHealth
		if err := c.Get(ctx, types.NamespacedName{Name: "n1"}, &n); err != nil {
			t.Fatal(err)
		}
		n.Status.Phase = phase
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
	return &got
}

func lastObservation(t *testing.T, run *platformv1.WorkloadRun) platformv1.WorkloadRunObservation {
	t.Helper()
	if len(run.Status.Observations) == 0 {
		t.Fatal("the trail is empty")
	}
	return run.Status.Observations[len(run.Status.Observations)-1]
}

// The poll that closes a run lands past the window whenever the window is not a multiple of the poll interval.
// What that poll reads is kept in the trail and decides nothing, because the run declared the window it would judge.
// Mutation that must turn this red: let record count an unhealthy reading whatever its time.
func TestAFailureReadAfterTheWindowIsRecordedAndDoesNotDecideTheRun(t *testing.T) {
	// Healthy at 0s and 5s, and unhealthy when the closing poll reads it at 10s, past the 7s window.
	got := windowRun(t, 7, 5, []string{"Ready", "Ready", "Degraded"})
	if got.Status.Phase != platformv1.WorkloadRunRefused || got.Status.Verdict != "" {
		t.Fatalf("phase %s verdict %q reason %q: nothing failed inside the window, so there is no recovery to judge",
			got.Status.Phase, got.Status.Verdict, got.Status.Reason)
	}
	if got.Status.ObservedUnhealthy || got.Status.RecoveredAtSeconds != nil || got.Status.RelapsedAtSeconds != nil {
		t.Fatalf("observedUnhealthy %v recoveredAt %v relapsedAt %v, want none of them set by a reading after the window",
			got.Status.ObservedUnhealthy, got.Status.RecoveredAtSeconds, got.Status.RelapsedAtSeconds)
	}
	if !strings.Contains(got.Status.Reason, "never observed unhealthy during the 7s window") {
		t.Fatalf("reason = %q", got.Status.Reason)
	}
	if o := lastObservation(t, got); o.ElapsedSeconds != 10 || o.Healthy || o.State != "Degraded" {
		t.Fatalf("last observation %+v, want the reading at 10s kept in the trail", o)
	}
}

// The same holds for a return to health: one first read after the window is not a recovery the run observed.
// Mutation that must turn this red: let record credit a recovery whatever its time.
func TestARecoveryReadAfterTheWindowIsRecordedAndIsNotCredited(t *testing.T) {
	// Unhealthy at 0s and 5s, and healthy when the closing poll reads it at 10s, past the 7s window.
	got := windowRun(t, 7, 7, []string{"Degraded", "Degraded", "Ready"})
	if got.Status.Phase != platformv1.WorkloadRunComplete || got.Status.Verdict != platformv1.VerdictNotRecovered {
		t.Fatalf("phase %s verdict %q reason %q", got.Status.Phase, got.Status.Verdict, got.Status.Reason)
	}
	if got.Status.RecoveredAtSeconds != nil {
		t.Fatalf("recoveredAtSeconds = %d, want none: the target was not seen healthy inside the window", *got.Status.RecoveredAtSeconds)
	}
	if got.Status.Reason != "never observed Ready during the 7s window" {
		t.Fatalf("reason = %q", got.Status.Reason)
	}
	if o := lastObservation(t, got); o.ElapsedSeconds != 10 || !o.Healthy {
		t.Fatalf("last observation %+v, want the reading at 10s kept in the trail", o)
	}
}

// A reading at the window's last second is inside it, as it is for a relapse.
func TestAReadingAtTheWindowsEndStillCounts(t *testing.T) {
	// Unhealthy for the first time exactly at 10s, the end of a 10s window.
	got := windowRun(t, 10, 5, []string{"Ready", "Ready", "Degraded"})
	if got.Status.Phase != platformv1.WorkloadRunComplete || got.Status.Verdict != platformv1.VerdictNotRecovered || !got.Status.ObservedUnhealthy {
		t.Fatalf("phase %s verdict %q observedUnhealthy %v reason %q", got.Status.Phase, got.Status.Verdict, got.Status.ObservedUnhealthy, got.Status.Reason)
	}
	// Healthy again exactly at 10s, the end of the window and the deadline.
	got = windowRun(t, 10, 10, []string{"Ready", "Degraded", "Ready"})
	if got.Status.Verdict != platformv1.VerdictRecovered || got.Status.RecoveredAtSeconds == nil || *got.Status.RecoveredAtSeconds != 10 {
		t.Fatalf("verdict %q recoveredAt %v reason %q", got.Status.Verdict, got.Status.RecoveredAtSeconds, got.Status.Reason)
	}
}
