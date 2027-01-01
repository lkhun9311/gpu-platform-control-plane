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
	"encoding/json"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

var nan = math.NaN()

// every makes a replica's scrapes 30 s apart, the last one at 600, from one count each; a NaN is a scrape that failed.
func every(started float64, counts ...float64) []scrape {
	var out []scrape
	for i, count := range counts {
		if !math.IsNaN(count) {
			out = append(out, scrape{at: float64(600 - 30*(len(counts)-1-i)), started: started, admitted: count, counted: true, shared: 1})
		}
	}
	return out
}

func changed(scrapes []scrape, change func(i int, one *scrape)) []scrape {
	for i := range scrapes {
		change(i, &scrapes[i])
	}
	return scrapes
}

// The window is 480 to 600.
//
// Mutations that turn it red: leave out a start as a point; take a lower start difference, or any, for a restart; let the count alone say what a restart is;
// take an old count whole; divide by the window although the count rose over longer; call a count with nothing to compare with 0.
func TestARateFollowsTheCountFromOneKnownPointToTheNext(t *testing.T) {
	restart := func(at int, started float64) func(int, *scrape) {
		return func(i int, one *scrape) {
			if i >= at {
				one.started = started
			}
		}
	}
	for name, c := range map[string]struct {
		replicas [][]scrape
		want     float64 // NaN is a rate that is not known.
	}{
		"a steady count":                        {[][]scrape{every(0, 10, 25, 40, 55, 70)}, 30},
		"no request in the window":              {[][]scrape{every(0, 7, 7, 7, 7, 7)}, 0},
		"no count of the tenant":                {[][]scrape{changed(every(0, 0, 0, 0, 0, 0), func(_ int, one *scrape) { one.counted = false })}, nan},
		"the tenant's first burst":              {[][]scrape{changed(every(0, 0, 0, 0, 60, 60), func(i int, one *scrape) { one.counted = i > 2 })}, 30},
		"a first burst on a new replica":        {[][]scrape{every(530, 60, 60)}, 30},
		"a burst before the first scrape in it": {[][]scrape{every(0, 100, 160, 160, 160, 160)}, 30},
		"a burst as the window began":           {[][]scrape{every(0, 100, 160, 160, 160, 160, 160)}, 0},
		// 60 requests came somewhere in the 240 s between the two scrapes around the gap.
		"a gap in the scrapes":               {[][]scrape{every(0, 40, nan, nan, nan, nan, nan, nan, 100, 100)}, 15},
		"an old count after a long gap":      {[][]scrape{every(0, 90000, 90000)}, nan},
		"an old count with a zero before it": {[][]scrape{every(0, 0, 20)}, 10},
		// The new process took 60 and the old one had stopped at 60 too, and then at less.
		"a restart that reached the old count": {[][]scrape{changed(every(0, 60, 60, 60, 60, 60), restart(3, 545))}, 30},
		"a restart that passed the old count":  {[][]scrape{changed(every(0, 20, 20, 20, 60, 60), restart(3, 545))}, 30},
		"both sides of a restart":              {[][]scrape{changed(every(0, 30, 30, 60, 0, 60), restart(3, 550))}, 45},
		// The scrape of the old process is in the window, and all of the new one's came at once.
		"an old sample in the window before a restart": {[][]scrape{changed(every(0, 50, 50, 50, 50, 80), restart(4, 575))}, 40},
		"two restarts":                      {[][]scrape{changed(changed(every(0, 9, 9, 9, 9, 9), restart(2, 515)), restart(4, 580))}, 9},
		"a corrected clock":                 {[][]scrape{changed(every(0, 90000, 90000, 90000, 90000, 90000), restart(3, 9))}, 0},
		"a node's clock behind":             {[][]scrape{changed(every(0, 60, 60, 60, 60, 60), restart(3, 527))}, 30},
		"a replica that is gone":            {[][]scrape{every(0, 5, 5, 5, 5, 5), every(0, 9, 9, nan, nan, nan, nan, nan, nan)}, 0},
		"the sum over replicas":             {[][]scrape{every(0, 10, 25, 40, 55, 70), every(530, 20, 20)}, 40},
		"a sum with one that is not known":  {[][]scrape{every(0, 10, 25, 40, 55, 70), every(0, 900, 900)}, nan},
		"a fall without a start time":       {[][]scrape{changed(every(nan, 0, 90, 90, 90, 60), func(int, *scrape) {})}, 75},
		"a young process's corrected clock": {[][]scrape{changed(every(530, 60, 60, 60), restart(1, 530.5))}, 30},
		"a last scrape as the window began": {[][]scrape{every(0, 5, nan, nan, nan, nan)}, nan},
		"no replica":                        {nil, nan},
	} {
		got := nan
		if p := rateOf(c.replicas, 480).PerMinute; p != nil {
			got = *p
		}
		if got != c.want && !(math.IsNaN(got) && math.IsNaN(c.want)) {
			t.Errorf("%s: %v a minute, want %v", name, got, c.want)
		}
	}
}

// Mutations that turn it red: ask about the replicas of now only; pass over the count of decisions; read a closed replica's gauge; call one replica apart.
func TestReplicasThatEachAllowTheWholeLimitCountApart(t *testing.T) {
	memory := func(_ int, one *scrape) { one.shared = 0 }
	closed := func(_ int, one *scrape) { one.shared, one.closed = 0, true }
	alone := func(counts ...float64) []scrape {
		return changed(every(0, counts...), func(_ int, one *scrape) { one.alone = one.admitted })
	}
	fine := func() []scrape { return every(0, 1, 1, 1, 1, 1) }
	for name, c := range map[string]struct {
		replicas [][]scrape
		want     bool
	}{
		"one count in Redis":                 {[][]scrape{fine(), fine()}, false},
		"memory":                             {[][]scrape{changed(fine(), memory), changed(fine(), memory)}, true},
		"one replica in memory":              {[][]scrape{changed(fine(), memory)}, false},
		"a replica that was replaced":        {[][]scrape{changed(every(0, 1, 1, 1, nan, nan), memory), changed(every(560, 1, 1), memory)}, true},
		"a replica gone before the window":   {[][]scrape{changed(every(0, 1, 1, nan, nan, nan, nan, nan, nan), memory), changed(fine(), memory)}, false},
		"closed without Redis":               {[][]scrape{changed(fine(), closed), changed(fine(), closed)}, false},
		"alone between two scrapes":          {[][]scrape{fine(), alone(0, 0, 0, 5, 5)}, true},
		"alone before the first scrape":      {[][]scrape{fine(), alone(0, 5, 5, 5, 5)}, true},
		"alone long ago":                     {[][]scrape{fine(), alone(5, 5, 5, 5, 5)}, false},
		"alone at an unknown time":           {[][]scrape{fine(), alone(5, 5)}, true},
		"a new replica that decided alone":   {[][]scrape{fine(), changed(alone(3, 3), func(_ int, one *scrape) { one.started = 550 })}, true},
		"alone and the only one in the time": {[][]scrape{alone(0, 0, 0, 5, 5)}, false},
	} {
		if got := rateOf(c.replicas, 480).CountedApart; got != c.want {
			t.Errorf("%s: apart is %v, want %v", name, got, c.want)
		}
	}
}

// Every request of a made-up replica is known here, and so is which of them a scrape of their own process came after.
// The count has to be those of them that came after its last known point before the window, whatever restarts and missed scrapes lie between.
//
// Mutations that turn it red: each one of the first test.
func TestTheCountIsEveryRequestThatAScrapeSaw(t *testing.T) {
	restarts, unknown := 0, 0
	for seed := range uint64(20000) {
		r := rand.New(rand.NewPCG(seed, 1))
		const end = 1200.0
		from := end - rateWindow.Seconds()
		skew := float64(r.IntN(29) - 14)
		busy, falls := r.Float64()*0.5, r.Float64()*0.02
		started, count, missed := -float64(r.IntN(2000)), float64(r.IntN(3)*r.IntN(500)), 0
		if started == 0 || r.IntN(4) == 0 {
			started, count = float64(r.IntN(1150)), 0
		}
		type request struct{ at, started float64 }
		var requests []request
		var scrapes []scrape
		var of []float64 // The true start of the process behind each scrape.
		moved := 0.0
		for at := max(0, started); at < end; at++ {
			switch {
			case at > started+1 && r.Float64() < falls:
				started, count, moved = at+1+float64(r.IntN(5)), 0, 0
				restarts++
			case at >= started && r.Float64() < busy:
				count++
				requests = append(requests, request{at, started})
			}
			if int(at)%15 != 14 || at < started {
				continue
			}
			if missed == 0 && r.IntN(12) == 0 {
				missed = 1 + r.IntN(30)
			}
			if missed > 0 {
				missed--
				continue
			}
			// A correction moves the start time of a process that has run for long.
			if len(scrapes) > 0 && scrapes[len(scrapes)-1].at-started > 40 && r.IntN(20) == 0 {
				moved = float64(r.IntN(9) - 4)
			}
			if at > end-rateWindow.Seconds()-rateLookback.Seconds() {
				scrapes = append(scrapes, scrape{at: at + 0.5, started: started + skew + moved, admitted: count, counted: count > 0, shared: 1})
				of = append(of, started)
			}
		}
		if len(scrapes) == 0 || scrapes[len(scrapes)-1].at <= from {
			continue
		}
		rise, seconds, sure := grown(scrapes, func(one scrape) float64 { return one.admitted }, from)
		if !sure {
			unknown++
			if first := scrapes[0]; first.at <= from || first.admitted == 0 || first.started > from-rateLookback.Seconds() {
				t.Fatalf("seed %d: not sure although %+v says where the count began", seed, first)
			}
			continue
		}
		since := math.Inf(-1)
		for _, one := range scrapes {
			if one.at <= from {
				since = one.at
			}
		}
		want := 0.0
		for _, one := range requests {
			seen := false
			for i, s := range scrapes {
				seen = seen || s.at > one.at && s.at > from && of[i] == one.started
			}
			if one.at > since && seen {
				want++
			}
		}
		if rise != want {
			t.Fatalf("seed %d: %v requests, want %v of the scrapes %+v", seed, rise, want, scrapes)
		}
		if seconds < rateWindow.Seconds() || seconds > (rateWindow+rateLookback).Seconds()+clocksApart {
			t.Fatalf("seed %d: counted over %v s", seed, seconds)
		}
	}
	if restarts < 1000 || unknown < 100 {
		t.Errorf("%d restarts and %d counts of unknown age are too few to say anything", restarts, unknown)
	}
}

// Mutations that turn it red: join the metrics of two pods; drop the time of the question; take another program's start time for a gateway.
func TestTheScrapesOfAReplicaAreJoinedByTheirMoment(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	g := func(name, pod, extra, values string) string {
		return `{"metric":{"__name__":"` + name + `","namespace":"gw","pod":"` + pod + `"` + extra + `},"values":[` + values + `]}`
	}
	answer := func(series string) {
		s.answers[prometheusQueryPath] = says(`{"status":"success","data":{"resultType":"matrix","result":[` + series + `]}}`)
	}
	answer(g(sharedMetric, "a", "", `[1,"1"],[2,"0"]`) + "," + g(startMetric, "a", "", `[1,"0.5"],[2,"0.5"]`) + "," +
		g(admittedMetric, "a", `,"tenant":"team-a"`, `[2,"7"]`) + "," + g(aloneMetric, "a", `,"policy":"local"`, `[2,"3"]`) + "," +
		g(sharedMetric, "b", "", `[1,"0"]`) + "," + g(aloneMetric, "b", `,"policy":"closed"`, `[1,"9"]`) + "," + g(startMetric, "billing", "", `[1,"0"]`))
	got, err := r.server.gatewayScrapes(t.Context(), "team-a", r.server.now())
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b []scrape) int { return len(b) - len(a) })
	if len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 1 {
		t.Fatalf("the scrapes are %+v", got)
	}
	if one := got[0][1]; one != (scrape{at: 2, started: 0.5, admitted: 7, counted: true, shared: 0, alone: 3}) {
		t.Errorf("the second scrape of a is %+v", one)
	}
	if one := got[0][0]; one != (scrape{at: 1, started: 0.5, shared: 1}) {
		t.Errorf("the first scrape of a is %+v", one)
	}
	if one := got[1][0]; !one.closed || one.alone != 0 {
		t.Errorf("the scrape of b is %+v", one)
	}
	for name, body := range map[string]http.HandlerFunc{
		"an error":     says(`{"status":"error"}`),
		"a vector":     says(`{"status":"success","data":{"resultType":"vector","result":[]}}`),
		"no number":    says(`{"status":"success","data":{"resultType":"matrix","result":[` + g(sharedMetric, "a", "", `[1,"NaN"]`) + `]}}`),
		"no such pair": says(`{"status":"success","data":{"resultType":"matrix","result":[` + g(sharedMetric, "a", "", `["x","1"]`) + `]}}`),
	} {
		s.answers[prometheusQueryPath] = body
		if part := get[usagePanel](r, panelPath).Rate; part.Value != nil || part.Source.State == incident.Answered {
			b, _ := json.Marshal(part)
			t.Errorf("%s: the rate is %s", name, b)
		}
	}
}
