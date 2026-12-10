package main

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

// usageMetricCardinalityLimit bounds the data points each usage instrument keeps.
// Tenants come from the api-keys Secret and models from the InferenceDeployments, so neither is a caller's choice, but
// a fleet with many of both could still outgrow what a collector should hold.
// Past the limit the SDK adds into one data point marked otel.metric.overflow, so the totals stay whole and only the
// per-tenant split of the excess is lost.
// It is stated here rather than left to the SDK's default, which is the same number today and is not ours to keep.
const usageMetricCardinalityLimit = 2000

// usageExportTimeout bounds one export, stated so OTEL_EXPORTER_OTLP_TIMEOUT does not set it.
const usageExportTimeout = 10 * time.Second

// usageMetricExporter builds the OTLP exporter over conn; tests replace it to see the conn and count exporters made.
//
// The exporter is handed a connection the gateway built, so none of the OTEL_EXPORTER_OTLP_* variables decides where
// or how it sends.
// With WithGRPCConn the exporter dials nothing itself: its newClient makes a connection from the endpoint, TLS and
// certificate settings only when cfg.GRPCConn is nil, and every one of those settings reaches the wire only through
// the dial options of that connection (otlpmetricgrpc v1.47.0 client.go newClient, internal/oconf/options.go
// NewGRPCConfig).
// Headers and the export timeout do not go through the connection, so they are set here as options, which apply after
// the environment: no headers, and usageExportTimeout.
// Cumulative temporality is fixed the same way, so OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE cannot turn it to
// delta, under which one lost export is usage lost for good.
var usageMetricExporter = func(ctx context.Context, conn *grpc.ClientConn) (sdkmetric.Exporter, error) {
	return otlpmetricgrpc.New(ctx, otlpmetricgrpc.WithGRPCConn(conn), otlpmetricgrpc.WithHeaders(map[string]string{}),
		otlpmetricgrpc.WithTimeout(usageExportTimeout), otlpmetricgrpc.WithTemporalitySelector(cumulative))
}

func cumulative(sdkmetric.InstrumentKind) metricdata.Temporality {
	return metricdata.CumulativeTemporality
}

// startUsageMetrics builds the meter the usage hook reports to when --usage-otlp-endpoint is set, and returns the exit
// step that flushes it and closes its connection.
// With no endpoint it returns a nil meter and no step, and makes no connection, exporter or provider.
// A setting that cannot work is an error, as it is for the ledger, so an operator who asked for export does not get a
// process quietly exporting nothing.
func startUsageMetrics(ctx context.Context, endpoint, caFile string) (*gateway.UsageMeter, []exitStep, error) {
	if endpoint == "" {
		if caFile != "" {
			return nil, nil, errors.New("--usage-otlp-ca-file needs --usage-otlp-endpoint")
		}
		return nil, nil, nil
	}
	// The exporter still reads OTEL_EXPORTER_OTLP_METRICS_ENDPOINT before WithGRPCConn takes over, and on a parse error
	// the SDK prints the raw value to stderr, credentials included.
	// The gateway exports no other metrics, so that variable has no use here, and refusing it keeps its value out of the
	// log; the generic OTEL_EXPORTER_OTLP_ENDPOINT is left alone, since the trace exporter already reads and logs it.
	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")) != "" {
		return nil, nil, errors.New("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT is set, but usage metrics go only to " +
			"--usage-otlp-endpoint; unset it")
	}
	ep, err := parseUsageEndpoint(endpoint)
	if err != nil {
		return nil, nil, err
	}
	conn, err := dialUsageCollector(ep, caFile)
	if err != nil {
		return nil, nil, err
	}
	exp, err := usageMetricExporter(ctx, conn)
	if err != nil {
		// The constructor's error is not wrapped, because it may quote what it was given.
		return nil, nil, errors.Join(errors.New("--usage-otlp-endpoint: the OTLP exporter could not be built"),
			conn.Close())
	}
	// Every replica reports the same attribute sets, so each process needs its own instance id or a backend would read
	// several replicas' cumulative counts as one series that keeps jumping.
	// A fresh id per start also makes a restart a new series rather than a reset of the old one.
	instance := make([]byte, 16)
	if _, err := rand.Read(instance); err != nil {
		return nil, nil, errors.Join(err, exp.Shutdown(ctx), conn.Close())
	}
	// The attributes come first so the environment's, applied after them, win, as the service name does for traces.
	// The resource only labels the series, so it is the one part of this path the OTEL_* environment still reaches.
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", "gpuaas-gateway"),
			attribute.String("service.instance.id", hex.EncodeToString(instance))),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, nil, errors.Join(err, exp.Shutdown(ctx), conn.Close())
	}
	// The periodic reader takes its interval and timeout from OTEL_METRIC_EXPORT_INTERVAL and OTEL_METRIC_EXPORT_TIMEOUT.
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp)),
		sdkmetric.WithResource(res), sdkmetric.WithCardinalityLimit(usageMetricCardinalityLimit))
	m, err := gateway.NewUsageMeter(mp)
	if err != nil {
		return nil, nil, errors.Join(err, mp.Shutdown(ctx), conn.Close())
	}
	// The exporter does not close a connection it was given, and the flush needs it, so it is closed after.
	flush := func(ctx context.Context) error { return errors.Join(mp.Shutdown(ctx), conn.Close()) }
	return m, []exitStep{{name: "flush usage metrics", run: flush}}, nil
}

// usageEndpoint is the collector address usage metrics are sent to, as parseUsageEndpoint accepted it.
type usageEndpoint struct {
	// hostPort is dialled as dns:///hostPort.
	hostPort string
	// tls is set for https:// and clear for http://, so TLS is always what the value says and never inferred.
	tls bool
}

// parseUsageEndpoint accepts the collector address in one form only: http://HOST:PORT or https://HOST:PORT.
// HOST is a DNS name or an IP address, an IPv6 one in brackets, and PORT is 1 to 65535.
//
// The OTLP exporter and grpc-go accept many more forms, and several export somewhere other than the value seems to
// say: a host alone gets port 443, an empty host means localhost, dns://server:port names the DNS server, and a
// scheme-less value takes its TLS from whatever else the environment holds.
// Usage export is a new opt-in, so it takes the one form whose destination and TLS can be read off the value.
// A refusal names the flag and the reason, never the value, which can carry credentials.
func parseUsageEndpoint(v string) (usageEndpoint, error) {
	refuse := func(reason string) (usageEndpoint, error) {
		return usageEndpoint{}, fmt.Errorf("--usage-otlp-endpoint %s; the accepted form is http://HOST:PORT or "+
			"https://HOST:PORT", reason)
	}
	scheme, rest, ok := strings.Cut(strings.TrimSpace(v), "://")
	if !ok {
		return refuse("has no http:// or https:// scheme")
	}
	var ep usageEndpoint
	switch strings.ToLower(scheme) {
	case "http":
	case "https":
		ep.tls = true
	default:
		return refuse("has a scheme other than http or https")
	}
	host, port, err := net.SplitHostPort(rest)
	if err != nil {
		return refuse("is not HOST:PORT after the scheme")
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

// usageTransport is the transport credentials for ep: plain text for http, and TLS for https, verified against the
// system roots or, when caFile is set, against the certificates it holds alone.
func usageTransport(ep usageEndpoint, caFile string) (credentials.TransportCredentials, error) {
	if !ep.tls {
		if caFile != "" {
			return nil, errors.New("--usage-otlp-ca-file is for an https:// endpoint, and --usage-otlp-endpoint is http://")
		}
		return insecure.NewCredentials(), nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, errors.New("--usage-otlp-ca-file could not be read")
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("--usage-otlp-ca-file holds no PEM certificate")
		}
	}
	return credentials.NewTLS(cfg), nil
}

// dialUsageCollector makes the connection the exporter sends through.
// The target is dns:///HOST:PORT, so a host named like a resolver, unix or passthrough, is still looked up as a host.
// The proxy is off, because grpc-go would otherwise take one from HTTPS_PROXY, and the environment does not choose
// where usage goes.
// NewClient connects lazily, so this makes no connection yet and fails only for options it cannot use.
func dialUsageCollector(ep usageEndpoint, caFile string) (*grpc.ClientConn, error) {
	creds, err := usageTransport(ep, caFile)
	if err != nil {
		return nil, err
	}
	conn, err := grpc.NewClient("dns:///"+ep.hostPort, grpc.WithTransportCredentials(creds), grpc.WithNoProxy())
	if err != nil {
		return nil, errors.New("--usage-otlp-endpoint: the gRPC connection could not be set up")
	}
	return conn, nil
}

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
