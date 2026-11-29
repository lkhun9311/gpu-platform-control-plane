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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A quota child is deleted by name after its ownership was checked on an earlier read.
// Without a precondition the API server deletes whatever holds the name at that moment, which may be an object
// this policy never owned.
// Each of the four deletes has to carry the UID and resourceVersion of the copy it just checked.
// Mutation that must turn these red: drop the Preconditions option from any one of the four deletes.
var _ = Describe("quota cleanup deletes only the child it checked", func() {
	ctx := context.Background()
	const policyName = "precond"
	const tenant = "precond-t"
	const ns = "precond-ns"

	newPolicy := func(deleting bool) *platformv1.GPUQuotaPolicy {
		p := &platformv1.GPUQuotaPolicy{
			Name: policyName, UID: "policy-uid",
			Finalizers: []string{gpuQuotaFinalizer},
			Spec: platformv1.GPUQuotaPolicySpec{
				Tenant: tenant, TargetNamespace: ns, TrainingQuota: true,
				Limits: platformv1.GPUQuotaLimits{GPUCount: 2},
			},
		}
		if deleting {
			p.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		}
		return p
	}
	owned := func(p *platformv1.GPUQuotaPolicy, obj client.Object) client.Object {
		Expect(controllerutil.SetControllerReference(p, obj, k8sClient.Scheme())).To(Succeed())
		return obj
	}
	rqKey := types.NamespacedName{Name: quotaName(policyName), Namespace: ns}
	lqKey := types.NamespacedName{Name: kueueQueueName(tenant), Namespace: ns}
	cqKey := types.NamespacedName{Name: kueueQueueName(tenant)}

	children := func(p *platformv1.GPUQuotaPolicy) []client.Object {
		return []client.Object{
			owned(p, &corev1.ResourceQuota{Name: rqKey.Name, Namespace: ns, UID: "rq-a",
				Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{gpuRequestsResource: *resource.NewQuantity(2, resource.DecimalSI)}}}),
			owned(p, &kueuev1beta1.LocalQueue{Name: lqKey.Name, Namespace: ns, UID: "lq-a",
				Spec: kueuev1beta1.LocalQueueSpec{ClusterQueue: kueuev1beta1.ClusterQueueReference(cqKey.Name)}}),
			owned(p, &kueuev1beta1.ClusterQueue{Name: cqKey.Name, UID: "cq-a"}),
		}
	}

	// deletesSeen reconciles once and returns the options each Delete carried, keyed by kind and the stored copy it targeted.
	deletesSeen := func(p *platformv1.GPUQuotaPolicy, objs ...client.Object) (map[string]*client.DeleteOptions, map[string]client.Object) {
		base := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(append([]client.Object{p, &corev1.Namespace{Name: ns}}, objs...)...).
			WithStatusSubresource(&platformv1.GPUQuotaPolicy{}).
			Build()
		stored := map[string]client.Object{}
		for _, o := range objs {
			cur := o.DeepCopyObject().(client.Object)
			Expect(base.Get(ctx, client.ObjectKeyFromObject(o), cur)).To(Succeed())
			stored[fmt.Sprintf("%T", o)] = cur
		}
		seen := map[string]*client.DeleteOptions{}
		c := interceptor.NewClient(base, interceptor.Funcs{
			Delete: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				do := &client.DeleteOptions{}
				do.ApplyOptions(opts)
				seen[fmt.Sprintf("%T", obj)] = do
				return w.Delete(ctx, obj, opts...)
			},
		})
		_, err := (&GPUQuotaPolicyReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: policyName}})
		Expect(err).NotTo(HaveOccurred())
		return seen, stored
	}
	expectPrecondition := func(seen map[string]*client.DeleteOptions, stored map[string]client.Object, kind string) {
		do, ok := seen[kind]
		Expect(ok).To(BeTrue(), "no Delete of %s was sent", kind)
		Expect(do.Preconditions).NotTo(BeNil(), "the Delete of %s carried no precondition", kind)
		Expect(do.Preconditions.UID).NotTo(BeNil(), "the Delete of %s carried no UID", kind)
		Expect(*do.Preconditions.UID).To(Equal(stored[kind].GetUID()))
		Expect(do.Preconditions.ResourceVersion).NotTo(BeNil(), "the Delete of %s carried no resourceVersion", kind)
		Expect(*do.Preconditions.ResourceVersion).To(Equal(stored[kind].GetResourceVersion()))
	}

	It("conditions the ResourceQuota, LocalQueue and ClusterQueue deletes of the finalizer", func() {
		p := newPolicy(true)
		seen, stored := deletesSeen(p, children(p)...)
		expectPrecondition(seen, stored, "*v1.ResourceQuota")
		expectPrecondition(seen, stored, "*v1beta1.LocalQueue")
		expectPrecondition(seen, stored, "*v1beta1.ClusterQueue")
	})

	It("conditions the ResourceQuota delete when training quota moves the ceiling to Kueue", func() {
		p := newPolicy(false)
		seen, stored := deletesSeen(p, children(p)[0])
		expectPrecondition(seen, stored, "*v1.ResourceQuota")
	})
})
