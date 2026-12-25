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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A foreground delete waits for the children to go, and the garbage collector is what removes them.
// A reconcile that renders them again while the owner is being deleted keeps that delete from ever finishing.
// Mutation that must turn this red: drop the deletion check from Reconcile.
func TestADeploymentBeingDeletedRendersAndWritesNothing(t *testing.T) {
	for _, backend := range []string{"", platformv1.BackendKServe} {
		t.Run("backend "+backend, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, platformv1.AddToScheme} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			infd := &platformv1.InferenceDeployment{
				Name: "leaving", Namespace: "team-d", UID: "infd-uid",
				Spec: platformv1.InferenceDeploymentSpec{
					Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
					Image: "example/server:1", Replicas: 2, Port: 8080, Backend: backend,
				},
			}
			var writes []string
			note := func(verb string, obj client.Object) {
				writes = append(writes, fmt.Sprintf("%s %T", verb, obj))
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(infd).
				WithStatusSubresource(&platformv1.InferenceDeployment{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						note("create", obj)
						return w.Create(ctx, obj, opts...)
					},
					Update: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						note("update", obj)
						return w.Update(ctx, obj, opts...)
					},
					Patch: func(ctx context.Context, w client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
						note("patch", obj)
						return w.Patch(ctx, obj, p, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, w client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						note("update "+sub+" of", obj)
						return w.SubResource(sub).Update(ctx, obj, opts...)
					},
				}).Build()
			r := &InferenceDeploymentReconciler{Client: c, Scheme: scheme, KServeEnabled: true}
			key := client.ObjectKeyFromObject(infd)
			pass := func() {
				t.Helper()
				if _, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key}); err != nil {
					t.Fatalf("reconcile: %v", err)
				}
			}
			pass()
			pass()
			if !slices.ContainsFunc(writes, func(w string) bool { return strings.HasPrefix(w, "create ") }) {
				t.Fatalf("nothing was rendered before the delete, so the case proves nothing: %v", writes)
			}

			// The foreground delete: the API server stamps the object and holds it under this finalizer for the garbage collector.
			var live platformv1.InferenceDeployment
			if err := c.Get(ctx, key, &live); err != nil {
				t.Fatal(err)
			}
			live.Finalizers = append(live.Finalizers, metav1.FinalizerDeleteDependents)
			if err := c.Update(ctx, &live); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(ctx, &live); err != nil {
				t.Fatal(err)
			}
			// What the garbage collector does next, which envtest and the fake client do not.
			for _, child := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, newInferenceService()} {
				child.SetName(key.Name)
				child.SetNamespace(key.Namespace)
				if err := c.Delete(ctx, child); client.IgnoreNotFound(err) != nil {
					t.Fatal(err)
				}
			}
			writes = nil
			for range 3 {
				pass()
			}
			if len(writes) != 0 {
				t.Errorf("a deployment being deleted wrote: %v", writes)
			}
			for _, child := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, newInferenceService()} {
				if err := c.Get(ctx, key, child); !apierrors.IsNotFound(err) {
					t.Errorf("%T was rendered again under an owner that is being deleted (err %v)", child, err)
				}
			}
			// The finalizer is the garbage collector's, and the object is still there for it to release.
			if err := c.Get(ctx, key, &live); err != nil || len(live.Finalizers) != 1 {
				t.Errorf("the object or its finalizer was touched: finalizers %v err %v", live.Finalizers, err)
			}
		})
	}
}
