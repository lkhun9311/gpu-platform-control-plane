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
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

const (
	// annServingFailover is written on a surging Deployment's Pod template to roll its engine off a faulted node.
	// Its value names the taint, so one taint rolls the engine once and a later taint on the same node rolls it again.
	annServingFailover = gpuFaultAnnotationPrefix + "failover-of"
	// annServingRolledAt is when that roll was written, beside annServingFailover and in the same patch.
	// Each Deployment has its own, because engines on one node can be rolled at different times and each gets a whole grace.
	annServingRolledAt = gpuFaultAnnotationPrefix + "failover-rolled-at"
	// annServingDisplacedAt is when this platform first acted on a serving engine for the current latch.
	// It lives on the NodeHealth and goes with the latch, as tainted-at does.
	annServingDisplacedAt = gpuFaultAnnotationPrefix + "serving-displaced-at"
)

// ownerKindReplicaSet is the controller kind of a Deployment's Pod, which is how every serving engine is rendered.
const ownerKindReplicaSet = "ReplicaSet"

// servingFailoverValue names one taint on one node.
// It is keyed on tainted-at rather than the fingerprint, because a double-bit count that keeps rising changes the
// fingerprint on every scrape while the taint stays, and a value that followed it would restart the surging engine
// before it could ever become Ready.
func servingFailoverValue(nh *platformv1.NodeHealth) string {
	return nh.Spec.NodeName + "@" + nh.Annotations[annGPUFaultTaintedAt]
}

// surgeable reports whether a Deployment's rollout adds a Pod before it removes one.
// The arithmetic is the Deployment controller's: maxSurge rounds up, maxUnavailable rounds down, and both at zero
// means one unavailable, so the default 25%/25% on one replica is a surge and on four replicas is not.
func surgeable(dep *appsv1.Deployment) bool {
	if dep.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return false
	}
	replicas := int32(1)
	if dep.Spec.Replicas != nil {
		replicas = *dep.Spec.Replicas
	}
	def := intstr.FromString("25%")
	maxSurge, maxUnavailable := &def, &def
	if ru := dep.Spec.Strategy.RollingUpdate; ru != nil {
		if ru.MaxSurge != nil {
			maxSurge = ru.MaxSurge
		}
		if ru.MaxUnavailable != nil {
			maxUnavailable = ru.MaxUnavailable
		}
	}
	surge, err := intstr.GetScaledValueFromIntOrPercent(maxSurge, int(replicas), true)
	if err != nil {
		return false
	}
	unavailable, err := intstr.GetScaledValueFromIntOrPercent(maxUnavailable, int(replicas), false)
	if err != nil {
		return false
	}
	if surge == 0 && unavailable == 0 {
		unavailable = 1
	}
	return surge >= 1 && unavailable == 0
}

// surgeEligible reports whether rolling the whole Deployment is the right way to move its one faulted engine.
// Only a single-replica Deployment whose last rollout has finished qualifies.
// With more replicas, a template change would also restart the healthy ones, which keep serving while the faulted
// one is evicted alone.
// With a rollout still in progress, a second template change would replace whatever release that rollout is
// delivering, so the faulted Pod is evicted and the release is left to finish.
// A paused Deployment does not roll when its template changes, so a roll would start no replacement and only spend the
// grace; its Pod is evicted instead.
func surgeEligible(dep *appsv1.Deployment) bool {
	if dep.Spec.Paused || dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 || !surgeable(dep) {
		return false
	}
	st := dep.Status
	return st.ObservedGeneration >= dep.Generation && st.Replicas == st.UpdatedReplicas && st.UpdatedReplicas == *dep.Spec.Replicas
}

// deploymentOf follows a Pod's controller chain to its Deployment, read uncached; nil when the chain ends elsewhere.
// The UIDs are compared, so a ReplicaSet or Deployment recreated under the same name is not mistaken for the owner.
func (r *NodeHealthReconciler) deploymentOf(ctx context.Context, p *corev1.Pod) (*appsv1.Deployment, error) {
	ref := metav1.GetControllerOf(p)
	if ref == nil || ref.Kind != ownerKindReplicaSet {
		return nil, nil
	}
	var rs appsv1.ReplicaSet
	if err := r.GPUFault.APIReader.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: ref.Name}, &rs); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if rs.UID != ref.UID {
		return nil, nil
	}
	depRef := metav1.GetControllerOf(&rs)
	if depRef == nil || depRef.Kind != "Deployment" {
		return nil, nil
	}
	var dep appsv1.Deployment
	if err := r.GPUFault.APIReader.Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: depRef.Name}, &dep); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if dep.UID != depRef.UID {
		return nil, nil
	}
	return &dep, nil
}

// displaceServing moves every Deployment-owned GPU Pod off the faulted node.
//
// A single-replica Deployment that surges, with no rollout in progress, is rolled through its Pod template, so its new engine is Ready on another card before the
// old one is removed; the gpu-fault taint is what keeps the new engine off this node.
// That costs the clients nothing while the faulted card still answers, which is when a DCGM signal is most useful.
// A surge that has not taken the engine off the node within ServingSurgeGrace is followed by an eviction, because a
// card that is really gone serves nobody while the rollout waits for a spare that may never fit.
// Any other Deployment's Pod is evicted through the Eviction API, so a PodDisruptionBudget can refuse it, and a
// refusal is retried rather than forced.
// A GPU Pod no Deployment owns is reported and left, as the Job path leaves a Pod with no Workload.
//
// It returns whether to look again soon: an old engine still on the node, or an eviction refused.
func (r *NodeHealthReconciler) displaceServing(ctx context.Context, nh *platformv1.NodeHealth, fp string) (bool, error) {
	cfg := r.GPUFault
	log := logf.FromContext(ctx)
	var pods corev1.PodList
	if err := cfg.APIReader.List(ctx, &pods, client.MatchingFields{"spec.nodeName": nh.Spec.NodeName}); err != nil {
		return false, fmt.Errorf("list pods on faulted node %s: %w", nh.Spec.NodeName, err)
	}
	now := cfg.now()
	var since time.Time
	if at, err := time.Parse(time.RFC3339Nano, nh.Annotations[annServingDisplacedAt]); err == nil {
		since = at
	}
	value := servingFailoverValue(nh)
	waiting, acted := false, false
	// An error on one Pod is kept and the others are still moved, because the Pod that failed may fail on every pass.
	// The errors are returned only after the start of whatever this pass did is recorded below.
	// A roll whose start is lost has a grace that never ends.
	var failed error
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed || !requestsGPU(p) {
			continue
		}
		if owner := metav1.GetControllerOf(p); owner != nil && owner.Kind == ownerKindJob {
			// The Job path owns these, through Kueue.
			continue
		}
		if p.DeletionTimestamp != nil {
			// Already leaving; nothing to do but wait for it.
			continue
		}
		dep, err := r.deploymentOf(ctx, p)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("find the deployment of pod %s/%s: %w", p.Namespace, p.Name, err))
			continue
		}
		if dep == nil {
			cfg.event(nh, corev1.EventTypeWarning, "GPUFaultPodNotDisplaced", "Displace",
				"pod %s/%s uses a GPU on the faulted node and no Deployment owns it", p.Namespace, p.Name)
			continue
		}
		rolled := dep.Spec.Template.Annotations[annServingFailover] == value
		rolledAt := since
		if at, err := time.Parse(time.RFC3339Nano, dep.Spec.Template.Annotations[annServingRolledAt]); err == nil {
			rolledAt = at
		}
		if rolled && (rolledAt.IsZero() || now.Sub(rolledAt) < cfg.ServingSurgeGrace) {
			// Rolled already for this taint; the rollout is under way, and its generation is ahead of its status until
			// it ends, so the eligibility test below would no longer hold and must not turn the wait into an eviction.
			waiting = true
			// A roll an operator without annServingRolledAt wrote has only the NodeHealth's start, and that write can be lost.
			// Recording it now gives such a roll a grace that ends; without this, it would wait forever.
			acted = acted || since.IsZero()
			continue
		}
		if !rolled && surgeEligible(dep) {
			waiting = true
			base := dep.DeepCopy()
			if dep.Spec.Template.Annotations == nil {
				dep.Spec.Template.Annotations = map[string]string{}
			}
			dep.Spec.Template.Annotations[annServingFailover] = value
			dep.Spec.Template.Annotations[annServingRolledAt] = now.UTC().Format(time.RFC3339Nano)
			// Optimistic, so a Deployment another controller changed since the read is read again rather than overwritten.
			if err := r.Patch(ctx, dep, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				failed = errors.Join(failed, fmt.Errorf("roll deployment %s/%s off faulted node: %w", dep.Namespace, dep.Name, err))
				continue
			}
			acted = true
			gpuFaultWorkloadActionsTotal.WithLabelValues("serving-surged").Inc()
			log.Info("Rolled a serving Deployment off a faulted node", "deployment", dep.Namespace+"/"+dep.Name, "node", nh.Spec.NodeName)
			cfg.event(dep, corev1.EventTypeWarning, "GPUFaultServingSurged", "Displace",
				"its pod %s ran on node %s, which carries GPU fault %s", p.Name, nh.Spec.NodeName, fp)
			continue
		}
		ev := &policyv1.Eviction{Name: p.Name, Namespace: p.Namespace,
			// The UID precondition keeps the eviction from landing on a replacement Pod given the same name.
			DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &p.UID}}}
		switch err := r.SubResource("eviction").Create(ctx, p, ev); {
		case apierrors.IsTooManyRequests(err):
			waiting = true
			cfg.event(nh, corev1.EventTypeWarning, "GPUFaultEvictionBlocked", "Displace",
				"eviction of pod %s/%s from the faulted node was refused, likely by a disruption budget: %v", p.Namespace, p.Name, err)
			continue
		case apierrors.IsNotFound(err):
			continue
		case apierrors.IsConflict(err):
			// A replaced Pod fails the UID precondition with a Conflict, but so does a disruption budget updated
			// under the eviction, and nothing else would bring this NodeHealth back while the reading stays the same.
			// The next pass lists the node again, so a Pod that is really gone is simply not found there.
			waiting = true
			continue
		case err != nil:
			failed = errors.Join(failed, fmt.Errorf("evict pod %s/%s from faulted node: %w", p.Namespace, p.Name, err))
			continue
		}
		acted = true
		gpuFaultWorkloadActionsTotal.WithLabelValues("serving-evicted").Inc()
		log.Info("Evicted a serving Pod from a faulted node", "pod", p.Namespace+"/"+p.Name, "node", nh.Spec.NodeName)
		cfg.event(nh, corev1.EventTypeWarning, "GPUFaultServingEvicted", "Displace",
			"pod %s/%s of deployment %s evicted for GPU fault %s", p.Namespace, p.Name, dep.Name, fp)
	}
	if acted && since.IsZero() {
		base := nh.DeepCopy()
		nh.Annotations[annServingDisplacedAt] = now.UTC().Format(time.RFC3339Nano)
		if err := r.Patch(ctx, nh, client.MergeFrom(base)); err != nil {
			return false, errors.Join(failed, fmt.Errorf("record serving displacement on nodehealth %s: %w", nh.Name, err))
		}
	}
	if failed != nil {
		return false, failed
	}
	return waiting, nil
}
