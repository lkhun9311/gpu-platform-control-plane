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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpuclass"
)

var _ = Describe("GPUQuotaPolicy class limits", func() {
	const resourceName = "test-quota-classes"
	const tenant = "team-classes"
	const targetNS = "tenant-classes-ns"

	ctx := context.Background()
	key := types.NamespacedName{Name: resourceName}
	cqKey := types.NamespacedName{Name: "gpu-" + tenant}
	lqKey := types.NamespacedName{Name: "gpu-" + tenant, Namespace: targetNS}

	reconcileUntilSteady := func() {
		r := &GPUQuotaPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
	}

	ensure := func(rf *kueuev1beta1.ResourceFlavor) {
		if err := k8sClient.Create(ctx, rf); err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	}

	classFlavor := func(class string) *kueuev1beta1.ResourceFlavor {
		rf := &kueuev1beta1.ResourceFlavor{}
		rf.Name = gpuclass.FlavorName(class)
		rf.Spec.NodeLabels = map[string]string{gpuclass.Key: class}
		rf.Spec.NodeTaints = []corev1.Taint{{Key: gpuclass.Key, Value: class, Effect: corev1.TaintEffectNoSchedule}}
		return rf
	}

	classPolicy := func(classes ...platformv1.GPUClassLimit) *platformv1.GPUQuotaPolicy {
		var sum int32
		for _, c := range classes {
			sum += c.GPUCount
		}
		p := &platformv1.GPUQuotaPolicy{}
		p.Name = resourceName
		p.Spec = platformv1.GPUQuotaPolicySpec{
			Tenant: tenant, TargetNamespace: targetNS, TrainingQuota: true,
			Limits: platformv1.GPUQuotaLimits{GPUCount: sum, Classes: classes},
		}
		return p
	}

	synced := func() *platformv1.GPUQuotaPolicy {
		got := &platformv1.GPUQuotaPolicy{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}

	BeforeEach(func() {
		ns := &corev1.Namespace{}
		ns.Name = targetNS
		if err := k8sClient.Create(ctx, ns); err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		plain := &kueuev1beta1.ResourceFlavor{}
		plain.Name = gpuclass.PlainFlavor
		ensure(plain)
		ensure(classFlavor("a10g"))
		ensure(classFlavor("l40s"))
	})

	AfterEach(func() {
		policy := &platformv1.GPUQuotaPolicy{}
		if err := k8sClient.Get(ctx, key, policy); err == nil {
			policy.Finalizers = nil
			Expect(k8sClient.Update(ctx, policy)).To(Succeed())
			Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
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

	It("publishes one flavor quota for each class and none for the plain flavor", func() {
		Expect(k8sClient.Create(ctx, classPolicy(
			platformv1.GPUClassLimit{Class: "l40s", GPUCount: 3},
			platformv1.GPUClassLimit{Class: "a10g", GPUCount: 2},
		))).To(Succeed())
		reconcileUntilSteady()

		cq := &kueuev1beta1.ClusterQueue{}
		Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
		Expect(cq.Spec.ResourceGroups).To(HaveLen(1))
		flavors := cq.Spec.ResourceGroups[0].Flavors
		Expect(flavors).To(HaveLen(2))
		Expect(string(flavors[0].Name)).To(Equal("gpu-a10g"))
		Expect(flavors[0].Resources[0].NominalQuota.Value()).To(Equal(int64(2)))
		Expect(string(flavors[1].Name)).To(Equal("gpu-l40s"))
		Expect(flavors[1].Resources[0].NominalQuota.Value()).To(Equal(int64(3)))
		Expect(synced().Status.Phase).To(Equal(phaseSynced))
	})

	// Mutation that turns this red: skip classFlavorProblem in syncKueueTrainingQuota.
	It("is Degraded, names the known classes and writes no queue for a class no flavor defines", func() {
		Expect(k8sClient.Create(ctx, classPolicy(
			platformv1.GPUClassLimit{Class: "a10g", GPUCount: 1},
			platformv1.GPUClassLimit{Class: "h100", GPUCount: 1},
		))).To(Succeed())
		reconcileUntilSteady()

		got := synced()
		Expect(got.Status.Phase).To(Equal(phaseDegraded))
		cond := meta.FindStatusCondition(got.Status.Conditions, conditionSynced)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(reasonGPUClassUnknown))
		Expect(cond.Message).To(ContainSubstring("no ResourceFlavor gpu-h100 defines class h100"))
		Expect(cond.Message).To(ContainSubstring("a10g, l40s"))
		Expect(errors.IsNotFound(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{}))).To(BeTrue(),
			"a queue was written for a policy whose class limits cannot hold")
	})

	// Kueue reports a missing flavor and says nothing about one that places its Pods on any node.
	It("is Degraded for a class whose flavor has lost its node labels", func() {
		broken := classFlavor("nolabel")
		broken.Spec.NodeLabels = nil
		ensure(broken)
		Expect(k8sClient.Create(ctx, classPolicy(platformv1.GPUClassLimit{Class: "nolabel", GPUCount: 1}))).To(Succeed())
		reconcileUntilSteady()

		got := synced()
		Expect(got.Status.Phase).To(Equal(phaseDegraded))
		cond := meta.FindStatusCondition(got.Status.Conditions, conditionSynced)
		Expect(cond.Reason).To(Equal(reasonGPUClassUnknown))
		Expect(cond.Message).To(ContainSubstring("nodeLabels"))
		Expect(errors.IsNotFound(k8sClient.Get(ctx, cqKey, &kueuev1beta1.ClusterQueue{}))).To(BeTrue())
	})

	// Kueue accepts such an edit of a flavor in use, and would then give this quota to a job of any class.
	//
	// Mutation that turns this red: skip holdOnMalformedFlavor in syncKueueTrainingQuota.
	It("stops new admissions while a flavor in use is malformed, and starts them again once it is whole", func() {
		ensure(classFlavor("edited"))
		Expect(k8sClient.Create(ctx, classPolicy(platformv1.GPUClassLimit{Class: "edited", GPUCount: 1}))).To(Succeed())
		reconcileUntilSteady()
		stopPolicy := func() kueuev1beta1.StopPolicy {
			cq := &kueuev1beta1.ClusterQueue{}
			Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
			return *cq.Spec.StopPolicy
		}
		edit := func(change func(*kueuev1beta1.ResourceFlavor)) {
			rf := &kueuev1beta1.ResourceFlavor{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: gpuclass.FlavorName("edited")}, rf)).To(Succeed())
			change(rf)
			Expect(k8sClient.Update(ctx, rf)).To(Succeed())
			reconcileUntilSteady()
		}
		whole := classFlavor("edited").Spec
		Expect(stopPolicy()).To(Equal(kueuev1beta1.None))
		for _, change := range []func(*kueuev1beta1.ResourceFlavor){
			func(rf *kueuev1beta1.ResourceFlavor) { rf.Spec.NodeTaints = nil },
			func(rf *kueuev1beta1.ResourceFlavor) {
				rf.Spec.Tolerations = []corev1.Toleration{gpuclass.Toleration("edited")}
			},
		} {
			edit(change)
			Expect(stopPolicy()).To(Equal(kueuev1beta1.Hold))
			Expect(synced().Status.Phase).To(Equal(phaseDegraded))
			edit(func(rf *kueuev1beta1.ResourceFlavor) { rf.Spec = *whole.DeepCopy() })
			Expect(stopPolicy()).To(Equal(kueuev1beta1.None))
			Expect(synced().Status.Phase).To(Equal(phaseSynced))
		}

		// A person who drains the queue while it is held keeps the drain when the flavor is whole again.
		//
		// Mutation that turns this red: set StopPolicy to None in releaseHold whatever it is.
		edit(func(rf *kueuev1beta1.ResourceFlavor) { rf.Spec.NodeTaints = nil })
		held := &kueuev1beta1.ClusterQueue{}
		Expect(k8sClient.Get(ctx, cqKey, held)).To(Succeed())
		held.Spec.StopPolicy = ptr.To(kueuev1beta1.HoldAndDrain)
		Expect(k8sClient.Update(ctx, held)).To(Succeed())
		edit(func(rf *kueuev1beta1.ResourceFlavor) { rf.Spec = *whole.DeepCopy() })
		Expect(stopPolicy()).To(Equal(kueuev1beta1.HoldAndDrain))
		Expect(k8sClient.Get(ctx, cqKey, held)).To(Succeed())
		Expect(held.Annotations).NotTo(HaveKey(kueueHeldAnnotation))
		held.Spec.StopPolicy = ptr.To(kueuev1beta1.None)
		Expect(k8sClient.Update(ctx, held)).To(Succeed())

		// A queue that a person stopped stays stopped.
		cq := &kueuev1beta1.ClusterQueue{}
		Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
		drain := kueuev1beta1.HoldAndDrain
		cq.Spec.StopPolicy = &drain
		Expect(k8sClient.Update(ctx, cq)).To(Succeed())
		edit(func(rf *kueuev1beta1.ResourceFlavor) { rf.Spec.NodeTaints = nil })
		edit(func(rf *kueuev1beta1.ResourceFlavor) { rf.Spec = *whole.DeepCopy() })
		Expect(stopPolicy()).To(Equal(kueuev1beta1.HoldAndDrain))
	})

	It("wakes the policies that limit the class of an edited flavor, and no other", func() {
		Expect(k8sClient.Create(ctx, classPolicy(platformv1.GPUClassLimit{Class: "a10g", GPUCount: 1}))).To(Succeed())
		r := &GPUQuotaPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		Expect(r.mapFlavorToPolicies(ctx, classFlavor("a10g"))).To(ConsistOf(reconcile.Request{NamespacedName: key}))
		Expect(r.mapFlavorToPolicies(ctx, classFlavor("l40s"))).To(BeEmpty())
	})

	It("keeps rendering the plain flavor alone for a policy with one plain limit, with class flavors present", func() {
		p := classPolicy()
		p.Spec.Limits = platformv1.GPUQuotaLimits{GPUCount: 4}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		reconcileUntilSteady()

		cq := &kueuev1beta1.ClusterQueue{}
		Expect(k8sClient.Get(ctx, cqKey, cq)).To(Succeed())
		flavors := cq.Spec.ResourceGroups[0].Flavors
		Expect(flavors).To(HaveLen(1))
		Expect(string(flavors[0].Name)).To(Equal("gpu"))
		Expect(flavors[0].Resources[0].NominalQuota.Value()).To(Equal(int64(4)))
		Expect(synced().Status.Phase).To(Equal(phaseSynced))
	})

	Context("the rules the API server holds", func() {
		It("refuses class limits without trainingQuota", func() {
			p := classPolicy(platformv1.GPUClassLimit{Class: "a10g", GPUCount: 1})
			p.Spec.TrainingQuota = false
			err := k8sClient.Create(ctx, p)
			Expect(err).To(MatchError(ContainSubstring("limits.classes needs trainingQuota")))
		})

		It("refuses a gpuCount that is not the sum of the classes", func() {
			p := classPolicy(platformv1.GPUClassLimit{Class: "a10g", GPUCount: 1}, platformv1.GPUClassLimit{Class: "l40s", GPUCount: 2})
			p.Spec.Limits.GPUCount = 4
			err := k8sClient.Create(ctx, p)
			Expect(err).To(MatchError(ContainSubstring("gpuCount must equal the sum")))
		})

		It("refuses an empty class list, which would read as a plain limit", func() {
			// omitempty drops an empty list from the typed object, so it is sent as written.
			u := &unstructured.Unstructured{}
			Expect(u.UnmarshalJSON([]byte(`{"apiVersion":"platform.lkhun9311.github.io/v1","kind":"GPUQuotaPolicy","metadata":{"name":"` + resourceName +
				`"},"spec":{"tenant":"` + tenant + `","targetNamespace":"` + targetNS + `","trainingQuota":true,"limits":{"gpuCount":0,"classes":[]}}}`))).To(Succeed())
			err := k8sClient.Create(ctx, u)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("spec.limits.classes"))
		})

		It("refuses adding class limits to a policy created with one plain limit", func() {
			p := classPolicy()
			p.Spec.Limits = platformv1.GPUQuotaLimits{GPUCount: 2}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			p.Spec.Limits.Classes = []platformv1.GPUClassLimit{{Class: "a10g", GPUCount: 2}}
			Expect(k8sClient.Update(ctx, p)).To(MatchError(ContainSubstring("fixed at creation")))
		})

		It("refuses dropping class limits from a policy created with them", func() {
			p := classPolicy(platformv1.GPUClassLimit{Class: "a10g", GPUCount: 2})
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			p.Spec.Limits.Classes = nil
			Expect(k8sClient.Update(ctx, p)).To(MatchError(ContainSubstring("fixed at creation")))
		})

		It("refuses taking a class out, and accepts a new count and a new class", func() {
			p := classPolicy(platformv1.GPUClassLimit{Class: "a10g", GPUCount: 2}, platformv1.GPUClassLimit{Class: "l40s", GPUCount: 1})
			Expect(k8sClient.Create(ctx, p)).To(Succeed())

			p.Spec.Limits = platformv1.GPUQuotaLimits{GPUCount: 2, Classes: []platformv1.GPUClassLimit{{Class: "a10g", GPUCount: 2}}}
			Expect(k8sClient.Update(ctx, p)).To(MatchError(ContainSubstring("cannot be taken out")))

			Expect(k8sClient.Get(ctx, key, p)).To(Succeed())
			p.Spec.Limits = platformv1.GPUQuotaLimits{GPUCount: 4, Classes: []platformv1.GPUClassLimit{
				{Class: "a10g", GPUCount: 0}, {Class: "l40s", GPUCount: 3}, {Class: "t4", GPUCount: 1},
			}}
			Expect(k8sClient.Update(ctx, p)).To(Succeed())
		})
	})
})
