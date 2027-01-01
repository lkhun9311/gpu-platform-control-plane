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
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// NodeHealthReconciler reconciles a NodeHealth object
type NodeHealthReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// GPUFault turns on the DCGM fault path; nil keeps the reconciler readiness-only, as it always was.
	GPUFault *GPUFaultConfig
}

// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=nodehealths,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=nodehealths/status,verbs=update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=list
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;patch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// finalize removes this NodeHealth's taints from its node, requeues the work it displaced, and only then drops the
// finalizer.
// The finalizer stays while any Workload it displaced is still inactive, read past the cache: one whose eviction Kueue
// has not finished, one whose Pod still holds the node, or one the cache has not seen yet.
// Once the NodeHealth is gone nothing else would requeue that work.
func (r *NodeHealthReconciler) finalize(ctx context.Context, nh *platformv1.NodeHealth) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	// The displaced work is settled first, and the taints stay while it is not, so the faulted node takes no new GPU
	// work during the wait.
	if r.GPUFault != nil {
		if _, err := r.reactivateDisplaced(ctx, nh); err != nil {
			return ctrl.Result{}, err
		}
		pending, err := r.displacedStillInactive(ctx, nh)
		if err != nil {
			return ctrl.Result{}, err
		}
		if pending {
			return ctrl.Result{RequeueAfter: displacedPodPoll}, nil
		}
	}
	var node corev1.Node
	switch err := r.Get(ctx, types.NamespacedName{Name: nh.Spec.NodeName}, &node); {
	case err == nil:
		base := node.DeepCopy()
		// The gpu-fault taint is this resource's too, so it goes with the resource whether or not the
		// fault path is still enabled; a taint nobody will ever remove is the worse failure.
		removedGPU := removeGPUFaultTaint(&node)
		if removeUnhealthyTaint(&node) || removedGPU {
			// Locked for the reason the quarantine patch below is: the taints list is replaced whole.
			if err := r.Patch(ctx, &node, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, fmt.Errorf("remove unhealthy taint from node %s on deletion: %w", node.Name, err)
			}
			log.Info("Removed unhealthy taint on deletion", "node", node.Name)
		}
	case apierrors.IsNotFound(err):
		// Node already gone; nothing to clean up.
	default:
		return ctrl.Result{}, fmt.Errorf("get node %s on deletion: %w", nh.Spec.NodeName, err)
	}
	controllerutil.RemoveFinalizer(nh, nodeHealthFinalizer)
	if err := r.Update(ctx, nh); err != nil {
		return ctrl.Result{}, fmt.Errorf("remove finalizer from nodehealth %s: %w", nh.Name, err)
	}
	// A latch still waiting for its write goes with the NodeHealth it was decided for.
	if r.GPUFault != nil {
		r.GPUFault.forget(nh)
	}
	return ctrl.Result{}, nil
}

// heldGPUFault is the GPU fault that keeps the node quarantined, "" for none.
// With the fault path on it is the decision's latch.
// With the path off there is no decision, but a fault it latched before, whose taint is still on the node, still holds
// it: the taint stays, as the runbook keeps a faulted card out of service until it is repaired or acknowledged, and
// the status says so rather than Ready beside the taint.
// Turning the path on again resumes from that latch.
func (r *NodeHealthReconciler) heldGPUFault(nh *platformv1.NodeHealth, node *corev1.Node, d *gpuFaultDecision,
	nodeFound bool) string {
	if d != nil {
		return d.latch
	}
	if r.GPUFault != nil || !nodeFound || !slices.ContainsFunc(node.Spec.Taints, isGPUFaultTaint) {
		return ""
	}
	return nh.Annotations[annGPUFaultFingerprint]
}

// Reconcile observes the target Node, reflects its readiness into NodeHealth status, and enforces quarantine:
// a not-ready node is tainted so the scheduler stops placing GPU workloads on it,
// and the taint is removed when the node recovers or the NodeHealth is deleted.
func (r *NodeHealthReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	var nh platformv1.NodeHealth
	if err := r.Get(ctx, req.NamespacedName, &nh); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Handle deletion: remove our taint from the node, then drop the finalizer.
	if !nh.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(&nh, nodeHealthFinalizer) {
			return ctrl.Result{}, nil
		}
		return r.finalize(ctx, &nh)
	}

	// Ensure the finalizer is present before doing work.
	if !controllerutil.ContainsFinalizer(&nh, nodeHealthFinalizer) {
		controllerutil.AddFinalizer(&nh, nodeHealthFinalizer)
		if err := r.Update(ctx, &nh); err != nil {
			return ctrl.Result{}, fmt.Errorf("add finalizer to nodehealth %s: %w", nh.Name, err)
		}
		return ctrl.Result{}, nil
	}

	// Observe the target Node and compute the desired status + taint enforcement.
	desired := nh.Status.DeepCopy()
	desired.ObservedGeneration = nh.Generation

	var node corev1.Node
	var nodeBase *corev1.Node
	// nodeChanged is the readiness taint's change alone, because the taint metric below counts only that one.
	nodeChanged := false
	err := r.Get(ctx, types.NamespacedName{Name: nh.Spec.NodeName}, &node)
	// The DCGM path runs only on a node that exists, and only when it was turned on.
	// It is decided before the phase is set, so that a latched GPU fault quarantines a node whose kubelet is
	// Ready without the phase passing through Ready, which would move lastTransitionTime on every reconcile.
	var gpuDecision *gpuFaultDecision
	if r.GPUFault != nil && err == nil {
		d := r.decideGPUFaultFor(&nh)
		gpuDecision = &d
	}
	heldFault := r.heldGPUFault(&nh, &node, gpuDecision, err == nil)
	// readinessTaint is "applied" or "removed" when the readiness taint changed, for the metric that counts only it.
	readinessTaint := ""
	switch {
	case apierrors.IsNotFound(err):
		// No node to manage: report Pending and clear any fault signal.
		setPhase(desired, phasePending)
		desired.FaultSignal = nil
		setReadyCondition(desired, false, reasonNodeNotFound, "Target node not found", nh.Generation)
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("get node %s: %w", nh.Spec.NodeName, err)
	case isNodeReady(&node):
		nodeBase = node.DeepCopy()
		if heldFault != "" {
			setPhase(desired, phaseQuarantine)
			desired.FaultSignal = &platformv1.FaultSignal{Source: faultSourceDCGM, Code: heldFault}
		} else {
			setPhase(desired, phaseReady)
			desired.FaultSignal = nil
		}
		if removeUnhealthyTaint(&node) {
			nodeChanged, readinessTaint = true, "removed"
		}
		setReadyCondition(desired, true, reasonNodeReady, "Target node is Ready", nh.Generation)
	default:
		nodeBase = node.DeepCopy()
		setPhase(desired, phaseQuarantine)
		desired.FaultSignal = &platformv1.FaultSignal{Source: faultSourceNodeNotReady}
		if ensureUnhealthyTaint(&node) {
			nodeChanged, readinessTaint = true, "applied"
		}
		setReadyCondition(desired, false, reasonNodeNotReady, "Target node is not Ready", nh.Generation)
	}
	if gpuDecision != nil {
		if applyGPUFaultToNode(&node, *gpuDecision) {
			nodeChanged = true
		}
		applyGPUFaultToStatus(desired, *gpuDecision, nh.Generation)
	}

	// Enforce taint changes on the node first, so status never claims a quarantine we failed to apply.
	// The patch carries the resourceVersion that was read, because a merge patch replaces the whole taints list:
	// without the lock, a taint another controller added after the read was dropped (codex audit, 2026-10-28).
	// A conflict returns an error, and the requeue reads the Node again.
	if nodeChanged {
		if err := r.Patch(ctx, &node, client.MergeFromWithOptions(nodeBase, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("update node %s taints: %w", node.Name, err)
		}
		log.Info("Updated node taints", "node", node.Name, "phase", desired.Phase)

		// Count the taint transition only after the patch succeeds, so the metric never claims an enforcement that did not happen.
		//
		// Only the readiness taint is counted here; the gpu-fault taint has its own series.
		if readinessTaint != "" {
			nodeHealthTaintTotal.WithLabelValues(readinessTaint).Inc()
		}
	}
	// After the Node patch, so that tainted-at is a time the taint existed.
	var result ctrl.Result
	// A deleted node is the usual end of a faulted card, and the work displaced from it must still be requeued.
	if r.GPUFault != nil && apierrors.IsNotFound(err) {
		waiting, rerr := r.reactivateDisplaced(ctx, &nh)
		if rerr != nil {
			return ctrl.Result{}, rerr
		}
		if waiting {
			result.RequeueAfter = displacedPodPoll
		}
	}
	if gpuDecision != nil {
		requeue, err := r.recordGPUFault(ctx, &nh, *gpuDecision, &node)
		if err != nil {
			// The taint may be on the node already, so a new latch that may not have reached the NodeHealth is kept
			// for the retry.
			// Keeping one that did reach it changes nothing, because the annotation is read first.
			if gpuDecision.newLatch {
				r.GPUFault.remember(&nh, *gpuDecision)
			}
			return ctrl.Result{}, err
		}
		r.GPUFault.forget(&nh)
		result.RequeueAfter = requeue
	}

	// Idempotent: write status only when it actually changed.
	if !equality.Semantic.DeepEqual(nh.Status, *desired) {
		nh.Status = *desired
		if err := r.Status().Update(ctx, &nh); err != nil {
			return ctrl.Result{}, fmt.Errorf("update nodehealth status %s: %w", nh.Name, err)
		}
		log.Info("Updated NodeHealth status", "name", nh.Name, "phase", desired.Phase)
	}

	return result, nil
}

// NodeNameIndex is the cache field-index key over NodeHealth.spec.nodeName.
//
// It mirrors the gateway's ModelNameIndex: the lookup that needs it runs on the hot path, so it resolves against the informer cache with no field selector and no apiserver call.
const NodeNameIndex = ".spec.nodeName"

// indexNodeHealthByNodeName is the extractor behind NodeNameIndex.
//
// It is a named function rather than a literal because the tests must register the identical extractor to make MatchingFields behave as it does against the manager's cache.
func indexNodeHealthByNodeName(o client.Object) []string {
	return []string{o.(*platformv1.NodeHealth).Spec.NodeName}
}

// mapNodeToNodeHealth maps a Node event to reconcile requests for every NodeHealth whose spec.nodeName matches the node.
// This propagates node-side drift back into status.
//
// The lookup goes through NodeNameIndex rather than listing and filtering in Go, because kubelet posts a status heartbeat for every node on a fixed cadence: an unindexed List would walk every NodeHealth in the cluster once per node per heartbeat, so its cost grows with the product of the two rather than with the handful of objects that actually match.
func (r *NodeHealthReconciler) mapNodeToNodeHealth(ctx context.Context, obj client.Object) []reconcile.Request {
	var list platformv1.NodeHealthList
	if err := r.List(ctx, &list, client.MatchingFields{NodeNameIndex: obj.GetName()}); err != nil {
		// A map function has no error return, so the only alternative to logging is dropping the failure on the floor.
		//
		// That is the worst outcome available here: drift stops reaching status and the resource simply stops updating, with nothing anywhere saying which node stopped being watched or why.
		logf.FromContext(ctx).Error(err, "Could not list NodeHealth resources for Node event", "node", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{
			Name: list.Items[i].Name,
		})
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *NodeHealthReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The index must exist before the Node watch can fire, so it is registered here rather than lazily.
	//
	// context.Background() rather than a scoped context because IndexField only installs the extractor on the cache; it starts nothing that would need cancelling.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &platformv1.NodeHealth{}, NodeNameIndex, indexNodeHealthByNodeName); err != nil {
		return fmt.Errorf("index nodehealth by %s: %w", NodeNameIndex, err)
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&platformv1.NodeHealth{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapNodeToNodeHealth))
	if r.GPUFault != nil {
		if r.GPUFault.Events == nil || r.GPUFault.Store == nil || r.GPUFault.APIReader == nil {
			return fmt.Errorf("gpu fault path enabled without its store, wake-up channel or API reader")
		}
		// The scraper's wake-ups, and the displaced Workloads, whose eviction finishing is what lets them be
		// reactivated; without the second watch a reactivation would wait for the next Node heartbeat.
		b = b.WatchesRawSource(source.Channel(r.GPUFault.Events, &handler.EnqueueRequestForObject{})).
			Watches(&kueuev1beta1.Workload{}, handler.EnqueueRequestsFromMapFunc(r.mapWorkloadToNodeHealth))
	}
	return b.Named("nodehealth").Complete(r)
}
