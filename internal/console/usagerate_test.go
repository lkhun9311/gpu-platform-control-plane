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
	"fmt"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/incident"
)

var nan = math.NaN()

// every makes a replica's scrapes 30 s apart, the last one at 600, from one count each; a NaN is a scrape that failed.
func every(started float64, counts ...float64) []scrape {
	var out []scrape
	for i, count := range counts {
		if !math.IsNaN(count) {
			out = append(out, scrape{at: float64(600 - 30*(len(counts)-1-i)), started: started, admitted: count, counted: true, counts: true, shared: 1})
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
// take an old count whole; divide by the window although the count rose over longer; call a count with nothing to compare with 0;
// take a gateway that does not count for one that let nothing through, in the window or just before it.
func TestARateFollowsTheCountFromOneKnownPointToTheNext(t *testing.T) {
	restart := func(at int, started float64) func(int, *scrape) {
		return func(i int, one *scrape) {
			if i >= at {
				one.started = started
			}
		}
	}
	older := func(_ int, one *scrape) { one.counted, one.counts = false, false }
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
		"two restarts":                           {[][]scrape{changed(changed(every(0, 9, 9, 9, 9, 9), restart(2, 515)), restart(4, 580))}, 9},
		"a corrected clock":                      {[][]scrape{changed(every(0, 90000, 90000, 90000, 90000, 90000), restart(3, 9))}, 0},
		"a node's clock behind":                  {[][]scrape{changed(every(0, 60, 60, 60, 60, 60), restart(3, 527))}, 30},
		"a replica that is gone":                 {[][]scrape{every(0, 5, 5, 5, 5, 5), every(0, 9, 9, nan, nan, nan, nan, nan, nan)}, 0},
		"the sum over replicas":                  {[][]scrape{every(0, 10, 25, 40, 55, 70), every(530, 20, 20)}, 40},
		"a sum with one that is not known":       {[][]scrape{every(0, 10, 25, 40, 55, 70), every(0, 900, 900)}, nan},
		"a fall with the start time of long ago": {[][]scrape{every(0, 0, 90, 90, 90, 60)}, 75},
		"a young process's corrected clock":      {[][]scrape{changed(every(530, 60, 60, 60), restart(1, 530.5))}, 30},
		// The new process started within the window, so the time before that is none of its count's.
		"a restart after a gap":                   {[][]scrape{changed(every(0, 40, nan, nan, nan, nan, nan, nan, nan, 60, 60, 60, 60), restart(1, 485))}, 30},
		"a restart after a gap before the window": {[][]scrape{changed(every(0, 40, nan, nan, nan, nan, 60, 60, 60), restart(1, 420))}, 20},
		// By its node's clock the new process started 10 s before the old one's last scrape.
		"a restart over the window's begin with a clock behind": {[][]scrape{changed(every(0, 60, nan, 60, 60, 60, 60), restart(1, 440))}, 24},
		// One process with its clock put right, or two with the second as busy as the first: 60 requests or 120.
		"a young process that may have been replaced": {[][]scrape{changed(every(535, 60, 60, 60), restart(1, 540))}, nan},
		"the same with a lower count":                 {[][]scrape{changed(every(535, 60, 30, 30), restart(1, 545))}, 45},
		"the same with no count before":               {[][]scrape{changed(every(535, 0, 60, 60), restart(1, 545))}, 30},
		"the same before the window":                  {[][]scrape{changed(every(385, 60, 60, 60, 60, 60, 60, 60, 60), restart(1, 390))}, 0},
		"a last scrape as the window began":           {[][]scrape{every(0, 5, nan, nan, nan, nan)}, nan},
		"no replica":                                  {nil, nan},
		// An upgrade is under way, and nobody knows what the old replica let through.
		"a replica from before the counter":                 {[][]scrape{every(0, 10, 25, 40, 55, 70), changed(every(0, 0, 0, 0, nan, nan), older)}, nan},
		"the same with its last scrape as the window began": {[][]scrape{every(0, 10, 25, 40, 55, 70), changed(every(0, 0, nan, nan, nan, nan), older)}, nan},
		"the same a little before the window":               {[][]scrape{every(0, 10, 25, 40, 55, 70), changed(every(0, 0, nan, nan, nan, nan, nan), older)}, nan},
		"a replica from before the counter, gone":           {[][]scrape{every(0, 10, 25, 40, 55, 70), changed(every(0, 0, 0, nan, nan, nan, nan, nan, nan), older)}, 30},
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
	again := func(at int, started float64) func(int, *scrape) {
		return func(i int, one *scrape) {
			if i >= at {
				one.started = started
			}
		}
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
		"memory that began anew":             {[][]scrape{changed(changed(fine(), memory), again(3, 545))}, true},
		"memory that began anew before":      {[][]scrape{changed(changed(fine(), memory), again(1, 470))}, false},
		"Redis over a restart":               {[][]scrape{changed(fine(), again(3, 545))}, false},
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
			// A correction moves the start time of a process that runs.
			if r.IntN(20) == 0 {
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
			doubt := false
			for i, one := range scrapes[1:] {
				moved := math.Abs(one.started - scrapes[i].started)
				doubt = doubt || one.at > from && moved > startMoves && moved <= clocksApart && one.started > scrapes[i].at-clocksApart
			}
			if first := scrapes[0]; !doubt && (first.at <= from || first.admitted == 0 || first.started > from-rateLookback.Seconds()) {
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
		want, began := 0.0, from
		for _, one := range requests {
			seen, known := false, one.started
			for _, s := range scrapes {
				if s.at <= one.at {
					known = max(known, s.at)
				}
			}
			for i, s := range scrapes {
				seen = seen || s.at > one.at && s.at > from && of[i] == one.started
			}
			if one.at > since && seen {
				want++
				began = min(began, known)
			}
		}
		if rise != want {
			t.Fatalf("seed %d: %v requests, want %v of the scrapes %+v", seed, rise, want, scrapes)
		}
		// The time is from the last moment that was known before the first of them, give or take what the clocks are apart.
		if full := max(rateWindow.Seconds(), scrapes[len(scrapes)-1].at-began); seconds < rateWindow.Seconds() || math.Abs(seconds-full) > 20 {
			t.Fatalf("seed %d: counted over %v s and not %v, of the scrapes %+v", seed, seconds, full, scrapes)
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
		g(admittedMetric, "a", `,"tenant":"team-a"`, `[2,"7"]`) + "," + g(admittedMetric, "a", "", `[2,"0"]`) + "," + g(aloneMetric, "a", `,"policy":"local"`, `[2,"3"]`) + "," +
		g(sharedMetric, "b", "", `[1,"0"],[2,"0"]`) + "," + g(aloneMetric, "b", `,"policy":"closed"`, `[1,"9"]`) + "," +
		// The second scrape of b has no start time, and billing is no gateway.
		g(startMetric, "b", "", `[1,"0"]`) + "," + g(startMetric, "billing", "", `[1,"0"]`))
	got, _, _, err := r.server.gatewayScrapes(t.Context(), "team-a", r.server.now())
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b []scrape) int { return len(b) - len(a) })
	if len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 1 {
		t.Fatalf("the scrapes are %+v", got)
	}
	if one := got[0][1]; one != (scrape{at: 2, started: 0.5, admitted: 7, counted: true, counts: true, shared: 0, alone: 3}) {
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

// A count that stands still because nobody reads it is no count of no requests.
//
// Mutations that turn it red: leave out any of the three ways to be silent; take a replica that is gone, or another program, for a silent one;
// count from a try in place of an answer.
func TestTheRateIsNotKnownWhileAGatewayDoesNotAnswer(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	now := seconds(r.server.now())
	// Every 15 s from the first to the last of these seconds before now.
	line := func(name, pod, job, extra, value string, first, last int) string {
		var values []string
		for ago := first; ago >= last; ago -= 15 {
			values = append(values, fmt.Sprintf(`[%f,"%s"]`, now-float64(ago), value))
		}
		return fmt.Sprintf(`{"metric":{"__name__":"%s","namespace":"gw","pod":"%s","job":"%s"%s},"values":[%s]}`, name, pod, job, extra, strings.Join(values, ","))
	}
	gateway := func(pod string, last, tried int) string {
		const job = "gateway"
		return strings.Join([]string{line(sharedMetric, pod, job, "", "1", 405, last), line(startMetric, pod, job, "", "1000", 405, last),
			line(admittedMetric, pod, job, "", "0", 405, last), line(admittedMetric, pod, job, `,"tenant":"team-a"`, "7", 405, last), line(triedMetric, pod, job, "", "1", 405, tried)}, ",")
	}
	for name, c := range map[string]struct {
		series string
		known  bool
	}{
		"all answer":                         {gateway("a", 0, 0) + "," + gateway("b", 0, 0), true},
		"two scrapes were missed":            {gateway("a", 30, 0), true},
		"the only one is silent":             {gateway("a", 105, 0), false},
		"one of two is silent":               {gateway("a", 0, 0) + "," + gateway("b", 105, 0), false},
		"one was silent before the window":   {gateway("a", 0, 0) + "," + gateway("b", 300, 0), false},
		"one never answered":                 {gateway("a", 0, 0) + "," + line(triedMetric, "b", "gateway", "", "0", 405, 0), false},
		"one is starting":                    {gateway("a", 0, 0) + "," + line(triedMetric, "b", "gateway", "", "0", 30, 0), true},
		"one is gone":                        {gateway("a", 0, 0) + "," + gateway("b", 105, 75), true},
		"one failed for a time and is gone":  {gateway("a", 0, 0) + "," + gateway("b", 165, 75), true},
		"another program is silent":          {gateway("a", 0, 0) + "," + line(triedMetric, "x", "billing", "", "0", 405, 0), true},
		"Prometheus asked nobody for a time": {gateway("a", 60, 60), false},
	} {
		s.answers[prometheusQueryPath] = says(`{"status":"success","data":{"resultType":"matrix","result":[` + c.series + `]}}`)
		part := get[usagePanel](r, panelPath).Rate
		if part.Value == nil || part.Source.State != incident.Answered {
			t.Fatalf("%s: no answer: %+v", name, part.Source)
		}
		if (part.Value.PerMinute != nil) != c.known {
			t.Errorf("%s: the rate is known: %v, want %v", name, !c.known, c.known)
		}
	}
}

// Mutation that turns it red: end the window at the time of the question.
func TestALateScrapeDoesNotLowerTheRate(t *testing.T) {
	r, s := recordRig(t)
	r.signIn(tenantUser)
	now := seconds(r.server.now())
	for _, late := range []float64{0, 14, 16, 29} {
		var counts, ones, starts []string
		for i := range 20 {
			at := now - late - 15*float64(i)
			counts = append([]string{fmt.Sprintf(`[%f,"%d"]`, at, 9000-15*i)}, counts...)
			ones = append([]string{fmt.Sprintf(`[%f,"1"]`, at)}, ones...)
			starts = append([]string{fmt.Sprintf(`[%f,"1000"]`, at)}, starts...)
		}
		series := func(name, extra string, values []string) string {
			return fmt.Sprintf(`{"metric":{"__name__":"%s","pod":"a"%s},"values":[%s]}`, name, extra, strings.Join(values, ","))
		}
		s.answers[prometheusQueryPath] = says(`{"status":"success","data":{"resultType":"matrix","result":[` + series(sharedMetric, "", ones) + "," +
			series(startMetric, "", starts) + "," + series(admittedMetric, "", ones) + "," + series(admittedMetric, `,"tenant":"team-a"`, counts) + `]}}`)
		if p := get[usagePanel](r, panelPath).Rate.Value; p == nil || p.PerMinute == nil || math.Abs(*p.PerMinute-60) > 0.01 {
			t.Errorf("%v s late: the rate is %+v, want 60", late, p)
		}
	}
}
