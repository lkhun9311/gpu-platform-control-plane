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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// A foreground delete, which is how Argo CD prunes, keeps the InferenceDeployment until the garbage collector has
// removed its Deployment and Service.
// A reconcile that renders them again on the terminating object restores each one the collector removes, so the
// owner never goes, and a pruned canary of the release cell stayed "Pending deletion" past every sync timeout.
//
// Mutation that turns this red: drop the deletion-timestamp check at the top of Reconcile.
func TestReconcileRendersNothingForATerminatingInferenceDeployment(t *testing.T) {
	s := gfScheme(t)
	now := metav1.Now()
	infd := &platformv1.InferenceDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "chat-canary", Namespace: "serving",
			DeletionTimestamp: &now, Finalizers: []string{metav1.FinalizerDeleteDependents},
		},
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
			Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "serving"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(ns, infd).
		WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	r := &InferenceDeploymentReconciler{Client: c, Scheme: s}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "serving", Name: "chat-canary"}}); err != nil {
		t.Fatalf("reconcile of a terminating deployment failed: %v", err)
	}
	var deps appsv1.DeploymentList
	if err := c.List(context.Background(), &deps); err != nil {
		t.Fatal(err)
	}
	var svcs corev1.ServiceList
	if err := c.List(context.Background(), &svcs); err != nil {
		t.Fatal(err)
	}
	if len(deps.Items) != 0 || len(svcs.Items) != 0 {
		t.Fatalf("a terminating InferenceDeployment rendered %d Deployment(s) and %d Service(s)",
			len(deps.Items), len(svcs.Items))
	}
}

// The same reconcile on a live object must still render, or the test above passes on a reconciler that renders
// nothing at all.
func TestReconcileRendersALiveInferenceDeployment(t *testing.T) {
	s := gfScheme(t)
	infd := &platformv1.InferenceDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "serving"},
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
			Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "serving"}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(ns, infd).
		WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	r := &InferenceDeploymentReconciler{Client: c, Scheme: s}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{
		Namespace: "serving", Name: "chat"}}); err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	var deps appsv1.DeploymentList
	if err := c.List(context.Background(), &deps); err != nil {
		t.Fatal(err)
	}
	if len(deps.Items) != 1 {
		t.Fatalf("a live InferenceDeployment rendered %d Deployments, want 1", len(deps.Items))
	}
}
