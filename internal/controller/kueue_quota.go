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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpuclass"
)

const (
	// kueueCohort is the single cohort every tenant ClusterQueue joins.
	//
	// One shared cohort is what makes cross-tenant borrowing and reclaim coherent: an idle tenant's nominal quota can be lent within the cohort and reclaimed by preemption when its owner submits.
	kueueCohort = "gpu-platform"

	// kueueFlavor is the shared ResourceFlavor the ClusterQueue of a policy with one plain limit references.
	//
	// The flavor is a static fixture shared across tenants, so this controller references it by name and never creates or owns it.
	// A policy with limits.classes references the class flavors instead, which are fixtures of the same kind.
	kueueFlavor = gpuclass.PlainFlavor

	// kueueHeldAnnotation marks a ClusterQueue that this controller stopped because a class flavor it uses is malformed.
	// It keeps the controller from starting a queue that a person stopped.
	kueueHeldAnnotation = "platform.lkhun9311.github.io/held-for-gpu-class"

	// reasonGPUClassUnknown marks a policy that sets a limit for a class no well formed ResourceFlavor defines.
	reasonGPUClassUnknown = "GPUClassUnknown"

	// reasonKueueConflict marks a deterministic failure to adopt a Kueue queue this policy does not own.
	reasonKueueConflict = "KueueQueueConflict"
)

// kueueGPUResource is the extended resource the tenant's ClusterQueue caps.
//
// Where a policy sets trainingQuota, this key in Kueue is the namespace's only GPU ledger.
// Training Jobs are charged here, and so are serving Pods, through the queue label the InferenceDeployment controller writes.
// The namespace ResourceQuota is removed in that mode, so the same GPUs are not counted twice.
var kueueGPUResource = corev1.ResourceName("nvidia.com/gpu")

// kueueQueueName is the deterministic name of the per-tenant ClusterQueue and LocalQueue.
func kueueQueueName(tenant string) string {
	return "gpu-" + tenant
}

// applyClusterQueueSpec sets only the fields this controller owns on the ClusterQueue.
//
// It leaves server-defaulted fields (queueingStrategy, stopPolicy, flavorFungibility) untouched, so drift detection compares like with like and does not fight the apiserver in an update loop.
func applyClusterQueueSpec(cq *kueuev1beta1.ClusterQueue, policy *platformv1.GPUQuotaPolicy) {
	cq.Spec.Cohort = kueuev1beta1.CohortReference(kueueCohort)
	// Only the tenant's own namespace may admit into its queue: an empty selector let a LocalQueue in any namespace
	// spend this tenant's quota.
	// The API server sets kubernetes.io/metadata.name to the namespace's name and refuses changes to it, so no one can
	// relabel another namespace into this selector.
	cq.Spec.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key:      corev1.LabelMetadataName,
		Operator: metav1.LabelSelectorOpIn,
		Values:   []string{policy.Spec.TargetNamespace},
	}}}
	cq.Spec.ResourceGroups = []kueuev1beta1.ResourceGroup{{
		CoveredResources: []corev1.ResourceName{kueueGPUResource},
		Flavors:          flavorQuotas(&policy.Spec.Limits),
	}}

	if cq.Spec.Preemption == nil {
		cq.Spec.Preemption = &kueuev1beta1.ClusterQueuePreemption{}
	}
	cq.Spec.Preemption.ReclaimWithinCohort = kueuev1beta1.PreemptionPolicyAny
	cq.Spec.Preemption.WithinClusterQueue = kueuev1beta1.PreemptionPolicyLowerPriority
}

// flavorQuotas is the GPU quota of the tenant's ClusterQueue, one entry for each flavor it may use.
//
// A policy with one plain limit gets the plain flavor alone, exactly as before class limits existed.
// That is what keeps such a policy admitting what it admitted: the plain flavor matches every node and every Pod.
//
// A policy with class limits gets one flavor for each class and not the plain one.
// Kueue keeps quota by flavor, so cards of one class are never charged to, borrowed from or preempted for another.
// Leaving the plain flavor out is what makes a Pod that names no class wait, where it would otherwise spend a ceiling no class owns.
//
// The classes are sorted, so the same policy always renders the same list and the drift check does not rewrite the queue for an order.
func flavorQuotas(limits *platformv1.GPUQuotaLimits) []kueuev1beta1.FlavorQuotas {
	one := func(flavor string, count int32) kueuev1beta1.FlavorQuotas {
		return kueuev1beta1.FlavorQuotas{
			Name: kueuev1beta1.ResourceFlavorReference(flavor),
			Resources: []kueuev1beta1.ResourceQuota{{
				Name:         kueueGPUResource,
				NominalQuota: *resource.NewQuantity(int64(count), resource.DecimalSI),
			}},
		}
	}
	if len(limits.Classes) == 0 {
		return []kueuev1beta1.FlavorQuotas{one(kueueFlavor, limits.GPUCount)}
	}
	classes := slices.Clone(limits.Classes)
	slices.SortFunc(classes, func(a, b platformv1.GPUClassLimit) int { return strings.Compare(a.Class, b.Class) })
	out := make([]kueuev1beta1.FlavorQuotas, 0, len(classes))
	for _, c := range classes {
		q := one(gpuclass.FlavorName(c.Class), c.GPUCount)
		if c.GPUCount == 0 {
			// Zero is how a class is stopped, and without this limit its jobs would still borrow what another tenant leaves idle.
			q.Resources[0].BorrowingLimit = resource.NewQuantity(0, resource.DecimalSI)
		}
		out = append(out, q)
	}
	return out
}

// classFlavorProblem says why the policy's class limits cannot be published, or "" when they can.
//
// Kueue reports a missing flavor on the ClusterQueue, and says nothing about a flavor that exists and has lost its node label or its taint.
// Such a flavor would charge the class and place the Pod anywhere, so the policy is refused here before its queue is written.
func (r *GPUQuotaPolicyReconciler) classFlavorProblem(ctx context.Context, policy *platformv1.GPUQuotaPolicy) (string, error) {
	var problems []string
	for _, c := range policy.Spec.Limits.Classes {
		var rf kueuev1beta1.ResourceFlavor
		switch err := r.Get(ctx, types.NamespacedName{Name: gpuclass.FlavorName(c.Class)}, &rf); {
		case apierrors.IsNotFound(err):
			problems = append(problems, fmt.Sprintf("no ResourceFlavor %s defines class %s", gpuclass.FlavorName(c.Class), c.Class))
		case err != nil:
			return "", err
		default:
			if class, err := gpuclass.Of(&rf); err != nil {
				problems = append(problems, err.Error())
			} else if class != c.Class {
				problems = append(problems, fmt.Sprintf("ResourceFlavor %s does not define class %s", rf.Name, c.Class))
			}
		}
	}
	if len(problems) == 0 {
		return "", nil
	}
	known, err := gpuclass.Known(ctx, r.Client)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("limits.classes cannot be published: %s; known classes: [%s]",
		strings.Join(problems, "; "), strings.Join(known, ", ")), nil
}

// holdOnMalformedFlavor stops new admissions of the policy's queue while a class flavor in it is malformed.
//
// Kueue accepts an edit that takes the taint or the label out of a flavor in use, and would then charge this quota for jobs of any class.
// What the queue already admitted runs on.
// A flavor that is gone needs nothing here, because Kueue stops the queue for that itself.
func (r *GPUQuotaPolicyReconciler) holdOnMalformedFlavor(ctx context.Context, policy *platformv1.GPUQuotaPolicy) error {
	var cq kueuev1beta1.ClusterQueue
	if err := r.Get(ctx, types.NamespacedName{Name: kueueQueueName(policy.Spec.Tenant)}, &cq); err != nil {
		return client.IgnoreNotFound(err)
	}
	stopped := cq.Spec.StopPolicy != nil && *cq.Spec.StopPolicy != kueuev1beta1.None
	if !metav1.IsControlledBy(&cq, policy) || stopped {
		return nil
	}
	for _, g := range cq.Spec.ResourceGroups {
		for _, f := range g.Flavors {
			var rf kueuev1beta1.ResourceFlavor
			if err := r.Get(ctx, types.NamespacedName{Name: string(f.Name)}, &rf); apierrors.IsNotFound(err) {
				continue
			} else if err != nil {
				return err
			}
			if _, problem := gpuclass.Of(&rf); problem == nil {
				continue
			}
			hold := kueuev1beta1.Hold
			cq.Spec.StopPolicy = &hold
			metav1.SetMetaDataAnnotation(&cq.ObjectMeta, kueueHeldAnnotation, rf.Name)
			if err := r.Update(ctx, &cq); err != nil {
				return err
			}
			logf.FromContext(ctx).Info("Stopped admissions of a ClusterQueue with a malformed class flavor", "clusterQueue", cq.Name, "flavor", rf.Name)
			return nil
		}
	}
	return nil
}

// releaseHold starts a queue again that holdOnMalformedFlavor stopped, and reports whether it was one.
func releaseHold(cq *kueuev1beta1.ClusterQueue) bool {
	if _, held := cq.Annotations[kueueHeldAnnotation]; !held {
		return false
	}
	delete(cq.Annotations, kueueHeldAnnotation)
	// Anything other than the hold itself was set by a person since, such as a drain.
	if cq.Spec.StopPolicy != nil && *cq.Spec.StopPolicy == kueuev1beta1.Hold {
		none := kueuev1beta1.None
		cq.Spec.StopPolicy = &none
	}
	return true
}

// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=resourceflavors,verbs=get;list;watch
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=clusterqueues,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=localqueues,verbs=get;list;watch;create;update;delete

// syncKueueTrainingQuota ensures the per-tenant Kueue ClusterQueue and LocalQueue track the policy.
//
// When trainingQuota is false the queues are removed, so training GPU quota is not double counted against the namespace ResourceQuota.
//
// It returns handled=true when the caller should return the given result immediately, which happens on an ownership conflict or a create race.
func (r *GPUQuotaPolicyReconciler) syncKueueTrainingQuota(ctx context.Context, policy *platformv1.GPUQuotaPolicy) (ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)

	// When the tenant does not opt into training quota, ensure any previously synced queues are removed.
	if !policy.Spec.TrainingQuota {
		if err := r.deleteKueueQuota(ctx, policy); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{}, false, nil
	}

	name := kueueQueueName(policy.Spec.Tenant)

	// Checked before the queue is written, so a class limit that cannot hold leaves the queue's quota as it was.
	problem, err := r.classFlavorProblem(ctx, policy)
	if err != nil {
		return ctrl.Result{}, false, err
	}
	if problem != "" {
		if err := r.holdOnMalformedFlavor(ctx, policy); err != nil {
			return ctrl.Result{}, false, err
		}
		res, err := r.markDegraded(ctx, policy, reasonGPUClassUnknown, problem)
		return res, true, err
	}

	// Sync the cluster-scoped ClusterQueue.
	//
	// A cluster-scoped GPUQuotaPolicy may own a cluster-scoped dependent, so the owner reference drives garbage collection.
	cqKey := types.NamespacedName{Name: name}
	var cq kueuev1beta1.ClusterQueue
	switch err := r.Get(ctx, cqKey, &cq); {
	case apierrors.IsNotFound(err):
		cq = kueuev1beta1.ClusterQueue{Name: name}
		applyClusterQueueSpec(&cq, policy)
		if err := controllerutil.SetControllerReference(policy, &cq, r.Scheme); err != nil {
			return ctrl.Result{}, false, err
		}
		if err := r.Create(ctx, &cq); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// Lost a race: the object now exists, so requeue and reconcile it on the next pass instead of failing.
				return ctrl.Result{RequeueAfter: time.Second}, true, nil
			}
			return ctrl.Result{}, false, err
		}
		log.Info("Created ClusterQueue", "clusterQueue", name)
	case err != nil:
		return ctrl.Result{}, false, err
	default:
		// Refuse to hijack a ClusterQueue this policy does not own.
		if !metav1.IsControlledBy(&cq, policy) {
			res, err := r.markDegraded(ctx, policy, reasonKueueConflict,
				fmt.Sprintf("ClusterQueue %s already exists and is not owned by this policy", name))
			return res, true, err
		}
		// Correct drift on the fields this controller owns, leaving server-defaulted fields intact.
		before := cq.Spec.DeepCopy()
		applyClusterQueueSpec(&cq, policy)
		if released := releaseHold(&cq); released || !equality.Semantic.DeepEqual(*before, cq.Spec) {
			if err := r.Update(ctx, &cq); err != nil {
				return ctrl.Result{}, false, err
			}
			log.Info("Corrected ClusterQueue drift", "clusterQueue", name)
		}
	}

	// Sync the namespaced LocalQueue in the tenant target namespace.
	lqKey := types.NamespacedName{Name: name, Namespace: policy.Spec.TargetNamespace}
	want := kueuev1beta1.ClusterQueueReference(name)
	var lq kueuev1beta1.LocalQueue
	switch err := r.Get(ctx, lqKey, &lq); {
	case apierrors.IsNotFound(err):
		lq = kueuev1beta1.LocalQueue{
			Name: name, Namespace: policy.Spec.TargetNamespace,
			Spec: kueuev1beta1.LocalQueueSpec{ClusterQueue: want},
		}
		if err := controllerutil.SetControllerReference(policy, &lq, r.Scheme); err != nil {
			return ctrl.Result{}, false, err
		}
		if err := r.Create(ctx, &lq); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return ctrl.Result{RequeueAfter: time.Second}, true, nil
			}
			return ctrl.Result{}, false, err
		}
		log.Info("Created LocalQueue", "localQueue", lqKey.String())
	case err != nil:
		return ctrl.Result{}, false, err
	default:
		if !metav1.IsControlledBy(&lq, policy) {
			res, err := r.markDegraded(ctx, policy, reasonKueueConflict,
				fmt.Sprintf("LocalQueue %s already exists and is not owned by this policy", lqKey.String()))
			return res, true, err
		}
		if lq.Spec.ClusterQueue != want {
			lq.Spec.ClusterQueue = want
			if err := r.Update(ctx, &lq); err != nil {
				return ctrl.Result{}, false, err
			}
			log.Info("Corrected LocalQueue drift", "localQueue", lqKey.String())
		}
	}

	return ctrl.Result{}, false, nil
}

// deleteKueueQuota removes the per-tenant Kueue ClusterQueue and LocalQueue this policy owns.
//
// It is called when trainingQuota flips false or on policy deletion, and it ignores not-found so it is safe to call repeatedly.
//
// The queue name is derived from the tenant, which two policies in different namespaces can share, so deletion only ever removes a queue this policy controls.
//
// Deleting purely by name would let a non-owning policy tear down another policy's active queue, which the create path already refuses to do.
//
// envtest has no garbage collector, so this explicit cleanup is what removes the owned queues in tests; in a real cluster the owner references remove them as well.
func (r *GPUQuotaPolicyReconciler) deleteKueueQuota(ctx context.Context, policy *platformv1.GPUQuotaPolicy) error {
	name := kueueQueueName(policy.Spec.Tenant)

	// Each delete is conditioned on the copy whose ownership was just checked.
	lqKey := types.NamespacedName{Name: name, Namespace: policy.Spec.TargetNamespace}
	if _, err := deleteOwnedChild(ctx, r.Client, r.Scheme, policy, lqKey, &kueuev1beta1.LocalQueue{}); err != nil {
		return err
	}
	if _, err := deleteOwnedChild(ctx, r.Client, r.Scheme, policy, types.NamespacedName{Name: name}, &kueuev1beta1.ClusterQueue{}); err != nil {
		return err
	}
	return nil
}
