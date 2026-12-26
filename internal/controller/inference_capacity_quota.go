package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// quotaStaysFull says why the quota that refused the new engine would refuse it still with one old engine gone, or returns "" when it would not.
// A quota lowered under what already runs is the case it exists for: giving up an engine then only brings the use down to the limit.
func (r *InferenceDeploymentReconciler) quotaStaysFull(ctx context.Context, ns, reason string, want *corev1.Pod, old []corev1.Pod) (string, error) {
	switch reason {
	case capacityReasonQuotaExceeded:
		return r.resourceQuotaStaysFull(ctx, ns, want, old)
	case capacityReasonAwaitingQuota:
		return r.queueStaysFull(ctx, ns, want, old)
	}
	return "", nil
}

func (r *InferenceDeploymentReconciler) resourceQuotaStaysFull(ctx context.Context, ns string, want *corev1.Pod, old []corev1.Pod) (string, error) {
	var quotas corev1.ResourceQuotaList
	if err := r.apiReader().List(ctx, &quotas, client.InNamespace(ns)); err != nil {
		return "", fmt.Errorf("list the resourcequotas of %s: %w", ns, err)
	}
	for i := range quotas.Items {
		q := &quotas.Items[i]
		// A quota's scopes are not read, so one that does not count engines can only keep an old engine, never give one up.
		for name, hard := range q.Status.Hard {
			for j := range old {
				freed, need := podQuotaUse(&old[j], name), podQuotaUse(want, name)
				if need.IsZero() && freed.IsZero() {
					continue
				}
				// A LimitRange may add to what the template asks, so the new engine is taken to need at least what the old one uses.
				after := q.Status.Used[name].DeepCopy()
				if need.Cmp(freed) > 0 {
					after.Add(need)
					after.Sub(freed)
				}
				if after.Cmp(hard) > 0 {
					return fmt.Sprintf("ResourceQuota %s would still be over its %s with one gone", q.Name, name), nil
				}
			}
		}
	}
	return "", nil
}

// podQuotaUse is what a ResourceQuota counts of one Pod under name; a name that counts something else is zero.
func podQuotaUse(p *corev1.Pod, name corev1.ResourceName) resource.Quantity {
	switch s := string(name); {
	case name == corev1.ResourcePods || s == "count/pods":
		return resource.MustParse("1")
	case strings.HasPrefix(s, "limits."):
		return resourcehelper.PodLimits(p, resourcehelper.PodResourcesOptions{})[corev1.ResourceName(strings.TrimPrefix(s, "limits."))]
	default:
		return resourcehelper.PodRequests(p, resourcehelper.PodResourcesOptions{})[corev1.ResourceName(strings.TrimPrefix(s, "requests."))]
	}
}

func (r *InferenceDeploymentReconciler) queueStaysFull(ctx context.Context, ns string, want *corev1.Pod, old []corev1.Pod) (string, error) {
	queue := want.Labels[kueueQueueLabel]
	for i := range old {
		if queue == "" || old[i].Labels[kueueQueueLabel] != queue {
			return "an old engine is not charged to the new one's queue", nil
		}
	}
	var lq kueuev1beta1.LocalQueue
	var cq kueuev1beta1.ClusterQueue
	err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: ns, Name: queue}, &lq)
	if err == nil {
		err = r.apiReader().Get(ctx, types.NamespacedName{Name: string(lq.Spec.ClusterQueue)}, &cq)
	}
	if apierrors.IsNotFound(err) {
		return "the queue " + queue + " does not exist", nil
	} else if err != nil {
		return "", fmt.Errorf("read the queue %s/%s: %w", ns, queue, err)
	}
	if !meta.IsStatusConditionTrue(cq.Status.Conditions, kueuev1beta1.ClusterQueueActive) {
		return "the ClusterQueue " + cq.Name + " admits nothing", nil
	}
	var nominal, reserved int64
	for _, g := range cq.Spec.ResourceGroups {
		for _, f := range g.Flavors {
			for _, res := range f.Resources {
				if res.Name == kueueGPUResource {
					nominal += res.NominalQuota.Value()
				}
			}
		}
	}
	for _, f := range cq.Status.FlavorsReservation {
		for _, res := range f.Resources {
			if res.Name == kueueGPUResource {
				reserved += res.Total.Value()
			}
		}
	}
	need := gpumeter.EffectiveGPURequest(want, nvidiaGPUResource)
	for i := range old {
		if reserved-gpumeter.EffectiveGPURequest(&old[i], nvidiaGPUResource)+need > nominal {
			return "the ClusterQueue " + cq.Name + " would still be over its GPUs with one gone", nil
		}
	}
	return "", nil
}
