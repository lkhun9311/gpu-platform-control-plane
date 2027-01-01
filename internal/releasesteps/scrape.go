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

package releasesteps

import (
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// The series a gateway process reports its picks in, named here so that the gateway and the reader cannot disagree.
const (
	// SeriesStepPicks counts the picks of one backend in one epoch by how they ended.
	SeriesStepPicks = "gpuaas_gateway_release_step_picks_total"
	// SeriesStepEpoch names the epoch the process credits a model's picks to now.
	SeriesStepEpoch = "gpuaas_gateway_release_step_epoch"
	// SeriesProcessStart is when the process began, which tells a restarted process from the one before it.
	SeriesProcessStart = "process_start_time_seconds"
)

// The outcomes of SeriesStepPicks.
const (
	OutcomeStarted  = "started"
	OutcomeOK       = "ok"
	OutcomeFailed   = "failed"
	OutcomeUnjudged = "unjudged"
)

// ModelKey names a model of a namespace, which is what an epoch is current for.
type ModelKey struct{ Namespace, Model string }

// PickKey names the picks of one backend in one epoch.
type PickKey struct{ Namespace, UID, Epoch string }

// PickCounts is how those picks went.
type PickCounts struct{ Started, OK, Failed, Unjudged int64 }

// ProcessCounts is what one gateway process said in one scrape.
type ProcessCounts struct {
	// Start is when the process began.
	Start time.Time
	// StartText is the same time as the process wrote it, which names the process.
	StartText string
	// Current is the epochs the process credits now, by the model each is current for.
	// Two models of a namespace may be released under one release id, so an epoch says nothing of another model's cohort.
	Current map[ModelKey][]string
	Picks   map[PickKey]PickCounts
}

// maxCount is the largest count a float64 holds exactly.
const maxCount = 1 << 53

// ParseStepScrape reads the release step series of one gateway process from the text its metrics port serves.
//
// Anything it would have to guess at is an error, and an error is a process that could not be read.
// A scrape without a start time is refused, because nothing would tell its counts from those of the process before a restart.
func ParseStepScrape(r io.Reader) (ProcessCounts, error) {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(r)
	if err != nil {
		return ProcessCounts{}, fmt.Errorf("parse the scrape: %w", err)
	}
	out := ProcessCounts{Current: map[ModelKey][]string{}, Picks: map[PickKey]PickCounts{}}
	start, ok := families[SeriesProcessStart]
	if !ok || start.GetType() != dto.MetricType_GAUGE || len(start.GetMetric()) != 1 || len(start.GetMetric()[0].GetLabel()) != 0 {
		return ProcessCounts{}, fmt.Errorf("the scrape has no single %s", SeriesProcessStart)
	}
	v := start.GetMetric()[0].GetGauge().GetValue()
	if !(v > 0) || math.IsInf(v, 0) || v > 1e11 {
		return ProcessCounts{}, fmt.Errorf("%s is %v, which is not a start time", SeriesProcessStart, v)
	}
	sec, frac := math.Modf(v)
	out.Start, out.StartText = time.Unix(int64(sec), int64(frac*1e9)), strconv.FormatFloat(v, 'f', -1, 64)
	if f, ok := families[SeriesStepEpoch]; ok {
		if f.GetType() != dto.MetricType_GAUGE {
			return ProcessCounts{}, fmt.Errorf("%s is not a gauge", SeriesStepEpoch)
		}
		for _, m := range f.GetMetric() {
			l := labelsOf(m)
			if m.GetGauge().GetValue() != 1 {
				return ProcessCounts{}, fmt.Errorf("%s%v is %v, want 1", SeriesStepEpoch, l, m.GetGauge().GetValue())
			}
			k := ModelKey{Namespace: l["namespace"], Model: l["model"]}
			out.Current[k] = append(out.Current[k], l["epoch"])
		}
	}
	f, ok := families[SeriesStepPicks]
	if !ok {
		return out, nil
	}
	if f.GetType() != dto.MetricType_COUNTER {
		return ProcessCounts{}, fmt.Errorf("%s is not a counter", SeriesStepPicks)
	}
	seen := map[PickKey]map[string]bool{}
	for _, m := range f.GetMetric() {
		l, v := labelsOf(m), m.GetCounter().GetValue()
		if !(v >= 0) || v > maxCount || v != math.Trunc(v) {
			return ProcessCounts{}, fmt.Errorf("%s%v is %v, which is not a count", SeriesStepPicks, l, v)
		}
		k := PickKey{Namespace: l["namespace"], UID: l["uid"], Epoch: l["epoch"]}
		c := out.Picks[k]
		to, known := map[string]*int64{OutcomeStarted: &c.Started, OutcomeOK: &c.OK, OutcomeFailed: &c.Failed, OutcomeUnjudged: &c.Unjudged}[l["outcome"]]
		if !known || k.UID == "" || k.Epoch == "" {
			return ProcessCounts{}, fmt.Errorf("%s%v is not a series a gateway writes", SeriesStepPicks, l)
		}
		// One object under two names would be two rows of one count, and nothing says which is whole.
		if seen[k] == nil {
			seen[k] = map[string]bool{}
		}
		if seen[k][l["outcome"]] {
			return ProcessCounts{}, fmt.Errorf("%s%v is reported twice", SeriesStepPicks, l)
		}
		seen[k][l["outcome"]] = true
		*to = int64(v)
		out.Picks[k] = c
	}
	for k, outcomes := range seen {
		// A pick is counted as started before it can end, so a row without that count is not a whole row.
		if len(outcomes) != 4 {
			return ProcessCounts{}, fmt.Errorf("%s of %v has %d of its four outcomes", SeriesStepPicks, k, len(outcomes))
		}
	}
	return out, nil
}

func labelsOf(m *dto.Metric) map[string]string {
	out := map[string]string{}
	for _, l := range m.GetLabel() {
		out[l.GetName()] = l.GetValue()
	}
	return out
}

// laterOf reports whether epoch now is a later cohort of the release that epoch then belongs to.
func laterOf(now, then string) bool {
	nr, ns, ok1 := cutEpoch(now)
	tr, ts, ok2 := cutEpoch(then)
	return ok1 && ok2 && nr == tr && ns > ts
}

// cutEpoch splits an epoch into its release and its sequence number.
func cutEpoch(e string) (string, int, bool) {
	if !epochName.MatchString(e) {
		return "", 0, false
	}
	i := strings.LastIndexByte(e, '.')
	n, err := strconv.Atoi(e[i+1:])
	return e[:i], n, err == nil
}
