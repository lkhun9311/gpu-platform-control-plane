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

// Package tracing installs OpenTelemetry trace export for the gateway and the operator, off unless the environment asks for it.
package tracing

import (
	"context"
	"errors"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Propagator is W3C trace context plus baggage.
//
// The gateway uses it directly rather than the global one, because the global default propagates nothing and a gateway whose export is off must still pass a caller's traceparent on to the engine.
var Propagator propagation.TextMapPropagator = propagation.NewCompositeTextMapPropagator(
	propagation.TraceContext{}, propagation.Baggage{})

// Enabled reports whether the environment asks for traces to be exported.
//
// Off is the default because an exporter with nowhere to send spans retries and logs on every batch, and a cluster with no collector should not pay for that.
// The variables are the OpenTelemetry SDK's own, so the standard documentation describes how to turn it on.
func Enabled(getenv func(string) string) bool {
	if strings.EqualFold(strings.TrimSpace(getenv("OTEL_SDK_DISABLED")), "true") {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(getenv("OTEL_TRACES_EXPORTER")), "none") {
		return false
	}
	return getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" || getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != ""
}

// Setup installs the W3C propagator and, when Enabled, an OTLP/gRPC exporter as the global tracer provider.
//
// The returned shutdown flushes buffered spans; it does nothing when export is off.
// service names the process in the trace backend, and OTEL_SERVICE_NAME overrides it.
func Setup(ctx context.Context, service string, getenv func(string) string) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(Propagator)
	if !Enabled(getenv) {
		return func(context.Context) error { return nil }, nil
	}
	// The exporter reads its endpoint, headers, TLS and timeout from the same OTEL_EXPORTER_OTLP_* variables.
	exp, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, err
	}
	// The attribute comes first so the environment's service name, applied after it, wins.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", service)),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, errors.Join(err, exp.Shutdown(ctx))
	}
	// The sampler is left to the SDK, which reads OTEL_TRACES_SAMPLER and defaults to parent-based always-on.
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}
