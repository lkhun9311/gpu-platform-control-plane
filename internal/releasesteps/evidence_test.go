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
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// gw is one gateway process as a test describes it.
type gw struct {
	pod string
	// start is seconds after t0, and negative for a process older than the release.
	start float64
	// current is the epoch it credits now, and picks its started, ok, failed and unjudged counts by epoch.
	current string
	picks   map[string][4]int64
	// down fails the scrape, and body replaces it.
	down bool
	body string
	// model is the model whose epoch it names, and "m" when empty.
	model string
}

func (g gw) id() string { return ProcessID("uid-"+g.pod, startText(g.start)) }

func startText(after float64) string {
	return strconv.FormatFloat(float64(t0.Unix())+after, 'f', -1, 64)
}

func (g gw) scrape() string {
	if g.body != "" {
		return g.body
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# TYPE %s gauge\n%s %s\n", SeriesProcessStart, SeriesProcessStart, startText(g.start))
	if g.current != "" {
		fmt.Fprintf(&b, "# TYPE %s gauge\n%s{namespace=\"ns\",model=%q,epoch=%q} 1\n", SeriesStepEpoch, SeriesStepEpoch, cmp.Or(g.model, "m"), g.current)
	}
	if len(g.picks) > 0 {
		fmt.Fprintf(&b, "# TYPE %s counter\n", SeriesStepPicks)
	}
	for epoch, c := range g.picks {
		for i, outcome := range []string{OutcomeStarted, OutcomeOK, OutcomeFailed, OutcomeUnjudged} {
			fmt.Fprintf(&b, "%s{namespace=\"ns\",name=\"m-canary\",uid=%q,epoch=%q,outcome=%q} %d\n", SeriesStepPicks, cand.UID, epoch, outcome, c[i])
		}
	}
	return b.String()
}

// sourceOf reads from the processes the test changes between two readings.
func sourceOf(gws *[]gw) *GatewayEvidence {
	return &GatewayEvidence{
		Replicas: func(context.Context) ([]GatewayReplica, error) {
			var out []GatewayReplica
			for _, g := range *gws {
				out = append(out, GatewayReplica{Pod: g.pod, UID: "uid-" + g.pod, URL: "http://" + g.pod})
			}
			return out, nil
		},
		Scrape: func(_ context.Context, r GatewayReplica) (io.ReadCloser, error) {
			for _, g := range *gws {
				if g.pod == r.Pod && !g.down {
					return io.NopCloser(strings.NewReader(g.scrape())), nil
				}
			}
			return nil, errors.New("connection refused")
		},
	}
}

// passes says whether the row lets the first step of the release in settling() go on.
func passes(e Evidence) bool {
	return settling().passed(e)
}

func TestGatewayEvidenceIsWholeOnlyWithEveryProcessOfTheCohort(t *testing.T) {
	a := gw{pod: "a", start: -3600, current: "r1.2", picks: map[string][4]int64{"r1.1": {60, 60, 0, 0}, "r1.2": {5, 4, 0, 0}}}
	b := gw{pod: "b", start: -1800, current: "r1.2", picks: map[string][4]int64{"r1.1": {40, 38, 1, 1}}}
	both := []string{a.id(), b.id()}
	change := func(g gw, f func(*gw)) gw {
		g.picks = map[string][4]int64{"r1.1": g.picks["r1.1"], "r1.2": g.picks["r1.2"]}
		f(&g)
		return g
	}
	for _, c := range []struct {
		name      string
		gws       []gw
		witnessed []string
		pass      bool
		check     func(*testing.T, Reading)
	}{
		{"every process read, each has left, all older than the cohort", []gw{a, b}, both, true, func(t *testing.T, r Reading) {
			want := Evidence{Epoch: "r1.1", Backend: cand.UID, Started: 100, OK: 98, Failed: 1, Unjudged: 1, Left: true, CoveredSince: r.Rows[1].CoveredSince}
			got := r.Rows[1]
			// Each process that was read is named with its own failures, the one that reported none as well.
			//
			// Mutation that turns this red: leave the failures by process out of the row.
			if len(got.FailedBy) != 2 || got.FailedBy[both[0]]+got.FailedBy[both[1]] != 1 {
				t.Errorf("the failures by process = %v", got.FailedBy)
			}
			got.FailedBy = nil
			if !reflect.DeepEqual(got, want) || !got.CoveredSince.Equal(t0.Add(-30*time.Minute)) || !r.Whole || !slices.Equal(r.Gateways, both) {
				t.Errorf("reading = %+v", r)
			}
			// The open epoch is nobody's past yet.
			if open := r.Rows[0]; open.Epoch != "r1.2" || open.Started != 5 || open.Left {
				t.Errorf("the open epoch = %+v", open)
			}
		}},
		{"a replica that cannot be read", []gw{a, change(b, func(g *gw) { g.down = true })}, both, false, func(t *testing.T, r Reading) {
			if e := r.Rows[1]; !e.Partial || e.Left || r.Whole || e.Started != 60 {
				t.Errorf("reading = %+v", r)
			}
		}},
		{"a replica whose answer is no scrape", []gw{a, change(b, func(g *gw) { g.body = "<html>bad gateway</html>" })}, both, false, nil},
		{"a replica that does not say when it began", []gw{a, change(b, func(g *gw) { g.body = strings.Replace(b.scrape(), SeriesProcessStart+" ", "other ", 1) })}, both, false, nil},
		{"a replica that restarted inside the cohort", []gw{a, change(b, func(g *gw) { g.start, g.picks = 20, map[string][4]int64{"r1.1": {40, 40, 0, 0}} })}, both, false,
			func(t *testing.T, r Reading) {
				if e := r.Rows[1]; !e.Partial || !e.CoveredSince.Equal(t0.Add(20*time.Second)) {
					t.Errorf("row = %+v", e)
				}
			}},
		{"a replica that was replaced inside the cohort", []gw{a, {pod: "c", start: 20, current: "r1.2", picks: map[string][4]int64{"r1.1": {40, 40, 0, 0}}}}, both, false, nil},
		{"a replica that is gone and was not replaced", []gw{change(a, func(g *gw) { g.picks["r1.1"] = [4]int64{100, 100, 0, 0} })}, both, false, func(t *testing.T, r Reading) {
			if e := r.Rows[1]; !e.Partial || !e.Left || !r.Whole {
				t.Errorf("reading = %+v", r)
			}
		}},
		// Not on record, and older than the cohort: every pick of the cohort it made is in its counts.
		{"a replica nobody witnessed that began before the cohort", []gw{a, b}, []string{a.id()}, true, nil},
		{"a replica nobody witnessed that began inside the cohort", []gw{a, change(b, func(g *gw) { g.start = 1 })}, []string{a.id()}, false, nil},
		{"a replica nobody witnessed that cannot be read", []gw{a, change(b, func(g *gw) { g.down = true })}, []string{a.id()}, false, func(t *testing.T, r Reading) {
			if e := r.Rows[1]; !e.Partial || e.Left || !e.CoveredSince.IsZero() {
				t.Errorf("row = %+v", e)
			}
		}},
		{"no process on record for the cohort", []gw{a, b}, nil, false, nil},
		{"a record that names more processes than it holds", []gw{a, b}, append([]string{WitnessOverflow}, both...), false, nil},
		{"a replica that has not left the cohort", []gw{a, change(b, func(g *gw) { g.current = "r1.1" })}, both, false, func(t *testing.T, r Reading) {
			if e := r.Rows[1]; e.Partial || e.Left {
				t.Errorf("row = %+v", e)
			}
		}},
		{"a replica that names no epoch", []gw{a, change(b, func(g *gw) { g.current = "" })}, both, false, nil},
		{"a replica in a later epoch of another release", []gw{a, change(b, func(g *gw) { g.current = "r2.9" })}, both, false, nil},
		{"a replica in an earlier epoch", []gw{a, change(b, func(g *gw) { g.current = "r1.1" })}, both, false, nil},
		{"no gateway at all", nil, both, false, func(t *testing.T, r Reading) {
			if r.Whole || len(r.Rows) != 2 || r.Rows[1].Left || !r.Rows[1].CoveredSince.IsZero() {
				t.Errorf("reading = %+v", r)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := sourceOf(&c.gws).Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.2", "r1.1"}, c.witnessed)
			if err != nil {
				t.Fatal(err)
			}
			if got := passes(r.Rows[1]); got != c.pass {
				t.Errorf("the closed cohort passes = %v, want %v: %+v", got, c.pass, r.Rows[1])
			}
			if c.check != nil {
				c.check(t, r)
			}
		})
	}
}

func TestGatewayEvidenceCountsOnlyTheBackendAndNamespaceAsked(t *testing.T) {
	a := gw{pod: "a", start: -60, body: strings.Join([]string{
		"# TYPE " + SeriesProcessStart + " gauge", SeriesProcessStart + " " + startText(-60),
		"# TYPE " + SeriesStepEpoch + " gauge",
		// Another namespace has moved on, and this one has not.
		SeriesStepEpoch + `{namespace="other",model="m",epoch="r1.2"} 1`,
		SeriesStepEpoch + `{namespace="ns",model="m",epoch="r1.1"} 1`,
		"# TYPE " + SeriesStepPicks + " counter",
		pickLines("ns", cand.UID, "r1.1", 30, 30, 0, 0), pickLines("other", cand.UID, "r1.1", 500, 500, 0, 0),
		pickLines("ns", stab.UID, "r1.1", 700, 700, 0, 0), pickLines("ns", cand.UID, "r0.1", 900, 900, 0, 0), ""}, "\n")}
	gws := []gw{a}
	r, err := sourceOf(&gws).Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, []string{a.id()})
	if err != nil {
		t.Fatal(err)
	}
	if e := r.Rows[0]; e.Started != 30 || e.OK != 30 || e.Left {
		t.Errorf("row = %+v", e)
	}
}

func pickLines(ns, uid, epoch string, c ...int64) string {
	var lines []string
	for i, outcome := range []string{OutcomeStarted, OutcomeOK, OutcomeFailed, OutcomeUnjudged} {
		lines = append(lines, fmt.Sprintf("%s{namespace=%q,name=\"x\",uid=%q,epoch=%q,outcome=%q} %d", SeriesStepPicks, ns, uid, epoch, outcome, c[i]))
	}
	return strings.Join(lines, "\n")
}

// A process drops the counts of an epoch it left long ago, and what it then reports is no longer the cohort.
func TestGatewayEvidenceRemembersACountThatWentBack(t *testing.T) {
	gws := []gw{{pod: "a", start: -60, current: "r1.2", picks: map[string][4]int64{"r1.1": {50, 50, 0, 0}}}}
	src := sourceOf(&gws)
	read := func() Evidence {
		t.Helper()
		r, err := src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, []string{gws[0].id()})
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows[0]
	}
	if e := read(); !passes(e) || e.Back {
		t.Fatalf("the first reading does not pass: %+v", e)
	}
	// A process that gives no answer once leaves a partial reading, and nothing went back.
	gws[0].down = true
	if e := read(); !e.Partial || e.Back {
		t.Errorf("a process that gave no answer: %+v", e)
	}
	gws[0].down = false
	// Mutation that turns this red: mark the row partial only, as for a process that gave no answer.
	gws[0].picks = map[string][4]int64{"r1.1": {30, 30, 0, 0}}
	if e := read(); !e.Partial || !e.Back || passes(e) {
		t.Errorf("a count that went back: %+v", e)
	}
	// It stays so when the count climbs again, because the picks that were dropped are still missing.
	gws[0].picks = map[string][4]int64{"r1.1": {45, 45, 0, 0}}
	if e := read(); !e.Partial {
		t.Errorf("after the count rose again: %+v", e)
	}
	gws[0].picks = nil
	if e := read(); !e.Partial {
		t.Errorf("a row that is gone: %+v", e)
	}
	src.Forget("ns", cand.UID)
	gws[0].picks = map[string][4]int64{"r1.1": {20, 20, 0, 0}}
	if e := read(); e.Partial {
		t.Errorf("after the release was forgotten: %+v", e)
	}
}

func TestGatewayEvidenceRefusesWhatItCannotTellApart(t *testing.T) {
	src := &GatewayEvidence{Replicas: func(context.Context) ([]GatewayReplica, error) { return nil, errors.New("forbidden") }}
	if _, err := src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, nil); err == nil {
		t.Error("a list that failed gave a reading")
	}
	one := gw{pod: "a", start: -60, current: "r1.2"}
	src = &GatewayEvidence{
		Replicas: func(context.Context) ([]GatewayReplica, error) {
			return []GatewayReplica{{Pod: "a", UID: "uid-a", URL: "x"}, {Pod: "a2", UID: "uid-a", URL: "x"}}, nil
		},
		Scrape: func(context.Context, GatewayReplica) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader(one.scrape())), nil
		},
	}
	if _, err := src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, nil); err == nil {
		t.Error("two replicas that answer as one process gave a reading")
	}
	gws := []gw{one}
	src = sourceOf(&gws)
	src.Replicas = func(context.Context) ([]GatewayReplica, error) {
		return []GatewayReplica{{Pod: "a", UID: "uid-a"}}, nil
	}
	if r, err := src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, nil); err != nil || r.Whole || !slices.Equal(r.Gateways, []string{ProcessID("uid-a", UnreadProcess)}) {
		t.Errorf("a replica with no address: %+v, %v", r, err)
	}
}

func TestParseStepScrapeRefusesWhatItWouldHaveToGuess(t *testing.T) {
	good := gw{pod: "a", start: -60.5, current: "r1.2", picks: map[string][4]int64{"r1.1": {7, 4, 2, 1}}}.scrape()
	p, err := ParseStepScrape(strings.NewReader(good))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Picks[PickKey{"ns", cand.UID, "r1.1"}]; got != (PickCounts{7, 4, 2, 1}) || !slices.Equal(p.Current[ModelKey{"ns", "m"}], []string{"r1.2"}) ||
		!p.Start.Equal(t0.Add(-60500*time.Millisecond)) || p.StartText != startText(-60.5) {
		t.Errorf("parsed %+v", p)
	}
	row := SeriesStepPicks + `{namespace="ns",name="m-canary",uid="uid-c",epoch="r1.1",outcome="ok"} 4`
	for name, body := range map[string]string{
		"a count that is no whole number": strings.Replace(good, row, strings.TrimSuffix(row, "4")+"4.5", 1),
		"a count below zero":              strings.Replace(good, row, strings.TrimSuffix(row, "4")+"-1", 1),
		"a count that is not a number":    strings.Replace(good, row, strings.TrimSuffix(row, "4")+"NaN", 1),
		"a count past what a float holds": strings.Replace(good, row, strings.TrimSuffix(row, "4")+"1e17", 1),
		"an outcome nobody writes":        strings.Replace(good, `outcome="ok"`, `outcome="fine"`, 1),
		"a row without all four outcomes": strings.Replace(good, row+"\n", "", 1),
		"a row reported twice":            strings.Replace(good, row, row+"\n"+strings.Replace(row, `name="m-canary"`, `name="m-other"`, 1), 1),
		"a row for no object":             strings.ReplaceAll(good, `uid="uid-c"`, `uid=""`),
		"an epoch gauge that is not one":  strings.Replace(good, `epoch="r1.2"} 1`, `epoch="r1.2"} 0`, 1),
		"a start time of zero":            strings.Replace(good, SeriesProcessStart+" "+startText(-60.5), SeriesProcessStart+" 0", 1),
		"a start time that is no number":  strings.Replace(good, SeriesProcessStart+" "+startText(-60.5), SeriesProcessStart+" NaN", 1),
		"two start times":                 good + SeriesProcessStart + `{pod="b"} 5` + "\n",
		"counts typed as a gauge":         strings.Replace(good, "# TYPE "+SeriesStepPicks+" counter", "# TYPE "+SeriesStepPicks+" gauge", 1),
		"no scrape at all":                "",
	} {
		if p, err := ParseStepScrape(strings.NewReader(body)); err == nil {
			t.Errorf("%s was read as %+v", name, p)
		}
	}
}

func TestLaterOfReadsOnlyTheSameRelease(t *testing.T) {
	for _, c := range []struct {
		now, then string
		want      bool
	}{
		{"r1.2", "r1.1", true}, {"r1.10", "r1.9", true}, {"r1.1", "r1.1", false}, {"r1.1", "r1.2", false}, {"r2.5", "r1.1", false},
		{"r1.2", "r1", false}, {"", "r1.1", false}, {"r1.x", "r1.1", false}, {"a.b.3", "a.b.2", false}, {"r1-a.3", "r1-a.2", true},
	} {
		if got := laterOf(c.now, c.then); got != c.want {
			t.Errorf("laterOf(%q, %q) = %v", c.now, c.then, got)
		}
	}
}

// Two models of a namespace may be released under one release id, and each cohort is closed by its own model's epoch only.
func TestGatewayEvidenceReadsTheEpochOfTheModelAsked(t *testing.T) {
	// The process has left the cohort of another model's release of the same name, and still credits this model's.
	gws := []gw{{pod: "a", start: -60, current: "r1.2", model: "other", picks: map[string][4]int64{"r1.1": {50, 50, 0, 0}}}}
	r, err := sourceOf(&gws).Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, []string{gws[0].id()})
	if err != nil || r.Rows[0].Left || passes(r.Rows[0]) {
		t.Fatalf("another model's later epoch closed the cohort: %+v, %v", r, err)
	}
	gws[0].model = "m"
	if r, err = sourceOf(&gws).Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, []string{gws[0].id()}); err != nil || !passes(r.Rows[0]) {
		t.Fatalf("the model's own later epoch: %+v, %v", r, err)
	}
}

// A replica that is listed and gives no answer is on the reading by its Pod, so a cohort it may have counted for is held to it.
func TestGatewayEvidenceNamesAReplicaItCouldNotRead(t *testing.T) {
	a := gw{pod: "a", start: -60, current: "r1.2", picks: map[string][4]int64{"r1.1": {50, 50, 0, 0}}}
	b := gw{pod: "b", start: -60, current: "r1.2", down: true}
	gws := []gw{a, b}
	src := sourceOf(&gws)
	r, err := src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, []string{a.id()})
	unread := ProcessID("uid-b", UnreadProcess)
	if err != nil || r.Whole || !slices.Equal(r.Gateways, []string{a.id(), unread}) {
		t.Fatalf("with b unread: %+v, %v", r, err)
	}
	witnessed := []string{a.id(), unread}
	// The replica is gone at the verdict: whatever it counted is lost, and the cohort does not pass.
	gws = []gw{a}
	if r, _ = src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, witnessed); passes(r.Rows[0]) || !r.Rows[0].Partial {
		t.Errorf("after the unread replica was gone: %+v", r.Rows[0])
	}
	// Another Pod does not stand in for it.
	gws = []gw{a, {pod: "c", start: -60, current: "r1.2"}}
	if r, _ = src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, witnessed); passes(r.Rows[0]) {
		t.Errorf("with another Pod in its place: %+v", r.Rows[0])
	}
	// It answers at the verdict, older than the cohort and with its counts: nothing is missing.
	b.down, b.picks = false, map[string][4]int64{"r1.1": {10, 10, 0, 0}}
	gws = []gw{a, b}
	if r, _ = src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, witnessed); !passes(r.Rows[0]) || r.Rows[0].Started != 60 {
		t.Errorf("once it answered: %+v", r.Rows[0])
	}
}

// A process that was not read in one look is held to what it said before that look.
func TestGatewayEvidenceKeepsTheCountsOfAProcessItDidNotReadOnce(t *testing.T) {
	gws := []gw{{pod: "a", start: -60, current: "r1.2", picks: map[string][4]int64{"r1.1": {100, 100, 0, 0}}}}
	src := sourceOf(&gws)
	read := func() Evidence {
		t.Helper()
		r, err := src.Evidence(t.Context(), "ns", "m", cand.UID, []string{"r1.1"}, []string{gws[0].id()})
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows[0]
	}
	if e := read(); !passes(e) {
		t.Fatalf("the first reading does not pass: %+v", e)
	}
	gws[0].down = true
	if e := read(); passes(e) {
		t.Fatalf("an unread process passed: %+v", e)
	}
	gws[0].down, gws[0].picks = false, map[string][4]int64{"r1.1": {50, 50, 0, 0}}
	if e := read(); !e.Partial || passes(e) {
		t.Errorf("a count that went back across a look that failed: %+v", e)
	}
}
