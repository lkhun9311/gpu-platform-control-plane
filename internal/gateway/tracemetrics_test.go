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
	"errors"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
)

func TestTraceSpansSeriesCarryEachStage(t *testing.T) {
	c := traceSpansCollector{counts: func() (tracing.SpanCounts, bool) {
		return tracing.SpanCounts{Ended: 90, Exported: 70, ExportError: 9}, true
	}}
	want := `
# HELP gpuaas_gateway_trace_spans_total Sampled trace spans this process ended, or carried in export calls that returned without or with an error, by stage. Once nothing is queued or in flight, ended minus exported minus export_error is the count the queue dropped.
# TYPE gpuaas_gateway_trace_spans_total counter
gpuaas_gateway_trace_spans_total{stage="ended"} 90
gpuaas_gateway_trace_spans_total{stage="export_error"} 9
gpuaas_gateway_trace_spans_total{stage="exported"} 70
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Fatal(err)
	}
}

// With export off the series is absent, so a dashboard reads "not exporting" and never "nothing lost".
func TestTraceSpansSeriesAbsentWithExportOff(t *testing.T) {
	c := traceSpansCollector{counts: func() (tracing.SpanCounts, bool) { return tracing.SpanCounts{}, false }}
	if n := testutil.CollectAndCount(c); n != 0 {
		t.Fatalf("%d series with export off", n)
	}
}

// The process registry must hold the collector, or the gateway's /metrics never shows it.
func TestTraceSpansCollectorIsRegistered(t *testing.T) {
	err := metrics.Registry.Register(traceSpansCollector{counts: tracing.Counts})
	if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
		t.Fatalf("registering a second copy returned %v, want AlreadyRegisteredError", err)
	}
}
