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
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"
)

// traceSpansDesc is the gateway's own account of its trace export.
//
// A collector outage used to show only as traces missing from the backend, which nobody looks for until they need one.
// With these, ended − exported − export_error is what the batch processor dropped once nothing is queued or in flight,
// and export_error is spans whose export call gave up, both readable from the gateway alone.
var traceSpansDesc = prometheus.NewDesc(metricPrefix+"trace_spans_total",
	"Sampled trace spans this process ended, or carried in export calls that returned without or with an error, by stage. "+
		"Once nothing is queued or in flight, ended minus exported minus export_error is the count the queue dropped.",
	[]string{"stage"}, nil)

// traceSpansCollector reads the counts at scrape time.
// With export off it emits nothing, because a zero would say no span was lost when none was ever sent.
type traceSpansCollector struct {
	counts func() (tracing.SpanCounts, bool)
}

func (traceSpansCollector) Describe(ch chan<- *prometheus.Desc) { ch <- traceSpansDesc }

func (c traceSpansCollector) Collect(ch chan<- prometheus.Metric) {
	n, ok := c.counts()
	if !ok {
		return
	}
	for _, s := range []struct {
		stage string
		v     uint64
	}{{"ended", n.Ended}, {"exported", n.Exported}, {"export_error", n.ExportError}} {
		ch <- prometheus.MustNewConstMetric(traceSpansDesc, prometheus.CounterValue, float64(s.v), s.stage)
	}
}

func init() {
	metrics.Registry.MustRegister(traceSpansCollector{counts: tracing.Counts})
}
