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
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// fleet is the gateway processes of one trace, and beside them what really happened.
//
// The oracle is the two sums below and nothing else.
// happened counts every failed pick of an epoch when it is made, and is never lowered.
// The processes hold what a reader can still be shown, which a restart, a Pod that leaves and a counter that starts again take away.
type fleet struct {
	gws      []gw
	happened map[string]int64
	pods     int
	// quietUntil is the last look in which a Pod's replica gives no answer.
	quietUntil map[string]int
}

// stillShown is the failed picks of an epoch that the processes of the fleet still hold.
func (f *fleet) stillShown(epoch string) int64 {
	var n int64
	for _, g := range f.gws {
		n += g.picks[epoch][2]
	}
	return n
}

func (f *fleet) join(startedAfter float64) *gw {
	f.pods++
	f.gws = append(f.gws, gw{pod: fmt.Sprintf("gw-%d", f.pods), start: startedAfter, picks: map[string][4]int64{}})
	return &f.gws[len(f.gws)-1]
}

// pick credits one pick of the candidate to a process, in the epoch that process is in.
func (f *fleet) pick(r *rand.Rand, failRate float64) {
	g := &f.gws[r.IntN(len(f.gws))]
	c := g.picks[g.current]
	c[0]++
	if r.Float64() < failRate {
		c[2]++
		f.happened[g.current]++
	} else {
		c[1]++
	}
	g.picks[g.current] = c
}

// A release must never leave a step, and so never complete, when a failure that happened in the step is not in the counts it was shown.
//
// Each trace runs the decision against the real reader of the gateways' counts, over gateway processes that this test moves.
// Between two looks one thing happens: picks, a process that starts again, a Pod that joins or leaves, a replica that gives no answer for a few looks,
// a counter that starts again in its process, the controller replaced, or the last two at once.
// A replica that gives no answer still serves, so a Pod can join, fail picks and leave without one look that read it.
// Only a counter that starts again before any look read what it held is left out, because no reader could tell that from a process that served nothing.
// The oracle does not ask the production code what is whole.
// It compares the failures that happened with the failures the processes still hold, at the moment a step is left.
//
// Mutations that turn this red, each run and seen: leave a step without asking for whole readings, take a partial reading for whole,
// keep no failures on record, keep no loss on record, and keep the failures of an epoch as one sum and not by process.
func TestNoStepIsLeftAfterAFailureThatHappenedWasLost(t *testing.T) {
	const traces = 3000
	plan := Plan{Steps: []Step{{50, 10 * time.Second}, {100, 10 * time.Second}}, MinSamples: 5, MaxErrorPermille: 400, Grace: 20 * time.Second, ProofMaxAge: time.Minute}
	tally := map[string]int{}
	for seed := range uint64(traces) {
		r := rand.New(rand.NewPCG(seed, 1203))
		f := &fleet{happened: map[string]int64{}, quietUntil: map[string]int{}}
		f.join(-3600)
		f.join(-3600)
		src := sourceOf(&f.gws)
		now := t0
		s, err := Begin("r1", plan, cand, stab, "rev-new", "rev-old", 2, candProven(now), 0, now)
		if err != nil {
			t.Fatal(err)
		}
		s.Gateways, _ = witnessOf(nil, []string{f.gws[0].id(), f.gws[1].id()})
		// How often a pick fails and how often the fleet changes are fixed for a trace, so that calm and rough traces both occur.
		failRate := []float64{0, 0.03, 0.1}[r.IntN(3)]
		rough := []int{0, 5, 20}[r.IntN(3)]
		spentUntil := 0
		var story []string
		lostIn := map[string]bool{}
		for tick := 1; tick <= 300 && !s.Over(); tick++ {
			now = now.Add(2 * time.Second)
			after := now.Sub(t0).Seconds()
			for i := range f.gws {
				f.gws[i].current = s.Epoch(s.Seq)
			}
			event := "picks"
			if r.IntN(100) < rough {
				event = []string{"restart", "join", "join unread", "leave", "unread", "counter", "controller", "counter and controller"}[r.IntN(8)]
			}
			i := r.IntN(len(f.gws))
			switch event {
			case "picks":
				for range 1 + r.IntN(30) {
					f.pick(r, failRate)
				}
			case "restart":
				f.gws[i].start, f.gws[i].picks = after, map[string][4]int64{}
			case "join", "join unread":
				g := f.join(after)
				g.current = s.Epoch(s.Seq)
				if event == "join unread" {
					f.quietUntil[g.pod] = tick + r.IntN(6)
				}
			case "leave":
				if len(f.gws) > 1 {
					f.gws = append(f.gws[:i:i], f.gws[i+1:]...)
				}
			case "unread":
				f.quietUntil[f.gws[i].pod] = tick + r.IntN(6)
			case "counter", "counter and controller":
				// Only a counter that the look before read: what it held is then known to somebody.
				if f.quietUntil[f.gws[i].pod] < tick-1 {
					f.gws[i].picks = map[string][4]int64{}
				}
			}
			for i := range f.gws {
				f.gws[i].down = tick <= f.quietUntil[f.gws[i].pod]
			}
			if strings.HasSuffix(event, "controller") {
				// A new controller has the record and none of the reader's memory.
				src, s = sourceOf(&f.gws), throughJSON(t, s)
			}
			if event != "picks" {
				story = append(story, fmt.Sprintf("%s: %s in %s", now.Sub(t0), event, s.Phase))
			}
			// A budget that is spent for a while keeps a passed step in a hold, where the fleet goes on changing.
			if spentUntil < tick && r.IntN(25) == 0 {
				spentUntil = tick + r.IntN(60)
			}
			in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), StableProof: proven(now)}
			if tick <= spentUntil {
				in.Budget = BudgetSpent
			}
			// The look is the driver's: the open epoch and the closed one, held to the processes on record.
			watched := []string{s.Epoch(s.Seq)}
			if s.Judged != 0 {
				watched = append(watched, s.Epoch(s.Judged))
			}
			if reading, err := src.Evidence(t.Context(), "ns", "m", cand.UID, watched, s.Gateways); err == nil {
				in.Evidence, in.Gateways = reading.Rows, reading.Gateways
			}
			for _, epoch := range watched {
				if f.happened[epoch] > f.stillShown(epoch) && !lostIn[epoch] {
					lostIn[epoch] = true
					tally["a loss while "+string(s.Phase)]++
				}
			}
			d := Decide(s, in)
			if d.Action == ActionAdvance || d.Action == ActionComplete {
				for _, epoch := range watched {
					if f.happened[epoch] != f.stillShown(epoch) {
						t.Fatalf("seed %d: %s from %s (%s) though %d failures happened in %s and the gateways hold %d\n%s\nrecord %s",
							seed, d.Action, s.Phase, s.Reason, f.happened[epoch], epoch, f.stillShown(epoch), strings.Join(story, "\n"), asJSON(t, s))
					}
				}
				tally[string(d.Action)+" from "+string(s.Phase)]++
			}
			if d.Action != ActionWait {
				s = d.Next
			}
		}
		end := string(s.Phase)
		for _, epoch := range []string{s.Epoch(s.Seq), s.Epoch(s.Judged)} {
			if lostIn[epoch] && s.Phase != PhaseCompleted {
				end += " with a loss in its last step"
				break
			}
		}
		tally["ended "+end]++
	}
	// A check whose traces never lose a failure, or never leave a step, would pass on anything.
	for _, want := range []string{"ended completed", "advance from settling", "advance from held", "complete from settling", "complete from held",
		"a loss while observing", "a loss while settling", "a loss while held", "ended held with a loss in its last step", "ended frozen with a loss in its last step"} {
		if tally[want] < 20 {
			t.Errorf("only %d traces reached %q of %v", tally[want], want, tally)
		}
	}
	t.Logf("%d traces: %v", traces, tally)
}
