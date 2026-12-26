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
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// fakeExporter returns err from every call, and blocks each call until release is closed when release is set.
type fakeExporter struct {
	err     error
	release chan struct{}
	mu      sync.Mutex
	got     int
}

func (f *fakeExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.got += len(spans)
	f.mu.Unlock()
	return f.err
}
func (*fakeExporter) Shutdown(context.Context) error { return nil }

func endSpans(tp *sdktrace.TracerProvider, n int) {
	tr := tp.Tracer("test")
	for range n {
		_, s := tr.Start(context.Background(), "op")
		s.End()
	}
}

func flush(t *testing.T, tp *sdktrace.TracerProvider) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tp.ForceFlush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

func TestAccountsCountEveryExportedSpan(t *testing.T) {
	a := &spanAccounts{}
	tp := newAccountedProvider(&fakeExporter{}, a, nil)
	endSpans(tp, 7)
	flush(t, tp)
	if got, want := a.counts(), (SpanCounts{Ended: 7, Exported: 7}); got != want {
		t.Fatalf("counts %+v, want %+v", got, want)
	}
}

// An export that fails is counted as failed, not as exported, so the shortfall shows on the gateway's own series.
func TestAccountsCountFailedExports(t *testing.T) {
	a := &spanAccounts{}
	tp := newAccountedProvider(&fakeExporter{err: errors.New("unavailable")}, a, nil)
	endSpans(tp, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tp.ForceFlush(ctx)
	if got, want := a.counts(), (SpanCounts{Ended: 4, ExportError: 4}); got != want {
		t.Fatalf("counts %+v, want %+v", got, want)
	}
}

// A span the full queue drops reaches no exporter, and only the difference between ended and the two export counts
// shows it.
func TestAccountsShowQueueDropsAsAShortfall(t *testing.T) {
	a := &spanAccounts{}
	exp := &fakeExporter{release: make(chan struct{})}
	tp := newAccountedProvider(exp, a, []sdktrace.BatchSpanProcessorOption{
		sdktrace.WithMaxQueueSize(2), sdktrace.WithMaxExportBatchSize(1), sdktrace.WithBatchTimeout(time.Millisecond),
	})
	endSpans(tp, 50)
	close(exp.release)
	flush(t, tp)
	c := a.counts()
	if c.Ended != 50 {
		t.Fatalf("ended %d, want 50", c.Ended)
	}
	exp.mu.Lock()
	got := exp.got
	exp.mu.Unlock()
	if c.Exported != uint64(got) || c.ExportError != 0 {
		t.Fatalf("counts %+v, but the exporter received %d spans", c, got)
	}
	if c.Ended-c.Exported-c.ExportError == 0 {
		t.Fatalf("a queue of 2 with a blocked exporter took all 50 spans: %+v", c)
	}
}

// recordOnly records every span without sampling it, so OnEnd sees spans the batch processor will never export.
// NeverSample would not do: its spans do not record, and no processor is called for them at all.
type recordOnly struct{}

func (recordOnly) ShouldSample(sdktrace.SamplingParameters) sdktrace.SamplingResult {
	return sdktrace.SamplingResult{Decision: sdktrace.RecordOnly}
}
func (recordOnly) Description() string { return "recordOnly" }

// Unsampled spans never reach the batch processor, so counting them as ended would report a drop that did not happen.
func TestAccountsSkipUnsampledSpans(t *testing.T) {
	a := &spanAccounts{}
	tp := newAccountedProvider(&fakeExporter{}, a, nil, sdktrace.WithSampler(recordOnly{}))
	endSpans(tp, 3)
	flush(t, tp)
	if got := a.counts(); got != (SpanCounts{}) {
		t.Fatalf("counts %+v for unsampled spans, want zero", got)
	}
}

// With export off there is no provider to count for, and Counts says so instead of returning zeros.
func TestCountsIsAbsentUntilSetupTurnsExportOn(t *testing.T) {
	prev := active.Swap(nil)
	t.Cleanup(func() { active.Store(prev) })
	if _, ok := Counts(); ok {
		t.Fatal("Counts reported a provider with none installed")
	}
	if _, err := Setup(context.Background(), "test", env(map[string]string{})); err != nil {
		t.Fatal(err)
	}
	if _, ok := Counts(); ok {
		t.Fatal("Setup with export off installed accounts")
	}
}

// Setup with export on is what the gateway runs, so the accounts it exposes must be the installed provider's.
func TestSetupOnInstallsTheAccountsCountsReads(t *testing.T) {
	prev := active.Swap(nil)
	before := otel.GetTracerProvider()
	t.Cleanup(func() { active.Store(prev); otel.SetTracerProvider(before) })
	shutdown, err := Setup(context.Background(), "test", env(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		_ = shutdown(ctx)
	})
	endSpans(otelProvider(t), 2)
	c, ok := Counts()
	if !ok || c.Ended != 2 {
		t.Fatalf("Counts after Setup and two spans: %+v, %v", c, ok)
	}
}

func otelProvider(t *testing.T) *sdktrace.TracerProvider {
	t.Helper()
	tp, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	if !ok {
		t.Fatalf("the global provider is %T", otel.GetTracerProvider())
	}
	return tp
}
