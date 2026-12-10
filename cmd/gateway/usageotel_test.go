package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	usageMetricExporter = func(context.Context, usageEndpoint) (sdkmetric.Exporter, error) {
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
	// The resource reads the process environment, not the injected getenv, and an id set there would replace ours.
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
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
	exp, err := usageMetricExporter(context.Background(), usageEndpoint{hostPort: "127.0.0.1:1", insecure: true})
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

// Usage export takes one form of endpoint, http(s)://HOST:PORT or HOST:PORT, from the variable the exporter would
// choose, and refuses every other form the exporter would accept.
// Mutations that turn this red: skip the port range check, accept a host without a port, accept another scheme, or
// skip the label check on a name.
func TestUsageOTLPMetricsEndpointTakesOneForm(t *testing.T) {
	const metricsVar, genericVar = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT"
	type want struct {
		hostPort string
		insecure bool
	}
	for _, c := range []struct {
		name             string
		metrics, generic string
		want             want
	}{
		{name: "host:port", generic: "collector:4317", want: want{hostPort: "collector:4317"}},
		{name: "http is insecure", generic: "http://collector:4317", want: want{"collector:4317", true}},
		{name: "https", generic: "https://collector.example.com:4317", want: want{hostPort: "collector.example.com:4317"}},
		{name: "scheme is case-insensitive", generic: "HTTP://collector:4317", want: want{"collector:4317", true}},
		{name: "metrics wins over generic", metrics: "https://usage:4317", generic: "http://traces:4317",
			want: want{hostPort: "usage:4317"}},
		{name: "blank metrics is unset, as the exporter trims it", metrics: "  \t", generic: "traces:4317",
			want: want{hostPort: "traces:4317"}},
		{name: "padded value", metrics: "  collector:4317\n", want: want{hostPort: "collector:4317"}},
		{name: "ipv4", metrics: "http://10.0.0.1:4317", want: want{"10.0.0.1:4317", true}},
		{name: "ipv6 in brackets", metrics: "https://[2001:db8::1]:4317", want: want{hostPort: "[2001:db8::1]:4317"}},
		{name: "port 65535", metrics: "collector:65535", want: want{hostPort: "collector:65535"}},

		{name: "both blank", metrics: " ", generic: "\t"},
		{name: "neither set"},
		{name: "a bad metrics value does not fall back", metrics: "collector", generic: "http://traces:4317"},
		{name: "ipv6 without a port", metrics: "https://[2001:db8::1]"},
		{name: "host without a port", generic: "collector.example.com"},
		{name: "https host without a port", metrics: "https://collector.example.com"},
		{name: "port above 65535", metrics: "collector:65536"},
		{name: "port 0", metrics: "collector:0"},
		{name: "port with a sign", metrics: "collector:+4317"},
		{name: "port with a leading zero", metrics: "collector:04317"},
		{name: "port that is a name", metrics: "collector:otlp"},
		{name: "empty port", metrics: "http://collector:"},
		{name: "port only", metrics: "http://:4317"},
		{name: "otlp scheme", metrics: "otlp:///"},
		{name: "passthrough", metrics: "passthrough:///collector:4317"},
		{name: "dns resolver target", metrics: "dns:///collector:4317"},
		{name: "dns server authority", metrics: "dns://collector:4317"},
		{name: "unix socket", metrics: "unix:///var/run/otel.sock"},
		{name: "authority without scheme", metrics: "//collector:4317"},
		{name: "path after the port", metrics: "http://collector:4317/v1/metrics"},
		{name: "credentials", metrics: "https://user:pw@collector:4317"},
		{name: "ipv6 unbracketed", metrics: "2001:db8::1:4317"},
		{name: "ipv6 zone", metrics: "http://[fe80::1%25eth0]:4317"},
		{name: "ipv4 in brackets", metrics: "http://[10.0.0.1]:4317"},
		{name: "label starting with a hyphen", metrics: "-collector:4317"},
		{name: "label ending with a hyphen", metrics: "collector-.example.com:4317"},
		{name: "empty label", metrics: "collector..example.com:4317"},
		{name: "trailing dot", metrics: "collector.example.com.:4317"},
		{name: "underscore", metrics: "otel_collector:4317"},
		{name: "label over 63 bytes", metrics: strings.Repeat("a", 64) + ".example.com:4317"},
		{name: "all-digit last label", metrics: "10.0.0.999:4317"},
		{name: "path that is no host", generic: "/var/run/collector"},
	} {
		env := map[string]string{metricsVar: c.metrics, genericVar: c.generic}
		got, err := usageMetricsEndpoint(func(k string) string { return env[k] })
		switch {
		case c.want.hostPort == "" && err == nil:
			t.Errorf("%s: accepted as %q", c.name, got.hostPort)
		case c.want.hostPort != "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want.hostPort != "" && (got.hostPort != c.want.hostPort || got.insecure != c.want.insecure):
			t.Errorf("%s: %q insecure %v, want %q insecure %v", c.name, got.hostPort, got.insecure, c.want.hostPort,
				c.want.insecure)
		}
	}
	// An insecure variable would send an https endpoint in plain text, so the two together are refused.
	env := map[string]string{metricsVar: "https://collector:4317", "OTEL_EXPORTER_OTLP_INSECURE": "true"}
	if _, err := usageMetricsEndpoint(func(k string) string { return env[k] }); err == nil {
		t.Error("https with OTEL_EXPORTER_OTLP_INSECURE=true was accepted")
	}

	// Through startup, the exporter is given exactly the address that was checked, and a refused one makes none.
	var gave []usageEndpoint
	prev := usageMetricExporter
	usageMetricExporter = func(_ context.Context, ep usageEndpoint) (sdkmetric.Exporter, error) {
		gave = append(gave, ep)
		return &captureExporter{}, nil
	}
	t.Cleanup(func() { usageMetricExporter = prev })
	for _, v := range []string{"collector", "http://[2001:db8::1]:4317"} {
		env := map[string]string{metricsVar: v, genericVar: "http://traces:4317"}
		steps, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{
			ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t), otlpMetrics: true,
			getenv: func(k string) string { return env[k] }})
		if err == nil {
			runExitSteps(context.Background(), steps...)
		}
	}
	if len(gave) != 1 || gave[0] != (usageEndpoint{variable: metricsVar, hostPort: "[2001:db8::1]:4317", insecure: true}) {
		t.Fatalf("exporters were given %+v, want only the checked [2001:db8::1]:4317 over plain text", gave)
	}
}

// A startup that fails after the ledger started still runs the ledger's exit steps, so rows already written are in a
// final export.
// A spooled recorder writes the previous process's records as soon as it starts, and a row written then and never
// exported would be missing from OTLP for good, since the next start finds it present and counts nothing.
// Mutation that turns this red: return the error from startListening without running the exit steps.
func TestUsageExitStepsRunWhenStartupFailsAfterTheLedger(t *testing.T) {
	exp, _ := fakeUsageExporter(t)
	env := map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "collector:4317"}
	s := &gateway.Server{}
	steps, err := startUsageLedger(context.Background(), s, usageFlags{
		ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t), otlpMetrics: true,
		getenv: func(k string) string { return env[k] }})
	if err != nil {
		t.Fatal(err)
	}
	submitThroughLedger(t, s, usage.Record{EntryID: "replayed", Tenant: "acme", Model: "llama", Status: 200,
		Outcome: usage.OutcomeCompleted, Accuracy: usage.AccuracyEngineFinal, InputTokens: 9, OutputTokens: 1,
		StartedAt: time.Now(), EndedAt: time.Now()})
	tracingFlushed := false
	_, _, _, err = startListening(context.Background(), steps,
		func() (func(context.Context) error, error) {
			return func(context.Context) error { tracingFlushed = true; return nil }, nil
		},
		func() (net.Listener, net.Listener, error) { return nil, nil, errors.New("address already in use") })
	if err == nil {
		t.Fatal("a failed listen was not reported")
	}
	if got := exportedSum(t, exp, gateway.UsageInputTokensMetric); got != 9 {
		t.Fatalf("exported input tokens %d after a failed start, want 9", got)
	}
	if !tracingFlushed {
		t.Fatal("the tracer set up before the failed listen was not flushed")
	}

	// A tracing failure comes before any listener, and the ledger's steps run then too, under a deadline.
	var ran []string
	probe := []exitStep{{name: "probe", run: func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("the exit steps ran without exit's deadline")
		}
		ran = append(ran, "probe")
		return nil
	}}}
	listened := false
	_, _, _, err = startListening(context.Background(), probe,
		func() (func(context.Context) error, error) { return nil, errors.New("bad sampler") },
		func() (net.Listener, net.Listener, error) { listened = true; return nil, nil, nil })
	if err == nil || listened || !slices.Equal(ran, []string{"probe"}) {
		t.Fatalf("tracing failure: err %v, listened %v, steps run %v", err, listened, ran)
	}
}

// A refusal names the variable and the reason, never the value, because an endpoint can carry credentials.
// The exporter constructor's own error is not passed on either, since it may quote what it was given.
// Mutations that turn this red: quote the value in a refusal, or wrap the constructor's error.
func TestUsageOTLPMetricsEndpointRefusalHidesTheValue(t *testing.T) {
	const secret = "s3cr3t-pw"
	for _, v := range []string{
		"https://user:" + secret + "@",
		"https://user:" + secret + "@:4317",
		"https://user:" + secret + "@[::1",
		"https://user:" + secret + "@collector:4317",
		"otlp://user:" + secret + "@collector:4317",
		"user:" + secret,
	} {
		_, err := usageMetricsEndpoint(func(k string) string {
			if k == "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT" {
				return v
			}
			return ""
		})
		if err == nil {
			t.Errorf("a value carrying credentials was accepted")
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the refusal carries the endpoint's credentials: %v", err)
		}
		if !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT") {
			t.Errorf("the refusal does not name the variable: %v", err)
		}
	}

	prev := usageMetricExporter
	usageMetricExporter = func(context.Context, usageEndpoint) (sdkmetric.Exporter, error) {
		return nil, errors.New("exporter refused header Authorization=Bearer " + secret)
	}
	t.Cleanup(func() { usageMetricExporter = prev })
	_, _, err := startUsageMetrics(context.Background(), true, func(k string) string {
		if k == "OTEL_EXPORTER_OTLP_ENDPOINT" {
			return "https://collector:4317"
		}
		return ""
	})
	if err == nil {
		t.Fatal("a failed exporter constructor was not reported")
	}
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Fatalf("the constructor's failure is reported as %q, want the variable name and no secret", err)
	}
}
