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
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Propagator is W3C trace context only.
//
// The gateway uses it directly rather than the global one, because the global default propagates nothing and a gateway whose export is off must still pass a trusted caller's traceparent on to the engine.
// Baggage is left out: it is arbitrary key-value data a caller chooses, and carrying it unfiltered to every engine is a channel nothing here needs (review of #741).
var Propagator propagation.TextMapPropagator = propagation.TraceContext{}

// maxAttributeValueLen is the span attribute value length limit when OTEL_ATTRIBUTE_VALUE_LENGTH_LIMIT does not set one.
// The SDK's own default is unlimited, and several gateway attributes carry values a caller chose.
const maxAttributeValueLen = 256

// spanLimits is the SDK's limits from the environment, with a finite attribute value length when the environment leaves it unlimited.
func spanLimits() sdktrace.SpanLimits {
	l := sdktrace.NewSpanLimits()
	if l.AttributeValueLengthLimit < 0 {
		l.AttributeValueLengthLimit = maxAttributeValueLen
	}
	return l
}

// MarkFailed sets span's status to error with a fixed description and the error's kind, and never the error's text.
//
// An error's text names what it failed to reach, such as a Pod IP, a Service name or a Redis address, and a trace backend is read by more people than the gateway's log (review of #741).
// The text stays in the log beside the request id.
func MarkFailed(span trace.Span, what string, err error) {
	span.SetStatus(codes.Error, what)
	if err != nil {
		span.SetAttributes(attribute.String("error.type", ErrorType(err)))
	}
}

// ErrorType is a short, address-free name for err's kind.
//
// It names the cause and not the wrapping.
// A reconciler returns its errors through fmt.Errorf with %w, so the outermost type was *fmt.wrapError for every
// failed reconcile, and an apiserver refusal was *errors.StatusError whether it was a conflict or a missing object.
// MarkFailed leaves the error's text out on purpose, which made that one value all a trace said about the cause.
func ErrorType(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	// Only a reason from the API's own list is used, because the field is a string that a webhook may fill with any text.
	if reason := apierrors.ReasonForError(err); apiReasons[reason] {
		return string(reason)
	}
	// A wrapper adds text and no kind, so the kind is that of the first error under such wrappers.
	for {
		inner := soleCause(err)
		if inner == nil {
			return fmt.Sprintf("%T", err)
		}
		err = inner
	}
}

// soleCause is the one error under a %w wrapper or under a join of exactly one error, and nil for anything else.
//
// A reconciler joins the errors of two steps even when only one of them failed, which leaves a join with one cause.
// A join of several has no single kind to report and is named as the join it is.
func soleCause(err error) error {
	switch fmt.Sprintf("%T", err) {
	case "*fmt.wrapError":
		return errors.Unwrap(err)
	case "*errors.joinError", "*fmt.wrapErrors":
		if many, ok := err.(interface{ Unwrap() []error }); ok {
			if causes := many.Unwrap(); len(causes) == 1 {
				return causes[0]
			}
		}
	}
	return nil
}

// apiReasons are the reasons the Kubernetes API defines for a refused request.
var apiReasons = map[metav1.StatusReason]bool{
	metav1.StatusReasonUnauthorized: true, metav1.StatusReasonForbidden: true, metav1.StatusReasonNotFound: true,
	metav1.StatusReasonAlreadyExists: true, metav1.StatusReasonConflict: true, metav1.StatusReasonGone: true,
	metav1.StatusReasonInvalid: true, metav1.StatusReasonServerTimeout: true, metav1.StatusReasonTimeout: true,
	metav1.StatusReasonTooManyRequests: true, metav1.StatusReasonBadRequest: true,
	metav1.StatusReasonMethodNotAllowed: true, metav1.StatusReasonNotAcceptable: true,
	metav1.StatusReasonRequestEntityTooLarge: true, metav1.StatusReasonUnsupportedMediaType: true,
	metav1.StatusReasonInternalError: true, metav1.StatusReasonExpired: true,
	metav1.StatusReasonServiceUnavailable: true, metav1.StatusReasonStoreReadError: true,
}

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
	// Parent-based is safe at the gateway because an external caller's request is a new root there, so the gateway's root sampler decides and not the caller's sampled flag.
	a := &spanAccounts{}
	tp := newAccountedProvider(exp, a, nil, sdktrace.WithResource(res), sdktrace.WithRawSpanLimits(spanLimits()))
	otel.SetTracerProvider(tp)
	active.Store(a)
	return tp.Shutdown, nil
}
