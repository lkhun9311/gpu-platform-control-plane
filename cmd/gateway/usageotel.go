package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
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

// usageMetricExporter builds the OTLP exporter for ep; tests replace it to count how often an exporter is made.
//
// The endpoint is passed as an option, and options apply after the environment, so the exporter dials the host and
// port usageMetricsEndpoint checked and never re-reads the endpoint variables itself.
// Headers, certificates, compression and timeout still come from the OTEL_EXPORTER_OTLP_* variables.
// Cumulative temporality is fixed the same way, so OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE cannot turn it to
// delta, under which one lost export is usage lost for good.
var usageMetricExporter = func(ctx context.Context, ep usageEndpoint) (sdkmetric.Exporter, error) {
	opts := []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpoint(ep.hostPort),
		otlpmetricgrpc.WithTemporalitySelector(cumulative)}
	if ep.insecure {
		opts = append(opts, otlpmetricgrpc.WithInsecure())
	}
	return otlpmetricgrpc.New(ctx, opts...)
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
	ep, err := usageMetricsEndpoint(getenv)
	if err != nil {
		return nil, nil, err
	}
	exp, err := usageMetricExporter(ctx, ep)
	if err != nil {
		// The constructor's error is not wrapped, because it may quote the endpoint or other variables, which can carry
		// credentials.
		return nil, nil, fmt.Errorf("--usage-otlp-metrics: the OTLP exporter for %s could not be built", ep.variable)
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

// usageEndpoint is the collector address usage metrics are sent to, as usageMetricsEndpoint accepted it.
type usageEndpoint struct {
	// variable is the environment variable it came from, which is all a refusal may name.
	variable string
	// hostPort is passed to the exporter as its endpoint.
	hostPort string
	// insecure is set for http://, which asks for a connection without TLS.
	insecure bool
}

// usageMetricsEndpoint reads the collector address from the variable the exporter would choose, and accepts it in one
// form only: http://HOST:PORT, https://HOST:PORT or HOST:PORT.
// HOST is a DNS name or an IP address, an IPv6 one in brackets, and PORT is 1 to 65535.
//
// The exporter accepts much more, and each extra form is a way to export somewhere other than the operator meant.
// A value it cannot parse is skipped for the generic, trace, endpoint or for localhost:4317; a host alone gets port 443
// from the resolver; an empty host means localhost; dns://server:port names the DNS server and no endpoint.
// Usage export is a new opt-in, so it takes the one form whose destination can be read off the value, and refuses the
// rest before the gateway listens.
//
// The variables are trimmed and a blank one is unset, and the metrics one wins, as in the exporter.
// A refusal names the variable and the reason, never the value, which can carry credentials.
func usageMetricsEndpoint(getenv func(string) string) (usageEndpoint, error) {
	name := "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	v := strings.TrimSpace(getenv(name))
	if v == "" {
		name = "OTEL_EXPORTER_OTLP_ENDPOINT"
		v = strings.TrimSpace(getenv(name))
	}
	if v == "" {
		return usageEndpoint{}, errors.New("--usage-otlp-metrics needs OTEL_EXPORTER_OTLP_METRICS_ENDPOINT or " +
			"OTEL_EXPORTER_OTLP_ENDPOINT")
	}
	refuse := func(reason string) (usageEndpoint, error) {
		return usageEndpoint{}, fmt.Errorf("--usage-otlp-metrics: %s %s; the accepted form is http://HOST:PORT, "+
			"https://HOST:PORT or HOST:PORT", name, reason)
	}
	ep := usageEndpoint{variable: name}
	rest := v
	if scheme, after, ok := strings.Cut(v, "://"); ok {
		switch strings.ToLower(scheme) {
		case "http":
			ep.insecure = true
		case "https":
			// The exporter lets an insecure variable override an https endpoint, which would send in plain text.
			if isTrue(getenv("OTEL_EXPORTER_OTLP_INSECURE")) || isTrue(getenv("OTEL_EXPORTER_OTLP_METRICS_INSECURE")) {
				return refuse("is https while OTEL_EXPORTER_OTLP_INSECURE or OTEL_EXPORTER_OTLP_METRICS_INSECURE is true")
			}
		default:
			return refuse("has a scheme other than http or https")
		}
		rest = after
	}
	host, port, err := net.SplitHostPort(rest)
	if err != nil {
		return refuse("is not HOST:PORT")
	}
	if !validPort(port) {
		return refuse("has a port that is not 1 to 65535")
	}
	if !validHost(host, strings.HasPrefix(rest, "[")) {
		return refuse("has a host that is neither a DNS name nor an IP address")
	}
	ep.hostPort = net.JoinHostPort(host, port)
	return ep, nil
}

func isTrue(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "true") }

// validPort reports whether p is a decimal port from 1 to 65535, with no sign and no leading zero.
func validPort(p string) bool {
	if p == "" || len(p) > 5 || p[0] == '0' {
		return false
	}
	n := 0
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n <= 65535
}

// validHost reports whether h is an IP address or a DNS name of valid labels.
// An IPv6 address must have been bracketed, because unbracketed it cannot be told from its port; a zone is refused,
// because a collector is not reached through a link-local interface name.
// A name's last label may not be all digits, so a mistyped IPv4 address is not read as a name.
func validHost(h string, bracketed bool) bool {
	if a, err := netip.ParseAddr(h); err == nil {
		return a.Zone() == "" && a.Is6() == bracketed
	}
	if bracketed || h == "" || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for _, c := range l {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

// getenvOr is getenv, or the process environment when getenv is nil.
func getenvOr(getenv func(string) string) func(string) string {
	if getenv == nil {
		return os.Getenv
	}
	return getenv
}
