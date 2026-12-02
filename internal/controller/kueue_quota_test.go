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

	"k8s.io/apimachinery/pkg/api/meta"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

var _ = Describe("GPUQuotaPolicy Kueue sync", func() {
	Context("When trainingQuota is set", func() {
		const resourceName = "test-quota-kueue"
		const tenant = "team-kueue"
		const targetNS = "tenant-kueue-ns"
		const gpuFlavor = "gpu"

		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName}
		cqKey := types.NamespacedName{Name: "gpu-" + tenant}
		lqKey := types.NamespacedName{Name: "gpu-" + tenant, Namespace: targetNS}

		reconciler := func() *GPUQuotaPolicyReconciler {
			return &GPUQuotaPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		}

		reconcileUntilSteady := func() {
			for range 3 {
				_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
			}
		}

		BeforeEach(func() {
			By("ensuring the target namespace exists")
			ns := &corev1.Namespace{Name: targetNS}
			if err := k8sClient.Create(ctx, ns); err != nil && !errors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}

			By("ensuring the shared gpu ResourceFlavor fixture exists")
			flavor := &kueuev1beta1.ResourceFlavor{Name: gpuFlavor}
			if err := k8sClient.Create(ctx, flavor); err != nil && !errors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		})

		AfterEach(func() {
			policy := &platformv1.GPUQuotaPolicy{}
			if err := k8sClient.Get(ctx, key, policy); err == nil {
				policy.Finalizers = nil
				Expect(k8sClient.Update(ctx, policy)).To(Succeed())
				Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
			}
			rqKey := types.NamespacedName{Name: "gpuquota-" + resourceName, Namespace: targetNS}
			rq := &corev1.ResourceQuota{}
			if err := k8sClient.Get(ctx, rqKey, rq); err == nil {
				Expect(k8sClient.Delete(ctx, rq)).To(Succeed())
			}
			lq := &kueuev1beta1.LocalQueue{}
			if err := k8sClient.Get(ctx, lqKey, lq); err == nil {
				Expect(k8sClient.Delete(ctx, lq)).To(Succeed())
			}
			cq := &kueuev1beta1.ClusterQueue{}
			if err := k8sClient.Get(ctx, cqKey, cq); err == nil {
				Expect(k8sClient.Delete(ctx, cq)).To(Succeed())
			}
		})

		It("creates a ClusterQueue and LocalQueue when trainingQuota is true", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())

			reconcileUntilSteady()

			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			Expect(string(cq.Spec.Cohort)).To(Equal("gpu-platform"))
			Expect(cq.Spec.ResourceGroups).To(HaveLen(1))
			Expect(cq.Spec.ResourceGroups[0].CoveredResources).To(ConsistOf(corev1.ResourceName("nvidia.com/gpu")))
			Expect(cq.Spec.ResourceGroups[0].Flavors).To(HaveLen(1))
			Expect(string(cq.Spec.ResourceGroups[0].Flavors[0].Name)).To(Equal(gpuFlavor))
			nominal := cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota
			Expect(nominal.Value()).To(Equal(int64(12)))
			Expect(cq.Spec.Preemption).NotTo(BeNil())
			Expect(cq.Spec.Preemption.ReclaimWithinCohort).To(Equal(kueuev1beta1.PreemptionPolicyAny))
			Expect(cq.Spec.Preemption.WithinClusterQueue).To(Equal(kueuev1beta1.PreemptionPolicyLowerPriority))
			// Only the policy's own namespace may admit into the queue; an empty selector admitted every namespace.
			Expect(cq.Spec.NamespaceSelector).To(Equal(&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: corev1.LabelMetadataName, Operator: metav1.LabelSelectorOpIn, Values: []string{targetNS},
			}}}))

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(metav1.IsControlledBy(cq, got)).To(BeTrue())

			lq := &kueuev1beta1.LocalQueue{}
			Expect(k8sClient.Get(ctx, lqKey, lq)).To(Succeed())
			Expect(string(lq.Spec.ClusterQueue)).To(Equal("gpu-" + tenant))
			Expect(metav1.IsControlledBy(lq, got)).To(BeTrue())
		})

		// Synced answers a narrower question than a reader assumes: it says the objects were WRITTEN.
		// A ClusterQueue written exactly as specified can still admit nothing — most obviously when the
		// shared ResourceFlavor it references is absent, which Kueue reports as Active=False FlavorNotFound.
		//
		// That happened on a live cluster.
		// The policy read Synced=True, phase=Synced, and every training Job submitted to it sat suspended
		// forever with the tenant's quota apparently in place.
		//
		// envtest runs no Kueue controller, so the Active condition is written by hand here — which is the
		// right fidelity for this spec: what is under test is whether the POLICY reads it, not whether Kueue
		// sets it.
		//
		// Mutation that turns this red: drop the Admitting condition, or report it True regardless.
		It("does not claim to be admitting when its ClusterQueue is not", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			// Kueue's own answer for a queue whose flavor does not exist.
			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			meta.SetStatusCondition(&cq.Status.Conditions, metav1.Condition{
				Type: "Active", Status: metav1.ConditionFalse, Reason: "FlavorNotFound",
				Message: "Can't admit new workloads: references missing ResourceFlavor(s): gpu.",
			})
			Expect(k8sClient.Status().Update(ctx, cq)).To(Succeed())

			reconcileUntilSteady()

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())

			// Synced stays true, because it IS synced.
			// The two facts are reported separately on purpose.
			synced := meta.FindStatusCondition(got.Status.Conditions, conditionSynced)
			Expect(synced).NotTo(BeNil())
			Expect(synced.Status).To(Equal(metav1.ConditionTrue))

			admitting := meta.FindStatusCondition(got.Status.Conditions, conditionAdmitting)
			Expect(admitting).NotTo(BeNil(), "a policy with a queue reports nothing about whether it admits")
			Expect(admitting.Status).To(Equal(metav1.ConditionFalse))
			// Kueue's reason is carried through rather than reworded, so an operator searching for the string
			// Kueue printed finds it here.
			Expect(admitting.Message).To(ContainSubstring("FlavorNotFound"))
		})

		It("says Unknown, not False, while the ClusterQueue has published no Active condition", func() {
			// The queue exists and has answered nothing yet.
			// Kueue writes Active on its own schedule, and there is no Kueue controller in envtest, so this
			// is the state right after the queue is created.
			//
			// It used to report Admitting=False/ClusterQueueInactive -- the same answer Kueue gives when a
			// queue authoritatively admits nothing.
			// An operator reading False could not tell "not yet" from "no", and the two call for opposite
			// responses: wait, or go find the missing ResourceFlavor.
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			By("confirming the queue really was created, so this tests the unreported path and not an absent queue")
			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			Expect(meta.FindStatusCondition(cq.Status.Conditions, "Active")).To(BeNil(),
				"the queue already reported Active, so this spec is exercising a different branch than it names")

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			admitting := meta.FindStatusCondition(got.Status.Conditions, conditionAdmitting)
			Expect(admitting).NotTo(BeNil())
			Expect(admitting.Status).To(Equal(metav1.ConditionUnknown),
				"a queue that has not answered was reported as a queue that said no")
			Expect(admitting.Reason).To(Equal(reasonQueueUnreported))

			By("checking the phase is untouched, since not-yet-answered is not an enforcement failure")
			Expect(got.Status.Phase).To(Equal(phaseSynced))
		})

		It("reports admitting once its ClusterQueue is active", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			meta.SetStatusCondition(&cq.Status.Conditions, metav1.Condition{
				Type: "Active", Status: metav1.ConditionTrue, Reason: "Ready", Message: "Can admit new workloads",
			})
			Expect(k8sClient.Status().Update(ctx, cq)).To(Succeed())

			reconcileUntilSteady()

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			admitting := meta.FindStatusCondition(got.Status.Conditions, conditionAdmitting)
			Expect(admitting).NotTo(BeNil())
			Expect(admitting.Status).To(Equal(metav1.ConditionTrue),
				"an active queue was still reported as not admitting, so the condition is a constant")
		})

		// Kueue's Active condition has three statuses, and Unknown is Kueue saying it cannot tell.
		// It used to fall through to Admitting=False, a verdict Kueue never gave.
		//
		// Mutation that turns this red: map every non-True Active status to False.
		It("says Unknown, not False, when the ClusterQueue itself reports Active=Unknown", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			meta.SetStatusCondition(&cq.Status.Conditions, metav1.Condition{
				Type: "Active", Status: metav1.ConditionUnknown, Reason: "QueueStateUnknown",
				Message: "queue state could not be determined",
			})
			Expect(k8sClient.Status().Update(ctx, cq)).To(Succeed())

			reconcileUntilSteady()

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			admitting := meta.FindStatusCondition(got.Status.Conditions, conditionAdmitting)
			Expect(admitting).NotTo(BeNil())
			Expect(admitting.Status).To(Equal(metav1.ConditionUnknown),
				"Kueue said it could not tell, and the policy reported that the queue admits nothing")
			Expect(admitting.Reason).To(Equal(reasonQueueActiveUnknown))
			// Kueue's own reason is carried through, as it is for Active=False.
			Expect(admitting.Message).To(ContainSubstring("QueueStateUnknown"))
		})

		// A degrade returns before the Admitting condition is recomputed.
		// Without its own handling, an Admitting=True from the last healthy pass survived beside phase=Degraded.
		// The LocalQueue is the object swapped here because a training policy has no namespace ResourceQuota to collide with.
		//
		// Mutation that turns this red: leave Admitting untouched in markDegraded.
		It("stops reporting Admitting=True once a policy that was admitting degrades on a conflict", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			meta.SetStatusCondition(&cq.Status.Conditions, metav1.Condition{
				Type: "Active", Status: metav1.ConditionTrue, Reason: "Ready", Message: "Can admit new workloads",
			})
			Expect(k8sClient.Status().Update(ctx, cq)).To(Succeed())
			reconcileUntilSteady()

			By("confirming the policy really was admitting, so the degrade below has a True to leave behind")
			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			admitting := meta.FindStatusCondition(got.Status.Conditions, conditionAdmitting)
			Expect(admitting).NotTo(BeNil())
			Expect(admitting.Status).To(Equal(metav1.ConditionTrue))

			By("replacing the policy's LocalQueue with one it does not own")
			lq := &kueuev1beta1.LocalQueue{}
			Expect(k8sClient.Get(ctx, lqKey, lq)).To(Succeed())
			Expect(k8sClient.Delete(ctx, lq)).To(Succeed())
			foreign := &kueuev1beta1.LocalQueue{
				Name: lqKey.Name, Namespace: lqKey.Namespace,
				Spec: kueuev1beta1.LocalQueueSpec{ClusterQueue: "someone-else"},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())

			_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(phaseDegraded))
			admitting = meta.FindStatusCondition(got.Status.Conditions, conditionAdmitting)
			Expect(admitting).NotTo(BeNil(), "a training policy stopped saying anything about admission")
			Expect(admitting.Status).To(Equal(metav1.ConditionUnknown),
				"a degraded policy still reported the Admitting=True of its last healthy pass")
			Expect(admitting.Reason).To(Equal(reasonPolicyDegraded))
			Expect(admitting.ObservedGeneration).To(Equal(got.Generation))
		})

		It("creates neither a ClusterQueue nor a LocalQueue when trainingQuota is false", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   false,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())

			reconcileUntilSteady()

			Expect(errors.IsNotFound(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{}))).To(BeTrue())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, lqKey, &kueuev1beta1.LocalQueue{}))).To(BeTrue())
		})

		// trainingQuota is immutable because flipping it moved the ceiling between ledgers in one reconcile: from
		// false to true the ResourceQuota went and the GPU Pods it was charging kept running with Kueue never
		// counting them.
		// Both directions are refused by the API server, and nothing the controller had synced moves.
		//
		// Mutation that turns this red: delete the XValidation rule on GPUQuotaPolicySpec, and regenerate the CRD.
		It("refuses flipping trainingQuota from true to false and leaves the queues in place", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			got.Spec.TrainingQuota = false
			err := k8sClient.Update(ctx, got)
			Expect(errors.IsInvalid(err)).To(BeTrue(), "the flip was not refused as invalid: %v", err)
			Expect(err.Error()).To(ContainSubstring("trainingQuota is immutable"))

			reconcileUntilSteady()
			Expect(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{})).To(Succeed())
			Expect(k8sClient.Get(ctx, lqKey, &kueuev1beta1.LocalQueue{})).To(Succeed())
		})

		It("deletes the ClusterQueue and LocalQueue on policy deletion", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			Expect(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{})).To(Succeed())
			Expect(k8sClient.Get(ctx, lqKey, &kueuev1beta1.LocalQueue{})).To(Succeed())

			toDelete := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, toDelete)).To(Succeed())
			Expect(k8sClient.Delete(ctx, toDelete)).To(Succeed())

			reconcileUntilSteady()

			Expect(errors.IsNotFound(k8sClient.Get(ctx, key, &platformv1.GPUQuotaPolicy{}))).To(BeTrue())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{}))).To(BeTrue())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, lqKey, &kueuev1beta1.LocalQueue{}))).To(BeTrue())
		})

		It("does not delete a ClusterQueue owned by another policy sharing the tenant", func() {
			By("creating the owning policy with training quota")
			owner := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, owner)).To(Succeed())
			reconcileUntilSteady()
			Expect(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{})).To(Succeed())

			By("creating a second policy for the same tenant in another namespace, opted out of training quota")
			otherNS := targetNS + "-2"
			ns := &corev1.Namespace{Name: otherNS}
			if err := k8sClient.Create(ctx, ns); err != nil && !errors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}
			otherKey := types.NamespacedName{Name: resourceName + "-2"}
			other := &platformv1.GPUQuotaPolicy{
				Name: otherKey.Name,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: otherNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   false,
				},
			}
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			for range 3 {
				_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: otherKey})
				Expect(err).NotTo(HaveOccurred())
			}

			By("confirming the non-owning policy did not remove the owner's ClusterQueue")
			Expect(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{})).To(Succeed())

			By("cleaning up the second policy")
			got := &platformv1.GPUQuotaPolicy{}
			if err := k8sClient.Get(ctx, otherKey, got); err == nil {
				got.Finalizers = nil
				Expect(k8sClient.Update(ctx, got)).To(Succeed())
				Expect(k8sClient.Delete(ctx, got)).To(Succeed())
			}
		})

		// The tenant field's comment tells operators that one tenant across namespaces is not supported, and why.
		// This pins the training half of that statement: the second policy is Degraded, not silently sharing a queue.
		It("degrades a second training policy for the same tenant instead of sharing its ClusterQueue", func() {
			owner := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, owner)).To(Succeed())
			reconcileUntilSteady()

			otherNS := targetNS + "-3"
			if err := k8sClient.Create(ctx, &corev1.Namespace{Name: otherNS}); err != nil && !errors.IsAlreadyExists(err) {
				Expect(err).NotTo(HaveOccurred())
			}
			otherKey := types.NamespacedName{Name: resourceName + "-3"}
			Expect(k8sClient.Create(ctx, &platformv1.GPUQuotaPolicy{
				Name: otherKey.Name,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: otherNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 4},
					TrainingQuota:   true,
				},
			})).To(Succeed())
			for range 3 {
				_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: otherKey})
				Expect(err).NotTo(HaveOccurred())
			}

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, otherKey, got)).To(Succeed())
			Expect(got.Status.Phase).To(Equal(phaseDegraded))
			cond := findCondition(got.Status.Conditions, conditionSynced)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal(reasonKueueConflict))

			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			nominal := cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota
			Expect(nominal.Value()).To(Equal(int64(12)), "the second policy rewrote the first one's quota")

			got.Finalizers = nil
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			Expect(k8sClient.Delete(ctx, got)).To(Succeed())
		})

		It("corrects a mutated ClusterQueue nominal quota (drift recovery)", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota = *resource.NewQuantity(99, resource.DecimalSI)
			Expect(k8sClient.Update(ctx, cq)).To(Succeed())

			reconcileUntilSteady()

			corrected := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, corrected)).To(Succeed())
			nominal := corrected.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota
			Expect(nominal.Value()).To(Equal(int64(12)))
		})

		It("does not cap GPUs in a namespace ResourceQuota when trainingQuota is true", func() {
			By("creating a policy with training quota enabled")
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   true,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			By("confirming the GPU ceiling lives only in the ClusterQueue, not a namespace ResourceQuota")
			rqKey := types.NamespacedName{Name: "gpuquota-" + resourceName, Namespace: targetNS}
			Expect(errors.IsNotFound(k8sClient.Get(ctx, rqKey, &corev1.ResourceQuota{}))).To(BeTrue())
			Expect(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{})).To(Succeed())
		})

		// The direction the rule exists for. false is never stored, because the field is omitempty, which is why
		// the rule is written on the spec rather than on the field: on the field it would not be evaluated here.
		//
		// Mutation that turns this red: move the rule onto the trainingQuota field as self == oldSelf.
		It("refuses flipping trainingQuota from false to true and keeps the namespace ResourceQuota", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
					TrainingQuota:   false,
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())
			reconcileUntilSteady()

			rqKey := types.NamespacedName{Name: "gpuquota-" + resourceName, Namespace: targetNS}
			Expect(k8sClient.Get(ctx, rqKey, &corev1.ResourceQuota{})).To(Succeed())

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			got.Spec.TrainingQuota = true
			err := k8sClient.Update(ctx, got)
			Expect(errors.IsInvalid(err)).To(BeTrue(), "the flip was not refused as invalid: %v", err)
			Expect(err.Error()).To(ContainSubstring("trainingQuota is immutable"))

			reconcileUntilSteady()
			Expect(k8sClient.Get(ctx, rqKey, &corev1.ResourceQuota{})).To(Succeed())
			Expect(errors.IsNotFound(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{}))).To(BeTrue())
		})

		// The rule must not refuse an ordinary edit of a policy whose trainingQuota was never set.
		//
		// Mutation that turns this red: write the rule as self.trainingQuota == oldSelf.trainingQuota, which
		// errors when the field is absent.
		It("still accepts an edit that leaves an unset trainingQuota unset", func() {
			policy := &platformv1.GPUQuotaPolicy{
				Name: resourceName,
				Spec: platformv1.GPUQuotaPolicySpec{
					Tenant:          tenant,
					TargetNamespace: targetNS,
					Limits:          platformv1.GPUQuotaLimits{GPUCount: 12},
				},
			}
			Expect(k8sClient.Create(ctx, policy)).To(Succeed())

			got := &platformv1.GPUQuotaPolicy{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			got.Spec.Limits.GPUCount = 8
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
		})
	})
})
