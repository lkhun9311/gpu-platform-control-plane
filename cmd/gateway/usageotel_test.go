package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// captureExporter keeps what it is asked to export, in place of an OTLP connection.
type captureExporter struct {
	mu  sync.Mutex
	got []metricdata.ResourceMetrics
}

func (e *captureExporter) Temporality(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

func (e *captureExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

func (e *captureExporter) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.got = append(e.got, *rm)
	return nil
}

func (e *captureExporter) ForceFlush(context.Context) error { return nil }
func (e *captureExporter) Shutdown(context.Context) error   { return nil }

// fakeUsageExporter swaps in a capturing exporter and counts how many the gateway asks for.
func fakeUsageExporter(t *testing.T) (*captureExporter, *int) {
	t.Helper()
	exp, made := &captureExporter{}, new(int)
	prev := usageMetricExporter
	usageMetricExporter = func(context.Context) (sdkmetric.Exporter, error) {
		*made++
		return exp, nil
	}
	t.Cleanup(func() { usageMetricExporter = prev })
	return exp, made
}

func usageToken(t *testing.T) string {
	t.Helper()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	return token
}

func stepNames(steps []exitStep) []string {
	var names []string
	for _, s := range steps {
		names = append(names, s.name)
	}
	return names
}

// Usage export is off unless asked for: without the flag no exporter is made and exit has nothing to flush, even with
// an OTLP endpoint in the environment for traces.
// Mutation that turns this red: start the meter provider whenever an endpoint is set, ignoring the flag.
func TestUsageOTLPMetricsOffMakesNoExporter(t *testing.T) {
	_, made := fakeUsageExporter(t)
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "collector:4317"}
	steps, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{
		ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t),
		getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatal(err)
	}
	defer runExitSteps(context.Background(), steps...)
	if *made != 0 {
		t.Fatalf("%d exporters made with --usage-otlp-metrics off", *made)
	}
	if slices.Contains(stepNames(steps), "flush usage metrics") {
		t.Fatalf("exit flushes usage metrics that were never turned on: %v", stepNames(steps))
	}
}

// Settings under which export cannot work are refused before the gateway listens, and none of them makes an exporter.
// Mutations that turn this red: drop otlpMetrics from the no-ledger check, or drop the endpoint or disabled checks.
func TestUsageOTLPMetricsRefusesSettingsThatCannotWork(t *testing.T) {
	_, made := fakeUsageExporter(t)
	token := usageToken(t)
	endpoint := map[string]string{"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "collector:4317"}
	for name, f := range map[string]usageFlags{
		"no ledger": {otlpMetrics: true, getenv: func(k string) string { return endpoint[k] }},
		"no endpoint": {ledgerPath: filepath.Join(t.TempDir(), "a.db"), tokenFile: token, otlpMetrics: true,
			getenv: func(string) string { return "" }},
		"sdk disabled": {ledgerPath: filepath.Join(t.TempDir(), "b.db"), tokenFile: token, otlpMetrics: true,
			getenv: func(k string) string {
				if k == "OTEL_SDK_DISABLED" {
					return "true"
				}
				return endpoint[k]
			}},
		"exporter none": {ledgerPath: filepath.Join(t.TempDir(), "c.db"), tokenFile: token, otlpMetrics: true,
			getenv: func(k string) string {
				if k == "OTEL_METRICS_EXPORTER" {
					return "none"
				}
				return endpoint[k]
			}},
	} {
		if steps, err := startUsageLedger(context.Background(), &gateway.Server{}, f); err == nil {
			runExitSteps(context.Background(), steps...)
			t.Errorf("%s: accepted", name)
		}
	}
	if *made != 0 {
		t.Fatalf("%d exporters made by refused settings", *made)
	}
}

// With the flag, one exporter is made, the ledger's inserts reach it, and its flush runs after the ledger closes so
// the rows the close writes are in the last export.
// Each process is its own series through service.instance.id, so replicas' cumulative counts are never merged.
// Mutations that turn this red: put the metrics flush ahead of the ledger close, hand the recorder a nil meter, or
// drop the instance id.
func TestUsageOTLPMetricsExportsWhatTheLedgerWrote(t *testing.T) {
	exp, made := fakeUsageExporter(t)
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "collector:4317"}
	s := &gateway.Server{}
	steps, err := startUsageLedger(context.Background(), s, usageFlags{
		ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t), otlpMetrics: true,
		getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatal(err)
	}
	if *made != 1 {
		t.Fatalf("%d exporters made, want 1", *made)
	}
	want := []string{"drain usage records", "close usage ledger", "flush usage metrics"}
	if got := stepNames(steps); !slices.Equal(got, want) {
		t.Fatalf("exit steps %v, want %v", got, want)
	}
	// The record goes in through the recorder the gateway built, and only the close step writes it.
	submitThroughLedger(t, s, usage.Record{EntryID: "e1", Tenant: "acme", Model: "llama", Status: 200,
		Outcome: usage.OutcomeCompleted, Accuracy: usage.AccuracyEngineFinal, InputTokens: 12, OutputTokens: 5,
		StartedAt: time.Now(), EndedAt: time.Now()})
	runExitSteps(context.Background(), steps...)
	if lost := s.Usage().Recorder.Lost(); lost != 0 {
		t.Fatalf("the ledger lost %d records, so the fixture tests nothing", lost)
	}
	if got := exportedSum(t, exp, gateway.UsageInputTokensMetric); got != 12 {
		t.Fatalf("exported input tokens %d, want 12", got)
	}
	rm, _ := lastExport(exp)
	if v, ok := rm.Resource.Set().Value("service.instance.id"); !ok || len(v.AsString()) != 32 {
		t.Fatalf("the resource carries no per-process service.instance.id: %v", rm.Resource)
	}
}

// Past the cardinality limit the SDK folds new series into one overflow data point, and the totals stay whole.
// This is what keeps a billing sum right when the per-tenant split is not.
// Mutation that turns this red: build the provider with WithCardinalityLimit(0), which keeps every series.
func TestUsageOTLPMetricsOverflowKeepsTheTotal(t *testing.T) {
	exp, _ := fakeUsageExporter(t)
	meter, steps, err := startUsageMetrics(context.Background(), true, func(k string) string {
		if k == "OTEL_EXPORTER_OTLP_ENDPOINT" {
			return "collector:4317"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	hook := gateway.ObserveUsageWritten(meter)
	n := usageMetricCardinalityLimit + 50
	for i := range n {
		hook(usage.Record{Tenant: fmt.Sprintf("tenant-%d", i), Model: "llama", Outcome: usage.OutcomeCompleted,
			Accuracy: usage.AccuracyEngineFinal, InputTokens: 2})
	}
	runExitSteps(context.Background(), steps...)
	if got := exportedSum(t, exp, gateway.UsageInputTokensMetric); got != int64(2*n) {
		t.Fatalf("exported input tokens %d, want %d", got, 2*n)
	}
	points := exportedPoints(exp, gateway.UsageInputTokensMetric)
	if points > usageMetricCardinalityLimit {
		t.Fatalf("%d data points exported, above the limit of %d", points, usageMetricCardinalityLimit)
	}
	if !exportedHasOverflow(exp, gateway.UsageInputTokensMetric) {
		t.Fatal("no otel.metric.overflow data point though the series outnumbered the limit")
	}
}

// The OTLP exporter stays cumulative whatever the temporality preference in the environment says.
// Mutation that turns this red: build the exporter without WithTemporalitySelector.
func TestUsageOTLPExporterIgnoresADeltaPreference(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "delta")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	exp, err := usageMetricExporter(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = exp.Shutdown(context.Background()) }()
	if got := exp.Temporality(sdkmetric.InstrumentKindCounter); got != metricdata.CumulativeTemporality {
		t.Fatalf("counter temporality %v, want cumulative", got)
	}
}

// submitThroughLedger submits r through the recorder the server was given.
func submitThroughLedger(t *testing.T, s *gateway.Server, r usage.Record) {
	t.Helper()
	l := s.Usage()
	if l == nil {
		t.Fatal("the server keeps no usage ledger")
	}
	if !l.Recorder.Submit(r) {
		t.Fatal("the recorder did not take the record")
	}
}

// lastExport is the final export, which a cumulative exporter makes the whole count.
func lastExport(exp *captureExporter) (metricdata.ResourceMetrics, bool) {
	exp.mu.Lock()
	defer exp.mu.Unlock()
	if len(exp.got) == 0 {
		return metricdata.ResourceMetrics{}, false
	}
	return exp.got[len(exp.got)-1], true
}

func eachPoint(exp *captureExporter, name string, f func(metricdata.DataPoint[int64])) {
	rm, ok := lastExport(exp)
	if !ok {
		return
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range sum.DataPoints {
					f(dp)
				}
			}
		}
	}
}

func exportedSum(t *testing.T, exp *captureExporter, name string) int64 {
	t.Helper()
	if _, ok := lastExport(exp); !ok {
		t.Fatal("nothing was exported")
	}
	var total int64
	eachPoint(exp, name, func(dp metricdata.DataPoint[int64]) { total += dp.Value })
	return total
}

func exportedPoints(exp *captureExporter, name string) int {
	n := 0
	eachPoint(exp, name, func(metricdata.DataPoint[int64]) { n++ })
	return n
}

func exportedHasOverflow(exp *captureExporter, name string) bool {
	found := false
	eachPoint(exp, name, func(dp metricdata.DataPoint[int64]) {
		if v, ok := dp.Attributes.Value(attribute.Key("otel.metric.overflow")); ok && v.AsBool() {
			found = true
		}
	})
	return found
}
