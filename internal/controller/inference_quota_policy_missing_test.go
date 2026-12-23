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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A tenant's namespace that no GPUQuotaPolicy targets is given no GPUs, and the object says why.
// Mutation that must turn this red: skip the unmeteredTenantGPUs check in reconcileServing.
func TestGPUsAreNotRenderedInATenantNamespaceWithoutAQuotaPolicy(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	server := func(ns, name string, gpus int32) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: name, Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
				Image: "example/server:1", Replicas: 4, Port: 8080, GPUCount: gpus, GPUClass: "a10g",
			},
		}
	}
	kserve := server("team-new", "kserve", 2)
	kserve.Spec.Backend = "KServe"
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformv1.InferenceDeployment{}).WithObjects(
		// The namespace as the tenant bundle renders it, and one that is nobody's tenant namespace.
		&corev1.Namespace{Name: "team-new", Labels: map[string]string{tenantNamespaceLabel: "team-new"}},
		&corev1.Namespace{Name: "lab"},
		server("team-new", "gpu", 2), server("team-new", "cpu", 0), kserve, server("lab", "gpu", 2),
	).Build()
	r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme, KServeEnabled: true}
	settle := func(key types.NamespacedName) *platformv1.InferenceDeployment {
		t.Helper()
		for range 3 {
			if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
				t.Fatalf("reconcile %s: %v", key, err)
			}
		}
		var got platformv1.InferenceDeployment
		if err := c.Get(ctx, key, &got); err != nil {
			t.Fatal(err)
		}
		return &got
	}
	rendered := func(key types.NamespacedName) bool {
		t.Helper()
		err := c.Get(ctx, key, &appsv1.Deployment{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	for _, name := range []string{"gpu", "kserve"} {
		key := types.NamespacedName{Namespace: "team-new", Name: name}
		got := settle(key)
		if rendered(key) {
			t.Errorf("%s: a Deployment with GPUs was rendered in a tenant namespace no policy targets", name)
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable)
		if got.Status.Phase != infdPhaseDegraded || cond == nil || cond.Reason != infdReasonQuotaPolicyMissing ||
			!strings.Contains(cond.Message, "no GPUQuotaPolicy has taken charge of tenant namespace team-new") {
			t.Errorf("%s: phase %s condition %+v, want Degraded with %s and the namespace named", name, got.Status.Phase, cond, infdReasonQuotaPolicyMissing)
		}
	}
	isvc := newInferenceService()
	if err := c.Get(ctx, types.NamespacedName{Namespace: "team-new", Name: "kserve"}, isvc); !apierrors.IsNotFound(err) {
		t.Errorf("an InferenceService with GPUs was rendered in a tenant namespace no policy targets (err %v)", err)
	}
	// What needs no budget, and what is not a tenant's namespace, is rendered as before.
	for _, key := range []types.NamespacedName{{Namespace: "team-new", Name: "cpu"}, {Namespace: "lab", Name: "gpu"}} {
		if settle(key); !rendered(key) {
			t.Errorf("%s was not rendered", key)
		}
	}

	// A policy that is listed and has not reconciled has not turned the guards on, so the refusal stands.
	policy := &platformv1.GPUQuotaPolicy{Name: "team-new", Spec: platformv1.GPUQuotaPolicySpec{Tenant: "team-new", TargetNamespace: "team-new"}}
	if err := c.Create(ctx, policy); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: "team-new", Name: "gpu"}
	if settle(key); rendered(key) {
		t.Fatal("GPUs were rendered for a policy whose reconcile has not labelled the namespace")
	}
	// The policy's reconcile labels the namespace, and from then on the admission guards decide each Pod.
	var ns corev1.Namespace
	if err := c.Get(ctx, types.NamespacedName{Name: "team-new"}, &ns); err != nil {
		t.Fatal(err)
	}
	ns.Labels[platformv1.QuotaEnforcedLabel] = platformv1.QuotaEnforcedValue
	if err := c.Update(ctx, &ns); err != nil {
		t.Fatal(err)
	}
	got := settle(key)
	if !rendered(key) {
		t.Fatalf("the deployment stayed refused after a policy took charge of its namespace: %+v", got.Status)
	}
	if cond := meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable); cond != nil && cond.Reason == infdReasonQuotaPolicyMissing {
		t.Fatalf("the condition still says %s", cond.Reason)
	}

	// A deployment rendered before the refusal applied to it can still give its devices up.
	// Mutation that must turn this red: drop shrinkRefused from the refusal.
	delete(ns.Labels, platformv1.QuotaEnforcedLabel)
	if err := c.Update(ctx, &ns); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	got.Spec.Replicas = 0
	got.Spec.Image = "example/server:2"
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	settle(key)
	var dep appsv1.Deployment
	if err := c.Get(ctx, key, &dep); err != nil {
		t.Fatal(err)
	}
	if *dep.Spec.Replicas != 0 {
		t.Errorf("replicas = %d: a refused deployment could not be scaled down", *dep.Spec.Replicas)
	}
	if img := dep.Spec.Template.Spec.Containers[0].Image; img != "example/server:1" {
		t.Errorf("image = %s: a refused deployment was rendered anew", img)
	}
}

// The KServe backend gives devices up through its InferenceService, which a refused deployment must still be able to shrink.
// Mutation that must turn this red: return from shrinkRefused for the KServe backend.
func TestARefusedKServeDeploymentCanStillBeScaledDown(t *testing.T) {
	r, c, infd := quotaRefusalFixture(t, "KServe")
	ctx := context.Background()
	isvc := newInferenceService()
	isvc.SetName(infd.Name)
	isvc.SetNamespace(infd.Namespace)
	isvc.Object["spec"] = map[string]any{"predictor": map[string]any{"minReplicas": int64(4), "maxReplicas": int64(4), "keep": "me"}}
	if err := controllerutil.SetControllerReference(infd, isvc, r.Scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, isvc); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}); err != nil {
		t.Fatal(err)
	}
	got := newInferenceService()
	if err := c.Get(ctx, client.ObjectKeyFromObject(infd), got); err != nil {
		t.Fatal(err)
	}
	pred, _, _ := unstructured.NestedMap(got.Object, "spec", "predictor")
	if pred["minReplicas"] != int64(1) || pred["maxReplicas"] != int64(1) || pred["keep"] != "me" {
		t.Fatalf("predictor = %v, want one replica and nothing else changed", pred)
	}
}

// Under autoscaling the ceiling is what a tenant lowers, and a refused deployment must still follow it down.
// Mutation that must turn this red: leave autoscaled deployments out of shrinkRefused.
func TestARefusedAutoscaledDeploymentFollowsALowerCeiling(t *testing.T) {
	r, c, infd := quotaRefusalFixture(t, "")
	ctx := context.Background()
	infd.Spec.Autoscaling = &platformv1.InferenceAutoscaling{MinReplicas: 1, MaxReplicas: 2}
	if err := c.Update(ctx, infd); err != nil {
		t.Fatal(err)
	}
	dep := &appsv1.Deployment{Name: infd.Name, Namespace: infd.Namespace, Spec: appsv1.DeploymentSpec{Replicas: new(int32(8))}}
	if err := controllerutil.SetControllerReference(infd, dep, r.Scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, dep); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(infd), dep); err != nil {
		t.Fatal(err)
	}
	if *dep.Spec.Replicas != 2 {
		t.Fatalf("replicas = %d, want the lowered ceiling of 2", *dep.Spec.Replicas)
	}
}

// A cache behind the API server must not let the GPUs through.
// Mutation that must turn this red: answer from the cached read alone.
func TestAStaleCacheOfTheNamespaceDoesNotLetGPUsThrough(t *testing.T) {
	for name, read := range map[string]func(*corev1.Namespace) error{
		"the namespace is not in the cache yet": func(*corev1.Namespace) error {
			return apierrors.NewNotFound(corev1.Resource("namespaces"), "team-new")
		},
		"the cache still shows an enforcement label that was removed": func(ns *corev1.Namespace) error {
			ns.Name = "team-new"
			ns.Labels = map[string]string{tenantNamespaceLabel: "team-new", platformv1.QuotaEnforcedLabel: platformv1.QuotaEnforcedValue}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c, infd := quotaRefusalFixture(t, "")
			r.APIReader = c
			r.Client = interceptor.NewClient(c, interceptor.Funcs{
				Get: func(ctx context.Context, w client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if ns, ok := obj.(*corev1.Namespace); ok {
						return read(ns)
					}
					return w.Get(ctx, key, obj, opts...)
				},
			})
			if _, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(context.Background(), client.ObjectKeyFromObject(infd), &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
				t.Fatalf("a Deployment with GPUs was rendered on a stale cache (err %v)", err)
			}
		})
	}
}

// The name can change hands between the ownership read and the patch, and the patch must then fail.
// Mutation that must turn this red: patch without the optimistic lock.
func TestAScaleDownDoesNotLandOnAnotherOwnersDeployment(t *testing.T) {
	r, c, infd := quotaRefusalFixture(t, "")
	ctx := context.Background()
	dep := &appsv1.Deployment{Name: infd.Name, Namespace: infd.Namespace, Spec: appsv1.DeploymentSpec{Replicas: new(int32(4))}}
	foreign := dep.DeepCopy()
	if err := controllerutil.SetControllerReference(infd, dep, r.Scheme); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, dep); err != nil {
		t.Fatal(err)
	}
	r.Client = interceptor.NewClient(c, interceptor.Funcs{
		Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				if err := w.Delete(ctx, dep.DeepCopy()); err != nil {
					return err
				}
				// One more write puts the new object at a version the old one never had.
				if err := w.Create(ctx, foreign); err != nil {
					return err
				}
				foreign.Labels = map[string]string{"owner": "someone-else"}
				if err := w.Update(ctx, foreign); err != nil {
					return err
				}
			}
			return w.Patch(ctx, obj, patch, opts...)
		},
	})
	if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(infd)}); !apierrors.IsConflict(err) {
		t.Fatalf("reconcile returned %v, want a conflict", err)
	}
	var got appsv1.Deployment
	if err := c.Get(ctx, client.ObjectKeyFromObject(infd), &got); err != nil {
		t.Fatal(err)
	}
	if *got.Spec.Replicas != 4 {
		t.Fatalf("another owner's Deployment was scaled to %d", *got.Spec.Replicas)
	}
}

// quotaRefusalFixture is one GPU deployment of one replica in a tenant namespace that no policy has labelled.
func quotaRefusalFixture(t *testing.T, backend string) (*InferenceDeploymentReconciler, client.WithWatch, *platformv1.InferenceDeployment) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := platformv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	infd := &platformv1.InferenceDeployment{
		Name: "gpu", Namespace: "team-new", UID: "infd-uid",
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
			Image: "example/server:1", Replicas: 1, Port: 8080, GPUCount: 2, GPUClass: "a10g",
		},
	}
	if backend != "" {
		infd.Spec.Backend = platformv1.BackendKServe
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&platformv1.InferenceDeployment{}).WithObjects(
		&corev1.Namespace{Name: "team-new", Labels: map[string]string{tenantNamespaceLabel: "team-new"}}, infd,
	).Build()
	return &InferenceDeploymentReconciler{Client: c, Scheme: scheme, KServeEnabled: true}, c, infd
}
