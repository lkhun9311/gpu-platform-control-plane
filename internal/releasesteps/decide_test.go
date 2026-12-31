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
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

var (
	t0    = time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	cand  = Identity{Name: "m-canary", UID: "uid-c", Digest: "dc"}
	stab  = Identity{Name: "m", UID: "uid-s", Digest: "ds"}
	plan3 = Plan{Steps: []Step{{10, time.Minute}, {50, time.Minute}, {100, 5 * time.Minute}},
		MinSamples: 20, MaxErrorPermille: 50, Grace: 30 * time.Second, ProofMaxAge: time.Minute}
)

// observing is a release in its first step, begun at t0 before the two gateway processes that ran then.
func observing() State {
	return State{Release: "r1", Plan: plan3, Candidate: cand, Stable: stab, CandidateArtifact: "rev-new", StableArtifact: "rev-old", StableReplicas: 2,
		Phase: PhaseObserving, Step: 0, Seq: 1, StepSince: t0, Since: t0, Gateways: both}
}

// settling is the same release with its first cohort closed a minute after t0.
func settling() State {
	s := observing()
	s.Phase, s.Judged, s.Seq, s.Since = PhaseSettling, 1, 2, t0.Add(time.Minute)
	return s
}

func with(s State, change func(*State)) State {
	change(&s)
	return s
}

// counts is evidence of the candidate that every gateway covered from before the release and has left.
// cohort is the full name of an epoch the tests write in short, "r1.2" for the second of release r1, of one candidate object.
func cohort(uid, short string) string {
	release, seq, _ := strings.Cut(short, ".")
	n, err := strconv.Atoi(seq)
	if err != nil {
		panic(err)
	}
	return State{Release: release, Candidate: Identity{UID: uid}}.Epoch(n)
}

// Both processes were read, and the first of them reported every failure.
func counts(epoch string, started, ok, failed, unjudged int64) Evidence {
	return Evidence{Epoch: cohort(cand.UID, epoch), Backend: cand.UID, Started: started, OK: ok, Failed: failed, Unjudged: unjudged,
		Left: true, CoveredSince: t0.Add(-time.Hour), FailedBy: map[string]int64{both[0]: failed, both[1]: 0}}
}

func evWith(e Evidence, change func(*Evidence)) Evidence {
	change(&e)
	return e
}

// proven is a proof of the old revision that holds at now.
func proven(now time.Time) *Proof {
	return &Proof{Target: stab, Artifact: "rev-old", Answering: 2, Covered: true, CheckedAt: now.Add(-time.Second)}
}

// candProven is a proof that the candidate still answers with what it was released as.
func candProven(now time.Time) *Proof {
	return &Proof{Target: cand, Artifact: "rev-new", Answering: 1, Covered: true, CheckedAt: now.Add(-time.Second)}
}

func proofWith(now time.Time, change func(*Proof)) *Proof {
	p := proven(now)
	change(p)
	return p
}

func TestDecide(t *testing.T) {
	mid, end := t0.Add(30*time.Second), t0.Add(time.Minute)
	judge := t0.Add(70 * time.Second)
	late := t0.Add(time.Minute + 31*time.Second)
	bad := counts("r1.1", 40, 30, 10, 0)
	good := counts("r1.1", 100, 100, 0, 0)
	held := with(settling(), func(s *State) {
		s.Phase, s.Reason = PhaseHeld, ReasonBudgetSpent
		s.Verdicts = []VerdictRecord{{Step: 0, Weight: 10, Epoch: cohort(cand.UID, "r1.1"), Verdict: VerdictPass, Started: 100, OK: 95, Failed: 5}}
	})
	due := with(observing(), func(s *State) {
		s.Phase, s.RollbackDue, s.Cause, s.Reason = PhaseFrozen, true, ReasonErrorRate, ReasonUnproven
	})
	lastStep := with(settling(), func(s *State) { s.Step, s.Judged, s.Seq = 2, 5, 6 })
	in := func(now time.Time, budget BudgetState, proof *Proof, ev ...Evidence) Inputs {
		// The epochs that are open in the records of this table are read whole and without a pick, unless a row reads them otherwise.
		for _, open := range []string{"r1.2", "r1.6"} {
			if !slices.ContainsFunc(ev, func(e Evidence) bool { return e.Epoch == cohort(cand.UID, open) }) {
				ev = append(ev, stillOpen(open, 0, 0, 0, 0))
			}
		}
		return Inputs{Now: now, Candidate: cand, Evidence: ev, Budget: budget, StableProof: proof, CandidateProof: candProven(now), Gateways: both}
	}
	rows := []struct {
		name    string
		s       State
		in      Inputs
		action  Action
		verdict Verdict
		reason  string
		check   func(*testing.T, State)
	}{
		{"observing: healthy counts before the step ends change nothing", observing(), in(mid, BudgetOK, nil, good), ActionWait, VerdictNone, ReasonObserving, nil},
		{"observing: a pass is not read from an open cohort, however long it lasted", observing(), in(end.Add(-time.Nanosecond), BudgetOK, nil, good), ActionWait, VerdictNone, ReasonObserving, nil},
		{"observing: the step ends by closing its cohort at the same weight", observing(), in(end, BudgetOK, nil, good), ActionCloseEpoch, VerdictNone, ReasonSettling,
			func(t *testing.T, n State) {
				if n.Phase != PhaseSettling || n.Judged != 1 || n.Seq != 2 || n.Step != 0 || n.Weight() != 10 || !n.Since.Equal(end) || !n.StepSince.Equal(t0) {
					t.Errorf("next = %+v", n)
				}
			}},
		{"observing: a failure with the old revision proven rolls back", observing(), in(mid, BudgetOK, proven(mid), bad), ActionRollBack, VerdictFail, ReasonErrorRate,
			func(t *testing.T, n State) {
				if n.Phase != PhaseRolledBack || n.Weight() != 0 || n.Seq != 2 || n.Affected() != 10 || len(n.Verdicts) != 1 || n.Verdicts[0].Failed != 10 {
					t.Errorf("next = %+v, affected %d", n, n.Affected())
				}
			}},
		{"observing: a failure with no proof freezes at the weight and owes a rollback", observing(), in(mid, BudgetOK, nil, bad), ActionFreeze, VerdictFail, ReasonUnproven,
			func(t *testing.T, n State) {
				if n.Phase != PhaseFrozen || !n.RollbackDue || n.Cause != ReasonErrorRate || n.Weight() != 10 || n.Seq != 1 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"observing: a spent budget does not stop a rollback", observing(), in(mid, BudgetSpent, proven(mid), bad), ActionRollBack, VerdictFail, ReasonErrorRate, nil},
		{"observing: two failures of three already exceed what the smallest passing cohort allows", observing(), in(mid, BudgetOK, proven(mid), counts("r1.1", 3, 1, 2, 0)), ActionRollBack, VerdictFail, ReasonErrorRate, nil},
		{"observing: one failure of three does not, and goes on record", observing(), in(mid, BudgetOK, proven(mid), counts("r1.1", 3, 2, 1, 0)), ActionWitness, VerdictNone, ReasonObserving,
			func(t *testing.T, n State) {
				if n.Phase != PhaseObserving || n.Seq != 1 || n.Weight() != 10 || n.Failures[cohort(cand.UID, "r1.1")][both[0]] != 1 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"observing: failures of an earlier release's epoch are refused", observing(), in(mid, BudgetOK, proven(mid), counts("r0.1", 40, 30, 10, 0)), ActionWait, VerdictNone, ReasonObserving, nil},
		{"observing: failures of another backend are refused", observing(), in(mid, BudgetOK, proven(mid), evWith(bad, func(e *Evidence) { e.Backend = stab.UID })), ActionWait, VerdictNone, ReasonObserving, nil},
		{"observing: counts that cannot be are refused", observing(), in(mid, BudgetOK, proven(mid), counts("r1.1", 5, 0, 10, 0)), ActionWait, VerdictNone, ReasonObserving, nil},
		{"observing: negative counts are refused", observing(), in(mid, BudgetOK, proven(mid), counts("r1.1", 40, -10, 50, 0)), ActionWait, VerdictNone, ReasonObserving, nil},
		{"observing: a partial reading can still show a failure", observing(), in(mid, BudgetOK, proven(mid), evWith(bad, func(e *Evidence) { e.Partial, e.Left = true, false })), ActionRollBack, VerdictFail, ReasonErrorRate, nil},
		{"observing: a candidate with another digest has failed", observing(), Inputs{Now: mid, Candidate: Identity{Name: cand.Name, UID: cand.UID, Digest: "other"}, Budget: BudgetOK, StableProof: proven(mid), Evidence: []Evidence{good}}, ActionRollBack, VerdictFail, ReasonCandidateChanged, nil},
		{"observing: a candidate that is gone has failed", observing(), Inputs{Now: mid, Budget: BudgetOK, Evidence: []Evidence{good}}, ActionFreeze, VerdictFail, ReasonUnproven, nil},
		{"observing: a clock behind the record decides nothing", observing(), in(t0.Add(-time.Second), BudgetOK, proven(mid), good), ActionWait, VerdictNone, ReasonClockBehind, nil},
		{"observing: a clock behind the record does not judge a failure, and keeps the failures it read", observing(), in(t0.Add(-time.Second), BudgetOK, proven(mid), bad), ActionWitness, VerdictNone, ReasonClockBehind,
			func(t *testing.T, n State) {
				if n.Phase != PhaseObserving || n.Weight() != 10 || len(n.Verdicts) != 0 || n.Failures[cohort(cand.UID, "r1.1")][both[0]] != 10 {
					t.Errorf("next = %+v", n)
				}
			}},

		{"settling: a closed cohort that passes moves to the next weight", settling(), in(judge, BudgetOK, nil, good), ActionAdvance, VerdictPass, "",
			func(t *testing.T, n State) {
				if n.Phase != PhaseObserving || n.Step != 1 || n.Weight() != 50 || n.Seq != 3 || n.Judged != 0 || !n.StepSince.Equal(judge) || len(n.Verdicts) != 1 || n.Verdicts[0].Verdict != VerdictPass || n.Verdicts[0].Epoch != cohort(cand.UID, "r1.1") {
					t.Errorf("next = %+v", n)
				}
			}},
		{"settling: exactly the allowed share of failures passes", settling(), in(judge, BudgetOK, nil, counts("r1.1", 100, 95, 5, 0)), ActionAdvance, VerdictPass, "", nil},
		{"settling: one more failure fails", settling(), in(judge, BudgetOK, proven(judge), counts("r1.1", 100, 94, 6, 0)), ActionRollBack, VerdictFail, ReasonErrorRate, nil},
		{"settling: unjudged picks are in neither side", settling(), in(judge, BudgetOK, nil, counts("r1.1", 100, 20, 0, 80)), ActionAdvance, VerdictPass, "", nil},
		{"settling: a pass with the budget spent is held at the weight", settling(), in(judge, BudgetSpent, nil, good), ActionHold, VerdictPass, ReasonBudgetSpent,
			func(t *testing.T, n State) {
				if n.Phase != PhaseHeld || n.Step != 0 || n.Seq != 2 || n.Weight() != 10 || len(n.Verdicts) != 1 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"settling: a pass with the budget unknown is held", settling(), in(judge, BudgetUnknown, nil, good), ActionHold, VerdictPass, ReasonBudgetUnknown, nil},
		{"settling: a budget state nobody defined is unknown", settling(), in(judge, BudgetState("fine"), nil, good), ActionHold, VerdictPass, ReasonBudgetUnknown, nil},
		{"settling: no pass while a gateway has not left the cohort", settling(), in(judge, BudgetOK, nil, evWith(good, func(e *Evidence) { e.Left = false })), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: no pass from a partial reading", settling(), in(judge, BudgetOK, nil, evWith(good, func(e *Evidence) { e.Partial = true })), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: no pass from a gateway that started after the cohort opened", settling(), in(judge, BudgetOK, nil, evWith(good, func(e *Evidence) { e.CoveredSince = t0.Add(time.Second) })), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: no pass when nobody knows since when the counts run", settling(), in(judge, BudgetOK, nil, evWith(good, func(e *Evidence) { e.CoveredSince = time.Time{} })), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: no pass below the smallest cohort", settling(), in(judge, BudgetOK, nil, counts("r1.1", 19, 19, 0, 0)), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: open requests count against the pass", settling(), in(judge, BudgetOK, nil, counts("r1.1", 100, 90, 0, 0)), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: a few open requests within the allowed share pass", settling(), in(judge, BudgetOK, nil, counts("r1.1", 100, 97, 0, 0)), ActionAdvance, VerdictPass, "", nil},
		{"settling: the next epoch's counts are not the cohort's", settling(), in(judge, BudgetOK, nil, counts("r1.2", 100, 100, 0, 0)), ActionWait, VerdictNone, ReasonSettling, nil},
		{"settling: open requests at the end of the grace freeze and do not roll back", settling(), in(late, BudgetOK, proven(late), counts("r1.1", 100, 90, 0, 0)), ActionFreeze, VerdictNotEnough, ReasonNotEnough,
			func(t *testing.T, n State) {
				if n.Phase != PhaseFrozen || n.RollbackDue || n.Weight() != 10 || n.Seq != 2 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"settling: metrics that disappeared freeze at the end of the grace", settling(), in(late, BudgetOK, proven(late)), ActionFreeze, VerdictNotEnough, ReasonNotEnough, nil},
		{"settling: a small cohort freezes at the end of the grace", settling(), in(late, BudgetOK, proven(late), counts("r1.1", 19, 19, 0, 0)), ActionFreeze, VerdictNotEnough, ReasonNotEnough, nil},
		{"settling: a pass that arrives in the last moment of the grace still counts", settling(), in(late.Add(-time.Second), BudgetOK, nil, good), ActionAdvance, VerdictPass, "", nil},
		{"settling: a failure in the epoch that followed the cohort rolls back, with both cohorts on record", settling(), in(judge, BudgetOK, proven(judge), counts("r1.1", 100, 97, 3, 0), counts("r1.2", 40, 30, 10, 0)), ActionRollBack, VerdictFail, ReasonErrorRate,
			func(t *testing.T, n State) {
				if len(n.Verdicts) != 2 || n.Verdicts[1].Verdict != VerdictFail || n.Affected() != 13 {
					t.Errorf("affected %d of %+v, want 3 of the closed cohort and 10 of the open one", n.Affected(), n.Verdicts)
				}
			}},
		{"settling: the watch at 100 completes on a pass", lastStep, in(judge, BudgetOK, nil, counts("r1.5", 100, 100, 0, 0)), ActionComplete, VerdictPass, "",
			func(t *testing.T, n State) {
				if n.Phase != PhaseCompleted || n.Weight() != 100 || n.Step != 2 || n.Seq != 6 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"settling: a failure after 100 rolls back", lastStep, in(judge, BudgetOK, proven(judge), counts("r1.5", 100, 80, 20, 0)), ActionRollBack, VerdictFail, ReasonErrorRate, nil},
		{"settling: the watch does not complete while the budget is spent", lastStep, in(judge, BudgetSpent, nil, counts("r1.5", 100, 100, 0, 0)), ActionHold, VerdictPass, ReasonBudgetSpent, nil},

		{"held: goes on when the budget is ok, without a second verdict", held, in(late.Add(time.Hour), BudgetOK, nil, counts("r1.1", 100, 95, 5, 0)), ActionAdvance, VerdictNone, "",
			func(t *testing.T, n State) {
				if n.Step != 1 || n.Seq != 3 || n.Phase != PhaseObserving || len(n.Verdicts) != 1 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"held: stays while the budget is spent, also with no evidence left", held, in(late.Add(time.Hour), BudgetSpent, nil), ActionWait, VerdictNone, ReasonBudgetSpent, nil},
		{"held: reports the budget as it is now", held, in(late, BudgetUnknown, nil), ActionWait, VerdictNone, ReasonBudgetUnknown, nil},
		{"held: a failure in the open epoch still rolls back", held, in(late, BudgetOK, proven(late), counts("r1.2", 40, 30, 10, 0)), ActionRollBack, VerdictFail, ReasonErrorRate, nil},
		{"held: a later failure in the cohort that passed is counted once with its pass", held, in(late, BudgetOK, proven(late), evWith(counts("r1.1", 100, 92, 8, 0), func(e *Evidence) { e.Partial = true })), ActionRollBack, VerdictFail, ReasonErrorRate,
			func(t *testing.T, n State) {
				// The pass, the reading of the open epoch beside the failure, and the failure.
				if len(n.Verdicts) != 3 || n.Affected() != 8 {
					t.Errorf("affected %d of %+v, want the cohort's 8 failures once", n.Affected(), n.Verdicts)
				}
			}},

		{"frozen, rollback due: rolls back once the proof arrives", due, in(late, BudgetOK, proven(late)), ActionRollBack, VerdictNone, ReasonErrorRate,
			func(t *testing.T, n State) {
				if n.Phase != PhaseRolledBack || n.RollbackDue || n.Weight() != 0 || n.Seq != 2 {
					t.Errorf("next = %+v", n)
				}
			}},
		{"frozen, rollback due: waits without it", due, in(late, BudgetOK, nil, good), ActionWait, VerdictNone, ReasonUnproven, nil},
		{"frozen for want of evidence: nothing moves it, not a failure with a proof either", with(settling(), func(s *State) { s.Phase, s.Reason = PhaseFrozen, ReasonNotEnough }), in(late, BudgetOK, proven(late), bad, good), ActionWait, VerdictNone, ReasonOver, nil},
		{"rolled back: nothing moves it", with(observing(), func(s *State) { s.Phase = PhaseRolledBack }), in(late, BudgetOK, proven(late), good), ActionWait, VerdictNone, ReasonOver, nil},
		{"completed: nothing moves it", with(lastStep, func(s *State) { s.Phase = PhaseCompleted }), in(late, BudgetOK, proven(late), counts("r1.6", 40, 0, 40, 0)), ActionWait, VerdictNone, ReasonOver, nil},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			before := r.s
			d := Decide(r.s, r.in)
			if d.Action != r.action || d.Verdict != r.verdict || d.Reason != r.reason {
				t.Fatalf("Decide = %s, verdict %q, reason %q; want %s, %q, %q", d.Action, d.Verdict, d.Reason, r.action, r.verdict, r.reason)
			}
			if d.Action == ActionWait && !sameState(d.Next, before) {
				t.Errorf("a wait changed the record: %+v", d.Next)
			}
			if r.check != nil {
				r.check(t, d.Next)
			}
		})
	}
}

// sameState compares what Decide may change.
func sameState(a, b State) bool {
	return a.Phase == b.Phase && a.Step == b.Step && a.Seq == b.Seq && a.Judged == b.Judged && a.Since.Equal(b.Since) &&
		a.StepSince.Equal(b.StepSince) && a.Reason == b.Reason && a.RollbackDue == b.RollbackDue && a.Cause == b.Cause && len(a.Verdicts) == len(b.Verdicts)
}

// Every way a proof can fall short is one row, and each must leave the weight where it is.
func TestARollbackNeedsEveryPartOfTheProof(t *testing.T) {
	now := t0.Add(30 * time.Second)
	bad := counts("r1.1", 40, 30, 10, 0)
	short := map[string]Inputs{
		"another object":            {StableProof: proofWith(now, func(p *Proof) { p.Target.UID = "uid-new" })},
		"another spec":              {StableProof: proofWith(now, func(p *Proof) { p.Target.Digest = "dx" })},
		"another artifact answered": {StableProof: proofWith(now, func(p *Proof) { p.Artifact = "rev-other" })},
		"a replica differed":        {StableProof: proofWith(now, func(p *Proof) { p.Others = 1 })},
		"a way was not asked":       {StableProof: proofWith(now, func(p *Proof) { p.Covered = false })},
		"fewer replicas than served before, as after a scale down with the object still Ready": {StableProof: proofWith(now, func(p *Proof) { p.Answering = 1 })},
		"too old":                {StableProof: proofWith(now, func(p *Proof) { p.CheckedAt = now.Add(-time.Minute - time.Second) })},
		"from the future":        {StableProof: proofWith(now, func(p *Proof) { p.CheckedAt = now.Add(time.Second) })},
		"a third backend serves": {StableProof: proven(now), OtherBackends: 1},
		"nobody asked":           {},
	}
	for name, in := range short {
		in.Now, in.Candidate, in.Evidence, in.Budget = now, cand, []Evidence{bad}, BudgetOK
		d := Decide(observing(), in)
		if d.Action != ActionFreeze || d.Next.Weight() != 10 || !d.Next.RollbackDue || d.Reason != ReasonUnproven {
			t.Errorf("%s: Decide = %s, weight %d, reason %q; want a freeze at 10", name, d.Action, d.Next.Weight(), d.Reason)
		}
	}
	if d := Decide(observing(), Inputs{Now: now, Candidate: cand, Evidence: []Evidence{bad}, Budget: BudgetOK, StableProof: proven(now)}); d.Action != ActionRollBack {
		t.Fatalf("the whole proof did not roll back: %s", d.Action)
	}
}

func TestBeginNeedsAProvenCandidateAndAPlan(t *testing.T) {
	candProof := &Proof{Target: cand, Artifact: "rev-new", Answering: 1, Covered: true, CheckedAt: t0.Add(-time.Second)}
	s, err := Begin("r1", plan3, cand, stab, "rev-new", "rev-old", 2, candProof, 0, t0)
	if err != nil {
		t.Fatal(err)
	}
	if s.Phase != PhaseObserving || s.Step != 0 || s.Seq != 1 || s.Weight() != 10 || !s.StepSince.Equal(t0) || s.Share().String() != "10/dc/"+cohort(cand.UID, "r1.1") || s.StableReplicas != 2 || s.StableArtifact != "rev-old" {
		t.Errorf("Begin = %+v, share %s", s, s.Share())
	}
	noWatch := plan3
	noWatch.Steps = plan3.Steps[:2]
	huge := plan3
	huge.MinSamples = maxMinSamples + 1
	falling := plan3
	falling.Steps = []Step{{50, time.Minute}, {10, time.Minute}, {100, time.Minute}}
	refused := map[string]func() (State, error){
		"no proof of the candidate": func() (State, error) { return Begin("r1", plan3, cand, stab, "rev-new", "rev-old", 2, nil, 0, t0) },
		"the candidate answers with something else": func() (State, error) {
			return Begin("r1", plan3, cand, stab, "rev-newer", "rev-old", 2, candProof, 0, t0)
		},
		"a proof of another object": func() (State, error) {
			return Begin("r1", plan3, Identity{Name: cand.Name, UID: "x", Digest: cand.Digest}, stab, "rev-new", "rev-old", 2, candProof, 0, t0)
		},
		"a plan that stops before 100": func() (State, error) {
			return Begin("r1", noWatch, cand, stab, "rev-new", "rev-old", 2, candProof, 0, t0)
		},
		"a sample count that wraps the error rule": func() (State, error) {
			return Begin("r1", huge, cand, stab, "rev-new", "rev-old", 2, candProof, 0, t0)
		},
		"a plan whose weights fall": func() (State, error) {
			return Begin("r1", falling, cand, stab, "rev-new", "rev-old", 2, candProof, 0, t0)
		},
		"a third backend": func() (State, error) {
			return Begin("r1", plan3, cand, stab, "rev-new", "rev-old", 2, candProof, 1, t0)
		},
		"an old revision that served with nothing": func() (State, error) {
			return Begin("r1", plan3, cand, stab, "rev-new", "rev-old", 0, candProof, 0, t0)
		},
		"a release id the annotation cannot carry": func() (State, error) {
			return Begin("r/1", plan3, cand, stab, "rev-new", "rev-old", 2, candProof, 0, t0)
		},
		"the same object twice": func() (State, error) {
			return Begin("r1", plan3, cand, cand, "rev-new", "rev-old", 2, candProof, 0, t0)
		},
	}
	for name, begin := range refused {
		if s, err := begin(); err == nil {
			t.Errorf("%s: Begin gave %+v", name, s)
		}
	}
}

// A record is acted on only when it could have been written here for this object.
func TestReadStateRefusesARecordItCouldNotHaveWritten(t *testing.T) {
	object := func(record string) *platformv1.InferenceDeployment {
		d := &platformv1.InferenceDeployment{}
		d.Name, d.UID, d.Annotations = cand.Name, "uid-c", map[string]string{RecordAnnotation: record}
		return d
	}
	encode := func(s State) string {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if s, has, err := ReadState(object(encode(observing()))); err != nil || !has || s.Weight() != 10 {
		t.Fatalf("ReadState of a good record = %+v, %v, %v", s, has, err)
	}
	// Every record Decide writes is one ReadState takes back.
	for _, good := range []State{settling(), with(settling(), func(s *State) {
		s.Phase, s.Verdicts = PhaseHeld, []VerdictRecord{{Step: 0, Verdict: VerdictPass}}
	}), with(observing(), func(s *State) {
		s.Phase, s.Step, s.Verdicts = PhaseCompleted, 2, []VerdictRecord{{Step: 2, Verdict: VerdictPass}}
	}), with(observing(), func(s *State) { s.Phase = PhaseRolledBack }), with(observing(), func(s *State) { s.Phase = PhaseFrozen })} {
		if _, _, err := ReadState(object(encode(good))); err != nil {
			t.Errorf("ReadState refused a record in phase %s: %v", good.Phase, err)
		}
	}
	if _, has, err := ReadState(&platformv1.InferenceDeployment{}); has || err != nil {
		t.Fatalf("ReadState without a record = %v, %v", has, err)
	}
	refused := map[string]string{
		"not JSON":                    "{",
		"a step past the plan":        encode(with(observing(), func(s *State) { s.Step = 3 })),
		"a step before the plan":      encode(with(observing(), func(s *State) { s.Step = -1 })),
		"no plan":                     encode(with(observing(), func(s *State) { s.Plan = Plan{} })),
		"no epoch":                    encode(with(observing(), func(s *State) { s.Seq = 0 })),
		"copied from another object":  encode(with(observing(), func(s *State) { s.Candidate.UID = "uid-elsewhere" })),
		"held with no pass on record": encode(with(observing(), func(s *State) { s.Phase, s.Judged, s.Seq = PhaseHeld, 1, 2 })),
		"held on the pass of another step": encode(with(observing(), func(s *State) {
			s.Phase, s.Judged, s.Seq, s.Step = PhaseHeld, 3, 4, 1
			s.Verdicts = []VerdictRecord{{Step: 0, Verdict: VerdictPass}}
		})),
		"completed with no pass on record":     encode(with(observing(), func(s *State) { s.Phase, s.Step = PhaseCompleted, 2 })),
		"completed before the last step":       encode(with(observing(), func(s *State) { s.Phase, s.Verdicts = PhaseCompleted, []VerdictRecord{{Verdict: VerdictPass}} })),
		"settling on no closed cohort":         encode(with(observing(), func(s *State) { s.Phase = PhaseSettling })),
		"settling on an earlier step's cohort": encode(with(settling(), func(s *State) { s.Seq, s.Judged, s.Step = 4, 1, 1 })),
		"a phase nobody defined":               encode(with(observing(), func(s *State) { s.Phase = "promoted" })),
	}
	for name, record := range refused {
		if s, _, err := ReadState(object(record)); err == nil {
			t.Errorf("%s: ReadState gave %+v", name, s)
		}
	}
}

func TestTheRecordNamesTheGatewayProcessesOfItsCohort(t *testing.T) {
	mid := t0.Add(30 * time.Second)
	open := with(observing(), func(s *State) { s.Gateways = []string{"a@1", "b@2"} })
	in := Inputs{Now: mid, Candidate: cand, Budget: BudgetOK, Gateways: []string{"b@2", "a@1"}}
	if d := Decide(open, in); d.Action != ActionWait {
		t.Fatalf("the processes on record again = %s", d.Action)
	}
	// A process that began to serve inside the cohort goes on record before anything else is decided, the end of the step included.
	in.Gateways, in.Now = []string{"c@3", "a@1"}, t0.Add(time.Hour)
	d := Decide(open, in)
	if d.Action != ActionWitness || !slices.Equal(d.Next.Gateways, []string{"a@1", "b@2", "c@3"}) || d.Next.Phase != PhaseObserving || d.Next.Seq != open.Seq ||
		!d.Next.Since.Equal(open.Since) || d.Next.Weight() != open.Weight() {
		t.Fatalf("a new process = %s, %+v", d.Action, d.Next)
	}
	if d := Decide(d.Next, in); d.Action != ActionCloseEpoch || len(d.Next.Gateways) != 3 {
		t.Fatalf("after it was recorded = %s, %+v", d.Action, d.Next.Gateways)
	}
	// A failure does not wait for it.
	in.Evidence, in.StableProof = []Evidence{counts("r1.1", 40, 30, 10, 0)}, proven(in.Now)
	if d := Decide(open, in); d.Action != ActionRollBack {
		t.Fatalf("a failure beside a new process = %s", d.Action)
	}
	// A process first seen while the cohort settles goes on record as well, before any verdict.
	// It may have counted picks of the cohort unseen, and off the record it could vanish and leave the rest to pass.
	closed := with(settling(), func(s *State) { s.Gateways = []string{"a@1"} })
	in = Inputs{Now: t0.Add(70 * time.Second), Candidate: cand, Budget: BudgetOK, Gateways: []string{"a@1", "z@9"},
		Evidence: []Evidence{counts("r1.1", 100, 100, 0, 0), stillOpen("r1.2", 0, 0, 0, 0)}, CandidateProof: candProven(t0.Add(70 * time.Second))}
	d = Decide(closed, in)
	if d.Action != ActionWitness || !slices.Equal(d.Next.Gateways, []string{"a@1", "z@9"}) || d.Next.Phase != PhaseSettling || d.Next.Seq != closed.Seq ||
		!d.Next.Since.Equal(closed.Since) || len(d.Next.Verdicts) != 0 {
		t.Fatalf("a new process while settling = %s, %+v", d.Action, d.Next)
	}
	// The next cohort is opened before the processes that are read then, and no others.
	in.Gateways = []string{"z@9"}
	if d = Decide(d.Next, in); d.Action != ActionAdvance || !slices.Equal(d.Next.Gateways, []string{"z@9"}) {
		t.Fatalf("the next cohort = %s, opened before %v", d.Action, d.Next.Gateways)
	}
	// More processes than a record holds leave it with a name no process has.
	var many []string
	for i := range maxWitnessed + 5 {
		many = append(many, fmt.Sprintf("p%03d@1", i))
	}
	d = Decide(open, Inputs{Now: mid, Candidate: cand, Budget: BudgetOK, Gateways: many})
	if d.Action != ActionWitness || len(d.Next.Gateways) != maxWitnessed || !slices.Contains(d.Next.Gateways, WitnessOverflow) {
		t.Fatalf("too many processes = %s, %d names", d.Action, len(d.Next.Gateways))
	}
	if d := Decide(d.Next, Inputs{Now: mid, Candidate: cand, Budget: BudgetOK, Gateways: many}); d.Action != ActionWait {
		t.Fatalf("a full record was written again: %s", d.Action)
	}
}

// A weight goes up only for a candidate whose replicas were just asked and answered with what the release began with.
func TestAWeightGoesUpOnlyForACandidateThatStillAnswersWithItsArtifact(t *testing.T) {
	judge := t0.Add(70 * time.Second)
	good := counts("r1.1", 100, 100, 0, 0)
	in := func(p *Proof) Inputs {
		return Inputs{Now: judge, Candidate: cand, Budget: BudgetOK, Evidence: []Evidence{good, stillOpen("r1.2", 0, 0, 0, 0)}, CandidateProof: p, Gateways: both}
	}
	if d := Decide(settling(), in(candProven(judge))); d.Action != ActionAdvance || d.Next.Weight() != 50 {
		t.Fatalf("with a proof = %s at weight %d", d.Action, d.Next.Weight())
	}
	short := map[string]*Proof{
		"nobody asked":                      nil,
		"another artifact":                  {Target: cand, Artifact: "rev-other", Answering: 1, Covered: true, CheckedAt: judge},
		"a replica that answers otherwise":  {Target: cand, Artifact: "rev-new", Answering: 1, Others: 1, Covered: true, CheckedAt: judge},
		"no replica answering":              {Target: cand, Artifact: "rev-new", Covered: true, CheckedAt: judge},
		"a way to it nobody asked":          {Target: cand, Artifact: "rev-new", Answering: 1, CheckedAt: judge},
		"an old answer":                     {Target: cand, Artifact: "rev-new", Answering: 1, Covered: true, CheckedAt: judge.Add(-plan3.ProofMaxAge - time.Second)},
		"an answer from the future":         {Target: cand, Artifact: "rev-new", Answering: 1, Covered: true, CheckedAt: judge.Add(time.Second)},
		"the answer of the old revision":    proven(judge),
		"the answer of an object since new": {Target: Identity{Name: cand.Name, UID: "uid-later", Digest: cand.Digest}, Artifact: "rev-new", Answering: 1, Covered: true, CheckedAt: judge},
	}
	for name, p := range short {
		d := Decide(settling(), in(p))
		// The pass is kept on record, and the weight stays where it was judged.
		if d.Action != ActionHold || d.Reason != ReasonCandidateUnproven || d.Verdict != VerdictPass || d.Next.Phase != PhaseHeld || d.Next.Weight() != 10 || d.Next.Seq != 2 {
			t.Errorf("%s: %s (%s), next %+v", name, d.Action, d.Reason, d.Next)
			continue
		}
		if again := Decide(d.Next, in(p)); again.Action != ActionWait || again.Reason != ReasonCandidateUnproven {
			t.Errorf("%s, held: %s (%s)", name, again.Action, again.Reason)
		}
		if then := Decide(d.Next, read(in(candProven(judge)))); then.Action != ActionAdvance || then.Next.Weight() != 50 {
			t.Errorf("%s, then proven: %s", name, then.Action)
		}
	}
	// A budget that holds is named first, because nobody is asked while the weight could not go up anyway.
	spent := in(nil)
	spent.Budget = BudgetSpent
	if d := Decide(settling(), spent); d.Action != ActionHold || d.Reason != ReasonBudgetSpent {
		t.Errorf("a spent budget and no proof: %s (%s)", d.Action, d.Reason)
	}
	// The watch at full weight ends without one: no weight goes up there.
	last := with(settling(), func(s *State) { s.Step, s.Judged, s.Seq = 2, 5, 6 })
	done := in(nil)
	done.Evidence = []Evidence{counts("r1.5", 100, 100, 0, 0), stillOpen("r1.6", 0, 0, 0, 0)}
	if d := Decide(last, done); d.Action != ActionComplete {
		t.Errorf("the end of the watch with no proof: %s (%s)", d.Action, d.Reason)
	}
}

// Mutation that turns this red: leave the candidate out of the epoch's name.
func TestAReleaseIDUsedAgainForAnotherObjectNamesOtherEpochs(t *testing.T) {
	first := State{Release: "r1", Candidate: Identity{Name: "m-canary", UID: "uid-c"}}
	again := State{Release: "r1", Candidate: Identity{Name: "m-canary", UID: "uid-later"}}
	if first.Epoch(1) == again.Epoch(1) {
		t.Fatalf("both objects' first cohort is %s", first.Epoch(1))
	}
	// A gateway that still credits the first release's last epoch has not left the second's first.
	if laterOf(first.Epoch(3), again.Epoch(1)) {
		t.Fatalf("%s closes %s, a cohort of another object", first.Epoch(3), again.Epoch(1))
	}
	if !laterOf(again.Epoch(2), again.Epoch(1)) {
		t.Fatalf("%s does not close %s", again.Epoch(2), again.Epoch(1))
	}
	// The longest release id still gives a name the gateway reads.
	long := State{Release: strings.Repeat("a", 40), Candidate: first.Candidate}
	if _, ok := ParseShare(Share{Weight: 10, Digest: "d", Epoch: long.Epoch(999999999)}.String()); !ok {
		t.Fatalf("the gateway does not read %s", long.Epoch(999999999))
	}
}

// Mutation that turns this red: leave the third deployment out of what holds a step that passed.
func TestAThirdDeploymentHoldsAStepThatPassedUntilItIsGone(t *testing.T) {
	last := with(settling(), func(s *State) { s.Step, s.Judged, s.Seq = 2, 5, 6 })
	for name, c := range map[string]struct {
		from  State
		epoch string
		then  Action
	}{"in the middle": {settling(), "r1.1", ActionAdvance}, "at the end": {last, "r1.5", ActionComplete}} {
		now := c.from.Since.Add(10 * time.Second)
		in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), OtherBackends: 1,
			Evidence: []Evidence{counts(c.epoch, 100, 100, 0, 0), stillOpen("r1.2", 0, 0, 0, 0), stillOpen("r1.6", 0, 0, 0, 0)}}
		d := Decide(c.from, in)
		if d.Action != ActionHold || d.Reason != ReasonOtherBackend || d.Next.Weight() != c.from.Weight() {
			t.Errorf("%s: with a third deployment the step did %s for %q", name, d.Action, d.Reason)
			continue
		}
		in.OtherBackends = 0
		if d = Decide(d.Next, read(in)); d.Action != c.then {
			t.Errorf("%s: after it was gone the step did %s for %q, want %s", name, d.Action, d.Reason, c.then)
		}
	}
}

// Mutation that turns this red: leave the set-aside weights out of what holds a step that passed.
func TestWeightsThatAreSetAsideHoldAStepThatPassed(t *testing.T) {
	last := with(settling(), func(s *State) { s.Step, s.Judged, s.Seq = 2, 5, 6 })
	for name, c := range map[string]struct {
		from  State
		epoch string
		then  Action
	}{"in the middle": {settling(), "r1.1", ActionAdvance}, "at the end": {last, "r1.5", ActionComplete}} {
		now := c.from.Since.Add(10 * time.Second)
		in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), StableProof: proven(now), WeightsSetAside: true,
			Evidence: []Evidence{counts(c.epoch, 100, 100, 0, 0), stillOpen("r1.2", 0, 0, 0, 0), stillOpen("r1.6", 0, 0, 0, 0)}}
		d := Decide(c.from, in)
		if d.Action != ActionHold || d.Reason != ReasonWeightsSetAside || d.Next.Weight() != c.from.Weight() {
			t.Errorf("%s: with the weights set aside the step did %s for %q", name, d.Action, d.Reason)
			continue
		}
		if again := Decide(d.Next, read(in)); again.Action == c.then {
			t.Errorf("%s: the hold ended while the weights were still set aside", name)
		}
		// The way down stays open, because the gateways send the requests to the old revision meanwhile.
		in.Abort = true
		if down := Decide(d.Next, read(in)); down.Action != ActionRollBack {
			t.Errorf("%s: an abort did %s for %q, want %s", name, down.Action, down.Reason, ActionRollBack)
		}
		in.Abort, in.WeightsSetAside = false, false
		if d = Decide(d.Next, read(in)); d.Action != c.then {
			t.Errorf("%s: once the weights applied again the step did %s for %q, want %s", name, d.Action, d.Reason, c.then)
		}
	}
}

// read is the inputs with every gateway process read.
func read(in Inputs) Inputs {
	in.Gateways = both
	return in
}

// A failure of the requests that were sent during a hold may be in the counts that could not be read.
//
// Mutation that turns this red: go on from a hold without asking whether the gateways were read.
func TestAHoldDoesNotEndOnCountsThatNobodyCouldRead(t *testing.T) {
	whole := []Evidence{counts("r1.1", 100, 100, 0, 0), stillOpen("r1.2", 0, 0, 0, 0)}
	d := Decide(settling(), Inputs{Now: settling().Since.Add(10 * time.Second), Candidate: cand, Budget: BudgetSpent, Evidence: whole})
	if d.Action != ActionHold {
		t.Fatalf("the step did %s for %q, want a hold", d.Action, d.Reason)
	}
	now := d.Next.Since.Add(time.Minute)
	for name, gateways := range map[string][]string{"no answer at all": nil, "one replica unread": {"gw-a@1", ProcessID("gw-b", UnreadProcess)}} {
		in := Inputs{Now: now, Candidate: cand, Budget: BudgetOK, CandidateProof: candProven(now), Gateways: gateways, Evidence: whole}
		held := d.Next
		// The replica that gave no answer goes on record first, as any process seen during a hold does.
		if got := Decide(held, in); len(gateways) > 0 && got.Action == ActionWitness {
			held = got.Next
		}
		if got := Decide(held, in); got.Action != ActionWait || got.Reason != ReasonEvidenceUnread {
			t.Errorf("%s: the hold did %s for %q", name, got.Action, got.Reason)
		}
		if got := Decide(held, read(in)); got.Action != ActionAdvance {
			t.Errorf("%s, then all read: the hold did %s for %q", name, got.Action, got.Reason)
		}
	}
}
