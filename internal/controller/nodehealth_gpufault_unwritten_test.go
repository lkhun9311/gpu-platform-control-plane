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
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The taint goes on the node before the latch is written to the NodeHealth, and the two are separate writes.
// A latch whose write failed is still the latch at the next reconcile of the same operator process, so a reading
// that has changed meanwhile is judged against it and the taint stays.
// Mutation that must turn this red: stop remembering a latch whose write failed.
func TestALatchWhoseWriteFailedStillHoldsTheNode(t *testing.T) {
	failing := true
	funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		if _, ok := obj.(*platformv1.NodeHealth); ok && failing {
			return errors.New("the API server did not answer")
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
	g := servingRig(t, funcs)
	fault := faultAssessment(79, 0)

	g.scrape(fault)
	if _, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"}); err == nil {
		t.Fatal("the reconcile whose latch could not be written reported no error")
	}
	nh, node := g.state()
	if !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) || nh.Annotations[annGPUFaultFingerprint] != "" {
		t.Fatalf("after the failed write: taints %v fingerprint %q, want the taint on and no latch written",
			node.Spec.Taints, nh.Annotations[annGPUFaultFingerprint])
	}

	// An application Xid has replaced the fatal one before the retry, so the reading carries no fault and is not zero.
	g.now = g.now.Add(time.Second)
	g.scrape(faultAssessment(31, 0))
	failing = false
	g.reconcile()
	nh, node = g.state()
	if !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		t.Fatal("the taint came off although the card that faulted was never read clean")
	}
	if got := nh.Annotations[annGPUFaultFingerprint]; got != fault.Fingerprint() {
		t.Fatalf("fingerprint %q, want the latch %q written by the retry", got, fault.Fingerprint())
	}
	if nh.Annotations[annGPUFaultObservedAt] != gfT0.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("observed-at %q, want the time the fault was first read", nh.Annotations[annGPUFaultObservedAt])
	}
	if c := meta.FindStatusCondition(nh.Status.Conditions, conditionGPUHealthy); c == nil || c.Status != metav1.ConditionFalse {
		t.Fatalf("GPUHealthy = %+v, want False", c)
	}

	// Once written, the latch is released as any other is: by a reading of the card that is all zero.
	g.now = g.now.Add(time.Second)
	g.scrape(faultAssessment(0, 0))
	g.reconcile()
	nh, node = g.state()
	if slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) || nh.Annotations[annGPUFaultFingerprint] != "" {
		t.Fatalf("after a clean reading: taints %v fingerprint %q", node.Spec.Taints, nh.Annotations[annGPUFaultFingerprint])
	}
	if len(g.r.GPUFault.unwritten) != 0 {
		t.Fatalf("%d latch(es) still remembered after they were written", len(g.r.GPUFault.unwritten))
	}
}

// The same holds when the NodeHealth already carried a latch and the write that failed was of a longer one.
// Mutation that must turn this red: use a remembered latch only when the NodeHealth carries none.
func TestALongerLatchWhoseWriteFailedIsNotLostToTheOneAlreadyWritten(t *testing.T) {
	failing := false
	funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		if _, ok := obj.(*platformv1.NodeHealth); ok && failing {
			return errors.New("the API server did not answer")
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
	g := servingRig(t, funcs)
	scrape := func(body string) {
		g.now = g.now.Add(time.Second)
		o := scrapeOf(t, body)
		g.store.recordSuccess("gpu-1", g.now, o.Assessment)
	}

	scrape(cardLines("GPU-A", 79) + cardLines("GPU-B", 0))
	g.reconcile()
	// GPU-A leaves the scrape and GPU-B faults, and the latch that names both cannot be written.
	scrape(cardLines("GPU-B", 79))
	failing = true
	if _, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"}); err == nil {
		t.Fatal("the reconcile whose latch could not be written reported no error")
	}
	// Before the retry the scrape carries only GPU-A, all zero.
	scrape(cardLines("GPU-A", 0))
	failing = false
	g.reconcile()
	nh, node := g.state()
	if !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		t.Fatal("the taint came off although GPU-B, which faulted, was never read clean")
	}
	if got := nh.Annotations[annGPUFaultFingerprint]; got != xidA+","+xidB {
		t.Fatalf("fingerprint %q, want both cards", got)
	}
	// The condition names the latch that holds the node, and not the shorter one it was written beside.
	if c := meta.FindStatusCondition(nh.Status.Conditions, conditionGPUHealthy); c == nil || c.Status != metav1.ConditionFalse ||
		!strings.Contains(c.Message, xidA+","+xidB) {
		t.Fatalf("GPUHealthy = %+v, want False with both cards in its message", c)
	}
}

// A remembered latch belongs to the NodeHealth it was decided for, and not to a later one of the same name.
// Mutation that must turn this red: remember by name alone, or keep the entry when the NodeHealth is deleted.
func TestARememberedLatchDoesNotOutliveItsNodeHealth(t *testing.T) {
	cfg := &GPUFaultConfig{}
	first := &platformv1.NodeHealth{ObjectMeta: metav1.ObjectMeta{Name: "nh-1", UID: "uid-1"}}
	again := &platformv1.NodeHealth{ObjectMeta: metav1.ObjectMeta{Name: "nh-1", UID: "uid-2"}}
	cfg.remember(first, gpuFaultDecision{latch: xidA})
	if _, ok := cfg.remembered(again); ok {
		t.Fatal("a NodeHealth made again under the same name was given the latch of the one before it")
	}
	if u, ok := cfg.remembered(first); !ok || u.latch != xidA {
		t.Fatalf("remembered = %+v %v", u, ok)
	}
	cfg.forget(first)
	if len(cfg.unwritten) != 0 {
		t.Fatalf("%d entries left after the NodeHealth was forgotten", len(cfg.unwritten))
	}
}
