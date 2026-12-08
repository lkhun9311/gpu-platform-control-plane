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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// displaceAndEvict latches a fault on gpu-1, which deactivates wl-1, then plays Kueue's eviction and the Pod's exit.
func displaceAndEvict(t *testing.T, g *gfRig) {
	t.Helper()
	ctx := context.Background()
	g.scrape(faultAssessment(0, 1))
	g.reconcile()
	var wl kueuev1beta1.Workload
	if err := g.c.Get(ctx, types.NamespacedName{Namespace: "t", Name: "wl-1"}, &wl); err != nil {
		t.Fatal(err)
	}
	if ptr.Deref(wl.Spec.Active, true) {
		t.Fatal("the fault did not deactivate the workload, so this test proves nothing")
	}
	meta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: "Deactivated"})
	meta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending"})
	if err := g.c.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	if err := g.c.Delete(ctx, &corev1.Pod{Name: "on-node", Namespace: "t"}); err != nil {
		t.Fatal(err)
	}
}

func workloadActive(t *testing.T, g *gfRig) bool {
	t.Helper()
	var wl kueuev1beta1.Workload
	if err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "t", Name: "wl-1"}, &wl); err != nil {
		t.Fatal(err)
	}
	return ptr.Deref(wl.Spec.Active, true)
}

// Deleting a faulted node is the ordinary remediation, and the work displaced from it must still be requeued.
// Before this, reactivation ran only while the Node existed, so the Workload stayed inactive for good.
// Mutation that turns this red: drop the reactivation from the node-not-found branch.
func TestDisplacedWorkloadIsReactivatedAfterTheFaultedNodeIsDeleted(t *testing.T) {
	g := newGFRig(t, true, gpuPod("on-node", "gpu-1", "uid-1", "1"), workload("wl-1", "uid-1"))
	displaceAndEvict(t, g)
	if err := g.c.Delete(context.Background(), &corev1.Node{Name: "gpu-1"}); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	if !workloadActive(t, g) {
		t.Fatal("a workload displaced from a node that was then deleted stayed deactivated")
	}
}

// The NodeHealth provisioner deletes a NodeHealth whose node is gone, and an operator may delete one by hand.
// Mutation that turns this red: drop the reactivation from the deletion branch.
func TestDisplacedWorkloadIsReactivatedWhenItsNodeHealthIsDeleted(t *testing.T) {
	g := newGFRig(t, true, gpuPod("on-node", "gpu-1", "uid-1", "1"), workload("wl-1", "uid-1"))
	displaceAndEvict(t, g)
	if err := g.c.Delete(context.Background(), &platformv1.NodeHealth{Name: "nh-1"}); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	if !workloadActive(t, g) {
		t.Fatal("a workload displaced by a NodeHealth that was then deleted stayed deactivated")
	}
}

// A NodeHealth deleted before Kueue has finished evicting what it displaced keeps its finalizer until it can requeue
// that work, because once it is gone nothing wakes on the eviction.
// Mutation that turns this red: drop the displacedStillInactive check from the deletion branch.
func TestNodeHealthDeletedBeforeEvictionKeepsItsFinalizerUntilTheRequeue(t *testing.T) {
	ctx := context.Background()
	g := newGFRig(t, true, gpuPod("on-node", "gpu-1", "uid-1", "1"), workload("wl-1", "uid-1"))
	g.scrape(faultAssessment(0, 1))
	g.reconcile()
	if workloadActive(t, g) {
		t.Fatal("the fault did not deactivate the workload, so this test proves nothing")
	}
	if err := g.c.Delete(ctx, &platformv1.NodeHealth{Name: "nh-1"}); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	var nh platformv1.NodeHealth
	if err := g.c.Get(ctx, types.NamespacedName{Name: "nh-1"}, &nh); err != nil {
		t.Fatalf("the NodeHealth went before its displaced workload was requeued: %v", err)
	}
	// While it waits, the faulted node stays tainted, so no new GPU work lands there.
	// Mutation that turns this red: remove the taints before the wait.
	var node corev1.Node
	if err := g.c.Get(ctx, types.NamespacedName{Name: "gpu-1"}, &node); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		t.Fatal("the gpu-fault taint was removed while the NodeHealth still waited for its displaced work")
	}

	// Kueue finishes the eviction and the Pod leaves; the next pass requeues the workload and lets the NodeHealth go.
	var wl kueuev1beta1.Workload
	if err := g.c.Get(ctx, types.NamespacedName{Namespace: "t", Name: "wl-1"}, &wl); err != nil {
		t.Fatal(err)
	}
	meta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: "Deactivated"})
	meta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending"})
	if err := g.c.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	if err := g.c.Delete(ctx, &corev1.Pod{Name: "on-node", Namespace: "t"}); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	if !workloadActive(t, g) {
		t.Fatal("the displaced workload was not requeued after its eviction finished")
	}
	if err := g.c.Get(ctx, types.NamespacedName{Name: "nh-1"}, &nh); err == nil {
		t.Fatal("the NodeHealth kept its finalizer after it had requeued its work")
	}
}

// A Workload that finished after it was displaced has nothing left to requeue, so it does not hold the finalizer.
// Mutation that turns this red: drop the Finished condition from displacedStillInactive.
func TestAFinishedDisplacedWorkloadDoesNotHoldTheFinalizer(t *testing.T) {
	ctx := context.Background()
	g := newGFRig(t, true, gpuPod("on-node", "gpu-1", "uid-1", "1"), workload("wl-1", "uid-1"))
	g.scrape(faultAssessment(0, 1))
	g.reconcile()
	var wl kueuev1beta1.Workload
	if err := g.c.Get(ctx, types.NamespacedName{Namespace: "t", Name: "wl-1"}, &wl); err != nil {
		t.Fatal(err)
	}
	meta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "Succeeded"})
	if err := g.c.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	if err := g.c.Delete(ctx, &platformv1.NodeHealth{Name: "nh-1"}); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	var nh platformv1.NodeHealth
	if err := g.c.Get(ctx, types.NamespacedName{Name: "nh-1"}, &nh); err == nil {
		t.Fatal("a finished displaced workload kept the NodeHealth's finalizer")
	}
}

// A NodeHealth whose nodeName is empty displaced nothing, so it must not touch a Workload a person deactivated.
// Mutation that turns this red: drop the empty-name guard from reactivateDisplaced.
func TestAnEmptyNodeNameReactivatesNothing(t *testing.T) {
	ctx := context.Background()
	stopped := workload("wl-stopped", "uid-9")
	stopped.Spec.Active = new(false)
	stopped.Annotations = map[string]string{"note": "deactivated by a person"}
	meta.SetStatusCondition(&stopped.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadEvicted, Status: metav1.ConditionTrue, Reason: "Deactivated"})
	meta.SetStatusCondition(&stopped.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending"})
	g := newGFRig(t, true, stopped)
	var nh platformv1.NodeHealth
	if err := g.c.Get(ctx, types.NamespacedName{Name: "nh-1"}, &nh); err != nil {
		t.Fatal(err)
	}
	nh.Spec.NodeName = ""
	if err := g.c.Update(ctx, &nh); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	var wl kueuev1beta1.Workload
	if err := g.c.Get(ctx, types.NamespacedName{Namespace: "t", Name: "wl-stopped"}, &wl); err != nil {
		t.Fatal(err)
	}
	if ptr.Deref(wl.Spec.Active, true) {
		t.Fatal("a NodeHealth with an empty nodeName reactivated a workload a person had deactivated")
	}
}

// A finished Workload is not reactivated, even when it was evicted and its Pod left.
// Mutation that turns this red: drop the Finished condition from reactivateDisplaced.
func TestAFinishedDisplacedWorkloadIsNotReactivated(t *testing.T) {
	ctx := context.Background()
	g := newGFRig(t, true, gpuPod("on-node", "gpu-1", "uid-1", "1"), workload("wl-1", "uid-1"))
	displaceAndEvict(t, g)
	var wl kueuev1beta1.Workload
	if err := g.c.Get(ctx, types.NamespacedName{Namespace: "t", Name: "wl-1"}, &wl); err != nil {
		t.Fatal(err)
	}
	meta.SetStatusCondition(&wl.Status.Conditions, metav1.Condition{Type: kueuev1beta1.WorkloadFinished, Status: metav1.ConditionTrue, Reason: "Succeeded"})
	if err := g.c.Status().Update(ctx, &wl); err != nil {
		t.Fatal(err)
	}
	if err := g.c.Delete(ctx, &platformv1.NodeHealth{Name: "nh-1"}); err != nil {
		t.Fatal(err)
	}
	g.reconcile()
	if workloadActive(t, g) {
		t.Fatal("a finished workload was reactivated")
	}
}
