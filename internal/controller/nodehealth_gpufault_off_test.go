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
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// With the fault path off, a fault it latched still holds the node: the taint stays, as the runbook keeps a faulted
// card out of service until it is repaired or acknowledged, and the status says why instead of Ready.
// Mutation that turns this red: drop the latched-fault branch from reflectGPUFault.
func TestALatchedFaultKeepsTheNodeQuarantinedWithTheFaultPathOff(t *testing.T) {
	g := newGFRig(t, false)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	g.r.GPUFault = nil
	g.reconcile()
	nh, node := g.state()
	if !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		t.Fatal("turning the fault path off removed the quarantine of a fault nobody repaired or acknowledged")
	}
	if nh.Status.Phase != phaseQuarantine || nh.Status.FaultSignal == nil || nh.Status.FaultSignal.Source != faultSourceDCGM {
		t.Fatalf("phase %s, fault signal %+v beside a gpu-fault taint; want Quarantine from dcgm", nh.Status.Phase, nh.Status.FaultSignal)
	}
	// The phase holds still across reconciles rather than passing through Ready each time.
	// The transition time is moved an hour back first.
	// Two reconciles usually land in the same second, and the fake client keeps whole seconds, so without this a pass
	// through Ready and back would leave the same value and the check below could not see it.
	old := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	nh.Status.LastTransitionTime = &old
	if err := g.c.Status().Update(context.Background(), nh); err != nil {
		t.Fatal(err)
	}
	before := nh.Status.LastTransitionTime
	g.reconcile()
	if nh, _ := g.state(); !nh.Status.LastTransitionTime.Equal(before) {
		t.Fatalf("lastTransitionTime moved from %v to %v on a reconcile that changed nothing", before, nh.Status.LastTransitionTime)
	}
}

// A gpu-fault taint an operator put on by hand with the fault path off, as the runbook describes, is left alone, and
// the node's phase follows its readiness as before.
func TestAHandPlacedGPUFaultTaintIsLeftAloneWithTheFaultPathOff(t *testing.T) {
	ctx := context.Background()
	g := newGFRig(t, false)
	g.r.GPUFault = nil
	_, node := g.state()
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: gpuFaultTaintKey, Effect: corev1.TaintEffectNoSchedule})
	if err := g.c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	nh, node := g.state()
	if !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		t.Fatal("a gpu-fault taint placed by hand was removed")
	}
	if nh.Status.Phase != phaseReady {
		t.Fatalf("phase %s for a Ready node with no latched fault, want Ready", nh.Status.Phase)
	}
}
