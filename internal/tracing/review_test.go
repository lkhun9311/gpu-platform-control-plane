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

package tracing

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type panickingReconciler struct{}

func (panickingReconciler) Reconcile(context.Context, reconcile.Request) (reconcile.Result, error) {
	panic("reconcile bug")
}

type failingReconciler struct{ err error }

func (f failingReconciler) Reconcile(context.Context, reconcile.Request) (reconcile.Result, error) {
	return reconcile.Result{}, f.err
}

// controller-runtime recovers a panicking reconcile, so the span is all that tells a trace reader it failed (review of #741).
func TestAPanickingReconcileEndsItsSpanAsFailed(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	r := Reconciler("serving", panickingReconciler{}, sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	func() {
		defer func() { _ = recover() }()
		_, _ = r.Reconcile(context.Background(), reconcile.Request{})
	}()
	ended := spans.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	if ended[0].Status().Code != codes.Error {
		t.Fatalf("a reconcile that panicked was exported with status %v, want Error", ended[0].Status().Code)
	}
}

// An error's text names what it failed to reach, so it must not be the exported status.
func TestAFailedReconcileExportsNoErrorText(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	r := Reconciler("serving", failingReconciler{errors.New("dial tcp 10.96.0.1:443: connect: connection refused")},
		sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans)))
	_, _ = r.Reconcile(context.Background(), reconcile.Request{})
	sp := spans.Ended()[0]
	if sp.Status().Code != codes.Error {
		t.Fatalf("status = %v, want Error", sp.Status().Code)
	}
	if strings.Contains(sp.Status().Description, "10.96.0.1") {
		t.Fatalf("status description leaked the address: %q", sp.Status().Description)
	}
	for _, ev := range sp.Events() {
		for _, kv := range ev.Attributes {
			if strings.Contains(kv.Value.String(), "10.96.0.1") {
				t.Fatalf("event %q leaked the address", ev.Name)
			}
		}
	}
}

// The SDK leaves attribute values unlimited unless the environment sets a limit.
func TestSpanLimitsBoundAttributeValuesByDefault(t *testing.T) {
	t.Setenv("OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	t.Setenv("OTEL_SPAN_ATTRIBUTE_VALUE_LENGTH_LIMIT", "")
	if got := spanLimits().AttributeValueLengthLimit; got <= 0 {
		t.Fatalf("attribute value length limit = %d, want a finite bound", got)
	}
}
