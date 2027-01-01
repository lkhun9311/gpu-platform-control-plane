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
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const minute = int64(time.Minute)

// origin is a whole minute, so a step of the replay is a whole minute of the fixture.
const origin = int64(1_800_000_000) * int64(time.Second)

// process builds the records of one gateway process.
type process struct {
	pod string
	rec GatewayRecords
	n   int
}

// stream adds one streaming request that ended at the given time, with its first content after wait when it had any.
func (p *process) stream(tenant, model, outcome string, ended int64, wait time.Duration) {
	p.n++
	yes := true
	id := fmt.Sprintf("%s-%d", p.pod, p.n)
	entered := ended - int64(10*time.Second)
	p.rec.Arrives = append(p.rec.Arrives, GatewayLine{Ev: "arrive", RequestID: id, Tenant: tenant, Stream: &yes, ArrivedUnixNanos: entered})
	d := GatewayLine{Ev: "done", RequestID: id, Tenant: tenant, Model: model, StreamOutcome: outcome, Status: 200,
		EnteredUnixNanos: entered, EndedUnixNanos: ended, StreamEndedUnixNanos: ended}
	if wait > 0 {
		d.FirstContentUnixNanos, d.FirstContentWaitNanos, d.LastContentUnixNanos = entered+int64(wait), int64(wait), entered+int64(wait)
	}
	p.rec.Dones = append(p.rec.Dones, d)
}

func (p *process) process() Process { return Process{Pod: p.pod, Records: &p.rec} }

var replayConfig = ReplayConfig{Namespace: "gw", Step: time.Minute}

func mustSeries(t *testing.T, procs ...Process) []*Series {
	t.Helper()
	s, err := BuildSeries(procs, replayConfig)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// at is an evaluation time as minutes after the origin.
func at(ms int64) int64 { return (ms*int64(time.Millisecond) - origin) / minute }

// The first case of config/prometheus/gateway_slo_rules_test.yaml, written as request records instead of as series:
// half of the streams are cut after their first content for 40 minutes, under a 200 every time.
func outage() *process {
	p := &process{pod: "g0"}
	for m := range int64(560) {
		for i := range int64(60) {
			outcome := "complete"
			if m >= 400 && m < 440 && i%2 == 0 {
				outcome = "cut_after_content"
			}
			p.stream("a", "m", outcome, origin+m*minute+(i+1)*int64(900*time.Millisecond), 300*time.Millisecond)
		}
	}
	return p
}

func TestAnOutageOfCutStreamsFiresAndRecoversWhenTheRulesSay(t *testing.T) {
	series := mustSeries(t, outage().process())
	firings := Replay(series, replayConfig)
	if len(firings) != 2 {
		t.Fatalf("got %+v, want the fast and the slow completion alert once each", firings)
	}
	fast, slow := firings[0], firings[1]
	// The rule file's own test has the fast alert silent at 405 minutes, firing at 420 and silent again at 447.
	if fast.Alert != "GatewayStreamLossBurnFast" || at(fast.Fired) <= 405 || at(fast.Fired) > 420 || at(fast.Recovered) <= 440 || at(fast.Recovered) > 447 {
		t.Fatalf("the fast alert fired at minute %d and recovered at %d, outside what the rule file's test has", at(fast.Fired), at(fast.Recovered))
	}
	if got := [4]int64{at(fast.Fired), at(fast.Recovered), at(slow.Fired), at(slow.Recovered)}; got != [4]int64{418, 444, 409, 798} {
		t.Fatalf("fast fired and recovered, slow fired and recovered at minutes %v", got)
	}
	// The same records after a restart of whatever reads them give the same times.
	again := Replay(mustSeries(t, outage().process()), replayConfig)
	if fmt.Sprint(again) != fmt.Sprint(firings) {
		t.Fatalf("a second replay gave %+v, the first %+v", again, firings)
	}
	promtoolAgrees(t, series, firings)
}

// A status code shows none of it: every request of the outage was a 200.
func TestTheOutageIsInvisibleInTheStatus(t *testing.T) {
	p := outage()
	for i := range p.rec.Dones {
		if p.rec.Dones[i].Status != 200 {
			t.Fatal("the fixture has a status other than 200")
		}
		// What a count by status would have recorded.
		p.rec.Dones[i].StreamOutcome = "complete"
	}
	if firings := Replay(mustSeries(t, p.process()), replayConfig); len(firings) != 0 {
		t.Fatalf("got %+v from statuses alone, want silence, which is the failure the outcome exists to end", firings)
	}
}

func TestTheIncreaseIsPrometheusExtrapolatedIncrease(t *testing.T) {
	// A counter that restarted between its third and fourth sample.
	s := &Series{T: []int64{0, 60_000, 120_000, 180_000, 240_000}, V: []float64{0, 10, 20, 5, 15}, adj: []float64{0, 0, 0, 20, 20}}
	for _, c := range []struct {
		name     string
		t        int64
		window   time.Duration
		leftOpen bool
		want     float64
		ok       bool
	}{
		{"the whole range, the reset added back", 240_000, 4 * time.Minute, false, 35, true},
		// Prometheus 3 leaves the first sample out: 25 over 180 s, stretched by the 60 s to the range's start.
		{"the same range, left open", 240_000, 4 * time.Minute, true, 25 * 240.0 / 180, true},
		// Two samples 60 s apart in a 90 s range: 10, stretched by 30 s at the start.
		{"two samples", 120_000, 90 * time.Second, false, 10 * 90.0 / 60, true},
		// The counter was at 0 at the first sample, so it is not extrapolated back before it.
		{"not back past zero", 60_000, 5 * time.Minute, false, 10, true},
		{"one sample is no increase", 0, time.Minute, false, 0, false},
		{"a range after the last sample", 600_000, time.Minute, false, 0, false},
	} {
		got, ok := s.extrapolated(c.t, c.window, false, c.leftOpen)
		if ok != c.ok || math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: got %v %t, want %v %t", c.name, got, ok, c.want, c.ok)
		}
	}
	if got, _ := s.extrapolated(240_000, 4*time.Minute, true, false); math.Abs(got-35.0/240) > 1e-12 {
		t.Errorf("the rate is %v, want the increase over the range's seconds", got)
	}
}

func TestTheReplaysWindowsAreTheRuleFiles(t *testing.T) {
	rules, err := os.ReadFile("../../config/prometheus/gateway_slo_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	name := func(d time.Duration) string {
		switch {
		case d >= 24*time.Hour:
			return fmt.Sprintf("%dd", d/(24*time.Hour))
		case d >= time.Hour:
			return fmt.Sprintf("%dh", d/time.Hour)
		}
		return fmt.Sprintf("%dm", d/time.Minute)
	}
	for _, o := range []struct{ series, budget string }{{"gateway:stream_lost", "0.01"}, {"gateway:stream_late", "0.05"}} {
		for _, p := range burnPairs {
			bar := fmt.Sprintf(" > (%v * %s)", p.factor, o.budget)
			for _, want := range []string{
				o.series + ":ratio_rate" + name(p.long) + bar,
				o.series + ":ratio_rate" + name(p.short) + bar,
				fmt.Sprintf("%s:increase%s >= %d", o.series, name(p.long), minimumBehindAnAlert),
			} {
				if !strings.Contains(string(rules), want) {
					t.Errorf("the rule file has no %q", want)
				}
			}
		}
	}
}

func TestRecordsTheReplayCannotPlaceAreRefused(t *testing.T) {
	p := &process{pod: "g0"}
	p.stream("a", "m", "complete", origin+minute, time.Second)
	old := *p
	old.rec.Arrives = []GatewayLine{{Ev: "arrive", RequestID: "x", ArrivedUnixNanos: origin}}
	noWait := &process{pod: "g0"}
	noWait.stream("a", "m", "complete", origin+minute, time.Second)
	noWait.rec.Dones[0].FirstContentWaitNanos = 0
	silent := &process{pod: "g0"}
	silent.stream("a", "m", "", origin+minute, time.Second)
	impossible := &process{pod: "g0"}
	impossible.stream("a", "m", "complete", origin+minute, time.Second)
	impossible.rec.Dones[0].Status = 503
	atEnd := &process{pod: "g0"}
	atEnd.stream("a", "m", "complete", origin+minute, time.Second)
	atEnd.rec.Dones[0].FirstContentAtEnd = true
	twin := &process{pod: "g0"}
	twin.stream("a", "m", "complete", origin+minute+1, time.Second)
	for name, procs := range map[string][]Process{
		"a gateway older than the stream fields":    {old.process()},
		"a done line without an outcome":            {silent.process()},
		"a line the ledger believes in nothing":     {impossible.process()},
		"first content timed at the handler's end":  {atEnd.process()},
		"content without its wait":                  {noWait.process()},
		"two processes of one Pod at the same time": {p.process(), twin.process()},
	} {
		if _, err := BuildSeries(procs, replayConfig); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// A part of a millisecond is lost where the evaluations are timed and kept where the samples are, so the two would drift apart.
	for _, step := range []time.Duration{1500 * time.Microsecond, time.Minute + time.Nanosecond} {
		if _, err := BuildSeries([]Process{p.process()}, ReplayConfig{Namespace: "gw", Step: step}); err == nil {
			t.Errorf("a step of %v was accepted", step)
		}
	}
	if _, err := BuildSeries([]Process{p.process()}, ReplayConfig{Namespace: "gw"}); err == nil {
		t.Error("no step: no error")
	}
}

// Random traffic over two Pods and two models, with a Pod that restarts, so its counters reset, and one that is killed.
func randomTraffic(seed int64) []Process {
	r := rand.New(rand.NewSource(seed))
	restart, kill := 120+r.Int63n(240), 200+r.Int63n(250)
	pods := []*process{{pod: "g0"}, {pod: "g0"}, {pod: "g1"}}
	rates := []int{0, 1, 2, 20}
	losses := []float64{0, 0, 0.02, 0.1, 0.5, 1}
	lates := []float64{0, 0, 0.1, 0.8}
	lost := []string{"cut_after_content", "cut_before_content", "engine_error", "failed"}
	type phase struct {
		rate       int
		loss, late float64
	}
	phases := map[string]phase{}
	for m := range int64(480) {
		for _, model := range []string{"m", "n"} {
			if m%30 == 0 {
				phases[model] = phase{rates[r.Intn(len(rates))], losses[r.Intn(len(losses))], lates[r.Intn(len(lates))]}
			}
			ph := phases[model]
			for i, p := range pods {
				// The first process of g0 ends at the restart and the second begins two minutes later; g1 ends at the kill.
				alive := [...]bool{m < restart, m >= restart+2, m < kill}[i]
				n := ph.rate
				if ph.rate == 1 {
					// A quiet model: one stream every ten minutes.
					n = 0
					if m%10 == int64(i) {
						n = 1
					}
				}
				for range n {
					if !alive {
						continue
					}
					ended := origin + m*minute + 1 + r.Int63n(minute-1)
					wait := 300 * time.Millisecond
					if r.Float64() < ph.late {
						wait = 2 * time.Second
					}
					tenant := []string{"a", "b"}[r.Intn(2)]
					switch x := r.Float64(); {
					case x < ph.loss:
						o := lost[r.Intn(len(lost))]
						if o == "cut_before_content" || o == "failed" {
							wait = 0
						}
						p.stream(tenant, model, o, ended, wait)
					case x < ph.loss+0.05*ph.late:
						p.stream(tenant, model, "client_left_late", ended, 0)
					case x < ph.loss+0.05:
						p.stream(tenant, model, "refused", ended, 0)
					default:
						p.stream(tenant, model, "complete", ended, wait)
					}
				}
			}
		}
	}
	// Requests the gateway never routed: their series begin already raised, where a zero the replay invented would add a first increment promtool does not see.
	// A second source keeps the traffic above as it was.
	u := rand.New(rand.NewSource(seed + 1000))
	begin := 30 + u.Int63n(300)
	for m := begin; m < begin+60; m++ {
		for i, p := range pods {
			if ![...]bool{m < restart, m >= restart+2, m < kill}[i] {
				continue
			}
			for range 3 {
				o := "failed"
				if u.Intn(4) == 0 {
					o = "caller_error"
				}
				p.stream("a", unresolvedModel, o, origin+m*minute+1+u.Int63n(minute-1), 0)
			}
		}
	}
	var out []Process
	for _, p := range pods {
		if p.n > 0 {
			out = append(out, p.process())
		}
	}
	return out
}

func TestTheReplayAgreesWithPromtoolOnRandomTraffic(t *testing.T) {
	alerts := map[string]int{}
	recovered, resets := 0, 0
	for seed := int64(1); seed <= 4; seed++ {
		series := mustSeries(t, randomTraffic(seed)...)
		for _, s := range series {
			if s.adj[len(s.adj)-1] > 0 {
				resets++
			}
		}
		firings := Replay(series, replayConfig)
		for _, f := range firings {
			alerts[f.Alert]++
			if f.Recovered != 0 {
				recovered++
			}
		}
		promtoolAgrees(t, series, firings)
	}
	// A comparison of silence with silence would pass too.
	if len(alerts) != 4 || recovered < 8 || resets < 4 {
		t.Fatalf("the traffic fired %v, recovered %d times and reset %d counters, too little to compare", alerts, recovered, resets)
	}
}

var alertLabels = map[string][2]string{
	"GatewayStreamLossBurnFast":         {"critical", "stream-completion"},
	"GatewayStreamLossBurnSlow":         {"warning", "stream-completion"},
	"GatewayStreamFirstContentBurnFast": {"critical", "stream-first-content"},
	"GatewayStreamFirstContentBurnSlow": {"warning", "stream-first-content"},
}

// promtoolAgrees writes the series and the replay's answer for every evaluation step as a promtool unit test of the repository's rule file, and runs it.
//
// It is skipped, loudly, when there is no promtool, unless SLOLEDGER_REQUIRE_PROMTOOL is set; hack/check-slo-replay.sh sets it.
func promtoolAgrees(t *testing.T, series []*Series, firings []Firing) {
	t.Helper()
	promtool := findPromtool()
	if promtool == "" {
		if os.Getenv("SLOLEDGER_REQUIRE_PROMTOOL") != "" {
			t.Fatal("promtool not found: set PROMTOOL")
		}
		t.Skip("NOT RUN: promtool not found, so the replay was not compared with it; set PROMTOOL")
	}
	dir := t.TempDir()
	writeRules(t, dir)
	run := func(file string) ([]byte, error) {
		cmd := exec.Command(promtool, "test", "rules", file)
		cmd.Dir = dir
		return cmd.CombinedOutput()
	}
	write := func(file string, firings []Firing) {
		if err := os.WriteFile(filepath.Join(dir, file), mustJSON(t, promtoolTest(series, firings)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("replay_test.yaml", firings)
	if out, err := run("replay_test.yaml"); err != nil {
		t.Fatalf("promtool disagrees with the replay: %v\n%s", err, tail(out))
	}
	// The comparison must be able to fail: one recovery moved by a single step is a disagreement.
	for i, f := range firings {
		if f.Recovered == 0 {
			continue
		}
		moved := append([]Firing{}, firings...)
		moved[i].Recovered += replayConfig.Step.Milliseconds()
		write("moved_test.yaml", moved)
		if out, err := run("moved_test.yaml"); err == nil {
			t.Fatalf("promtool accepted a recovery one step late, so it compares nothing:\n%s", tail(out))
		}
		break
	}
}

func tail(b []byte) string {
	if len(b) > 3000 {
		return "..." + string(b[len(b)-3000:])
	}
	return string(b)
}

func findPromtool() string {
	if p := os.Getenv("PROMTOOL"); p != "" {
		return p
	}
	if p, err := filepath.Abs("../../bin/promtool"); err == nil {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	p, _ := exec.LookPath("promtool")
	return p
}

// writeRules gives promtool the rule groups of the repository's file with nothing changed but the annotations, which are removed.
func writeRules(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile("../../config/prometheus/gateway_slo_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			Groups []struct {
				Name  string           `json:"name"`
				Rules []map[string]any `json:"rules"`
			} `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	alerts := 0
	for _, g := range doc.Spec.Groups {
		for _, r := range g.Rules {
			delete(r, "annotations")
			if _, isAlert := alertLabels[fmt.Sprint(r["alert"])]; isAlert {
				alerts++
			}
		}
	}
	if alerts != len(alertLabels) {
		t.Fatalf("the rule file has %d of the %d burn alerts", alerts, len(alertLabels))
	}
	if err := os.WriteFile(filepath.Join(dir, "rules.json"), mustJSON(t, map[string]any{"groups": doc.Spec.Groups}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// promtoolTest is one promtool unit test: the series as its input, and for every step and alert the instances the replay has firing.
func promtoolTest(series []*Series, firings []Firing) map[string]any {
	step := replayConfig.Step.Milliseconds()
	first, last := series[0].T[0], series[0].T[0]
	for _, s := range series {
		first, last = min(first, s.T[0]), max(last, s.T[len(s.T)-1])
	}
	var input []map[string]string
	for _, s := range series {
		var labels []string
		for k, v := range s.Labels {
			labels = append(labels, fmt.Sprintf("%s=%q", k, v))
		}
		sort.Strings(labels)
		values := make([]string, 0, (last-first)/step+1)
		i := 0
		for t := first; t <= last; t += step {
			if i < len(s.T) && s.T[i] == t {
				values = append(values, fmt.Sprint(s.V[i]))
				i++
			} else {
				values = append(values, "_")
			}
		}
		input = append(input, map[string]string{"series": s.Name + "{" + strings.Join(labels, ",") + "}", "values": strings.Join(values, " ")})
	}
	var checks []map[string]any
	for t := first; t <= last+6*time.Hour.Milliseconds(); t += step {
		for name, l := range alertLabels {
			expected := []map[string]any{}
			for _, f := range firings {
				if f.Alert == name && f.Fired <= t && (f.Recovered == 0 || t < f.Recovered) {
					expected = append(expected, map[string]any{"exp_labels": map[string]string{
						"severity": l[0], "slo": l[1], "namespace": f.Namespace, "model": f.Model}})
				}
			}
			checks = append(checks, map[string]any{"eval_time": fmt.Sprintf("%dms", t-first), "alertname": name, "exp_alerts": expected})
		}
	}
	return map[string]any{
		"rule_files":          []string{"rules.json"},
		"evaluation_interval": replayConfig.Step.String(),
		// Without an order promtool evaluates the groups in any order, and the alerts then read the ratios of this step or of the one before.
		"group_eval_order": []string{"gateway.stream.objectives", "gateway.stream.burn"},
		"tests":            []map[string]any{{"interval": replayConfig.Step.String(), "input_series": input, "alert_rule_test": checks}},
	}
}

// find returns the one series with the name and labels.
func find(t *testing.T, series []*Series, name string, labels ...string) *Series {
	t.Helper()
	var found *Series
next:
	for _, s := range series {
		if s.Name != name {
			continue
		}
		for i := 0; i < len(labels); i += 2 {
			if s.Labels[labels[i]] != labels[i+1] {
				continue next
			}
		}
		if found != nil {
			t.Fatalf("two series are %s %v", name, labels)
		}
		found = s
	}
	if found == nil {
		t.Fatalf("no series is %s %v", name, labels)
	}
	return found
}

func TestTheSeriesAreTheCountersTheGatewayExported(t *testing.T) {
	first := &process{pod: "g0"}
	// It entered ten seconds before it ended, in the minute before the origin.
	first.stream("a", "m", "complete", origin+5*int64(time.Second), firstContentBar)
	first.stream("a", "m", "complete", origin+minute, firstContentBar+1)
	first.stream("a", "m", "cut_before_content", origin+2*minute+1, 0)
	first.stream("b", "m", "client_left_late", origin+2*minute+2, 0)
	// The same Pod again, three minutes later: a new process, whose counters begin at zero.
	second := &process{pod: "g0"}
	second.stream("a", "m", "complete", origin+6*minute+30*int64(time.Second), time.Second)
	// Given in the wrong order, because a restart is known by its time and not by its place on the command line.
	series := mustSeries(t, second.process(), first.process())

	// Ten outcomes for each of the two tenants, and a count and a bucket for the model they share.
	if len(series) != 22 {
		t.Fatalf("%d series, want 22", len(series))
	}
	minutes := func(s *Series) []int64 {
		var out []int64
		for _, ms := range s.T {
			out = append(out, at(ms))
		}
		return out
	}
	complete := find(t, series, seriesOutcomes, "tenant", "a", "outcome", "complete")
	// At zero on the first step after the first stream entered, counted on the step at or after each end, sampled once after the last record,
	// absent while no process ran, and back from zero in the second process.
	if got, want := fmt.Sprint(minutes(complete), complete.V), "[0 1 2 3 7] [0 2 2 2 1]"; got != want {
		t.Fatalf("complete is %s, want %s", got, want)
	}
	if got := fmt.Sprint(complete.adj); got != "[0 0 0 0 2]" {
		t.Fatalf("the resets are %s, want the 2 the first process had counted", got)
	}
	if got := fmt.Sprint(find(t, series, seriesOutcomes, "tenant", "a", "outcome", "cut_before_content").V); got != "[0 0 0 1 0]" {
		t.Fatalf("cut_before_content is %s", got)
	}
	// An outcome that never happened is a series at zero and not a missing one.
	if got := fmt.Sprint(find(t, series, seriesOutcomes, "tenant", "a", "outcome", "engine_error").V); got != "[0 0 0 0 0]" {
		t.Fatalf("engine_error is %s", got)
	}
	// The other tenant's series begin with its own first stream.
	late := find(t, series, seriesOutcomes, "tenant", "b", "outcome", "client_left_late")
	if got := fmt.Sprint(minutes(late), late.V); got != "[2 3] [0 1]" {
		t.Fatalf("client_left_late is %s", got)
	}
	// A first content is counted when it was flushed, which is before its stream ended, and is in the bucket at exactly the bar and not after it.
	count, bucket := find(t, series, seriesCount, "model", "m"), find(t, series, seriesBucket, "model", "m")
	if tenant, has := count.Labels["tenant"]; has {
		t.Fatalf("the first content count names the tenant %q, and the gateway's histogram has no tenant", tenant)
	}
	if got := fmt.Sprintf("%v %v %s", count.V, bucket.V, bucket.Labels["le"]); got != "[1 2 2 2 1] [1 1 1 1 1] 1.5" {
		t.Fatalf("the first content count and bucket are %s", got)
	}
}

// A request whose model never resolved is counted under a series the gateway creates only as it counts.
// Prometheus then sees no zero before the first increment, so the replay must not give it one.
func TestAnUnresolvedModelHasOnlyTheSeriesTheGatewayCreated(t *testing.T) {
	p := &process{pod: "g0"}
	p.stream("a", "m", "complete", origin+minute, time.Second)
	p.stream("a", unresolvedModel, "caller_error", origin+2*minute, 0)
	p.stream("a", unresolvedModel, "caller_error", origin+4*minute, 0)
	p.stream("a", unresolvedModel, "refused", origin+6*minute, 0)
	p.stream("a", "m", "complete", origin+9*minute, time.Second)
	firstAt := map[string]int64{"caller_error": origin + 2*minute, "refused": origin + 6*minute}
	seen := 0
	for _, s := range mustSeries(t, p.process()) {
		if s.Labels["model"] != unresolvedModel {
			continue
		}
		seen++
		began, counted := firstAt[s.Labels["outcome"]]
		if s.Name != seriesOutcomes || !counted {
			t.Errorf("the replay made %s%v, which the gateway never creates", s.Name, s.Labels)
			continue
		}
		if s.T[0] != began/1e6 || s.V[0] != 1 {
			t.Errorf("%v begins at %d with %v, want its first sample already raised at %d", s.Labels, s.T[0], s.V[0], began/1e6)
		}
	}
	if seen != 2 {
		t.Errorf("%d series of the unresolved model, want the two outcomes that were counted", seen)
	}

	// Content under a model that never resolved is a line no gateway writes.
	p.stream("a", unresolvedModel, "complete", origin+7*minute, time.Second)
	if _, err := BuildSeries([]Process{p.process()}, replayConfig); err == nil {
		t.Error("first content under the unresolved model was replayed")
	}
}
