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
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// captureExporter keeps what it is asked to export, in place of an OTLP connection.
type captureExporter struct {
	mu  sync.Mutex
	got []metricdata.ResourceMetrics
	// conns are the connections the gateway handed the exporter.
	conns []*grpc.ClientConn
	// targets are their targets.
	targets []string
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
	// The gateway refuses this variable beside --usage-otlp-endpoint, so one inherited from the shell must not decide the test.
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	exp, made := &captureExporter{}, new(int)
	prev := usageMetricExporter
	usageMetricExporter = func(_ context.Context, conn *grpc.ClientConn) (sdkmetric.Exporter, error) {
		*made++
		exp.conns, exp.targets = append(exp.conns, conn), append(exp.targets, conn.Target())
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

// Usage export is off unless --usage-otlp-endpoint is set: no exporter is made and exit has nothing to flush, even
// with OTLP endpoints in the environment for traces.
// Mutation that turns this red: take the endpoint from OTEL_EXPORTER_OTLP_ENDPOINT when the flag is empty.
func TestUsageOTLPMetricsOffMakesNoExporter(t *testing.T) {
	_, made := fakeUsageExporter(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector:4317")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "http://collector:4317")
	steps, err := startUsageLedger(context.Background(), &gateway.Server{}, usageFlags{
		ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer runExitSteps(context.Background(), steps...)
	if *made != 0 {
		t.Fatalf("%d exporters made with no --usage-otlp-endpoint", *made)
	}
	if slices.Contains(stepNames(steps), "flush usage metrics") {
		t.Fatalf("exit flushes usage metrics that were never turned on: %v", stepNames(steps))
	}
}

// Settings under which export cannot work are refused before the gateway listens, and none of them makes an exporter.
// Mutations that turn this red: drop the endpoint from the no-ledger check, accept a CA file for http, or accept a CA
// file that holds no certificate.
func TestUsageOTLPMetricsRefusesSettingsThatCannotWork(t *testing.T) {
	_, made := fakeUsageExporter(t)
	token := usageToken(t)
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "not.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca := writeTestCA(t, dir)
	ledger := func(name string) string { return filepath.Join(dir, name+".db") }
	for name, f := range map[string]usageFlags{
		"no ledger":           {otlpEndpoint: "http://collector:4317"},
		"ca without ledger":   {otlpCAFile: ca},
		"ca without endpoint": {ledgerPath: ledger("a"), tokenFile: token, otlpCAFile: ca},
		"no scheme":           {ledgerPath: ledger("b"), tokenFile: token, otlpEndpoint: "collector:4317"},
		"ca with http": {ledgerPath: ledger("c"), tokenFile: token, otlpEndpoint: "http://collector:4317",
			otlpCAFile: ca},
		"unreadable ca": {ledgerPath: ledger("d"), tokenFile: token, otlpEndpoint: "https://collector:4317",
			otlpCAFile: filepath.Join(dir, "absent.pem")},
		"ca not pem": {ledgerPath: ledger("e"), tokenFile: token, otlpEndpoint: "https://collector:4317",
			otlpCAFile: notPEM},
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

// With an endpoint, one exporter is made, the ledger's inserts reach it, and its flush runs after the ledger closes so
// the rows the close writes are in the last export.
// Each process is its own series through service.instance.id, so replicas' cumulative counts are never merged.
// Mutations that turn this red: put the metrics flush ahead of the ledger close, hand the recorder a nil meter, or
// drop the instance id.
func TestUsageOTLPMetricsExportsWhatTheLedgerWrote(t *testing.T) {
	// The resource reads the process environment, and an id set there would replace ours.
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	exp, made := fakeUsageExporter(t)
	s := &gateway.Server{}
	steps, err := startUsageLedger(context.Background(), s, usageFlags{
		ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t),
		otlpEndpoint: "http://collector:4317"})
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
	meter, steps, err := startUsageMetrics(context.Background(), "http://collector:4317", "")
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
	conn, err := dialUsageCollector(usageEndpoint{hostPort: "127.0.0.1:1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	exp, err := usageMetricExporter(context.Background(), conn)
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

// Usage export takes its collector in one form, http://HOST:PORT or https://HOST:PORT, and refuses every other form
// the exporter or grpc-go would accept.
// Mutations that turn this red: accept a value with no scheme, skip the port range check, accept another scheme, or
// skip the label check on a name.
func TestUsageOTLPEndpointTakesOneForm(t *testing.T) {
	for _, c := range []struct {
		value string
		want  usageEndpoint
	}{
		{"http://collector:4317", usageEndpoint{hostPort: "collector:4317"}},
		{"https://collector.example.com:4317", usageEndpoint{hostPort: "collector.example.com:4317", tls: true}},
		{"HTTPS://collector:4317", usageEndpoint{hostPort: "collector:4317", tls: true}},
		{"  http://collector:4317\n", usageEndpoint{hostPort: "collector:4317"}},
		{"http://10.0.0.1:4317", usageEndpoint{hostPort: "10.0.0.1:4317"}},
		{"https://[2001:db8::1]:4317", usageEndpoint{hostPort: "[2001:db8::1]:4317", tls: true}},
		{"http://collector:65535", usageEndpoint{hostPort: "collector:65535"}},
		// A host named like a grpc-go resolver is still a host, because it is dialled as dns:///HOST:PORT.
		{"http://unix:4317", usageEndpoint{hostPort: "unix:4317"}},
		{"http://passthrough:4317", usageEndpoint{hostPort: "passthrough:4317"}},

		{value: ""},
		{value: "collector:4317"},
		{value: "10.0.0.1:4317"},
		{value: "https://[2001:db8::1]"},
		{value: "collector.example.com"},
		{value: "https://collector.example.com"},
		{value: "http://collector:65536"},
		{value: "http://collector:0"},
		{value: "http://collector:+4317"},
		{value: "http://collector:04317"},
		{value: "http://collector:otlp"},
		{value: "http://collector:"},
		{value: "http://:4317"},
		{value: "otlp:///"},
		{value: "passthrough:///collector:4317"},
		{value: "dns:///collector:4317"},
		{value: "dns://collector:4317"},
		{value: "unix:///var/run/otel.sock"},
		{value: "//collector:4317"},
		{value: "http://collector:4317/v1/metrics"},
		{value: "https://user:pw@collector:4317"},
		{value: "http://[fe80::1%25eth0]:4317"},
		{value: "http://[10.0.0.1]:4317"},
		{value: "http://-collector:4317"},
		{value: "http://collector-.example.com:4317"},
		{value: "http://collector..example.com:4317"},
		{value: "http://collector.example.com.:4317"},
		{value: "http://otel_collector:4317"},
		{value: "http://" + strings.Repeat("a", 64) + ".example.com:4317"},
		{value: "http://10.0.0.999:4317"},
	} {
		got, err := parseUsageEndpoint(c.value)
		switch {
		case c.want.hostPort == "" && err == nil:
			t.Errorf("%q: accepted as %+v", c.value, got)
		case c.want.hostPort != "" && err != nil:
			t.Errorf("%q: refused: %v", c.value, err)
		case got != c.want:
			t.Errorf("%q: %+v, want %+v", c.value, got, c.want)
		}
	}
}

// The connection's target and credentials come from the flags alone, whatever the OTEL_EXPORTER_OTLP_* environment
// says, and a host named unix is dialled as a DNS name.
// Mutations that turn this red: dial HOST:PORT without the dns:/// prefix, give https plain text, or leave the
// connection open at exit.
func TestUsageOTLPConnectionIgnoresTheOTLPEnvironment(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://elsewhere:4317")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", filepath.Join(t.TempDir(), "absent.pem"))
	exp, _ := fakeUsageExporter(t)
	for _, endpoint := range []string{"http://unix:4317", "https://collector:4317"} {
		_, steps, err := startUsageMetrics(context.Background(), endpoint, "")
		if err != nil {
			t.Fatalf("%s: %v", endpoint, err)
		}
		runExitSteps(context.Background(), steps...)
	}
	if want := []string{"dns:///unix:4317", "dns:///collector:4317"}; !slices.Equal(exp.targets, want) {
		t.Fatalf("connections dialled %v, want %v", exp.targets, want)
	}
	// The exporter does not close a connection it was handed, so the exit step must.
	for _, conn := range exp.conns {
		if st := conn.GetState(); st != connectivity.Shutdown {
			t.Errorf("connection to %s is %v after exit, want shut down", conn.Target(), st)
		}
	}
	for _, c := range []struct {
		value, protocol string
	}{{"http://collector:4317", "insecure"}, {"https://collector:4317", "tls"}} {
		ep, err := parseUsageEndpoint(c.value)
		if err != nil {
			t.Fatal(err)
		}
		creds, err := usageTransport(ep, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := creds.Info().SecurityProtocol; got != c.protocol {
			t.Errorf("%s: transport %q, want %q", c.value, got, c.protocol)
		}
	}
}

// A startup that fails after the ledger started still runs the ledger's exit steps, so rows already written are in a
// final export.
// A spooled recorder writes the previous process's records as soon as it starts, and a row written then and never
// exported would be missing from OTLP for good, since the next start finds it present and counts nothing.
// Mutation that turns this red: return the error from startListening without running the exit steps.
func TestUsageExitStepsRunWhenStartupFailsAfterTheLedger(t *testing.T) {
	exp, _ := fakeUsageExporter(t)
	s := &gateway.Server{}
	steps, err := startUsageLedger(context.Background(), s, usageFlags{
		ledgerPath: filepath.Join(t.TempDir(), "usage.db"), tokenFile: usageToken(t),
		otlpEndpoint: "http://collector:4317"})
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

// A refusal names the flag and the reason, never the value, because an endpoint can carry credentials.
// The exporter constructor's own error is not passed on either, since it may quote what it was given.
// Mutations that turn this red: quote the value in a refusal, or wrap the constructor's error.
func TestUsageOTLPEndpointRefusalHidesTheValue(t *testing.T) {
	const secret = "s3cr3t-pw"
	for _, v := range []string{
		"https://user:" + secret + "@",
		"https://user:" + secret + "@:4317",
		"https://user:" + secret + "@[::1",
		"https://user:" + secret + "@collector:4317",
		"otlp://user:" + secret + "@collector:4317",
		"user:" + secret,
	} {
		_, err := parseUsageEndpoint(v)
		if err == nil {
			t.Errorf("a value carrying credentials was accepted")
			continue
		}
		if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "--usage-otlp-endpoint") {
			t.Errorf("the refusal is %q, want the flag name and no secret", err)
		}
	}

	prev := usageMetricExporter
	usageMetricExporter = func(context.Context, *grpc.ClientConn) (sdkmetric.Exporter, error) {
		return nil, errors.New("exporter refused header Authorization=Bearer " + secret)
	}
	t.Cleanup(func() { usageMetricExporter = prev })
	_, _, err := startUsageMetrics(context.Background(), "https://collector:4317", "")
	if err == nil {
		t.Fatal("a failed exporter constructor was not reported")
	}
	if strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "--usage-otlp-endpoint") {
		t.Fatalf("the constructor's failure is reported as %q, want the flag name and no secret", err)
	}
}

// OTEL_EXPORTER_OTLP_METRICS_ENDPOINT has no use beside --usage-otlp-endpoint, and the SDK would print a malformed value
// of it to stderr while building the exporter, so it is refused before any exporter is made, without echoing it.
// Mutation that turns this red: drop the refusal, and the exporter is built with the variable set.
func TestUsageOTLPRefusesTheMetricsEndpointVariable(t *testing.T) {
	const secret = "s3cr3t-pw"
	_, made := fakeUsageExporter(t)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "https://user:"+secret+"@[::1")
	_, _, err := startUsageMetrics(context.Background(), "http://collector:4317", "")
	if err == nil || !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT") || strings.Contains(err.Error(), secret) {
		t.Fatalf("startUsageMetrics = %v, want a refusal naming the variable and not its value", err)
	}
	if *made != 0 {
		t.Fatalf("%d exporters made while the variable was set", *made)
	}
}
