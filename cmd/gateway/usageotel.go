package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	grpcresolver "google.golang.org/grpc/resolver"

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
// The target is derived as the exporter's grpcEndpoint derives it (otlpmetricgrpc internal/oconf/envconfig.go, v1.47.0),
// and then checked the way grpc-go will resolve it (checkGRPCTarget).
//
// A refusal names the variable and the reason, never the value: an endpoint can carry user:password, and url.Parse's
// error quotes the whole input.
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
		return "", fmt.Errorf("--usage-otlp-metrics: %s does not parse as a URL, and the exporter would skip it and "+
			"send elsewhere", name)
	}
	var target string
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		target = u.Host
	case "":
		target = path.Join(u.Host, u.Path)
	default:
		target = u.String()
	}
	if reason := checkGRPCTarget(target); reason != "" {
		return "", fmt.Errorf("--usage-otlp-metrics: %s gives the exporter a gRPC target that %s", name, reason)
	}
	return target, nil
}

// checkGRPCTarget says why grpc-go could not reach target, or returns "" when it names a host to resolve.
//
// It follows grpc-go v1.85.0, which the exporter dials with grpc.NewClient.
// A target whose scheme has a registered resolver goes to that resolver with Target.Endpoint, the path or opaque part
// without its leading slash; any other target, a scheme-less host or a host:port that parses as scheme and opaque,
// is resolved as dns:///target, because NewClient's default scheme is dns (clientconn.go
// initParsedTargetAndResolverBuilder, dialoptions.go defaultDialOptions).
// So in dns://collector:4317 the collector is the DNS server and the endpoint is empty.
func checkGRPCTarget(target string) string {
	scheme, endpoint := "dns", target
	if u, err := url.Parse(target); err == nil && u.Scheme != "" && grpcresolver.Get(u.Scheme) != nil {
		scheme, endpoint = u.Scheme, strings.TrimPrefix(cmp.Or(u.Path, u.Opaque), "/")
	}
	if endpoint == "" {
		return "has no endpoint"
	}
	if scheme != "dns" && scheme != "passthrough" {
		return ""
	}
	// The DNS resolver's parseTarget (internal/resolver/dns/dns_resolver.go) takes an address, host:port, or a host
	// alone, to which it adds defaultPort 443.
	// Passthrough hands the same string to net.Dial, which reads it the same way apart from the default port.
	if _, err := netip.ParseAddr(endpoint); err == nil {
		return ""
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		host, port = endpoint, "443"
	}
	switch {
	case port == "":
		return "ends with a colon"
	case host == "":
		// Both grpc-go and net.Dial read an empty host as localhost, where a pod has no collector.
		return "names a port and no host"
	case !validHost(host):
		return "names no valid host"
	}
	return ""
}

// validHost reports whether h is an IP address or a DNS name, which is all a collector address can be.
func validHost(h string) bool {
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	for _, c := range h {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '.' && c != '_' {
			return false
		}
	}
	return true
}

// getenvOr is getenv, or the process environment when getenv is nil.
func getenvOr(getenv func(string) string) func(string) string {
	if getenv == nil {
		return os.Getenv
	}
	return getenv
}
