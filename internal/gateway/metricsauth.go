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

package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"net/http"
	"os"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// RequireMetricsBearerTokenFile makes /metrics demand the bearer token held in path.
//
// It refuses a missing or empty file rather than serving unauthenticated, because an operator who set the flag believes the endpoint is protected.
// A guard that silently turns itself off is worse than no guard: nobody goes looking for the gap.
// Trailing newlines are trimmed because `echo token > file` and a Secret written from a heredoc both leave one, and a token that silently never matches would lock Prometheus out instead.
// It must be called before MetricsHandler, which reads the token once when it builds the mux.
func (s *Server) RequireMetricsBearerTokenFile(path string) error {
	digest, err := tokenDigest(path, "/metrics")
	if err != nil {
		return err
	}
	s.metricsTokenDigest = digest
	return nil
}

// RequireUsageBearerTokenFile makes /usage demand the bearer token held in path, in place of the metrics token.
// It must be called before MetricsHandler, as RequireMetricsBearerTokenFile must.
func (s *Server) RequireUsageBearerTokenFile(path string) error {
	digest, err := tokenDigest(path, "/usage")
	if err != nil {
		return err
	}
	s.usageTokenDigest = digest
	return nil
}

// UsageAuthenticated reports whether /usage has a token to demand, from its own file or the metrics one.
func (s *Server) UsageAuthenticated() bool {
	return s.usageTokenDigest != nil || s.metricsTokenDigest != nil
}

// tokenDigest reads a bearer token file and returns the SHA-256 of the token in it.
func tokenDigest(path, endpoint string) ([]byte, error) {
	if path == "" {
		return nil, fmt.Errorf("%s bearer token file: empty path", endpoint)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s bearer token file: %w", endpoint, err)
	}
	token := strings.TrimRight(string(raw), "\r\n")
	if token == "" {
		return nil, fmt.Errorf("%s bearer token file %s is empty; refusing to serve %s unauthenticated", endpoint, path, endpoint)
	}
	digest := sha256.Sum256([]byte(token))
	return digest[:], nil
}

// usageHandler serves the usage report, and only to a caller holding a token.
//
// The report names every tenant and what each was served, so unlike /metrics it is never served open.
// With no token configured it refuses every request rather than falling back to an open endpoint: the process also
// refuses to start that way, and this keeps a Server built some other way from serving it open.
func (s *Server) usageHandler() http.Handler {
	return s.requireUsageToken(usage.Handler(s.usage.Store, s.usage.Prices, s.usage.Recorder.Lost))
}

// usageExportHandler serves the ledger's rows by cursor behind the same token as the report.
// The rows carry every tenant's requests, which is more than the report reveals, so they are never served open either.
func (s *Server) usageExportHandler() http.Handler {
	return s.requireUsageToken(countExportReads(usage.RecorderExportHandler(s.usage.Store, s.usage.Recorder)))
}

// countExportReads counts the reads of the usage export that were answered in full, so an alert can see that nobody
// collects the ledger.
// It sits behind the token, so a caller without one cannot keep the alert quiet.
func countExportReads(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &codeWriter{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(cw, r)
		if cw.code == http.StatusOK {
			usageExportReads.WithLabelValues().Inc()
		}
	})
}

func (s *Server) requireUsageToken(next http.Handler) http.Handler {
	digest := s.usageTokenDigest
	if digest == nil {
		digest = s.metricsTokenDigest
	}
	if digest == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "the usage report needs a bearer token and none is configured", http.StatusServiceUnavailable)
		})
	}
	return requireBearer(digest, s.traceUsage(next))
}

// traceUsage opens a server span for a usage read that already passed the usage token.
//
// The caller's traceparent is the span's parent, unlike on the inference port, because only a holder of the usage token reaches here.
// That caller is the control API, whose client span of the read then holds this one, so a reconciliation is one trace across both services.
// It sits behind the token check so that a request without the token never chooses a parent or writes a span.
func (s *Server) traceUsage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := tracing.Propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := s.tracer().Start(ctx, spanUsage, trace.WithSpanKind(trace.SpanKindServer),
			trace.WithAttributes(attribute.String("http.request.method", r.Method), attribute.String("url.path", r.URL.Path)))
		defer span.End()
		sw := &spanStatusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(ctx))
		code := sw.code
		if code == 0 {
			code = http.StatusOK
		}
		span.SetAttributes(attribute.Int("http.response.status_code", code))
		if code >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, "usage read failed")
		}
	})
}

// requireBearer wraps next so that only a request carrying the configured token reaches it.
//
// Both sides are hashed before the comparison because subtle.ConstantTimeCompare returns early on a length mismatch, which would leak the token's length.
// The 401 carries no body from next, so a refused scrape learns nothing about which series exist.
func requireBearer(digest []byte, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		sum := sha256.Sum256([]byte(got))
		if !ok || subtle.ConstantTimeCompare(sum[:], digest) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
