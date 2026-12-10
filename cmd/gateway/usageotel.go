package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// usageMetricCardinalityLimit bounds the data points each usage instrument keeps.
// Tenants come from the api-keys Secret and models from the InferenceDeployments, so neither is a caller's choice, but
// a fleet with many of both could still outgrow what a collector should hold.
// Past the limit the SDK adds into one data point marked otel.metric.overflow, so the totals stay whole and only the
// per-tenant split of the excess is lost.
// It is stated here rather than left to the SDK's default, which is the same number today and is not ours to keep.
const usageMetricCardinalityLimit = 2000

// usageMetricExporter builds the OTLP exporter; tests replace it to count how often an exporter is made.
// The exporter reads its endpoint, headers, TLS and timeout from the same OTEL_EXPORTER_OTLP_* variables the trace
// exporter reads.
// Cumulative temporality is fixed in code, after the environment, so OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE
// cannot turn it to delta, under which one lost export is usage lost for good.
var usageMetricExporter = func(ctx context.Context) (sdkmetric.Exporter, error) {
	return otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithTemporalitySelector(cumulative))
}

func cumulative(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

// startUsageMetrics builds the meter the usage hook reports to when --usage-otlp-metrics is set, and returns the exit
// step that flushes it.
// Off, it returns a nil meter and no step, and makes no exporter and no provider.
// A setting that cannot work is an error, as it is for the ledger, so an operator who asked for export does not get a
// process quietly exporting nothing.
func startUsageMetrics(ctx context.Context, enabled bool, getenv func(string) string) (*gateway.UsageMeter,
	[]exitStep, error) {
	if !enabled {
		return nil, nil, nil
	}
	if strings.EqualFold(strings.TrimSpace(getenv("OTEL_SDK_DISABLED")), "true") ||
		strings.EqualFold(strings.TrimSpace(getenv("OTEL_METRICS_EXPORTER")), "none") {
		return nil, nil, errors.New("--usage-otlp-metrics conflicts with OTEL_SDK_DISABLED=true or " +
			"OTEL_METRICS_EXPORTER=none")
	}
	if _, err := usageMetricsEndpoint(getenv); err != nil {
		return nil, nil, err
	}
	exp, err := usageMetricExporter(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("usage metrics exporter: %w", err)
	}
	// Every replica reports the same attribute sets, so each process needs its own instance id or a backend would read
	// several replicas' cumulative counts as one series that keeps jumping.
	// A fresh id per start also makes a restart a new series rather than a reset of the old one.
	instance := make([]byte, 16)
	if _, err := rand.Read(instance); err != nil {
		return nil, nil, errors.Join(err, exp.Shutdown(ctx))
	}
	// The attributes come first so the environment's, applied after them, win, as the service name does for traces.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", "gpuaas-gateway"),
			attribute.String("service.instance.id", hex.EncodeToString(instance))),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, nil, errors.Join(err, exp.Shutdown(ctx))
	}
	// The periodic reader takes its interval and timeout from OTEL_METRIC_EXPORT_INTERVAL and OTEL_METRIC_EXPORT_TIMEOUT.
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)),
		sdkmetric.WithResource(res), sdkmetric.WithCardinalityLimit(usageMetricCardinalityLimit))
	m, err := gateway.NewUsageMeter(mp)
	if err != nil {
		return nil, nil, errors.Join(err, mp.Shutdown(ctx))
	}
	return m, []exitStep{{name: "flush usage metrics", run: mp.Shutdown}}, nil
}

// usageMetricsEndpoint is the gRPC target the exporter will send to, chosen and read the way the exporter reads it.
//
// The exporter trims each variable and treats an empty one as unset, prefers the metrics variable over the generic
// one, and logs and skips a value url.Parse rejects.
// Skipping is the danger: a malformed metrics endpoint quietly sends usage to the generic, trace, endpoint, and with
// neither usable it sends to localhost:4317, where a pod has no collector.
// So the variable the exporter would choose is the one checked, and a value it would skip refuses the start instead
// of letting the exporter fall through to another destination.
// The target is derived as the exporter's grpcEndpoint derives it (otlpmetricgrpc internal/oconf/envconfig.go, v1.47.0).
func usageMetricsEndpoint(getenv func(string) string) (string, error) {
	name := "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		name = "OTEL_EXPORTER_OTLP_ENDPOINT"
		v = strings.TrimSpace(getenv(name))
	}
	if v == "" {
		return "", errors.New("--usage-otlp-metrics needs OTEL_EXPORTER_OTLP_METRICS_ENDPOINT or " +
			"OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	u, err := url.Parse(v)
	if err != nil {
		return "", fmt.Errorf("--usage-otlp-metrics: %s does not parse, and the exporter would skip it and send "+
			"elsewhere: %w", name, err)
	}
	var target string
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		target = u.Host
	case "":
		// Without a scheme only the //host:port form names a host.
		// A bare word parses as a path, which the exporter would dial with no port, so it is refused here.
		if u.Host != "" {
			target = path.Join(u.Host, u.Path)
		}
	default:
		// A host:port with a name for a host parses as scheme and opaque, and the exporter passes it on whole.
		if u.Opaque != "" || u.Host != "" || strings.Trim(u.Path, "/") != "" {
			target = u.String()
		}
	}
	if target == "" {
		return "", fmt.Errorf("--usage-otlp-metrics: %s=%q names no host to send to", name, v)
	}
	return target, nil
}

// getenvOr is getenv, or the process environment when getenv is nil.
func getenvOr(getenv func(string) string) func(string) string {
	if getenv == nil {
		return os.Getenv
	}
	return getenv
}
