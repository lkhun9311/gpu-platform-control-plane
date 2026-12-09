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
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr/funcr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

var _ = Describe("which policy charges this namespace", func() {
	ctx := context.Background()

	// The queue label decides whose quota this deployment's serving Pods are charged against, so choosing it
	// arbitrarily bills one tenant for another.
	// Nothing forbids two policies naming the same targetNamespace -- the admission webhook's quota-mode
	// check is written for exactly that case -- and `servingQueue` used to return the first match from a
	// List, whose order the API server does not promise.
	infdFor := func(name, ns string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: name, Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
			},
		}
	}
	trainingPolicy := func(name, tenant, target string) *platformv1.GPUQuotaPolicy {
		return &platformv1.GPUQuotaPolicy{
			Name: name, Namespace: "policy-home",
			Spec: platformv1.GPUQuotaPolicySpec{
				Tenant: tenant, TargetNamespace: target, TrainingQuota: true,
				Limits: platformv1.GPUQuotaLimits{GPUCount: 4},
			},
		}
	}
	reconcilerWith := func(objs ...client.Object) (*InferenceDeploymentReconciler, client.Client) {
		c := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithObjects(objs...).
			WithStatusSubresource(&platformv1.InferenceDeployment{}).
			Build()
		return &InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme()}, c
	}
	key := types.NamespacedName{Name: "served", Namespace: "team-a"}

	It("charges the one policy that claims the namespace", func() {
		r, c := reconcilerWith(infdFor("served", "team-a"), trainingPolicy("p1", "team-a", "team-a"))
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		dep := &appsv1.Deployment{}
		Expect(c.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Labels).To(HaveKeyWithValue(kueueQueueLabel, "gpu-team-a"))
	})

	It("charges nothing when no policy claims the namespace", func() {
		// A namespace with no GPUQuotaPolicy is one this platform makes no quota claim about, and serving
		// there must still reconcile -- otherwise a policy becomes a prerequisite for running at all.
		r, c := reconcilerWith(infdFor("served", "team-a"))
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		dep := &appsv1.Deployment{}
		Expect(c.Get(ctx, key, dep)).To(Succeed())
		Expect(dep.Labels).NotTo(HaveKey(kueueQueueLabel))
	})

	// Mutation that turns this red: return the first match from the List instead of refusing on more than one.
	It("refuses to choose when two policies claim the namespace", func() {
		r, c := reconcilerWith(
			infdFor("served", "team-a"),
			trainingPolicy("p1", "team-a", "team-a"),
			trainingPolicy("p2", "team-a-shadow", "team-a"),
		)
		for range 3 {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}

		got := &platformv1.InferenceDeployment{}
		Expect(c.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Phase).To(Equal(infdPhaseDegraded),
			"an ambiguous quota claim was resolved by List order instead of refused")

		cond := meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(infdReasonQuotaPolicyAmbiguous))
		// Both names, so an operator is told which objects to reconcile by hand, and in a stable order.
		Expect(cond.Message).To(ContainSubstring("p1, p2"))

		By("leaving no Deployment behind, since which queue it would carry is exactly what is undecided")
		dep := &appsv1.Deployment{}
		err := c.Get(ctx, key, dep)
		Expect(err).To(HaveOccurred())
	})
})

// The API server's own defaulting, asked of the API server.
//
// Two pieces of production code reason from these markers in comments: router.go:55 says "spec.port carries
// +kubebuilder:default=8080, so anything that went through the API server already has it set and zero cannot
// occur in production", and mltrainingjob_controller.go:236 says the CRD default of 1 applies only when the
// field is omitted. Nothing checked either claim. Every existing spec passes 8080 and 1/1 explicitly, so all
// of them would stay green if the markers were deleted.
//
// What is at stake is the stored record, not the running workload.
// Both call sites defend themselves anyway -- servingPort falls back to 8080 at router.go:59, defaultOne
// turns any non-positive value into 1 at mltrainingjob_controller.go:239 -- so losing a CRD default would
// break neither serving nor training.
// It would make the object the API hands back disagree with what actually runs, silently.
//
// Only omission is pinned, and the two cases left out are left out for different reasons.
//
// An "explicit zero" case is not written here because the TYPED client cannot express it: all three fields
// carry omitempty, so a Go zero is absent from the request body and is indistinguishable from not setting the
// field.
// Raw JSON or an unstructured object can express it, and doing so would test a different contract worth its
// own change -- port: 0 must be REJECTED (Minimum=1), and so, since 2026-11-07, must parallelism: 0 and
// completions: 0.
// The schema used to admit zero while defaultOne silently ran 1, so a 0 written to pause a job started a GPU
// Pod (codex review r8); the spec below this Describe pins the refusal.
//
// An "explicit non-zero survives" case is not written because a CRD default never overwrites a present
// value, so nothing in this tree today can redden it.
// A mutating or conversion webhook would change that; none exists here yet.
//
// Mutation that turns these red: delete the `default:` lines from
// config/crd/bases/platform.lkhun9311.github.io_{inferencedeployments,mltrainingjobs}.yaml, which is what
// envtest installs (suite_test.go:90).
// Verified 2026-09-27: both specs fail, reading back 0 instead of 8080 and 1.
// That mutation proves less than deleting the markers and regenerating would -- it cannot catch
// controller-gen failing to scan the package, or a later generation step restoring the default.
var _ = Describe("the defaults the CRDs promise", func() {
	ctx := context.Background()

	It("fills in the serving port when the spec omits it", func() {
		name := types.NamespacedName{Name: "defaulted-port", Namespace: "default"}
		Expect(k8sClient.Create(ctx, &platformv1.InferenceDeployment{
			Name: name.Name, Namespace: name.Namespace,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "vllm/vllm-openai:test", Replicas: 1, GPUCount: 1,
			},
		})).To(Succeed())

		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, name, got)).To(Succeed())
		Expect(got.Spec.Port).To(Equal(int32(8080)),
			"the API server did not default spec.port; the gateway's fallback comment reasons from this")
	})

	It("fills in parallelism and completions when the spec omits them", func() {
		name := types.NamespacedName{Name: "defaulted-job", Namespace: "default"}
		Expect(k8sClient.Create(ctx, &platformv1.MLTrainingJob{
			Name: name.Name, Namespace: name.Namespace,
			Spec: platformv1.MLTrainingJobSpec{
				Queue: "team-a", Image: "busybox", Command: []string{"true"}, GPUCount: 1,
			},
		})).To(Succeed())

		got := &platformv1.MLTrainingJob{}
		Expect(k8sClient.Get(ctx, name, got)).To(Succeed())
		Expect(got.Spec.Parallelism).To(Equal(int32(1)),
			"parallelism was not defaulted; the stored object would read 0 while defaultOne still runs the Job with 1")
		Expect(got.Spec.Completions).To(Equal(int32(1)), "completions was not defaulted")
	})

	// Mutation that turns this red: put Minimum=0 back on parallelism or completions and regenerate the CRD.
	It("refuses an explicit zero for parallelism and completions, which the controller would run as one", func() {
		for _, field := range []string{"parallelism", "completions"} {
			u := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": platformv1.GroupVersion.String(), "kind": "MLTrainingJob",
				"metadata": map[string]any{"name": "zero-" + field, "namespace": "default"},
				"spec": map[string]any{
					"queue": "team-a", "image": "busybox", "command": []any{"true"}, "gpuCount": int64(1),
					field: int64(0),
				},
			}}
			err := k8sClient.Create(ctx, u)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "an explicit %s: 0 was not refused: %v", field, err)
		}
	})
})

var _ = Describe("mapPolicyToInferenceDeployments", func() {
	ctx := context.Background()

	// The queue label this controller writes is decided by a GPUQuotaPolicy, and until the watch existed
	// nothing re-reconciled when one changed.
	// These specs pin the mapper; the Watches wiring itself is not covered, because the suite runs
	// reconcilers directly rather than through a manager — the same limit the NodeHealth mapper's specs work
	// within.
	infd := func(name, ns string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: name, Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
			},
		}
	}
	policyFor := func(target string) *platformv1.GPUQuotaPolicy {
		return &platformv1.GPUQuotaPolicy{
			Name: "p1", Namespace: "policy-home",
			Spec: platformv1.GPUQuotaPolicySpec{TargetNamespace: target, Tenant: "team-a"},
		}
	}
	mapper := func(objs ...client.Object) *InferenceDeploymentReconciler {
		c := fake.NewClientBuilder().WithScheme(k8sClient.Scheme()).WithObjects(objs...).Build()
		return &InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme()}
	}

	// The policy lives in one namespace and governs another, so reading the policy's own namespace would
	// enqueue nothing and leave every label stale.
	//
	// Mutation that turns this red: list without client.InNamespace, or use policy.Namespace as the filter.
	It("enqueues only the InferenceDeployments in the policy's target namespace", func() {
		r := mapper(infd("served", "team-a"), infd("elsewhere", "team-b"))
		reqs := r.mapPolicyToInferenceDeployments(ctx, policyFor("team-a"))
		Expect(reqs).To(HaveLen(1))
		Expect(reqs[0].Name).To(Equal("served"))
		Expect(reqs[0].Namespace).To(Equal("team-a"))
	})

	// A mapper wired to the wrong type would otherwise guess a namespace from an object that governs nothing.
	//
	// Mutation that turns this red: drop the type assertion and read GetNamespace() instead.
	It("enqueues nothing for an object that is not a GPUQuotaPolicy", func() {
		r := mapper(infd("served", "team-a"))
		Expect(r.mapPolicyToInferenceDeployments(ctx, infd("served", "team-a"))).To(BeEmpty())
	})

	// A dropped failure shows up as a queue label that silently stays wrong, with nothing naming the policy
	// that stopped being watched.
	//
	// Mutation that turns this red: return nil without logging when the List fails.
	It("reports a failed list rather than dropping it", func() {
		var logged []string
		recorder := funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{})
		c := fake.NewClientBuilder().
			WithScheme(k8sClient.Scheme()).
			WithInterceptorFuncs(interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return fmt.Errorf("cache read failed")
				},
			}).
			Build()
		r := &InferenceDeploymentReconciler{Client: c, Scheme: c.Scheme()}

		reqs := r.mapPolicyToInferenceDeployments(logf.IntoContext(ctx, recorder), policyFor("team-a"))

		// Nothing to enqueue is still the right return; the point is that it is no longer the only thing that happens.
		Expect(reqs).To(BeEmpty())
		Expect(logged).To(HaveLen(1))
		// The target namespace is what makes the line actionable, so it is asserted rather than just the message.
		Expect(logged[0]).To(ContainSubstring("team-a"))
		Expect(logged[0]).To(ContainSubstring("cache read failed"))
	})
})

var _ = Describe("InferenceDeployment Controller", func() {
	Context("When reconciling a resource", func() {
		const resourceName = "llama3-8b"
		const ns = "default"

		ctx := context.Background()
		key := types.NamespacedName{Name: resourceName, Namespace: ns}

		reconciler := func() *InferenceDeploymentReconciler {
			return &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		}

		newInfD := func(replicas, gpu int32) *platformv1.InferenceDeployment {
			return &platformv1.InferenceDeployment{
				Name: resourceName, Namespace: ns,
				Spec: platformv1.InferenceDeploymentSpec{
					Model:    platformv1.InferenceModel{Name: "llama3-8b", StorageURI: "s3://models/llama3-8b/v1"},
					Image:    "vllm/vllm-openai:test",
					GPUClass: "a10g",
					GPUCount: gpu,
					Replicas: replicas,
					Port:     8080,
				},
			}
		}

		AfterEach(func() {
			infd := &platformv1.InferenceDeployment{}
			if err := k8sClient.Get(ctx, key, infd); err == nil {
				Expect(k8sClient.Delete(ctx, infd)).To(Succeed())
			}
			for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
				_ = k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(ns))
			}
		})

		It("creates an owned Deployment and Service with the model spec", func() {
			Expect(k8sClient.Create(ctx, newInfD(2, 1))).To(Succeed())

			_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
			Expect(dep.Spec.Selector.MatchLabels).To(HaveKeyWithValue("app.kubernetes.io/instance", resourceName))
			c := dep.Spec.Template.Spec.Containers[0]
			Expect(c.Image).To(Equal("vllm/vllm-openai:test"))
			Expect(c.Ports[0].Name).To(Equal("http"))
			Expect(c.Ports[0].ContainerPort).To(Equal(int32(8080)))
			gpuReq := c.Resources.Requests[nvidiaGPUResource]
			gpuLim := c.Resources.Limits[nvidiaGPUResource]
			Expect(gpuReq.Value()).To(Equal(int64(1)))
			Expect(gpuLim.Value()).To(Equal(int64(1)))
			Expect(metav1.IsControlledBy(dep, mustGet(ctx, key))).To(BeTrue())

			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
			Expect(svc.Spec.Selector).To(HaveKeyWithValue("app.kubernetes.io/instance", resourceName))
			Expect(svc.Spec.Ports[0].Name).To(Equal("http"))
			Expect(svc.Spec.Ports[0].Port).To(Equal(int32(8080)))
			Expect(metav1.IsControlledBy(svc, mustGet(ctx, key))).To(BeTrue())
		})

		It("omits the GPU resource when GPUCount is zero", func() {
			Expect(k8sClient.Create(ctx, newInfD(1, 0))).To(Succeed())
			_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			_, hasReq := dep.Spec.Template.Spec.Containers[0].Resources.Requests[nvidiaGPUResource]
			Expect(hasReq).To(BeFalse())
		})

		// markDeploymentObserved patches the Deployment status as the (absent) Deployment controller would.
		markDeploymentObserved := func(ready int32) {
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.Replicas = ready
			dep.Status.UpdatedReplicas = ready
			dep.Status.ReadyReplicas = ready
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		}

		It("reports Progressing then Ready as the Deployment becomes ready", func() {
			Expect(k8sClient.Create(ctx, newInfD(2, 1))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			// Deployment status is stale (observedGeneration 0) -> Progressing.
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))

			markDeploymentObserved(2)
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := mustGet(ctx, key)
			Expect(got.Status.Phase).To(Equal("Ready"))
			Expect(got.Status.ReadyReplicas).To(Equal(int32(2)))
			Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		})

		It("reports Ready with ScaledToZero when replicas is zero", func() {
			Expect(k8sClient.Create(ctx, newInfD(0, 0))).To(Succeed())
			_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := mustGet(ctx, key)
			Expect(got.Status.Phase).To(Equal("Ready"))
			cond := findCondition(got.Status.Conditions, "Available")
			Expect(cond).NotTo(BeNil())
			Expect(cond.Reason).To(Equal("ScaledToZero"))
		})

		It("reports Degraded when the Deployment exceeds its progress deadline", func() {
			Expect(k8sClient.Create(ctx, newInfD(2, 1))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.Conditions = []appsv1.DeploymentCondition{{
				Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded",
			}}
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"))
		})

		It("refuses to adopt an unowned Deployment of the same name", func() {
			foreign := &appsv1.Deployment{
				Name: resourceName, Namespace: ns, Labels: map[string]string{"owner": "someone-else"},
				Spec: appsv1.DeploymentSpec{
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"owner": "someone-else"}},
					Template: corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"owner": "someone-else"}},
						Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "x", Image: "busybox"}}},
					},
				},
			}
			Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
			Expect(k8sClient.Create(ctx, newInfD(1, 1))).To(Succeed())

			before := testutil.ToFloat64(inferenceDeploymentDegradedTotal.WithLabelValues(infdReasonConflict))

			res, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			// The result is asserted, not discarded, because discarding it is what let a Degraded resource stay Degraded forever.
			//
			// The conflicting Deployment is not owned by this InferenceDeployment, so deleting it fires no Owns watch and schedules no reconcile; without a RequeueAfter nothing ever looks again and the resource never recovers on its own.
			Expect(res.RequeueAfter).To(BeNumerically(">", 0))

			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"))
			got := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.OwnerReferences).To(BeEmpty())
			Expect(got.Spec.Template.Spec.Containers[0].Image).To(Equal("busybox"))

			after := testutil.ToFloat64(inferenceDeploymentDegradedTotal.WithLabelValues(infdReasonConflict))
			Expect(after - before).To(Equal(1.0))
		})

		It("reports Progressing (not Ready) when Replicas=3 but desired is 2 (surplus not yet removed)", func() {
			// Create an InferenceDeployment with 2 desired replicas.
			Expect(k8sClient.Create(ctx, newInfD(2, 1))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			// Simulate a scale-down in flight: Deployment controller reports 3 total replicas (all updated, all ready) but the surplus old replica has not yet been removed.
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			dep.Status.ObservedGeneration = dep.Generation
			dep.Status.Replicas = 3
			dep.Status.UpdatedReplicas = 3
			dep.Status.ReadyReplicas = 3
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			// Must NOT report Ready: total replica count has not converged to desired=2.
			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
		})

		It("does not prematurely report Ready when scale-down to zero is not yet observed by the Deployment", func() {
			// Start with 2 ready replicas.
			Expect(k8sClient.Create(ctx, newInfD(2, 1))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			markDeploymentObserved(2)
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))

			// Scale to zero in the InferenceDeployment spec.
			infd := mustGet(ctx, key)
			infd.Spec.Replicas = 0
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())

			// Reconcile: the Deployment now has Replicas=0 in spec but the Deployment status still shows the old generation (ObservedGeneration < Generation).
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			// Stale gate fires before ScaledToZero: must not report Ready prematurely.
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			dep.Status.ObservedGeneration = dep.Generation - 1
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
		})

		It("is idempotent once steady", func() {
			// Create with 0 replicas so the reconciler reaches Ready on first pass without needing a manual Deployment status patch.
			Expect(k8sClient.Create(ctx, newInfD(0, 0))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			depBefore := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, depBefore)).To(Succeed())
			infdBefore := mustGet(ctx, key)

			// A second reconcile must not write any Deployment or InferenceDeployment update.
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			depAfter := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, depAfter)).To(Succeed())
			Expect(depAfter.ResourceVersion).To(Equal(depBefore.ResourceVersion))
			Expect(mustGet(ctx, key).ResourceVersion).To(Equal(infdBefore.ResourceVersion))
		})

		// scaleDeployment resizes the Deployment the way an autoscaler does, through its scale subresource.
		scaleDeployment := func(replicas int32) *appsv1.Deployment {
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			scale := &autoscalingv1.Scale{}
			Expect(k8sClient.SubResource("scale").Get(ctx, dep, scale)).To(Succeed())
			scale.Spec.Replicas = replicas
			Expect(k8sClient.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale))).To(Succeed())
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(replicas))
			return dep
		}

		// Two writers of one field undo each other on every reconcile, and the reconcile after an autoscaler's write is the one that would.
		// Mutation that must turn this red: write dep.Spec.Replicas unconditionally in mutateDeployment.
		It("leaves the Deployment's replicas to the autoscaler when replicasOwner is External", func() {
			infd := newInfD(1, 1)
			infd.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
			Expect(k8sClient.Create(ctx, infd)).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(int32(1)), "the Deployment starts at spec.replicas")

			scaled := scaleDeployment(3)
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			after := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, after)).To(Succeed())
			Expect(*after.Spec.Replicas).To(Equal(int32(3)))
			Expect(after.ResourceVersion).To(Equal(scaled.ResourceVersion), "the reconcile wrote the Deployment")

			// The phase is judged against the autoscaler's count, or three ready replicas would read as a scale-down in flight.
			markDeploymentObserved(3)
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			got := mustGet(ctx, key)
			Expect(got.Status.Phase).To(Equal("Ready"))
			Expect(got.Status.ReadyReplicas).To(Equal(int32(3)))
		})

		// Without the field the controller stays the one writer, so the same scale is undone, and handing ownership back restores spec.replicas.
		It("restores spec.replicas over a scale when the controller owns the replicas", func() {
			infd := newInfD(1, 1)
			infd.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal
			Expect(k8sClient.Create(ctx, infd)).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			scaleDeployment(3)

			infd = mustGet(ctx, key)
			infd.Spec.ReplicasOwner = ""
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(int32(1)))

			scaleDeployment(2)
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(int32(1)))
		})

		It("restores a drifted Deployment image", func() {
			Expect(k8sClient.Create(ctx, newInfD(1, 1))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			// Tamper with the Deployment image directly to simulate drift.
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			dep.Spec.Template.Spec.Containers[0].Image = "tampered:bad"
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())

			// The next reconcile must overwrite the drifted image.
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			restored := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, restored)).To(Succeed())
			Expect(restored.Spec.Template.Spec.Containers[0].Image).To(Equal("vllm/vllm-openai:test"))
		})

		It("refuses to adopt an unowned Service of the same name", func() {
			foreignSvc := &corev1.Service{
				Name: resourceName, Namespace: ns, Labels: map[string]string{"owner": "someone-else"},
				Spec: corev1.ServiceSpec{
					Selector: map[string]string{"owner": "someone-else"},
					Ports:    []corev1.ServicePort{{Name: "foreign", Port: 9999}},
				},
			}
			Expect(k8sClient.Create(ctx, foreignSvc)).To(Succeed())
			Expect(k8sClient.Create(ctx, newInfD(1, 1))).To(Succeed())

			_, err := reconciler().Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			// InferenceDeployment must be Degraded; we did not own the Service.
			Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"))

			// Service must not have been adopted or overwritten.
			got := &corev1.Service{}
			Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
			Expect(got.OwnerReferences).To(BeEmpty())
			Expect(got.Spec.Selector).To(HaveKeyWithValue("owner", "someone-else"))
		})

		It("removes the GPU resource when GPUCount changes from 1 to 0", func() {
			// Create an InferenceDeployment with 1 GPU and verify the resource is set.
			Expect(k8sClient.Create(ctx, newInfD(1, 1))).To(Succeed())
			r := reconciler()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers[0].Resources.Requests).To(HaveKey(nvidiaGPUResource))
			Expect(dep.Spec.Template.Spec.Containers[0].Resources.Limits).To(HaveKey(nvidiaGPUResource))

			// Update GPUCount to 0 and reconcile; the GPU resource must be removed.
			infd := mustGet(ctx, key)
			infd.Spec.GPUCount = 0
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())

			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())

			updated := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, updated)).To(Succeed())
			_, hasReq := updated.Spec.Template.Spec.Containers[0].Resources.Requests[nvidiaGPUResource]
			_, hasLim := updated.Spec.Template.Spec.Containers[0].Resources.Limits[nvidiaGPUResource]
			Expect(hasReq).To(BeFalse())
			Expect(hasLim).To(BeFalse())
		})

		newEngineInfD := func(mode string) *platformv1.InferenceDeployment {
			o := newInfD(1, 1)
			o.Spec.Model.StorageURI = "hf://Qwen/Qwen2.5-3B-Instruct"
			o.Spec.Image = platformv1.VLLMV0271Image
			o.Spec.Engine = &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{
				Profile: platformv1.VLLMProfileV0271A10G, ModelRevision: "aa8e72537993ba99e69dfaafa59ed015b17504d1"}}
			if mode == platformv1.AdmissionModeHoldCap {
				o.Spec.Admission = &platformv1.InferenceAdmission{Mode: mode, MaxHold: &metav1.Duration{Duration: 25 * time.Second}}
			}
			return o
		}
		capArgs := func(c corev1.Container) int {
			n := 0
			for _, a := range c.Args {
				if strings.HasPrefix(a, "--long-prefill-token-threshold=") {
					n++
				}
			}
			return n
		}
		reconcileOK := func(r *InferenceDeploymentReconciler) {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		getDep := func() *appsv1.Deployment {
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			return dep
		}

		It("renders the capped engine with Recreate, on an A10G, with an annotation that matches its arguments", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeHoldCap))).To(Succeed())
			reconcileOK(reconciler())
			dep := getDep()
			Expect(dep.Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
			Expect(dep.Spec.Template.Annotations).To(HaveKeyWithValue(admissionAnnotation, platformv1.AdmissionModeHoldCap))
			Expect(dep.Annotations).To(HaveKeyWithValue(renderedGenerationAnnotation, fmt.Sprint(mustGet(ctx, key).Generation)))
			c := dep.Spec.Template.Spec.Containers[0]
			Expect(c.Image).To(Equal(platformv1.VLLMV0271Image))
			Expect(capArgs(c)).To(Equal(1))
			terms := dep.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			Expect(terms).To(HaveLen(1))
			Expect(terms[0].MatchExpressions).To(ConsistOf(
				corev1.NodeSelectorRequirement{Key: corev1.LabelInstanceTypeStable, Operator: corev1.NodeSelectorOpIn,
					Values: []string{"g5.xlarge", "g5.2xlarge", "g5.4xlarge", "g5.8xlarge", "g5.16xlarge"}},
				// The sharing node group is an A10G too; only the exclusive groups carry this label.
				corev1.NodeSelectorRequirement{Key: "platform.lkhun9311.github.io/gpu", Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}},
			))
		})

		// The engine-version study's async arm is reconciled into a running template, not only admitted by the apiserver.
		It("renders the experimental profile with the async-scheduling choice it names", func() {
			o := newEngineInfD(platformv1.AdmissionModeOff)
			o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileExperimentalA10G
			o.Spec.Engine.VLLM.Experimental = &platformv1.VLLMExperimental{
				Release: platformv1.VLLMReleaseV0271, AsyncScheduling: platformv1.AsyncSchedulingEnabled}
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			reconcileOK(reconciler())
			dep := getDep()
			c := dep.Spec.Template.Spec.Containers[0]
			Expect(c.Image).To(Equal(platformv1.VLLMV0271Image))
			Expect(c.Args).To(ContainElement("--async-scheduling"))
			Expect(c.Args).NotTo(ContainElement("--no-async-scheduling"))
			Expect(capArgs(c)).To(Equal(0))
			var rendered renderedEngine
			Expect(json.Unmarshal([]byte(dep.Spec.Template.Annotations[renderedEngineAnnotation]), &rendered)).To(Succeed())
			Expect(rendered).To(Equal(renderedEngine{Image: c.Image, Args: c.Args}))
		})

		It("drops the cap and the annotation follows when HoldCap is turned off", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeHoldCap))).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			infd := mustGet(ctx, key)
			infd.Spec.Admission = nil
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			reconcileOK(r)
			dep := getDep()
			Expect(capArgs(dep.Spec.Template.Spec.Containers[0])).To(Equal(0))
			Expect(dep.Spec.Template.Annotations).To(HaveKeyWithValue(admissionAnnotation, platformv1.AdmissionModeOff))
		})

		// Going back to the generic container must not leave the engine's template behind.
		It("returns to the generic container without the engine's residue when engine is removed", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeOff))).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			Expect(getDep().Spec.Strategy.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
			Expect(getDep().Annotations).To(HaveKey(weightCacheAnnotation))
			infd := mustGet(ctx, key)
			infd.Spec.Engine = nil
			infd.Spec.Image = "vllm/vllm-openai:test"
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			reconcileOK(r)
			dep := getDep()
			Expect(dep.Spec.Template.Annotations).NotTo(HaveKey(admissionAnnotation))
			// A generic container left carrying it would trace a benchmark row to an engine that no longer runs.
			Expect(dep.Spec.Template.Annotations).NotTo(HaveKey(renderedEngineAnnotation))
			Expect(dep.Annotations).NotTo(HaveKey(renderedGenerationAnnotation))
			// A generic container has no hf-cache volume, so an annotation naming one would describe a mount that is gone.
			Expect(dep.Annotations).NotTo(HaveKey(weightCacheAnnotation))
			Expect(dep.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
			Expect(dep.Spec.Template.Spec.Volumes).To(BeEmpty())
			Expect(dep.Spec.Template.Spec.Tolerations).To(BeEmpty())
			Expect(dep.Spec.Template.Spec.Affinity).To(BeNil())
			Expect(dep.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--model-path"))
		})

		// The surge is written onto the Deployment the apiserver stores, and going back to Recreate clears its bounds, which the apiserver refuses alongside Recreate.
		// Mutation that turns this red: render Recreate unconditionally, or keep RollingUpdate's bounds under Recreate.
		It("renders engine.rollout Surge as a one-engine surge, and Recreate again once it is removed", func() {
			o := newEngineInfD(platformv1.AdmissionModeOff)
			o.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			s := getDep().Spec.Strategy
			Expect(s.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
			Expect(s.RollingUpdate).NotTo(BeNil())
			Expect(s.RollingUpdate.MaxSurge.String()).To(Equal("1"))
			Expect(s.RollingUpdate.MaxUnavailable.String()).To(Equal("0"))
			pre := getDep().Spec.Template.Spec.Containers[0].Lifecycle
			Expect(pre).NotTo(BeNil())
			Expect(pre.PreStop.Sleep.Seconds).To(Equal(int64(surgeDrainSeconds)))
			infd := mustGet(ctx, key)
			infd.Spec.Engine.Rollout = ""
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			reconcileOK(r)
			s = getDep().Spec.Strategy
			Expect(s.Type).To(Equal(appsv1.RecreateDeploymentStrategyType))
			Expect(s.RollingUpdate).To(BeNil())
			Expect(getDep().Spec.Template.Spec.Containers[0].Lifecycle).To(BeNil())
		})

		It("reports HoldCap only after the capped rollout completes, and Off once it is turned off", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeHoldCap))).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			Expect(mustGet(ctx, key).Status.Admission.Mode).To(Equal(platformv1.AdmissionModeOff))

			markDeploymentObserved(1)
			reconcileOK(r)
			got := mustGet(ctx, key)
			Expect(got.Status.Admission.Mode).To(Equal(platformv1.AdmissionModeHoldCap))
			Expect(got.Status.Admission.ObservedGeneration).To(Equal(got.Generation))

			got.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeOff}
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			reconcileOK(r)
			Expect(mustGet(ctx, key).Status.Admission.Mode).To(Equal(platformv1.AdmissionModeOff))
		})

		// The gateway binds a tier only on this condition, so it is pinned through Reconcile, not only through engineInForce:
		// deleting the call that writes it would leave the unit test green and every backend unbound.
		// Mutation that turns this red: drop setEngineStatus from Reconcile.
		It("reports the rendered engine in force only after its rollout, and forgets it once spec.engine goes", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeOff))).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			inForce := func() *metav1.Condition {
				return meta.FindStatusCondition(mustGet(ctx, key).Status.Conditions, platformv1.ConditionEngineInForce)
			}
			Expect(inForce()).NotTo(BeNil())
			Expect(inForce().Status).To(Equal(metav1.ConditionFalse))

			markDeploymentObserved(1)
			reconcileOK(r)
			got := mustGet(ctx, key)
			Expect(inForce().Status).To(Equal(metav1.ConditionTrue))
			Expect(inForce().ObservedGeneration).To(Equal(got.Generation))

			got.Spec.Engine = nil
			got.Spec.Admission = nil
			got.Spec.Image = "vllm/vllm-openai:test"
			Expect(k8sClient.Update(ctx, got)).To(Succeed())
			reconcileOK(r)
			Expect(inForce()).To(BeNil())
		})

		// A Deployment this controller does not own is not a capped engine.
		It("reports Off when a foreign Deployment takes the name", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeHoldCap))).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			markDeploymentObserved(1)
			reconcileOK(r)
			Expect(mustGet(ctx, key).Status.Admission.Mode).To(Equal(platformv1.AdmissionModeHoldCap))

			dep := getDep()
			dep.OwnerReferences = nil
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())
			_, _ = r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			got := mustGet(ctx, key)
			Expect(got.Status.Phase).To(Equal("Degraded"))
			Expect(got.Status.Admission.Mode).To(Equal(platformv1.AdmissionModeOff))
		})

		// A cache still holding the capped Deployment from before an Off-and-back must not read as a completed capped rollout.
		// The apiserver's copy is the one being rolled to the uncapped template.
		// The stale copy is built so that the generation stamp is its only difference from a fresh render: the rendering otherwise
		// replaces whole containers and so differs from any cached copy anyway, which would let this pass with no fence at all.
		It("does not report HoldCap from a stale cached Deployment after HoldCap is turned off and on again", func() {
			Expect(k8sClient.Create(ctx, newEngineInfD(platformv1.AdmissionModeHoldCap))).To(Succeed())
			r := reconciler()
			reconcileOK(r)
			markDeploymentObserved(1)
			reconcileOK(r)
			Expect(mustGet(ctx, key).Status.Admission.Mode).To(Equal(platformv1.AdmissionModeHoldCap))
			stale := getDep()
			staleStamp := stale.Annotations[renderedGenerationAnnotation]

			infd := mustGet(ctx, key)
			infd.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeOff}
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			reconcileOK(r)
			infd = mustGet(ctx, key)
			infd.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap, MaxHold: &metav1.Duration{Duration: 25 * time.Second}}
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())
			infd = mustGet(ctx, key)
			r.mutateDeployment(infd, stale, "", engineCache{})
			stale.Annotations[renderedGenerationAnnotation] = staleStamp

			direct, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			lagging := interceptor.NewClient(direct, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if d, ok := obj.(*appsv1.Deployment); ok && k == key {
						stale.DeepCopyInto(d)
						return nil
					}
					return c.Get(ctx, k, obj, opts...)
				},
			})
			_, _ = (&InferenceDeploymentReconciler{Client: lagging, Scheme: k8sClient.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(mustGet(ctx, key).Status.Admission.Mode).To(Equal(platformv1.AdmissionModeOff))
		})
	})
})

func mustGet(ctx context.Context, key types.NamespacedName) *platformv1.InferenceDeployment {
	infd := &platformv1.InferenceDeployment{}
	Expect(k8sClient.Get(ctx, key, infd)).To(Succeed())
	return infd
}
