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

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// controllerTracerName is the instrumentation scope of the operator's spans.
const controllerTracerName = "github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/controller"

// tracerFrom is tp's tracer, or the global provider's when tp is nil, which is a no-op unless Setup installed an exporter.
func tracerFrom(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		tp = otel.GetTracerProvider()
	}
	return tp.Tracer(controllerTracerName)
}

// Reconciler opens one span per reconcile of inner, named reconcile.<controller>.
//
// It wraps the reconciler rather than editing each Reconcile, so every return path, the early ones included, ends the span with the result it returned.
func Reconciler(controller string, inner reconcile.Reconciler, tp trace.TracerProvider) reconcile.Reconciler {
	return tracedReconciler{name: "reconcile." + controller, inner: inner, tracer: tracerFrom(tp)}
}

type tracedReconciler struct {
	name   string
	inner  reconcile.Reconciler
	tracer trace.Tracer
}

func (t tracedReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	ctx, span := t.tracer.Start(ctx, t.name, trace.WithAttributes(
		attribute.String("k8s.namespace.name", req.Namespace), attribute.String("k8s.object.name", req.Name)))
	// controller-runtime recovers a reconcile that panics, so without this the span of a panicking reconcile ended as a success (review of #741).
	returned := false
	defer func() {
		if !returned {
			span.SetStatus(codes.Error, "reconcile panicked")
		}
		span.End()
	}()
	res, err := t.inner.Reconcile(ctx, req)
	returned = true
	if err != nil {
		MarkFailed(span, "reconcile failed", err)
	}
	span.SetAttributes(attribute.Bool("reconcile.requeue", res.RequeueAfter > 0))
	return res, err
}

// Client wraps c so every write it makes is a span, a child of whatever reconcile span is in the call's context.
//
// Writes are what a reconcile does to the cluster, and the question a slow reconcile raises is which create or update it was waiting on.
// Reads are left out, because they are served from the informer cache and a span per cache hit would bury the writes.
func Client(c client.Client, tp trace.TracerProvider) client.Client {
	return &tracedClient{Client: c, tracer: tracerFrom(tp)}
}

type tracedClient struct {
	client.Client
	tracer trace.Tracer
}

// start opens a span for one write, named by verb and kind, with the object's namespace and name.
func (c *tracedClient) start(ctx context.Context, verb string, obj client.Object) (context.Context, trace.Span) {
	kind := "unknown"
	if gvk, err := apiutil.GVKForObject(obj, c.Scheme()); err == nil {
		kind = gvk.Kind
	}
	return c.tracer.Start(ctx, "k8s."+verb+" "+kind, trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("k8s.namespace.name", obj.GetNamespace()), attribute.String("k8s.object.name", obj.GetName())))
}

// done closes a write's span, marking it failed when the apiserver refused the write.
func done(span trace.Span, err error) error {
	if err != nil {
		MarkFailed(span, "write failed", err)
	}
	span.End()
	return err
}

func (c *tracedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	ctx, span := c.start(ctx, "create", obj)
	return done(span, c.Client.Create(ctx, obj, opts...))
}

func (c *tracedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	ctx, span := c.start(ctx, "update", obj)
	return done(span, c.Client.Update(ctx, obj, opts...))
}

func (c *tracedClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	ctx, span := c.start(ctx, "patch", obj)
	return done(span, c.Client.Patch(ctx, obj, patch, opts...))
}

func (c *tracedClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	ctx, span := c.start(ctx, "delete", obj)
	return done(span, c.Client.Delete(ctx, obj, opts...))
}

// Status wraps the status writer too, because a reconcile that ends in a status update conflict is a slow reconcile worth seeing.
func (c *tracedClient) Status() client.SubResourceWriter {
	return &tracedStatus{SubResourceWriter: c.Client.Status(), c: c}
}

type tracedStatus struct {
	client.SubResourceWriter
	c *tracedClient
}

func (s *tracedStatus) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	ctx, span := s.c.start(ctx, "update_status", obj)
	return done(span, s.SubResourceWriter.Update(ctx, obj, opts...))
}

func (s *tracedStatus) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	ctx, span := s.c.start(ctx, "patch_status", obj)
	return done(span, s.SubResourceWriter.Patch(ctx, obj, patch, opts...))
}
