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
	"slices"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
)

// tracingScheme is the scheme the two traced reconcilers need, built here so these tests run without envtest.
func tracingScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, platformv1.AddToScheme, kueuev1beta1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// writesUnder returns, for every reconcile span, the names of its direct children, and fails on a write span that is not a child of a reconcile.
//
// A write outside any reconcile span would be a trace that cannot answer "which reconcile was slow", so it is an error here, not a skipped span.
func writesUnder(t *testing.T, spans []sdktrace.ReadOnlySpan, reconcileName string) [][]string {
	t.Helper()
	parents := map[string]int{}
	var out [][]string
	for _, sp := range spans {
		if sp.Name() == reconcileName {
			if sp.Parent().IsValid() {
				t.Fatalf("%s has a parent %s; a reconcile is the root of its trace", sp.Name(), sp.Parent().SpanID())
			}
			parents[sp.SpanContext().SpanID().String()] = len(out)
			out = append(out, nil)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s span was recorded", reconcileName)
	}
	for _, sp := range spans {
		if sp.Name() == reconcileName {
			continue
		}
		i, ok := parents[sp.Parent().SpanID().String()]
		if !ok {
			t.Fatalf("span %s is not a child of any %s span", sp.Name(), reconcileName)
		}
		out[i] = append(out[i], sp.Name())
	}
	return out
}

// anyReconcileWrote reports whether one reconcile span carries every named child.
func anyReconcileWrote(per [][]string, want ...string) bool {
	for _, names := range per {
		all := true
		for _, w := range want {
			if !slices.Contains(names, w) {
				all = false
			}
		}
		if all {
			return true
		}
	}
	return false
}

// Issue #717: a serving reconcile is one span, and the Deployment and Service it creates are its children.
// Mutation that turns this red: drop the Create span from tracing.Client, or complete the controller without tracing.Reconciler.
func TestServingReconcileTracesItsChildWrites(t *testing.T) {
	scheme := tracingScheme(t)
	infd := &platformv1.InferenceDeployment{
		Name: "served", Namespace: "team-a",
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"},
			Image: "vllm/vllm-openai:test", Replicas: 1, Port: 8080,
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(infd).
		WithStatusSubresource(&platformv1.InferenceDeployment{}).Build()
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	r := &InferenceDeploymentReconciler{Client: tracing.Client(c, tp), Scheme: scheme}
	traced := tracing.Reconciler("inferencedeployment", r, tp)

	key := types.NamespacedName{Name: "served", Namespace: "team-a"}
	req := reconcile.Request{NamespacedName: key}
	if _, err := traced.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	per := writesUnder(t, spans.Ended(), "reconcile.inferencedeployment")
	if len(per) != 1 {
		t.Fatalf("one reconcile made %d reconcile spans", len(per))
	}
	if !anyReconcileWrote(per, "k8s.create Deployment", "k8s.create Service") {
		t.Fatalf("the reconcile that created the Deployment and Service has children %v", per[0])
	}
}

// Issue #717: a quota reconcile is one span, and the ResourceQuota it creates is its child.
// Mutation that turns this red: drop the Create span from tracing.Client.
func TestQuotaReconcileTracesItsChildWrites(t *testing.T) {
	scheme := tracingScheme(t)
	policy := &platformv1.GPUQuotaPolicy{
		Name: "p1",
		Spec: platformv1.GPUQuotaPolicySpec{
			Tenant: "team-a", TargetNamespace: "team-a",
			Limits: platformv1.GPUQuotaLimits{GPUCount: 2},
		},
	}
	ns := &corev1.Namespace{Name: "team-a"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(policy, ns).
		WithStatusSubresource(&platformv1.GPUQuotaPolicy{}).Build()
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	r := &GPUQuotaPolicyReconciler{Client: tracing.Client(c, tp), Scheme: scheme}
	traced := tracing.Reconciler("gpuquotapolicy", r, tp)

	key := types.NamespacedName{Name: "p1"}
	req := reconcile.Request{NamespacedName: key}
	// The first reconcile may only add the finalizer, so a few are run and the create is looked for in any of them.
	for range 3 {
		if _, err := traced.Reconcile(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	var rq corev1.ResourceQuota
	if err := c.Get(context.Background(), types.NamespacedName{Name: quotaName("p1"), Namespace: "team-a"}, &rq); err != nil {
		t.Fatalf("the reconciles did not create the ResourceQuota, so the spec proves nothing: %v", err)
	}

	per := writesUnder(t, spans.Ended(), "reconcile.gpuquotapolicy")
	if len(per) != 3 {
		t.Fatalf("three reconciles made %d reconcile spans", len(per))
	}
	if !anyReconcileWrote(per, "k8s.create ResourceQuota") {
		t.Fatalf("no reconcile span has the ResourceQuota create as a child: %v", per)
	}
}
