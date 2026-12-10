package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// testCA is a self-signed certificate for 127.0.0.1, used both as the collector's certificate and as the CA file.
type testCA struct {
	pem  []byte
	cert tls.Certificate
}

var (
	testCAOnce sync.Once
	testCAVal  testCA
	testCAErr  error
)

func makeTestCA() (testCA, error) {
	testCAOnce.Do(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			testCAErr = err
			return
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "usage-otlp-test"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			testCAErr = err
			return
		}
		testCAVal = testCA{
			pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		}
	})
	return testCAVal, testCAErr
}

// writeTestCA writes the test CA certificate into dir and returns its path.
func writeTestCA(t *testing.T, dir string) string {
	t.Helper()
	ca, err := makeTestCA()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(p, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeCollector is an OTLP metrics service that keeps what it receives.
type fakeCollector struct {
	colmetricpb.UnimplementedMetricsServiceServer
	mu       sync.Mutex
	requests []*colmetricpb.ExportMetricsServiceRequest
	headers  []metadata.MD
}

func (c *fakeCollector) Export(ctx context.Context, req *colmetricpb.ExportMetricsServiceRequest) (
	*colmetricpb.ExportMetricsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	c.headers = append(c.headers, md)
	return &colmetricpb.ExportMetricsServiceResponse{}, nil
}

// inputTokens is the input token sum of the last request, which a cumulative exporter makes the whole count.
func (c *fakeCollector) inputTokens() (int64, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.requests) == 0 {
		return 0, 0
	}
	var total int64
	for _, rm := range c.requests[len(c.requests)-1].GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() != gateway.UsageInputTokensMetric {
					continue
				}
				for _, dp := range m.GetSum().GetDataPoints() {
					total += dp.GetAsInt()
				}
			}
		}
	}
	return total, len(c.requests)
}

// startCollector serves a fake collector on a localhost port, over TLS when tlsCert is set.
func startCollector(t *testing.T, tlsCert *tls.Certificate) (*fakeCollector, string) {
	t.Helper()
	// The gateway refuses this variable beside --usage-otlp-endpoint, so one inherited from the shell must not decide the test.
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var opts []grpc.ServerOption
	if tlsCert != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{*tlsCert},
			MinVersion: tls.VersionTLS12})))
	}
	srv := grpc.NewServer(opts...)
	c := &fakeCollector{}
	colmetricpb.RegisterMetricsServiceServer(srv, c)
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return c, ln.Addr().String()
}

// exportOnce sends one record through the real exporter to endpoint and flushes it.
func exportOnce(t *testing.T, endpoint, caFile string) error {
	t.Helper()
	meter, steps, err := startUsageMetrics(context.Background(), endpoint, caFile)
	if err != nil {
		t.Fatal(err)
	}
	gateway.ObserveUsageWritten(meter)(usage.Record{Tenant: "acme", Model: "llama", Outcome: usage.OutcomeCompleted,
		Accuracy: usage.AccuracyEngineFinal, InputTokens: 12, OutputTokens: 5})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var flushErr error
	for _, st := range steps {
		if err := st.run(ctx); err != nil {
			flushErr = err
		}
	}
	return flushErr
}

// The real exporter reaches a plain-text collector at the flag's address, with no headers, while every
// OTEL_EXPORTER_OTLP_* variable points somewhere else, asks for TLS or adds a header.
// Mutations that turn this red: build the exporter without WithGRPCConn, or without WithHeaders.
func TestUsageOTLPRoundTripPlainText(t *testing.T) {
	c, addr := startCollector(t, nil)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "https://127.0.0.1:1")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", filepath.Join(t.TempDir(), "absent.pem"))
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=Bearer%20from-env")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "x-tenant=from-env")
	if err := exportOnce(t, "http://"+addr, ""); err != nil {
		t.Fatalf("flush: %v", err)
	}
	got, n := c.inputTokens()
	if n == 0 || got != 12 {
		t.Fatalf("collector received %d requests with %d input tokens, want 12", n, got)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, md := range c.headers {
		if len(md.Get("authorization")) > 0 || len(md.Get("x-tenant")) > 0 {
			t.Fatalf("the export carried headers from the environment: %v", md)
		}
	}
}

// The real exporter reaches a TLS collector verified against the CA file, and without the CA file the same collector
// is refused, so the roots in use are the flag's.
// Mutations that turn this red: give https insecure credentials, or ignore the CA file.
func TestUsageOTLPRoundTripTLS(t *testing.T) {
	ca, err := makeTestCA()
	if err != nil {
		t.Fatal(err)
	}
	c, addr := startCollector(t, &ca.cert)
	caFile := writeTestCA(t, t.TempDir())
	if err := exportOnce(t, "https://"+addr, caFile); err != nil {
		t.Fatalf("flush over TLS: %v", err)
	}
	if got, n := c.inputTokens(); n == 0 || got != 12 {
		t.Fatalf("collector received %d requests with %d input tokens, want 12", n, got)
	}
	// Against the system roots the self-signed collector is refused, which shows the CA file was what verified it.
	if err := exportOnce(t, "https://"+addr, ""); err == nil {
		t.Fatal("a self-signed collector was accepted without the CA file")
	}
}
