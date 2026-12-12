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
	"sync/atomic"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// SpanCounts is how many sampled spans this process ended, and how the export calls that carried them returned.
//
// The batch span processor drops a span without a word when its queue is full, and an export that fails after its
// retries reaches only the error handler's log line.
// Neither leaves a number anyone can alert on, so a collector outage was indistinguishable from a quiet hour.
// These count calls, not delivery: a call that returned an error may still have been partly accepted, since the OTLP
// exporter reports a partial success as an error, and a call that returned none says nothing about the collector's
// own later forwarding.
// Once no span is queued or in an export call, Ended − Exported − ExportError is the count the processor dropped.
type SpanCounts struct {
	// Ended is every sampled span ended, which is every span the batch processor was offered.
	Ended uint64
	// Exported is spans in export calls that returned without error.
	Exported uint64
	// ExportError is spans in export calls that returned an error, after the exporter's own retries and timeout.
	ExportError uint64
}

// spanAccounts holds one tracer provider's counts.
// Each provider gets its own, so a test's provider cannot move the numbers the process exposes.
type spanAccounts struct {
	ended, exported, failed atomic.Uint64
}

func (a *spanAccounts) counts() SpanCounts {
	return SpanCounts{Ended: a.ended.Load(), Exported: a.exported.Load(), ExportError: a.failed.Load()}
}

// active is the accounts of the provider Setup installed; nil until Setup turns export on.
var active atomic.Pointer[spanAccounts]

// Counts reports the installed provider's span counts, and false when export is off, so a caller can expose nothing
// rather than a zero that reads as "nothing was lost".
func Counts() (SpanCounts, bool) {
	a := active.Load()
	if a == nil {
		return SpanCounts{}, false
	}
	return a.counts(), true
}

// endCounter counts what the batch processor is offered.
// It skips unsampled spans for the same reason the batch processor does: they are never queued, so counting them
// would report a loss that did not happen.
type endCounter struct{ a *spanAccounts }

func (endCounter) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (c endCounter) OnEnd(s sdktrace.ReadOnlySpan) {
	if s.SpanContext().IsSampled() {
		c.a.ended.Add(1)
	}
}
func (endCounter) Shutdown(context.Context) error   { return nil }
func (endCounter) ForceFlush(context.Context) error { return nil }

// exportCounter wraps the real exporter and counts each call's spans by whether the call returned an error.
// The OTLP exporter retries inside ExportSpans, so an error here is a batch the processor will not send again.
type exportCounter struct {
	sdktrace.SpanExporter
	a *spanAccounts
}

func (e exportCounter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.SpanExporter.ExportSpans(ctx, spans)
	if err != nil {
		e.a.failed.Add(uint64(len(spans)))
	} else {
		e.a.exported.Add(uint64(len(spans)))
	}
	return err
}

// newAccountedProvider is the tracer provider Setup installs: exp behind a batch processor, with every span counted
// on its way in and every export counted on its way out.
// The end counter is registered first, so a span is counted as ended before the batch processor can export it.
func newAccountedProvider(exp sdktrace.SpanExporter, a *spanAccounts, batch []sdktrace.BatchSpanProcessorOption,
	opts ...sdktrace.TracerProviderOption) *sdktrace.TracerProvider {
	all := append([]sdktrace.TracerProviderOption{
		sdktrace.WithSpanProcessor(endCounter{a}),
		sdktrace.WithBatcher(exportCounter{SpanExporter: exp, a: a}, batch...),
	}, opts...)
	return sdktrace.NewTracerProvider(all...)
}
