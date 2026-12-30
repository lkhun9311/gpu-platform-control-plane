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
	"maps"
	"slices"
	"testing"
	"time"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// both is the two gateway processes that ran before the release began.
var both = []string{"gw-a@1", "gw-b@1"}

// stillOpen is a whole reading of an epoch that picks are still credited to.
func stillOpen(epoch string, started, ok, failed, unjudged int64) Evidence {
	return evWith(counts(epoch, started, ok, failed, unjudged), func(e *Evidence) { e.Left = false })
}

// heldStep is the first step after its cohort passed, held because the budget is spent, with both processes on record.
func heldStep(t *testing.T) State {
	t.Helper()
	s := with(settling(), func(s *State) { s.Gateways = both })
	d := Decide(s, Inputs{Now: s.Since.Add(10 * time.Second), Candidate: cand, Budget: BudgetSpent, Gateways: both,
		Evidence: []Evidence{counts("r1.1", 100, 100, 0, 0), stillOpen("r1.2", 0, 0, 0, 0)}})
	if d.Action != ActionHold || d.Reason != ReasonBudgetSpent {
		t.Fatalf("the step did %s for %q, want a hold for the budget", d.Action, d.Reason)
	}
	return d.Next
}

// The requests of a hold are judged by the look for a failure alone.
// A reading that lost counts shows no failure, so a hold ends only on a reading that lost none.
//
// Mutation that turns this red: end a hold without asking whether both readings are whole.
func TestAHoldEndsOnlyOnAWholeReadingOfBothCohorts(t *testing.T) {
	held := heldStep(t)
	now := held.Since.Add(time.Minute)
	closed, open := counts("r1.1", 100, 100, 0, 0), stillOpen("r1.2", 30, 30, 0, 0)
	lost := func(e *Evidence) { e.Partial = true }
	for name, ev := range map[string][]Evidence{
		"a process of the cohort is gone, or a count went back": {evWith(closed, lost), evWith(open, lost)},
		"the open epoch lost counts":                            {closed, evWith(open, lost)},
		"the closed cohort lost counts":                         {evWith(closed, lost), open},
		"the open epoch was not read":                           {closed},
		"the closed cohort was not read":                        {open},
		"a process began inside the step":                       {closed, evWith(open, func(e *Evidence) { e.CoveredSince = held.StepSince.Add(time.Second) })},
		"nobody knows since when the counts run":                {evWith(closed, func(e *Evidence) { e.CoveredSince = time.Time{} }), open},
		"counts that cannot be":                                 {closed, evWith(open, func(e *Evidence) { e.OK = e.Started + 1 })},
	} {
		in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: both, Evidence: ev}
		if d := Decide(held, in); d.Action != ActionWait || d.Reason != ReasonEvidenceUnread || d.Next.Weight() != held.Weight() {
			t.Errorf("%s: the hold did %s for %q", name, d.Action, d.Reason)
		}
	}
	in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: both, Evidence: []Evidence{closed, open}}
	if d := Decide(held, in); d.Action != ActionAdvance {
		t.Fatalf("with both readings whole the hold did %s for %q", d.Action, d.Reason)
	}
	// The watch at 100 is held to the same.
	last := with(held, func(s *State) {
		s.Step, s.Judged, s.Seq = 2, 5, 6
		s.Verdicts = []VerdictRecord{{Step: 2, Verdict: VerdictPass}}
	})
	in.Evidence = []Evidence{counts("r1.5", 100, 100, 0, 0), evWith(stillOpen("r1.6", 30, 30, 0, 0), lost)}
	if d := Decide(last, in); d.Action != ActionWait || d.Reason != ReasonEvidenceUnread {
		t.Errorf("the watch at 100 with the open epoch not whole did %s for %q", d.Action, d.Reason)
	}
	in.Evidence = []Evidence{counts("r1.5", 100, 100, 0, 0), stillOpen("r1.6", 30, 30, 0, 0)}
	if d := Decide(last, in); d.Action != ActionComplete {
		t.Errorf("the watch at 100 with both readings whole did %s for %q", d.Action, d.Reason)
	}
}

// A process that begins to serve during a hold counts picks of the open epoch.
// Off the record it could go again and leave the others' counts to look whole.
//
// Mutation that turns this red: put no process on record during a hold.
func TestAProcessThatAppearsDuringAHoldGoesOnRecord(t *testing.T) {
	held := heldStep(t)
	now := held.Since.Add(time.Minute)
	whole := []Evidence{counts("r1.1", 100, 100, 0, 0), stillOpen("r1.2", 30, 30, 0, 0)}
	in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: append(slices.Clone(both), "gw-c@3"), Evidence: whole}
	d := Decide(held, in)
	if d.Action != ActionWitness || !slices.Equal(d.Next.Gateways, []string{"gw-a@1", "gw-b@1", "gw-c@3"}) {
		t.Fatalf("a new process during a hold = %s for %q, on record %v", d.Action, d.Reason, d.Next.Gateways)
	}
	if n := d.Next; n.Phase != PhaseHeld || n.Reason != held.Reason || !n.Since.Equal(held.Since) || n.Seq != held.Seq || n.Judged != held.Judged ||
		n.Weight() != held.Weight() || len(n.Verdicts) != len(held.Verdicts) {
		t.Errorf("putting it on record changed more: %+v", n)
	}
	// A replica that gave no answer goes on record under its Pod, as in a step.
	in.Gateways = append(slices.Clone(both), ProcessID("gw-d", UnreadProcess))
	if d := Decide(held, in); d.Action != ActionWitness || !slices.Contains(d.Next.Gateways, ProcessID("gw-d", UnreadProcess)) {
		t.Errorf("an unread replica during a hold = %s, on record %v", d.Action, d.Next.Gateways)
	}
	// A failure does not wait for it.
	in.Evidence, in.StableProof = []Evidence{stillOpen("r1.2", 40, 30, 10, 0)}, proven(now)
	if d := Decide(held, in); d.Action != ActionRollBack {
		t.Errorf("a failure beside a new process = %s", d.Action)
	}
}

// The reader remembers earlier counts in its own memory, which a restart of the controller empties.
// The record does not forget, so failures it has seen are missed when a later reading lacks them.
//
// Mutation that turns this red: take a reading for whole without comparing its failures with the record.
func TestFailuresThatWereReadAreMissedWhenALaterReadingLacksThem(t *testing.T) {
	held := heldStep(t)
	now := held.Since.Add(time.Minute)
	closed := counts("r1.1", 100, 100, 0, 0)
	in := Inputs{Now: now, Candidate: cand, Budget: BudgetSpent, Gateways: both, Evidence: []Evidence{closed, stillOpen("r1.2", 30, 29, 1, 0)}}
	d := Decide(held, in)
	if d.Action != ActionWitness || d.Reason != ReasonBudgetSpent || d.Next.Failures[cohort(cand.UID, "r1.2")][both[0]] != 1 || len(held.Failures) != 0 {
		t.Fatalf("a failure read during a hold = %s for %q, on record %v, and in the record that was given %v", d.Action, d.Reason, d.Next.Failures, held.Failures)
	}
	seen := d.Next
	if d := Decide(seen, in); d.Action != ActionWait || d.Reason != ReasonBudgetSpent {
		t.Fatalf("the same reading again = %s for %q", d.Action, d.Reason)
	}
	// The process counts from nothing again and the controller that read the failure is gone.
	in.Budget, in.CandidateProof = BudgetOK, candProven(now)
	in.Evidence = []Evidence{closed, stillOpen("r1.2", 12, 12, 0, 0)}
	if d := Decide(seen, in); d.Action != ActionWitness || d.Reason != ReasonEvidenceUnread || d.Next.Phase != PhaseHeld || d.Next.Weight() != held.Weight() {
		t.Errorf("with the failure gone from the reading the hold did %s for %q", d.Action, d.Reason)
	}
	in.Evidence = []Evidence{closed, stillOpen("r1.2", 40, 39, 1, 0)}
	d = Decide(seen, in)
	if d.Action != ActionAdvance || len(d.Next.Failures) != 0 {
		t.Errorf("with the failure in the reading the hold did %s for %q, and the next step begins with %v", d.Action, d.Reason, d.Next.Failures)
	}

	// The same holds inside a step: a failure read while the cohort was open is missed at its verdict.
	open := with(observing(), func(s *State) { s.Gateways = both })
	mid := t0.Add(30 * time.Second)
	d = Decide(open, Inputs{Now: mid, Candidate: cand, Budget: BudgetOK, Gateways: both, Evidence: []Evidence{stillOpen("r1.1", 30, 29, 1, 0)}})
	if d.Action != ActionWitness || d.Reason != ReasonObserving || d.Next.Failures[cohort(cand.UID, "r1.1")][both[0]] != 1 {
		t.Fatalf("a failure read in an open cohort = %s for %q, on record %v", d.Action, d.Reason, d.Next.Failures)
	}
	d = Decide(d.Next, Inputs{Now: t0.Add(time.Minute), Candidate: cand, Budget: BudgetOK, Gateways: both})
	if d.Action != ActionCloseEpoch || d.Next.Failures[cohort(cand.UID, "r1.1")][both[0]] != 1 {
		t.Fatalf("the end of the step = %s, with %v on record", d.Action, d.Next.Failures)
	}
	judge := d.Next.Since.Add(10 * time.Second)
	in = Inputs{Now: judge, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(judge), Gateways: both,
		Evidence: []Evidence{counts("r1.1", 100, 100, 0, 0), stillOpen("r1.2", 0, 0, 0, 0)}}
	if d := Decide(d.Next, in); d.Action != ActionWitness || d.Reason != ReasonSettling || d.Next.Phase != PhaseSettling || len(d.Next.Verdicts) != 0 {
		t.Errorf("a cohort whose failure is gone from the reading did %s for %q", d.Action, d.Reason)
	}
	in.Evidence[0] = counts("r1.1", 100, 99, 1, 0)
	if d := Decide(d.Next, in); d.Action != ActionAdvance {
		t.Errorf("a cohort read with its failure did %s for %q", d.Action, d.Reason)
	}
}

// The look that shows a loss may be the only one that does, because later picks raise the counts past what went missing.
//
// Mutation that turns this red: keep no loss on record.
func TestALossThatWasSeenOnceIsNeverMendedByLaterCounts(t *testing.T) {
	held := with(heldStep(t), func(s *State) { s.Failures = map[string]map[string]int64{s.Epoch(2): {both[0]: 3}} })
	now := held.Since.Add(time.Minute)
	closed, open := counts("r1.1", 100, 100, 0, 0), cohort(cand.UID, "r1.2")
	look := func(s State, budget BudgetState, e Evidence) Decision {
		return Decide(s, Inputs{Now: now, Candidate: cand, Budget: budget, CandidateProof: candProven(now), Gateways: both, Evidence: []Evidence{closed, e}})
	}
	for name, e := range map[string]Evidence{
		"fewer failures than the record holds":       stillOpen("r1.2", 30, 29, 1, 0),
		"the same failures, from the other process":  evWith(stillOpen("r1.2", 100, 97, 3, 0), func(e *Evidence) { e.FailedBy = map[string]int64{both[0]: 0, both[1]: 3} }),
		"fewer beside a process that gave no answer": evWith(stillOpen("r1.2", 30, 29, 1, 0), func(e *Evidence) { e.Partial, e.FailedBy = true, map[string]int64{both[0]: 1} }),
		"a count the reader saw go back":             evWith(stillOpen("r1.2", 100, 97, 3, 0), func(e *Evidence) { e.Partial, e.Back = true, true }),
		"both, with the budget still spent":          evWith(stillOpen("r1.2", 30, 29, 1, 0), func(e *Evidence) { e.Partial, e.Back = true, true }),
		"fewer failures beside a process that began": evWith(stillOpen("r1.2", 30, 29, 1, 0), func(e *Evidence) { e.CoveredSince = held.StepSince.Add(time.Second) }),
	} {
		d := look(held, BudgetSpent, e)
		if d.Action != ActionWitness || !slices.Equal(d.Next.Lost, []string{open}) || len(held.Lost) != 0 || d.Next.Phase != PhaseHeld {
			t.Errorf("%s: %s for %q, lost on record %v, and in the record that was given %v", name, d.Action, d.Reason, d.Next.Lost, held.Lost)
			continue
		}
		// The failures come back and more, the budget too, and the hold stays.
		if d = look(d.Next, BudgetOK, stillOpen("r1.2", 300, 296, 4, 0)); d.Action == ActionAdvance || d.Reason != ReasonEvidenceUnread || d.Next.Phase != PhaseHeld {
			t.Errorf("%s, then more failures than before: the hold did %s for %q", name, d.Action, d.Reason)
		}
	}
	// A process that gave no answer has not lost its failures, and the reading without them is not whole.
	unread := evWith(stillOpen("r1.2", 10, 10, 0, 0), func(e *Evidence) { e.Partial, e.FailedBy = true, map[string]int64{both[1]: 0} })
	if d := look(held, BudgetSpent, unread); d.Action != ActionWait || len(d.Next.Lost) != 0 {
		t.Errorf("a reading with a process unread: %s, lost on record %v", d.Action, d.Next.Lost)
	}
	unread.Partial = false
	if d := look(held, BudgetOK, unread); d.Action != ActionWait || d.Reason != ReasonEvidenceUnread || len(d.Next.Lost) != 0 {
		t.Errorf("a reading that lacks a process whose failures are on record: %s for %q, lost on record %v", d.Action, d.Reason, d.Next.Lost)
	}
	// Failures are kept for the processes on record only, so the record grows with nothing else.
	stranger := evWith(stillOpen("r1.2", 100, 95, 5, 0), func(e *Evidence) { e.FailedBy = map[string]int64{both[0]: 3, both[1]: 0, "gw-x@7": 2} })
	if d := look(held, BudgetSpent, stranger); d.Action != ActionWait || len(d.Next.Failures[open]) != 1 {
		t.Errorf("failures of a process that is not on record: %s, on record %v", d.Action, d.Next.Failures)
	}
	// A loss in a cohort is on record through its verdict, and gone with the step.
	lost := with(settling(), func(s *State) { s.Lost = []string{s.Epoch(1)} })
	judge := lost.Since.Add(10 * time.Second)
	in := Inputs{Now: judge, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(judge), Gateways: both,
		Evidence: []Evidence{closed, stillOpen("r1.2", 0, 0, 0, 0)}}
	if d := Decide(lost, in); d.Action != ActionWait || d.Reason != ReasonSettling {
		t.Errorf("a cohort with a loss on record did %s for %q", d.Action, d.Reason)
	}
	in.Now = lost.Since.Add(plan3.Grace + time.Second)
	if d := Decide(lost, in); d.Action != ActionFreeze || d.Verdict != VerdictNotEnough {
		t.Errorf("after the grace it did %s with %q", d.Action, d.Verdict)
	}
	if d := look(with(held, func(s *State) { s.Failures = nil }), BudgetOK, stillOpen("r1.2", 30, 30, 0, 0)); d.Action != ActionAdvance || d.Next.Lost != nil || d.Next.Failures != nil {
		t.Errorf("the next step begins with %v lost and %v failed, after %s", d.Next.Lost, d.Next.Failures, d.Action)
	}
}

// A step is left on the pass of its closed cohort, and the picks made since are in the open epoch.
//
// Mutation that turns this red: go on from a pass without asking for the reading of the open epoch.
func TestAStepIsNotLeftWithoutAWholeReadingOfTheOpenEpoch(t *testing.T) {
	first := with(settling(), func(s *State) { s.Gateways = both })
	last := with(first, func(s *State) { s.Step, s.Judged, s.Seq = 2, 5, 6 })
	for name, c := range map[string]struct {
		from         State
		closed, open string
		then         Action
	}{"in the middle": {first, "r1.1", "r1.2", ActionAdvance}, "at the end": {last, "r1.5", "r1.6", ActionComplete}} {
		now := c.from.Since.Add(10 * time.Second)
		pass := counts(c.closed, 100, 100, 0, 0)
		for why, ev := range map[string][]Evidence{
			"not read":              {pass},
			"read with counts lost": {pass, evWith(stillOpen(c.open, 5, 5, 0, 0), func(e *Evidence) { e.Partial = true })},
		} {
			in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: both, Evidence: ev}
			d := Decide(c.from, in)
			if d.Action != ActionHold || d.Reason != ReasonEvidenceUnread || d.Next.Weight() != c.from.Weight() || d.Next.Phase != PhaseHeld {
				t.Errorf("%s, the open epoch %s: the step did %s for %q", name, why, d.Action, d.Reason)
				continue
			}
			in.Evidence = []Evidence{pass, stillOpen(c.open, 5, 5, 0, 0)}
			if d = Decide(d.Next, in); d.Action != c.then {
				t.Errorf("%s, the open epoch %s and then whole: the step did %s for %q, want %s", name, why, d.Action, d.Reason, c.then)
			}
		}
		// A pass is not written down beside a reading that names no gateway process at all.
		in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now),
			Evidence: []Evidence{pass, stillOpen(c.open, 5, 5, 0, 0)}}
		if d := Decide(c.from, in); d.Action != ActionHold || d.Reason != ReasonEvidenceUnread {
			t.Errorf("%s, no process named: the step did %s for %q", name, d.Action, d.Reason)
		}
	}
}

// heldByThePreviousVersion is the record of a held step as the version before the failures were kept wrote it.
const heldByThePreviousVersion = `{"release":"r1","plan":{"steps":[{"weight":10,"observe":60000000000},{"weight":50,"observe":60000000000},{"weight":100,"observe":90000000000}],"minSamples":20,"maxErrorPermille":50,"grace":30000000000,"proofMaxAge":60000000000},"candidate":{"name":"m-canary","uid":"uid-c","digest":"dc"},"stable":{"name":"m","uid":"uid-s","digest":"ds"},"candidateArtifact":"rev-new","stableArtifact":"rev-old","stableReplicas":2,"phase":"held","step":0,"seq":2,"judged":1,"gateways":["gw-a@1","gw-b@1"],"stepSince":"2026-12-29T00:00:00Z","since":"2026-12-29T00:01:10Z","reason":"budget-spent","verdicts":[{"step":0,"weight":10,"epoch":"r1-821c0e2c.1","verdict":"pass","started":100,"ok":99,"failed":1,"unjudged":0,"at":"2026-12-29T00:01:10Z"}]}`

// A release that was held when the controller was replaced goes on under the new rules, from the record it has.
func TestARecordOfThePreviousVersionIsReadAndHeldToTheNewRules(t *testing.T) {
	d := &platformv1.InferenceDeployment{}
	d.Name, d.UID, d.Annotations = cand.Name, "uid-c", map[string]string{RecordAnnotation: heldByThePreviousVersion}
	s, has, err := ReadState(d)
	if err != nil || !has || s.Phase != PhaseHeld || s.Weight() != 10 || !slices.Equal(s.Gateways, both) || s.Failures != nil {
		t.Fatalf("ReadState = %+v, %v, %v", s, has, err)
	}
	now := s.Since.Add(time.Minute)
	in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: []string{"gw-a@1", "gw-b@2"},
		Evidence: []Evidence{evWith(counts("r1.1", 60, 60, 0, 0), func(e *Evidence) { e.Partial = true }), evWith(stillOpen("r1.2", 0, 0, 0, 0), func(e *Evidence) { e.Partial = true })}}
	// A gateway process was replaced during the hold: the old rules went on here.
	got := Decide(s, in)
	if got.Action != ActionWitness || !slices.Equal(got.Next.Gateways, []string{"gw-a@1", "gw-b@1", "gw-b@2"}) {
		t.Fatalf("a replaced process = %s, on record %v", got.Action, got.Next.Gateways)
	}
	if got = Decide(got.Next, in); got.Action != ActionWait || got.Reason != ReasonEvidenceUnread {
		t.Errorf("after it was recorded the hold did %s for %q", got.Action, got.Reason)
	}
	// With nothing lost it goes on, and the failure of its pass is on record on the way.
	in.Gateways, in.Evidence = both, []Evidence{counts("r1.1", 100, 99, 1, 0), stillOpen("r1.2", 8, 8, 0, 0)}
	if got = Decide(s, in); got.Action != ActionAdvance || got.Next.Step != 1 {
		t.Errorf("with both readings whole the hold did %s for %q", got.Action, got.Reason)
	}
	// What the new version writes is still a record the reader takes.
	after := throughJSON(t, with(s, func(s *State) {
		s.Failures, s.Lost = map[string]map[string]int64{s.Epoch(2): {both[0]: 3}}, []string{s.Epoch(1)}
	}))
	if len(after.Failures) != 1 || !maps.Equal(after.Failures[s.Epoch(2)], map[string]int64{both[0]: 3}) || !slices.Equal(after.Lost, []string{s.Epoch(1)}) {
		t.Errorf("the failures on record came back as %v, and the losses as %v", after.Failures, after.Lost)
	}
}

// What a look shows of a loss is kept whatever else is wrong with the look.
//
// Mutations that turn this red: read a count that went back only from rows whose counts can be, decide nothing at all while the clock is behind,
// and compare a cohort with nothing but the failures kept by process.
func TestALossIsRecordedFromALookThatDecidesNothingElse(t *testing.T) {
	held := with(heldStep(t), func(s *State) { s.Failures = map[string]map[string]int64{s.Epoch(2): {both[0]: 1}} })
	now := held.Since.Add(time.Minute)
	closed, open := counts("r1.1", 100, 100, 0, 0), cohort(cand.UID, "r1.2")
	back := func(e *Evidence) { e.Partial, e.Back = true, true }
	// The counts of the row cannot be, so it shows neither a pass nor a failure, and the reader still saw a count go back.
	odd := evWith(stillOpen("r1.2", 50, 60, 0, 0), back)
	in := Inputs{Now: now, Candidate: cand, Budget: BudgetSpent, Gateways: both, Evidence: []Evidence{closed, odd}}
	if d := Decide(held, in); d.Action != ActionWitness || !slices.Equal(d.Next.Lost, []string{open}) {
		t.Errorf("a count that went back in a row that cannot be: %s, lost on record %v", d.Action, d.Next.Lost)
	}
	// A clock behind the record moves no phase, and the witnesses of the look are written all the same.
	in.Now, in.Evidence = held.Since.Add(-time.Second), []Evidence{closed, evWith(stillOpen("r1.2", 30, 30, 0, 0), back)}
	in.Gateways = append(slices.Clone(both), "gw-c@3")
	d := Decide(held, in)
	if d.Action != ActionWitness || d.Reason != ReasonClockBehind || !slices.Equal(d.Next.Lost, []string{open}) || !slices.Contains(d.Next.Gateways, "gw-c@3") {
		t.Fatalf("a loss seen with the clock behind: %s for %q, lost %v, processes %v", d.Action, d.Reason, d.Next.Lost, d.Next.Gateways)
	}
	if n := d.Next; n.Phase != PhaseHeld || !n.Since.Equal(held.Since) || n.Seq != held.Seq || n.Reason != held.Reason || len(n.Verdicts) != len(held.Verdicts) {
		t.Errorf("with the clock behind more than the witnesses changed: %+v", n)
	}
	if d := Decide(d.Next, in); d.Action != ActionWait || d.Reason != ReasonClockBehind {
		t.Errorf("the same look again: %s for %q", d.Action, d.Reason)
	}

	// A cohort that passed with failures is held to them, also in a record that kept none by process.
	passed := with(heldStep(t), func(s *State) { s.Verdicts[len(s.Verdicts)-1].Failed = 2 })
	in = Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: both,
		Evidence: []Evidence{counts("r1.1", 100, 99, 1, 0), stillOpen("r1.2", 30, 30, 0, 0)}}
	if d := Decide(passed, in); d.Action == ActionAdvance || !slices.Contains(d.Next.Lost, cohort(cand.UID, "r1.1")) {
		t.Errorf("a cohort read with fewer failures than its pass: %s, lost on record %v", d.Action, d.Next.Lost)
	}
	in.Evidence[0] = counts("r1.1", 100, 98, 2, 0)
	if d := Decide(passed, in); d.Action != ActionWitness && d.Action != ActionAdvance || len(d.Next.Lost) != 0 {
		t.Errorf("a cohort read with the failures of its pass: %s, lost on record %v", d.Action, d.Next.Lost)
	}
}

// A replica that gives no answer once is a process the record names already, when it names a process of that Pod.
// Its stand-in would add a name for every Pod that was slow once, until the record is full and no reading is whole.
//
// Mutation that turns this red: put the stand-in of every unread replica on record.
func TestAnUnreadReplicaOfAPodOnRecordAddsNoName(t *testing.T) {
	open := observing()
	in := Inputs{Now: t0.Add(30 * time.Second), Candidate: cand, Budget: BudgetOK, Gateways: []string{"gw-a@1", ProcessID("gw-b", UnreadProcess)}}
	if d := Decide(open, in); d.Action != ActionWait || !slices.Equal(d.Next.Gateways, both) {
		t.Errorf("an unread replica of a Pod on record: %s, on record %v", d.Action, d.Next.Gateways)
	}
	// A Pod the record does not know is held by its stand-in, and a later process of a known Pod by its own name.
	in.Gateways = []string{"gw-a@1", "gw-b@1", ProcessID("gw-c", UnreadProcess)}
	if d := Decide(open, in); d.Action != ActionWitness || !slices.Contains(d.Next.Gateways, ProcessID("gw-c", UnreadProcess)) {
		t.Errorf("an unread replica of a Pod off the record: %s, on record %v", d.Action, d.Next.Gateways)
	}
	in.Gateways = []string{"gw-a@1", "gw-b@2"}
	if d := Decide(open, in); d.Action != ActionWitness || !slices.Equal(d.Next.Gateways, []string{"gw-a@1", "gw-b@1", "gw-b@2"}) {
		t.Errorf("a later process of a Pod on record: %s, on record %v", d.Action, d.Next.Gateways)
	}
}
