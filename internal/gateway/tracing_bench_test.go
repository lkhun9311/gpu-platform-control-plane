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
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/onsi/gomega"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

// discardExporter takes every batch and drops it, so "on" pays for creating, recording and batching spans but not for a network.
type discardExporter struct{}

func (discardExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error { return nil }
func (discardExporter) Shutdown(context.Context) error                             { return nil }

// BenchmarkGatewayTracingOverhead measures client-observed latency through a live gateway with tracing off and on.
//
// The condition it measures is narrow and the reported numbers mean only this: one process, a loopback upstream that answers a short stream at once, concurrent clients over loopback, the memory rate limiter, and an exporter that drops batches.
// It reports p50 and p99 of each request's client-side duration, because a mean would hide a tail that tracing might add.
// Run with -benchtime=Nx so both arms send the same number of requests.
func BenchmarkGatewayTracingOverhead(b *testing.B) {
	gomega.RegisterTestingT(b)
	arms := []struct {
		name string
		tp   func() (trace.TracerProvider, func())
	}{
		{"off", func() (trace.TracerProvider, func()) { return noop.NewTracerProvider(), func() {} }},
		{"on", func() (trace.TracerProvider, func()) {
			tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(discardExporter{}))
			return tp, func() { _ = tp.Shutdown(context.Background()) }
		}},
	}
	for _, arm := range arms {
		b.Run(arm.name, func(b *testing.B) {
			upstream := streamingUpstream()
			defer upstream.Close()
			// A limit no benchmark reaches, so every request is proxied rather than refused.
			s := newProxyServerWithBurst(upstream.URL, 1_000_000, 1_000_000)
			tp, stop := arm.tp()
			defer stop()
			s.TracerProvider = tp
			gw := httptest.NewServer(s.Handler())
			defer gw.Close()
			client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
			body := `{"model":"` + testModel + `"}`

			const workers = 8
			durations := make([]time.Duration, 0, b.N)
			var mu sync.Mutex
			next := make(chan struct{}, b.N)
			for range b.N {
				next <- struct{}{}
			}
			close(next)
			b.ResetTimer()
			var wg sync.WaitGroup
			for range workers {
				wg.Go(func() {
					for range next {
						req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(body))
						req.Header.Set("Authorization", "Bearer "+testKey)
						start := time.Now()
						resp, err := client.Do(req)
						if err != nil {
							b.Error(err)
							return
						}
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
						d := time.Since(start)
						if resp.StatusCode != http.StatusOK {
							b.Errorf("status %d", resp.StatusCode)
							return
						}
						mu.Lock()
						durations = append(durations, d)
						mu.Unlock()
					}
				})
			}
			wg.Wait()
			b.StopTimer()
			slices.Sort(durations)
			if len(durations) == 0 {
				return
			}
			q := func(p float64) float64 { return float64(durations[int(p*float64(len(durations)-1))].Microseconds()) }
			b.ReportMetric(q(0.50), "p50-us")
			b.ReportMetric(q(0.99), "p99-us")
		})
	}
}
