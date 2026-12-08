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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/usage"
)

// The control API reads /usage and /usage/records with the usage token and a traceparent, and the gateway's span of
// that read is the child of the control API's client span, so one trace holds both sides.
// Mutation that turns this red: drop traceUsage from requireUsageToken, or extract before the token check.
var _ = Describe("usage read tracing", func() {
	const (
		callerTrace = "0af7651916cd43dd8448eb211c80319c"
		callerSpan  = "b7ad6b7169203331"
	)
	var (
		s     *Server
		spans *tracetest.SpanRecorder
	)

	BeforeEach(func() {
		store, err := usage.Open(filepath.Join(GinkgoT().TempDir(), "usage.db"))
		Expect(err).NotTo(HaveOccurred())
		rec := usage.NewRecorder(store, 1, nil, nil)
		DeferCleanup(func() { rec.Close(); _ = store.Close() })
		spans = tracetest.NewSpanRecorder()
		s = &Server{usage: &UsageLedger{Store: store, Recorder: rec}}
		s.TracerProvider = sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
		tokenFile := filepath.Join(GinkgoT().TempDir(), "usage-token")
		Expect(os.WriteFile(tokenFile, []byte("usage-secret\n"), 0o600)).To(Succeed())
		Expect(s.RequireUsageBearerTokenFile(tokenFile)).To(Succeed())
	})

	read := func(path, token string) int {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Traceparent", "00-"+callerTrace+"-"+callerSpan+"-01")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		s.MetricsHandler().ServeHTTP(rr, req)
		return rr.Code
	}

	for _, path := range []string{"/usage", "/usage/records?after=0"} {
		It("makes the caller's span the parent of "+path, func() {
			Expect(read(path, "usage-secret")).To(Equal(http.StatusOK))
			ended := spans.Ended()
			Expect(ended).To(HaveLen(1))
			sp := ended[0]
			Expect(sp.Name()).To(Equal(spanUsage))
			Expect(sp.SpanKind()).To(Equal(trace.SpanKindServer))
			Expect(sp.Parent().TraceID().String()).To(Equal(callerTrace))
			Expect(sp.Parent().SpanID().String()).To(Equal(callerSpan))
			Expect(sp.Parent().IsRemote()).To(BeTrue())
		})
	}

	// Only a holder of the usage token may choose a parent, so a refused read records nothing at all.
	It("opens no span for a read the token refuses", func() {
		Expect(read("/usage", "wrong")).To(Equal(http.StatusUnauthorized))
		Expect(spans.Ended()).To(BeEmpty())
	})
})
