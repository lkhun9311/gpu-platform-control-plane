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
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A preStop sleep is a drain only while the Pod's grace period outlasts it, on either backend.
// Mutation that must turn this red: stop writing terminationGracePeriodSeconds into the predictor.
func TestAKServePredictorGetsTheGracePeriodItsDrainNeeds(t *testing.T) {
	s := runtime.NewScheme()
	if err := platformv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	r := &InferenceDeploymentReconciler{Scheme: s}
	infd := &platformv1.InferenceDeployment{
		Name: "generic", Namespace: "team-k",
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
			Image: "example/server:1", Replicas: 1, Port: 8080, Backend: platformv1.BackendKServe,
		},
	}
	u := newInferenceService()
	mutateInferenceService(r, infd, u, "")
	containers, _, _ := unstructured.NestedSlice(u.Object, "spec", "predictor", "containers")
	sleep, found, _ := unstructured.NestedInt64(containers[0].(map[string]any), "lifecycle", "preStop", "sleep", "seconds")
	if !found {
		t.Fatal("a server without an engine is rendered without its preStop sleep")
	}
	grace, found, _ := unstructured.NestedInt64(u.Object, "spec", "predictor", "terminationGracePeriodSeconds")
	if !found || grace != sleep+drainShutdownSeconds {
		t.Fatalf("grace = %d (set %v) beside a %ds sleep, want %d as on the native Deployment", grace, found, sleep, sleep+drainShutdownSeconds)
	}

	// A predictor still on the default grace is not the rendering, and one with it is.
	// Mutation that must turn this red: drop the grace comparison from predictorRendered.
	scratch := &appsv1.Deployment{}
	r.mutateDeployment(infd, scratch, "", engineCache{})
	scratch.Spec.Replicas = new(int32(1))
	scratch.Spec.Template.Spec.Containers[0].Name = kserveContainerName
	if !predictorRendered(r, infd, scratch, "") {
		t.Fatal("the rendering itself was not recognised")
	}
	scratch.Spec.Template.Spec.TerminationGracePeriodSeconds = new(int64(defaultGraceSeconds))
	if predictorRendered(r, infd, scratch, "") {
		t.Fatalf("a predictor with a %ds grace and a %ds sleep was certified as rendered", defaultGraceSeconds, sleep)
	}

	// A rendering without a drain leaves the grace period to the API, and removes one written earlier.
	infd.Spec.Engine = &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{Profile: platformv1.VLLMProfileV0271A10G}}
	infd.Spec.GPUCount = 1
	mutateInferenceService(r, infd, u, "")
	if _, found, _ := unstructured.NestedInt64(u.Object, "spec", "predictor", "terminationGracePeriodSeconds"); found {
		t.Fatal("an engine that is replaced without a drain kept the drain's grace period")
	}
}

// The pull policy written beside an image is the one the API server would have stored for it.
// The envtest spec below checks two of these rows against a real API server; the rest follow the same rule.
func TestTheWrittenPullPolicyIsTheAPIDefaultForTheImage(t *testing.T) {
	for image, want := range map[string]corev1.PullPolicy{
		"example/server:1":                                        corev1.PullIfNotPresent,
		"example/server:latest":                                   corev1.PullAlways,
		"example/server":                                          corev1.PullAlways,
		"registry.local:5000/example/server":                      corev1.PullAlways,
		"registry.local:5000/example/server:v2":                   corev1.PullIfNotPresent,
		"example/server@sha256:" + strings.Repeat("a", 64):        corev1.PullIfNotPresent,
		"example/server:latest@sha256:" + strings.Repeat("a", 64): corev1.PullAlways,
	} {
		if got := defaultPullPolicy(image); got != want {
			t.Errorf("%s: %s, want %s", image, got, want)
		}
	}
}

var _ = Describe("a settled InferenceDeployment", func() {
	ctx := context.Background()
	const ns = "rendering-settles"

	// updates counts the Deployment and Service updates a reconciler sends through the returned client.
	counting := func() (client.Client, map[string]int) {
		base, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		updates := map[string]int{}
		return interceptor.NewClient(base, interceptor.Funcs{
			Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				switch obj.(type) {
				case *appsv1.Deployment:
					updates["Deployment"]++
				case *corev1.Service:
					updates["Service"]++
				}
				return w.Update(ctx, obj, opts...)
			},
		}), updates
	}

	reconcileOnce := func(r *InferenceDeploymentReconciler, key client.ObjectKey) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}

	BeforeEach(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
	})
	AfterEach(func() {
		for _, obj := range []client.Object{&platformv1.InferenceDeployment{}, &appsv1.Deployment{}, &corev1.Service{}} {
			Expect(k8sClient.DeleteAllOf(ctx, obj, client.InNamespace(ns))).To(Succeed())
		}
	})

	generic := func() *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: "steady", Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "example/server:1", Replicas: 1, Port: 8080,
			},
		}
	}
	engine := func() *platformv1.InferenceDeployment {
		infd := generic()
		infd.Name = "steady-engine"
		infd.Spec.Image = "vllm/vllm-openai@" + platformv1.VLLMV0271Digest
		infd.Spec.Model = platformv1.InferenceModel{Name: "Qwen/Qwen2.5-3B-Instruct", StorageURI: "hf://Qwen/Qwen2.5-3B-Instruct"}
		infd.Spec.GPUClass, infd.Spec.GPUCount, infd.Spec.Port = "a10g", 1, 8000
		infd.Spec.Engine = &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{
			Profile: platformv1.VLLMProfileV0271A10G, ModelRevision: "aa8e72537993ba99e69dfaafa59ed015b17504d1"}}
		return infd
	}

	// Only a real API server stores the defaults that made every pass look like a change.
	// Mutation that must turn this red: drop writeContainerDefaults from the Deployment's sync, or the Service port's protocol, or answer IfNotPresent for every image.
	DescribeTable("sends no update of its children while nothing changes",
		func(build func() *platformv1.InferenceDeployment) {
			infd := build()
			Expect(k8sClient.Create(ctx, infd)).To(Succeed())
			c, updates := counting()
			r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme.Scheme, APIReader: k8sClient}
			key := client.ObjectKeyFromObject(infd)
			// The finalizer, the create, and one pass over what the API server stored.
			for range 3 {
				reconcileOnce(r, key)
			}
			clear(updates)
			for range 5 {
				reconcileOnce(r, key)
			}
			Expect(updates).To(BeEmpty(), "five reconciles of an unchanged object sent these updates")

			// A change is still written, once.
			cur := &platformv1.InferenceDeployment{}
			Expect(k8sClient.Get(ctx, key, cur)).To(Succeed())
			cur.Spec.Replicas = 2
			if cur.Spec.Engine == nil {
				cur.Spec.Image = "example/server:latest"
			}
			Expect(k8sClient.Update(ctx, cur)).To(Succeed())
			for range 3 {
				reconcileOnce(r, key)
			}
			Expect(updates).To(Equal(map[string]int{"Deployment": 1}))
			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
			if cur.Spec.Engine == nil {
				// The pull policy follows the new tag, as it did when the field was never written.
				Expect(dep.Spec.Template.Spec.Containers[0].ImagePullPolicy).To(Equal(corev1.PullAlways))
			}

			// A pull policy edited into the Deployment is put back, as it was when the rendering left the field unset.
			dep.Spec.Template.Spec.Containers[0].ImagePullPolicy = corev1.PullNever
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())
			reconcileOnce(r, key)
			Expect(k8sClient.Get(ctx, key, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers[0].ImagePullPolicy).NotTo(Equal(corev1.PullNever))
		},
		Entry("a server without an engine", generic),
		Entry("a pinned engine", engine),
	)
})
