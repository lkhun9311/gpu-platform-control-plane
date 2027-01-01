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
package sloledger

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Series is one counter as a Prometheus would have scraped it: a name, its labels and a sample on each step it existed.
type Series struct {
	Name   string
	Labels map[string]string
	// T is in milliseconds, increasing, and V is the counter's value at each.
	T []int64
	V []float64
	// adj is the sum of the values lost at each counter reset so far, so an increase is one subtraction.
	adj []float64
}

// Process is the record of one gateway process and the Pod name its series carry.
// Two processes of one Pod name are a restart, and the series then drop to zero as the counter did.
type Process struct {
	Pod     string
	Records *GatewayRecords
}

// ReplayConfig says how the series are sampled and evaluated.
type ReplayConfig struct {
	Namespace string
	// Step is both the scrape interval and the evaluation interval.
	Step time.Duration
	// LeftOpen leaves the sample exactly at the start of a range out of it, as Prometheus 3 does and Prometheus 2 does not.
	LeftOpen bool
}

const (
	seriesOutcomes = "gpuaas_gateway_stream_outcomes_total"
	seriesCount    = "gpuaas_gateway_time_to_first_content_seconds_count"
	seriesBucket   = "gpuaas_gateway_time_to_first_content_seconds_bucket"
)

// The sets of series a rule selects, and the two speeds of alert each objective has.
const (
	setLost     = "lost"
	setCounted  = "counted"
	setLeftLate = "left late"
	alertFast   = "Fast"
	alertSlow   = "Slow"
)

type increment struct {
	at  int64
	key string
}

// unresolvedModel is the model label of a request the gateway never routed.
const unresolvedModel = "_unresolved"

// group is the tenant and model whose outcome series the gateway creates together.
// The first content histogram carries no tenant, so the first of a model's groups creates it for all of them.
type group struct{ tenant, model string }

// increments reads from one process's records when each of its counters went up, when each of its series was created, and its last stamp.
//
// The gateway creates every series of a tenant and model when it routes that pair's first stream, which begins maps by group.
// A request it never routed is counted under the unresolved model in a series created only by that count, which created maps by series.
func increments(p Process) (incs []increment, begins map[group]int64, created map[string]int64, last int64, err error) {
	begins, created = map[group]int64{}, map[string]int64{}
	fail := func(format string, args ...any) ([]increment, map[group]int64, map[string]int64, int64, error) {
		return nil, nil, nil, 0, fmt.Errorf(format, args...)
	}
	for i := range p.Records.Arrives {
		last = max(last, p.Records.Arrives[i].ArrivedUnixNanos)
		if p.Records.Arrives[i].Stream == nil {
			return fail("replay: request %s of %s has no stream field, so its gateway is older than the outcome in the record", p.Records.Arrives[i].RequestID, p.Pod)
		}
	}
	for i := range p.Records.Dones {
		d := &p.Records.Dones[i]
		last = max(last, d.EndedUnixNanos)
		if d.StreamOutcome == outcomeNone {
			continue
		}
		// A line the ledger believes in nothing is not replayed either, or the two would answer from different records.
		if class, known := gatewayOutcomeClass[d.StreamOutcome]; !known || d.Model == "" || d.EnteredUnixNanos <= 0 || contradictsItself(d, class) {
			return fail("replay: the done line of request %s of %s cannot be placed in a series", d.RequestID, p.Pod)
		}
		id := p.Pod + "\x00" + d.Tenant + "\x00" + d.Model + "\x00"
		counted := seriesOutcomes + "\x00" + id + d.StreamOutcome
		incs = append(incs, increment{d.EndedUnixNanos, counted})
		if d.Model == unresolvedModel {
			if d.FirstContentUnixNanos != 0 {
				return fail("replay: request %s of %s had content under a model that never resolved", d.RequestID, p.Pod)
			}
			if at, seen := created[counted]; !seen || d.EndedUnixNanos < at {
				created[counted] = d.EndedUnixNanos
			}
			continue
		}
		g := group{d.Tenant, d.Model}
		if at, seen := begins[g]; !seen || d.EnteredUnixNanos < at {
			begins[g] = d.EnteredUnixNanos
		}
		if d.FirstContentUnixNanos == 0 {
			continue
		}
		if d.FirstContentWaitNanos <= 0 || d.FirstContentAtEnd {
			// Content that left only as the handler returned was observed by the histogram later than the record timed it.
			return fail("replay: request %s of %s had content and no first content wait the histogram observed", d.RequestID, p.Pod)
		}
		all := histogramKey(p.Pod, d.Model)
		incs = append(incs, increment{d.FirstContentUnixNanos, seriesCount + all})
		if time.Duration(d.FirstContentWaitNanos) <= firstContentBar {
			incs = append(incs, increment{d.FirstContentUnixNanos, seriesBucket + all})
		}
	}
	sort.Slice(incs, func(i, j int) bool { return incs[i].at < incs[j].at })
	return incs, begins, created, last, nil
}

// histogramKey is the part of a histogram series' key that follows its name.
func histogramKey(pod, model string) string { return "\x00" + pod + "\x00" + model }

// planned is one series of one process: its name, its key among the increments, its labels and when the gateway created it.
type planned struct {
	name, key, tenant, model, label, value string
	began                                  int64
}

// plan lists the series a process exported, which are exactly those the gateway created.
func plan(pod string, begins map[group]int64, created map[string]int64) []planned {
	out := make([]planned, 0, len(begins)*(2+len(gatewayOutcomeClass))+len(created))
	models := map[string]int64{}
	for g, began := range begins {
		if at, seen := models[g.model]; !seen || began < at {
			models[g.model] = began
		}
		id := pod + "\x00" + g.tenant + "\x00" + g.model + "\x00"
		for o := range gatewayOutcomeClass {
			out = append(out, planned{seriesOutcomes, seriesOutcomes + "\x00" + id + o, g.tenant, g.model, "outcome", o, began})
		}
	}
	for model, began := range models {
		out = append(out,
			planned{seriesCount, seriesCount + histogramKey(pod, model), "", model, "", "", began},
			planned{seriesBucket, seriesBucket + histogramKey(pod, model), "", model, "le", "1.5", began})
	}
	for key, began := range created {
		part := strings.Split(key, "\x00")
		out = append(out, planned{seriesOutcomes, key, part[2], part[3], "outcome", part[4], began})
	}
	return out
}

// BuildSeries turns done lines into the counters the gateway exported while it wrote them.
//
// A stream outcome is counted when the handler returns, and a first content when it is flushed, so those are the stamps used.
// Every outcome series of a tenant and model begins at zero on the first step after that pair's first stream entered, because the gateway creates them all then.
// The first content series of a model begin with its first stream of any tenant.
// A series of the unresolved model begins already raised on the first step after its first count, because that count created it.
// Each process is sampled once more after its last record; a process that was killed may not have been.
func BuildSeries(procs []Process, cfg ReplayConfig) ([]*Series, error) {
	// Prometheus times evaluations in whole milliseconds, and a part of one would be kept by the samples and lost by the evaluations.
	if cfg.Step < time.Millisecond || cfg.Step%time.Millisecond != 0 {
		return nil, errors.New("replay: the step must be a whole number of milliseconds, and at least one")
	}
	step := cfg.Step.Nanoseconds()
	byKey := map[string]*Series{}
	var keys []string
	ordered := append([]Process{}, procs...)
	// A restarted Pod's earlier process comes first, so its samples are appended in the order of time.
	sort.SliceStable(ordered, func(i, j int) bool { return firstStamp(ordered[i].Records) < firstStamp(ordered[j].Records) })
	for _, p := range ordered {
		incs, begins, created, last, err := increments(p)
		if err != nil {
			return nil, err
		}
		end := ceilTo(last, step)
		for _, n := range plan(p.Pod, begins, created) {
			began := n.began
			s := byKey[n.key]
			if s == nil {
				s = &Series{Name: n.name, Labels: map[string]string{"namespace": cfg.Namespace, "pod": p.Pod, "model": n.model}}
				if n.tenant != "" {
					s.Labels["tenant"] = n.tenant
				}
				if n.label != "" {
					s.Labels[n.label] = n.value
				}
				byKey[n.key] = s
				keys = append(keys, n.key)
			}
			at, count, next := ceilTo(began, step), 0.0, 0
			if len(s.T) > 0 && at/1e6 <= s.T[len(s.T)-1] {
				return nil, fmt.Errorf("replay: two processes of Pod %s wrote at the same time, so they are not one Pod restarting", p.Pod)
			}
			for ; at <= end; at += step {
				for ; next < len(incs) && incs[next].at <= at; next++ {
					if incs[next].key == n.key {
						count++
					}
				}
				s.T, s.V = append(s.T, at/1e6), append(s.V, count)
			}
		}
	}
	sort.Strings(keys)
	out := make([]*Series, 0, len(keys))
	for _, k := range keys {
		s := byKey[k]
		s.adj = make([]float64, len(s.V))
		for i := 1; i < len(s.V); i++ {
			s.adj[i] = s.adj[i-1]
			if s.V[i] < s.V[i-1] {
				s.adj[i] += s.V[i-1]
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func firstStamp(g *GatewayRecords) int64 {
	first := int64(1<<63 - 1)
	for i := range g.Arrives {
		first = min(first, g.Arrives[i].ArrivedUnixNanos)
	}
	for i := range g.Dones {
		first = min(first, g.Dones[i].EnteredUnixNanos)
	}
	return first
}

func ceilTo(t, step int64) int64 { return (t + step - 1) / step * step }

// extrapolated is Prometheus' increase or rate of the series over the range that ends at t, and whether it has one.
//
// It follows promql's extrapolatedRate: the increase between the first and the last sample in the range, with resets added back,
// stretched to the range's edges when the samples reach close to them, and never back past where the counter would have been zero.
// A range with fewer than two samples has no value, which is not a value of zero.
func (s *Series) extrapolated(t int64, window time.Duration, perSecond, leftOpen bool) (float64, bool) {
	start := t - window.Milliseconds()
	lo := sort.Search(len(s.T), func(i int) bool { return s.T[i] >= start })
	if leftOpen {
		lo = sort.Search(len(s.T), func(i int) bool { return s.T[i] > start })
	}
	hi := sort.Search(len(s.T), func(i int) bool { return s.T[i] > t }) - 1
	if hi-lo < 1 {
		return 0, false
	}
	result := (s.V[hi] + s.adj[hi]) - (s.V[lo] + s.adj[lo])
	toStart := float64(s.T[lo]-start) / 1000
	toEnd := float64(t-s.T[hi]) / 1000
	sampled := float64(s.T[hi]-s.T[lo]) / 1000
	average := sampled / float64(hi-lo)
	threshold := average * 1.1
	if toStart >= threshold {
		toStart = average / 2
	}
	if result > 0 && s.V[lo] >= 0 {
		if toZero := sampled * (s.V[lo] / result); toZero < toStart {
			toStart = toZero
		}
	}
	if toEnd >= threshold {
		toEnd = average / 2
	}
	factor := (sampled + toStart + toEnd) / sampled
	if perSecond {
		factor /= window.Seconds()
	}
	return result * factor, true
}

// sum adds the values of the series that have one, as sum by (namespace, model) does, and has no value when none of them has.
// The compensated addition is the one Prometheus uses, so a bar is met here when it is met there.
func sum(series []*Series, t int64, window time.Duration, perSecond, leftOpen bool) (float64, bool) {
	total, lost, any := 0.0, 0.0, false
	for _, s := range series {
		v, ok := s.extrapolated(t, window, perSecond, leftOpen)
		if !ok {
			continue
		}
		next := total + v
		if math.Abs(total) >= math.Abs(v) {
			lost += (total - next) + v
		} else {
			lost += (v - next) + total
		}
		total, any = next, true
	}
	return total + lost, any
}

// term is one sum by (namespace, model) of an expression, added or subtracted.
type term struct {
	minus  bool
	series []*Series
}

// expression adds its terms in order; like a PromQL binary operation it has no value when one side has none.
func expression(terms []term, t int64, window time.Duration, perSecond, leftOpen bool) (float64, bool) {
	total := 0.0
	for i, tm := range terms {
		v, ok := sum(tm.series, t, window, perSecond, leftOpen)
		switch {
		case !ok:
			return 0, false
		case i == 0:
			total = v
		case tm.minus:
			total -= v
		default:
			total += v
		}
	}
	return total, len(terms) > 0
}

// objectiveRules are the series one objective's burn alerts read for one model, in the order the rules name them.
type objectiveRules struct {
	alert  string
	budget float64
	// numerator is what was lost or late, and denominator what was counted.
	numerator, denominator []term
}

// ratio is one recorded ratio: absent when nothing was counted, so a window without traffic is not a window without loss.
func (o objectiveRules) ratio(t int64, window time.Duration, leftOpen bool) (float64, bool) {
	num, ok := expression(o.numerator, t, window, true, leftOpen)
	den, okDen := expression(o.denominator, t, window, true, leftOpen)
	if !ok || !okDen || den <= 0 {
		return 0, false
	}
	return num / den, true
}

// The windows and the factors of config/prometheus/gateway_slo_rules.yaml; a test holds the two equal.
var burnPairs = []struct {
	alert       string
	long, short time.Duration
	factor      float64
}{
	{alertFast, time.Hour, 5 * time.Minute, 14.4},
	{alertFast, 6 * time.Hour, 30 * time.Minute, 6},
	{alertSlow, 72 * time.Hour, 6 * time.Hour, 1},
}

// minimumBehindAnAlert is the number of lost or late streams a long window must hold before its pair may fire.
const minimumBehindAnAlert = 5

// Firing is one stretch of one alert for one model, from the first evaluation that fired to the first that did not.
type Firing struct {
	Alert, Namespace, Model string
	// Fired and Recovered are evaluation times in milliseconds; Recovered is 0 when the alert was still firing at the last evaluation.
	Fired, Recovered int64
}

type target struct{ namespace, model string }

// fires evaluates one alert of one objective at t.
func (o objectiveRules) fires(alert string, t int64, leftOpen bool) bool {
	for _, p := range burnPairs {
		if p.alert != alert {
			continue
		}
		// The product is computed as the rule computes it, so the bar is the same float.
		bar := p.factor * o.budget
		long, okLong := o.ratio(t, p.long, leftOpen)
		short, okShort := o.ratio(t, p.short, leftOpen)
		behind, okBehind := expression(o.numerator, t, p.long, false, leftOpen)
		if okLong && okShort && okBehind && long > bar && short > bar && behind >= minimumBehindAnAlert {
			return true
		}
	}
	return false
}

// rulesOf sorts the series into the sets the rules select, for each namespace and model.
func rulesOf(series []*Series) (map[target][]objectiveRules, []target) {
	sets := map[target]map[string][]*Series{}
	var targets []target
	for _, s := range series {
		tg := target{s.Labels["namespace"], s.Labels["model"]}
		if sets[tg] == nil {
			sets[tg] = map[string][]*Series{}
			targets = append(targets, tg)
		}
		kind := s.Name
		if s.Name == seriesOutcomes {
			class := gatewayOutcomeClass[s.Labels["outcome"]]
			switch {
			case class == Bad:
				sets[tg][setLost] = append(sets[tg][setLost], s)
				kind = setCounted
			case class == Good:
				kind = setCounted
			case s.Labels["outcome"] == outcomeClientLeftLate:
				kind = setLeftLate
			default:
				continue
			}
		}
		sets[tg][kind] = append(sets[tg][kind], s)
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].namespace+"\x00"+targets[i].model < targets[j].namespace+"\x00"+targets[j].model
	})
	rules := map[target][]objectiveRules{}
	for _, tg := range targets {
		k := sets[tg]
		rules[tg] = []objectiveRules{
			{alert: "GatewayStreamLossBurn", budget: 0.01,
				numerator: []term{{series: k[setLost]}}, denominator: []term{{series: k[setCounted]}}},
			{alert: "GatewayStreamFirstContentBurn", budget: 0.05,
				numerator:   []term{{series: k[seriesCount]}, {minus: true, series: k[seriesBucket]}, {series: k[setLeftLate]}},
				denominator: []term{{series: k[seriesCount]}, {series: k[setLeftLate]}}},
		}
	}
	return rules, targets
}

// Replay evaluates the four burn alerts on every step from the first sample to six hours after the last, and returns when each fired and recovered.
//
// Six hours is the longest short window, so every alert that could still be firing on the samples is followed to its end.
func Replay(series []*Series, cfg ReplayConfig) []Firing {
	if len(series) == 0 {
		return nil
	}
	first, last := series[0].T[0], series[0].T[len(series[0].T)-1]
	for _, s := range series {
		first, last = min(first, s.T[0]), max(last, s.T[len(s.T)-1])
	}
	rules, targets := rulesOf(series)
	var out []Firing
	for _, tg := range targets {
		for _, o := range rules[tg] {
			for _, alert := range []string{alertFast, alertSlow} {
				open := -1
				for t := first; t <= last+6*time.Hour.Milliseconds(); t += cfg.Step.Milliseconds() {
					firing := o.fires(alert, t, cfg.LeftOpen)
					switch {
					case firing && open < 0:
						open = len(out)
						out = append(out, Firing{Alert: o.alert + alert, Namespace: tg.namespace, Model: tg.model, Fired: t})
					case !firing && open >= 0:
						out[open].Recovered = t
						open = -1
					}
				}
			}
		}
	}
	return out
}
