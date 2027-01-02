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

package console

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

const (
	prometheusName = "Prometheus"

	maxAlarms = 500
	// graphStep is the least time between two points, and graphPoints about how many points a line has at most.
	// A longer range has a point every wideStep, or every few of them.
	graphStep   = time.Minute
	wideStep    = 5 * time.Minute
	graphPoints = 500
	// maxSeries is how many lines a graph has at most; the highest are kept.
	maxSeries = 40

	unitRatio = "ratio"
	unitCount = "count"
)

// burnPair is two windows of a loss ratio that must both be above one limit, with the least number of lost streams.
type burnPair struct {
	long, short window
	// burn times the budget is the limit.
	burn    float64
	atLeast int
}

type window struct{ suffix, name string }

var (
	fiveMinutes   = window{"5m", "5 minutes"}
	thirtyMinutes = window{"30m", "30 minutes"}
	oneHour       = window{"1h", "1 hour"}
	sixHours      = window{"6h", "6 hours"}
	threeDays     = window{"3d", "3 days"}
)

// burnGraph is the graph of an alert on how fast an objective's budget is spent.
type burnGraph struct {
	// records is the prefix of the recorded series, budget the share that may be lost.
	records string
	budget  float64
	pairs   []burnPair
	// lost and counted choose the outcomes above and below the line of the ratio, when its lost ones have a cause each.
	lost, counted string
}

func (g burnGraph) ratio(w window) string    { return g.records + ":ratio_rate" + w.suffix }
func (g burnGraph) increase(w window) string { return g.records + ":increase" + w.suffix }

func number(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// limit is rounded, because 14.4 * 0.01 in binary is not the 0.144 a reader expects.
func (g burnGraph) limit(p burnPair) float64 { return math.Round(p.burn*g.budget*1e6) / 1e6 }

// rule is the alert's own expression, made from the same numbers as the graph.
// A test holds it equal to the rule file, so neither a limit nor a window can change in one place only.
func (g burnGraph) rule() string {
	arms := make([]string, 0, len(g.pairs))
	for _, p := range g.pairs {
		above := " > (" + number(p.burn) + " * " + number(g.budget) + ")"
		arm := g.ratio(p.long) + above + " and " + g.ratio(p.short) + above + " and " + g.increase(p.long) + " >= " + strconv.Itoa(p.atLeast)
		if len(g.pairs) > 1 {
			arm = "( " + arm + " )"
		}
		arms = append(arms, arm)
	}
	return strings.Join(arms, " or ")
}

func (g burnGraph) graph() graph {
	out := graph{unit: unitRatio, rule: g.rule()}
	arms := make([]string, 0, len(g.pairs))
	for _, p := range g.pairs {
		limit := g.limit(p)
		for _, w := range []window{p.short, p.long} {
			out.lines = append(out.lines, graphLine{name: w.name, query: peak(g.ratio(w)), limit: limit})
		}
		arms = append(arms, fmt.Sprintf("the %s and the %s share are both above %s and at least %d streams missed the objective in %s",
			p.long.name, p.short.name, strconv.FormatFloat(math.Round(limit*1e4)/100, 'g', -1, 64)+"%", p.atLeast, p.long.name))
	}
	if g.lost != "" {
		w := g.pairs[0].short
		out.parts = &graphParts{of: w.name, query: fmt.Sprintf(
			`sum by (namespace, model, outcome) (rate(gpuaas_gateway_stream_outcomes_total{outcome=~%q}[%s]))`+
				` / ignoring (outcome) group_left ()`+
				` (sum by (namespace, model) (rate(gpuaas_gateway_stream_outcomes_total{outcome=~%q}[%s])) > 0)`,
			g.lost, w.suffix, g.counted, w.suffix)}
	}
	out.condition = "It fires when " + strings.Join(arms, ", or when ") + "."
	return out
}

// graph is what an alarm's graph shows, chosen here so that no page sends a query.
type graph struct {
	unit, condition string
	lines           []graphLine
	// parts splits the first line into causes, and is nil when it has none that add up to it.
	parts *graphParts
	// rule is the expression the graph was made for.
	rule string
}

type graphLine struct {
	name string
	// query has %d where the seconds of a step go.
	query string
	limit float64
}

// graphParts is a question whose answers, one for each cause, add up to the line named of.
type graphParts struct{ of, query string }

// causeLabel is the label that tells the parts apart.
const causeLabel = "outcome"

// peak is the highest value within each step, so a short breach between two points is still on the graph.
func peak(series string) string { return "max_over_time(" + series + "[%ds])" }

// The two arms of GatewayResponsesCutShort.
// The second is for a counter that did not exist two minutes ago, whose first value increase() cannot see.
const (
	cutGrew = `sum by (model) (increase(gpuaas_gateway_responses_cut_short_total{cause!="client_gone"}[2m]))`
	cutNew  = `sum by (model) ( gpuaas_gateway_responses_cut_short_total{cause!="client_gone"} unless gpuaas_gateway_responses_cut_short_total{cause!="client_gone"} offset 2m )`
	cutRule = cutGrew + " > 0 or " + cutNew + " > 0"

	// The outcomes config/prometheus counts as lost, and those it counts at all.
	lostOutcomes    = "cut_after_content|cut_before_content|engine_error|failed"
	countedOutcomes = "complete|" + lostOutcomes

	unknownShare = `gateway:stream_outcome:share_rate1h{outcome="unknown"}`
	unknownLimit = 0.1
	unknownRule  = unknownShare + ` > 0.1 and on (namespace, model)` +
		` sum by (namespace, model) (increase(gpuaas_gateway_stream_outcomes_total{outcome="unknown"}[1h])) >= 5`
)

// graphs holds the alarms this server has a graph for.
var graphs = map[string]graph{
	"GatewayStreamLossBurnFast": burnGraph{records: "gateway:stream_lost", budget: 0.01, lost: lostOutcomes, counted: countedOutcomes, pairs: []burnPair{
		{oneHour, fiveMinutes, 14.4, 5}, {sixHours, thirtyMinutes, 6, 5}}}.graph(),
	"GatewayStreamLossBurnSlow": burnGraph{records: "gateway:stream_lost", budget: 0.01, lost: lostOutcomes, counted: countedOutcomes,
		pairs: []burnPair{{threeDays, sixHours, 1, 5}}}.graph(),
	"GatewayStreamFirstContentBurnFast": burnGraph{records: "gateway:stream_late", budget: 0.05, pairs: []burnPair{
		{oneHour, fiveMinutes, 14.4, 5}, {sixHours, thirtyMinutes, 6, 5}}}.graph(),
	"GatewayStreamFirstContentBurnSlow": burnGraph{records: "gateway:stream_late", budget: 0.05, pairs: []burnPair{{threeDays, sixHours, 1, 5}}}.graph(),
	"GatewayResponsesCutShort": {
		unit: unitCount, rule: cutRule,
		condition: "It fires when a response was cut short in the last 2 minutes by anything but its client's leaving.",
		// The arms that fired come first, because an increase of 0 would otherwise hide the first cut of a new counter.
		lines: []graphLine{{name: "2 minutes", query: "max_over_time((" + cutRule + " or " + cutGrew + ")[%ds:1m])"}},
	},
	"GatewayStreamOutcomesUnknown": {
		unit: unitRatio, rule: unknownRule,
		condition: "It fires when the share stays above 0.1 for 5 minutes and at least 5 streams of the last hour had no known end.",
		lines:     []graphLine{{name: "1 hour", query: peak(unknownShare), limit: unknownLimit}},
	},
}

type alarm struct {
	Name        string            `json:"name"`
	State       string            `json:"state"`
	Severity    string            `json:"severity"`
	Since       *time.Time        `json:"since,omitempty"`
	Labels      map[string]string `json:"labels"`
	Summary     string            `json:"summary"`
	Description string            `json:"description"`
	Runbook     string            `json:"runbook,omitempty"`
	Expr        string            `json:"expr"`
	ForSeconds  float64           `json:"forSeconds"`
	Graph       bool              `json:"graph"`
}

type alarmsAnswer struct {
	Source    opsSource `json:"source"`
	Truncated bool      `json:"truncated"`
	Alarms    []alarm   `json:"alarms"`
}

// The states an alarm can have, in the order they are listed.
const (
	stateFiring   = "firing"
	statePending  = "pending"
	stateUnknown  = "unknown"
	stateInactive = "inactive"
)

var alarmOrder = []string{stateFiring, statePending, stateUnknown, stateInactive}

type prometheusRules struct {
	Status string `json:"status"`
	Data   *struct {
		Groups []struct {
			Rules []struct {
				Type        string            `json:"type"`
				Name        string            `json:"name"`
				Query       string            `json:"query"`
				Duration    float64           `json:"duration"`
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
				Health      string            `json:"health"`
				Alerts      []struct {
					State       string            `json:"state"`
					ActiveAt    *time.Time        `json:"activeAt"`
					Labels      map[string]string `json:"labels"`
					Annotations map[string]string `json:"annotations"`
				} `json:"alerts"`
			} `json:"rules"`
		} `json:"groups"`
	} `json:"data"`
}

func (s *Server) alarms(ctx context.Context, _ session, r *http.Request) (any, *fault) {
	if _, refused := opsParams(r); refused != nil {
		return nil, refused
	}
	out := alarmsAnswer{Source: answered(""), Alarms: []alarm{}}
	var rules prometheusRules
	err := s.readWhole(ctx, incident.Endpoint{URL: s.cfg.PrometheusURL}, "/api/v1/rules", url.Values{"type": {"alert"}}, &rules)
	if err == nil && (rules.Status != prometheusSuccess || rules.Data == nil) {
		err = errNotPrometheus
	}
	if err != nil {
		out.Source = missing(prometheusName, err)
		return out, nil
	}
	for _, g := range rules.Data.Groups {
		for _, rule := range g.Rules {
			if rule.Type != "alerting" {
				continue
			}
			_, drawn := graphs[rule.Name]
			one := func(state string, since *time.Time, labels, notes map[string]string) {
				out.Alarms = append(out.Alarms, alarm{
					Name: rule.Name, State: state, Severity: cmp.Or(labels["severity"], rule.Labels["severity"]), Since: since,
					Labels: named(labels), Summary: notes["summary"], Description: notes["description"], Runbook: webLink(notes["runbook_url"]),
					Expr: rule.Query, ForSeconds: rule.Duration, Graph: drawn,
				})
			}
			for _, a := range rule.Alerts {
				state := a.State
				if state != stateFiring && state != statePending {
					state = stateUnknown
				}
				one(state, a.ActiveAt, a.Labels, a.Annotations)
			}
			if len(rule.Alerts) > 0 {
				continue
			}
			// A rule that cannot be evaluated has no active alert either, and must not read as a rule that is met.
			state := stateInactive
			if rule.Health != "ok" {
				state = stateUnknown
			}
			one(state, nil, rule.Labels, rule.Annotations)
		}
	}
	if len(out.Alarms) == 0 {
		out.Source = answered("Prometheus holds no alert rule, so nothing is being watched")
	}
	slices.SortStableFunc(out.Alarms, func(a, b alarm) int {
		return cmp.Or(cmp.Compare(slices.Index(alarmOrder, a.State), slices.Index(alarmOrder, b.State)), cmp.Compare(a.Name, b.Name))
	})
	if len(out.Alarms) > maxAlarms {
		out.Alarms, out.Truncated = out.Alarms[:maxAlarms], true
	}
	return out, nil
}

// named is labels without the two that have a field of their own.
func named(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if k != "alertname" && k != "severity" {
			out[k] = v
		}
	}
	return out
}

// webLink keeps a link only when it is one a browser opens as a page, because a rule's text could also hold a script.
func webLink(link string) string {
	u, err := url.Parse(link)
	if err != nil || !onTheWeb(u) {
		return ""
	}
	return link
}

type point struct {
	at    time.Time
	value *float64
}

// MarshalJSON writes [time, value], with null for a time without data.
func (p point) MarshalJSON() ([]byte, error) { return json.Marshal([]any{p.at, p.value}) }

type series struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
	Limit  float64           `json:"limit"`
	Points []point           `json:"points"`
	peak   float64
}

type graphAnswer struct {
	Source      opsSource `json:"source"`
	Unit        string    `json:"unit"`
	StepSeconds int64     `json:"stepSeconds"`
	// Limit is null when the lines have different ones.
	Limit     *float64 `json:"limit"`
	Condition string   `json:"condition"`
	Truncated bool     `json:"truncated"`
	Series    []series `json:"series"`
	// Parts splits the first series by cause, and is left out when it has no causes that add up to it.
	Parts *partsAnswer `json:"parts,omitempty"`
}

// partsAnswer has a source of its own, because the total can be known while its causes are not.
type partsAnswer struct {
	Source opsSource `json:"source"`
	// Of is the name of the line the parts add up to, at every time where they are known.
	Of     string `json:"of"`
	Series []part `json:"series"`
}

type part struct {
	Cause  string            `json:"cause"`
	Labels map[string]string `json:"labels"`
	Points []point           `json:"points"`
}

type prometheusMatrix struct {
	Status string `json:"status"`
	Data   *struct {
		ResultType string `json:"resultType"`
		Result     []struct {
			Metric map[string]string    `json:"metric"`
			Values [][2]json.RawMessage `json:"values"`
		} `json:"result"`
	} `json:"data"`
}

var errNotPrometheus = errors.New("the answer is not one of Prometheus")

func (s *Server) alarmGraph(ctx context.Context, _ session, r *http.Request) (any, *fault) {
	g, ok := graphs[r.PathValue("name")]
	if !ok {
		return nil, &fault{status: http.StatusNotFound, code: "no_graph", message: "the console has no graph for this alarm"}
	}
	q, refused := opsParams(r, "from", "to")
	if refused != nil {
		return nil, refused
	}
	from, to, refused := s.opsRange(q)
	if refused != nil {
		return nil, refused
	}
	step := graphStep
	for to.Sub(from)/step > graphPoints {
		step = step.Truncate(wideStep) + wideStep
	}
	// Counted back from the end, so the last point holds what happened just now.
	// Whole seconds, so that the times asked for are the times that come back.
	to = to.Truncate(time.Second)
	from = to.Add(-to.Sub(from).Truncate(step))
	out := graphAnswer{Source: answered(""), Unit: g.unit, StepSeconds: int64(step / time.Second), Condition: g.condition, Series: []series{}}
	if shared := g.lines[0].limit; !slices.ContainsFunc(g.lines, func(l graphLine) bool { return l.limit != shared }) {
		out.Limit = &shared
	}
	var without []string
	for _, line := range g.lines {
		found, err := s.readLine(ctx, line, from, to, step)
		if err != nil {
			// The lines that were read are dropped too, because a graph with one of its windows gone looks whole.
			out.Source, out.Series = missing(prometheusName, err), []series{}
			return out, nil
		}
		out.Series = append(out.Series, found...)
		if len(found) == 0 {
			without = append(without, line.name)
		}
	}
	if g.parts != nil {
		out.Parts = s.readParts(ctx, *g.parts, out.Series, from, to, step)
	}
	// A window that is not drawn would otherwise not be noticed, and the rule reads all of them.
	if len(without) > 0 {
		out.Source = answered("Prometheus holds no value in this time, which is not the same as zero, for: " + strings.Join(without, ", "))
	}
	if len(out.Series) > maxSeries {
		slices.SortStableFunc(out.Series, func(a, b series) int { return cmp.Compare(b.peak, a.peak) })
		out.Series, out.Truncated = out.Series[:maxSeries], true
		if out.Parts != nil {
			// Parts of a line that is not sent would have nothing to add up to.
			out.Parts.Series = slices.DeleteFunc(out.Parts.Series, func(p part) bool {
				return !slices.ContainsFunc(out.Series, func(l series) bool { return isOf(l, out.Parts.Of) && maps.Equal(l.Labels, p.Labels) })
			})
		}
	}
	return out, nil
}

// isOf says whether a series is of the window with this name, whose labels can follow the name.
func isOf(l series, window string) bool {
	return l.Name == window || strings.HasPrefix(l.Name, window+", ")
}

// partsEvery is how close together the parts are read, at most: often enough that a short breach is seen.
const partsEvery = time.Minute

// readParts reads the causes of a line and sets the line to their sum, so that a stack of them always reaches it.
//
// The highest values of two causes in a step need not be of the same moment, and then they add up to no value there was.
// So all causes are read at one moment of each step, the one with the highest sum.
// Where no cause is known the line keeps the value the rule recorded.
func (s *Server) readParts(ctx context.Context, g graphParts, lines []series, from, to time.Time, step time.Duration) *partsAnswer {
	out := &partsAnswer{Source: answered(""), Of: g.of, Series: []part{}}
	fine := max(partsEvery, step/5)
	// The first point stands for the step before it, as the others do.
	found, err := s.readMatrix(ctx, g.query, from.Add(fine-step), to, fine)
	if err != nil {
		out.Source = missing(prometheusName, err)
		return out
	}
	for i := range lines {
		line := &lines[i]
		if !isOf(*line, g.of) {
			continue
		}
		var causes []matrixLine
		for _, m := range found {
			if m.labels[causeLabel] == "" {
				continue
			}
			rest := named(m.labels)
			delete(rest, causeLabel)
			if maps.Equal(rest, line.Labels) {
				causes = append(causes, m)
			}
		}
		slices.SortFunc(causes, func(a, b matrixLine) int { return cmp.Compare(a.labels[causeLabel], b.labels[causeLabel]) })
		first := len(out.Series)
		for _, c := range causes {
			out.Series = append(out.Series, part{Cause: c.labels[causeLabel], Labels: line.Labels})
		}
		for p := range line.Points {
			end := line.Points[p].at
			var when time.Time
			var sum float64
			for t := end.Add(fine - step); !t.After(end); t = t.Add(fine) {
				total, known := 0.0, false
				for _, c := range causes {
					if v, ok := c.at[t.Unix()]; ok {
						total, known = total+v, true
					}
				}
				if known && (when.IsZero() || total >= sum) {
					when, sum = t, total
				}
			}
			for c := range causes {
				one := point{at: end}
				if v, ok := causes[c].at[when.Unix()]; ok && !when.IsZero() {
					one.value = &v
				}
				out.Series[first+c].Points = append(out.Series[first+c].Points, one)
			}
			if !when.IsZero() {
				line.Points[p].value, line.peak = &sum, max(line.peak, sum)
			}
		}
	}
	if len(out.Series) == 0 && len(lines) > 0 {
		out.Source = answered("Prometheus holds no value for any cause in this time")
	}
	return out
}

// matrixLine is one label set of an answer, with its values by time.
type matrixLine struct {
	labels map[string]string
	at     map[int64]float64
}

// readLine reads one line of a graph, once for each label set, with a point for every step.
func (s *Server) readLine(ctx context.Context, line graphLine, from, to time.Time, step time.Duration) ([]series, error) {
	found, err := s.readMatrix(ctx, fmt.Sprintf(line.query, int64(step/time.Second)), from, to, step)
	if err != nil {
		return nil, err
	}
	out := make([]series, 0, len(found))
	for _, m := range found {
		one := series{Name: line.name, Labels: named(m.labels), Limit: line.limit, peak: math.Inf(-1)}
		for t := from; !t.After(to); t = t.Add(step) {
			p := point{at: t}
			if value, ok := m.at[t.Unix()]; ok {
				p.value, one.peak = &value, max(one.peak, value)
			}
			one.Points = append(one.Points, p)
		}
		out = append(out, one)
	}
	// One name for two models could not be told apart in a legend.
	if len(out) > 1 {
		for i, one := range out {
			for _, k := range slices.Sorted(maps.Keys(one.Labels)) {
				out[i].Name += ", " + k + " " + one.Labels[k]
			}
		}
	}
	return out, nil
}

// readMatrix asks a question of this server's own over a range.
func (s *Server) readMatrix(ctx context.Context, query string, from, to time.Time, step time.Duration) ([]matrixLine, error) {
	seconds := int64(step / time.Second)
	var m prometheusMatrix
	err := s.readWhole(ctx, incident.Endpoint{URL: s.cfg.PrometheusURL}, "/api/v1/query_range", url.Values{
		"query": {query},
		"start": {strconv.FormatInt(from.Unix(), 10)}, "end": {strconv.FormatInt(to.Unix(), 10)}, "step": {strconv.FormatInt(seconds, 10)},
	}, &m)
	if err != nil {
		return nil, err
	}
	if m.Status != prometheusSuccess || m.Data == nil || m.Data.ResultType != "matrix" {
		return nil, errNotPrometheus
	}
	out := make([]matrixLine, 0, len(m.Data.Result))
	for _, result := range m.Data.Result {
		at := map[int64]float64{}
		for _, v := range result.Values {
			var when float64
			var text string
			if json.Unmarshal(v[0], &when) != nil || json.Unmarshal(v[1], &text) != nil {
				return nil, errNotPrometheus
			}
			value, err := strconv.ParseFloat(text, 64)
			if err != nil {
				return nil, errNotPrometheus
			}
			// NaN and infinity are what a division by nothing leaves, and JSON has no word for them.
			if !math.IsNaN(value) && !math.IsInf(value, 0) {
				at[int64(when)] = value
			}
		}
		out = append(out, matrixLine{result.Metric, at})
	}
	return out, nil
}
