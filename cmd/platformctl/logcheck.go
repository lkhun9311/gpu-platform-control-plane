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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const logCheckHelp = `platformctl log-check says whether lines that a gateway wrote are missing from the log store.

  platformctl log-check -logs-url URL -logs-credentials FILE [-gateway-namespace NAMESPACE] [-window 10m]
        prints each span with lost lines and exits 1 if there is one, or if the store does not answer
  platformctl log-check ... -listen ADDR [-interval 15s]
        asks again and again and serves what it found as metrics, which config/prometheus alerts on
        Only the gateway's request lines are numbered, so nothing is said of any other line.
`

// logCheck keeps the metrics of the last answer.
type logCheck struct {
	namespace string
	last      atomic.Pointer[prometheus.Registry]
}

// Gather gives the metrics of one answer.
// Each answer has a registry of its own, so a scrape never sees the numbers of one beside the time of another.
func (c *logCheck) Gather() ([]*dto.MetricFamily, error) { return c.last.Load().Gather() }

func newLogCheck(namespace string) *logCheck {
	c := &logCheck{namespace: namespace}
	c.take(nil, time.Unix(0, 0))
	return c
}

// take replaces what the metrics say.
// A failed question is not passed here, so the last answer stays and only its age grows.
// asked is when the question began: a slow answer says nothing about the lines that came while it was on its way.
func (c *logCheck) take(pods map[string]incident.PodLines, asked time.Time) {
	reg := prometheus.NewRegistry()
	vec := func(name, help string) *prometheus.GaugeVec {
		g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "gpuaas_log_check_" + name, Help: help}, []string{"namespace", "pod"})
		reg.MustRegister(g)
		return g
	}
	missingLines := vec("lines_missing", "Gateway request lines whose numbers show that they were written and that the log store does not hold, in the window that is looked at.")
	silentPods := vec("silent", "1 when a process of this gateway Pod stopped appearing in the log store without saying that it ended.")
	newest := vec("newest_line_timestamp_seconds", "Time of the newest numbered line the log store holds of this gateway Pod.")
	answered := prometheus.NewGauge(prometheus.GaugeOpts{Name: "gpuaas_log_check_last_success_timestamp_seconds", Help: "When the last question was asked that the log store answered, and 0 if it never did."})
	reg.MustRegister(answered)
	for pod, p := range pods {
		missing, silent := 0.0, 0.0
		for _, g := range p.Gaps {
			switch {
			case g.To.IsZero():
				silent = 1
			default:
				// The number of lines before the first stored one is not known, and there was at least one.
				missing += float64(max(g.Lines, 1))
			}
		}
		missingLines.WithLabelValues(c.namespace, pod).Set(missing)
		silentPods.WithLabelValues(c.namespace, pod).Set(silent)
		newest.WithLabelValues(c.namespace, pod).Set(float64(p.Newest.UnixMilli()) / 1000)
	}
	answered.Set(float64(asked.UnixMilli()) / 1000)
	c.last.Store(reg)
}

func checkLogs(ctx context.Context, out io.Writer, args []string) error {
	fs := flag.NewFlagSet("log-check", flag.ContinueOnError)
	var s incident.Sources
	fs.StringVar(&s.GatewayNamespace, "gateway-namespace", "gpu-platform-control-plane-system", "where the gateway runs")
	fs.StringVar(&s.Logs.URL, "logs-url", "", "the log store, VictoriaLogs (required)")
	cred := fs.String("logs-credentials", "", "file with the log store's reader token")
	window := fs.Duration("window", 10*time.Minute, "how far back is looked")
	listen := fs.String("listen", "", "serve /metrics here and go on asking; empty asks once")
	interval := fs.Duration("interval", 15*time.Second, "time between two questions with -listen")
	if err := parseAll(fs, args); err != nil {
		return err
	}
	if s.Logs.URL == "" {
		return errors.New("-logs-url is required")
	}
	if *window < 2*time.Minute || *interval <= 0 {
		return errors.New("-window must be at least 2m, and -interval above zero")
	}
	var err error
	if s.Logs.Authorization, err = incident.ReadAuthorization(*cred); err != nil {
		return err
	}
	ask := func() (map[string]incident.PodLines, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return s.RecentLines(ctx, *window)
	}
	if *listen == "" {
		pods, err := ask()
		if err != nil {
			return fmt.Errorf("the log store: %w", err)
		}
		return printGaps(out, pods)
	}

	c := newLogCheck(s.GatewayNamespace)
	failed := make(chan error, 1)
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(c, promhttp.HandlerOpts{}))
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { failed <- srv.ListenAndServe() }()
	defer func() { _ = srv.Close() }()
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	for {
		asked := time.Now()
		if pods, err := ask(); err != nil {
			_, _ = fmt.Fprintf(out, "%s the log store did not answer: %v\n", time.Now().UTC().Format(time.RFC3339), err)
		} else {
			c.take(pods, asked)
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			return err
		case <-tick.C:
		}
	}
}

// printGaps names every gap, and that there was no line to judge by is an error too.
func printGaps(out io.Writer, pods map[string]incident.PodLines) error {
	if len(pods) == 0 {
		return errors.New("the log store holds no numbered line of a gateway in that time, so nothing can be said")
	}
	n := 0
	for _, pod := range slices.Sorted(maps.Keys(pods)) {
		for _, g := range pods[pod].Gaps {
			n++
			_, _ = fmt.Fprintln(out, g)
		}
	}
	if n > 0 {
		return fmt.Errorf("%d spans with lost lines", n)
	}
	_, _ = fmt.Fprintf(out, "no line of %d gateway Pods is missing\n", len(pods))
	return nil
}
