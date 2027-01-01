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

package gateway

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/controller"
)

// The router trusts a status the controller writes, so the two halves are tested together here.
// Each spec runs the real reconciler and hands what it wrote to the real router.
// A controller that wrote another reason, another status, or let a later refusal overwrite the conflict would
// turn these red while the router specs, which inject the condition by hand, stayed green.
var _ = Describe("a refused Service, from the controller to the router", func() {
	ctx := context.Background()
	key := types.NamespacedName{Name: "served", Namespace: "vision"}

	newClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().
			WithScheme(newSchemeForTest()).
			WithIndex(&platformv1.InferenceDeployment{}, ModelNameIndex, func(o client.Object) []string {
				return []string{o.(*platformv1.InferenceDeployment).Spec.Model.Name}
			}).
			WithIndex(&platformv1.GPUQuotaPolicy{}, PolicyTenantIndex, PolicyTenantIndexer).
			WithStatusSubresource(&platformv1.InferenceDeployment{}).
			WithObjects(objs...).
			Build()
	}
	infd := func() *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: key.Name, Namespace: key.Namespace, UID: "served-uid", Generation: 1,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
			},
		}
	}
	foreignService := func() *corev1.Service {
		return &corev1.Service{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-svc",
			Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "x", Port: 9999}}},
		}
	}
	foreignDeployment := func() *appsv1.Deployment {
		labels := map[string]string{"owner": "someone-else"}
		return &appsv1.Deployment{
			Name: key.Name, Namespace: key.Namespace, UID: "foreign-dep",
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: labels},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "busybox"}}},
				},
			},
		}
	}
	reconcileOnce := func(c client.Client) {
		_, err := (&controller.InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}
	route := func(c client.Client) error {
		_, err := (&Server{Client: c}).backendsFor(ctx, policyFor("vision"), "m")
		return err
	}

	It("routes nowhere once the controller has refused the Service", func() {
		c := newClient(infd(), foreignService())
		reconcileOnce(c)
		Expect(route(c)).To(MatchError(ErrNoRoute))
	})

	// Mutation that must turn this red: check the Deployment before the Service in the reconciler.
	It("keeps routing nowhere when a foreign Deployment also takes the name and the spec changes", func() {
		c := newClient(infd(), foreignService())
		reconcileOnce(c)
		Expect(c.Delete(ctx, &appsv1.Deployment{Name: key.Name, Namespace: key.Namespace})).To(Succeed())
		Expect(c.Create(ctx, foreignDeployment())).To(Succeed())
		var d platformv1.InferenceDeployment
		Expect(c.Get(ctx, key, &d)).To(Succeed())
		d.Spec.Replicas = 2
		Expect(c.Update(ctx, &d)).To(Succeed())
		reconcileOnce(c)
		Expect(route(c)).To(MatchError(ErrNoRoute))

		// Steady under both conflicts: a further reconcile writes no status, so it does not requeue itself.
		// Mutation that must turn this red: write the plain ServiceConflict message even when one is on record.
		writes := 0
		counting := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, w client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				writes++
				return w.SubResource(sub).Update(ctx, obj, opts...)
			},
		})
		reconcileOnce(counting)
		Expect(writes).To(BeZero())
	})

	It("keeps routing nowhere when two quota policies claim the namespace", func() {
		claim := func(name string) *platformv1.GPUQuotaPolicy {
			return &platformv1.GPUQuotaPolicy{
				Name: name,
				Spec: platformv1.GPUQuotaPolicySpec{Tenant: name, TargetNamespace: key.Namespace, TrainingQuota: true,
					Limits: platformv1.GPUQuotaLimits{GPUCount: 1}},
			}
		}
		c := newClient(infd(), foreignService(), claim("p1"), claim("p2"))
		reconcileOnce(c)
		Expect(route(c)).To(MatchError(ErrNoRoute))
	})

	It("routes again once the foreign Service is gone and the controller has synced its own", func() {
		c := newClient(infd(), foreignService())
		reconcileOnce(c)
		Expect(c.Delete(ctx, foreignService())).To(Succeed())
		reconcileOnce(c)
		Expect(route(c)).To(Succeed())
		var svc corev1.Service
		Expect(c.Get(ctx, key, &svc)).To(Succeed())
		var d platformv1.InferenceDeployment
		Expect(c.Get(ctx, key, &d)).To(Succeed())
		Expect(metav1.IsControlledBy(&svc, &d)).To(BeTrue(), "the router routes again to a Service the controller did not make")
	})
})
