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
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// The model check drives Decide with inputs no gateway would send in that order: counts of other epochs and releases,
// readings that disagree, clocks that step back, proofs that fall short in one part, decisions that are thrown away
// before they are written, and a record that goes through JSON as it does across a restart.
// Each decision is compared with the oracle below, and each change of the record with the safety properties.

// witnessPass says, in its own arithmetic, whether the inputs hold a closed cohort that allows the next weight.
func witnessPass(s State, in Inputs) bool {
	seen := false
	for _, e := range in.Evidence {
		if e.Epoch != s.Epoch(s.Judged) || e.Backend != s.Candidate.UID || !countsCanBe(e) {
			continue
		}
		open := e.Started - e.OK - e.Failed - e.Unjudged
		judged := e.OK + e.Failed + open
		allowed := s.Plan.MaxErrorPermille * judged / 1000
		if !e.Left || e.Partial || e.CoveredSince.IsZero() || s.StepSince.Before(e.CoveredSince) ||
			e.OK+e.Failed < s.Plan.MinSamples || e.Failed+open > allowed {
			return false
		}
		seen = true
	}
	// The cohort is one of the watched epochs, and it passes on readings that lost nothing.
	return seen && closedWhole(s, in)
}

// closedWhole says whether the closed cohort alone was read with nothing lost.
func closedWhole(s State, in Inputs) bool {
	only := s
	only.Seq = s.Judged
	only.Phase = PhaseObserving
	return nothingLost(only, in)
}

func countsCanBe(e Evidence) bool {
	return min(e.Started, e.OK, e.Failed, e.Unjudged) >= 0 && e.Started >= e.OK+e.Failed+e.Unjudged
}

// watchedBy lists the epochs whose counts matter to the record now.
func watchedBy(s State) []string {
	if s.Phase == PhaseSettling || s.Phase == PhaseHeld {
		return []string{s.Epoch(s.Seq), s.Epoch(s.Judged)}
	}
	return []string{s.Epoch(s.Seq)}
}

// ours lists the readings of one watched epoch that can be the candidate's counts.
func ours(s State, in Inputs, epoch string) []Evidence {
	var out []Evidence
	for _, e := range in.Evidence {
		if e.Epoch == epoch && e.Backend == s.Candidate.UID && countsCanBe(e) && slices.Contains(watchedBy(s), epoch) {
			out = append(out, e)
		}
	}
	return out
}

// mostFailures is the most failed picks of an epoch that the record or any reading of this look knows of, for one process on record.
func mostFailures(s State, in Inputs, epoch, process string) int64 {
	most := s.Failures[epoch][process]
	for _, e := range ours(s, in, epoch) {
		if slices.Contains(s.Gateways, process) {
			most = max(most, e.FailedBy[process])
		}
	}
	return most
}

// reporters lists every process that the record or a reading names for an epoch.
func reporters(s State, in Inputs, epoch string) []string {
	var out []string
	for process := range s.Failures[epoch] {
		out = append(out, process)
	}
	for _, e := range ours(s, in, epoch) {
		for process := range e.FailedBy {
			out = append(out, process)
		}
	}
	return out
}

// lostBy says whether counts of a watched epoch went missing, in a look on record or in this one.
// This look shows it by a count that went back in its process, or by a process that reports fewer failures than the record holds for it.
func lostBy(s State, in Inputs, epoch string) bool {
	// What the reader saw go back counts from any row of the epoch, also one whose counts cannot be.
	for _, e := range in.Evidence {
		if e.Back && e.Epoch == epoch && e.Backend == s.Candidate.UID && slices.Contains(watchedBy(s), epoch) {
			return true
		}
	}
	for _, e := range ours(s, in, epoch) {
		if !e.Partial && e.Failed < passFailures(s, epoch) {
			return true
		}
		for process, now := range e.FailedBy {
			if now < s.Failures[epoch][process] {
				return true
			}
		}
	}
	return slices.Contains(s.Lost, epoch)
}

// passFailures is the failed picks in the last pass on record of an epoch.
func passFailures(s State, epoch string) int64 {
	var n int64
	for _, v := range s.Verdicts {
		if v.Epoch == epoch && v.Verdict == VerdictPass {
			n = v.Failed
		}
	}
	return n
}

// newFailures says whether a process reports more failed picks of a watched epoch than the record holds, or a loss shows that the record does not name.
func newFailures(s State, in Inputs) bool {
	for _, epoch := range watchedBy(s) {
		for _, process := range reporters(s, in, epoch) {
			if mostFailures(s, in, epoch, process) > s.Failures[epoch][process] {
				return true
			}
		}
		if lostBy(s, in, epoch) && !slices.Contains(s.Lost, epoch) {
			return true
		}
	}
	return false
}

// nothingLost says whether each watched epoch was read, and by no reading that lost counts or lacks a process whose failures are known.
func nothingLost(s State, in Inputs) bool {
	for _, epoch := range watchedBy(s) {
		read := ours(s, in, epoch)
		if len(read) == 0 || lostBy(s, in, epoch) {
			return false
		}
		for _, e := range read {
			if e.Partial || e.CoveredSince.IsZero() || s.StepSince.Before(e.CoveredSince) {
				return false
			}
			for _, process := range reporters(s, in, epoch) {
				if now, told := e.FailedBy[process]; mostFailures(s, in, epoch, process) > 0 && (!told || now < mostFailures(s, in, epoch, process)) {
					return false
				}
			}
		}
	}
	return true
}

// witnessFail says whether the inputs show the candidate failing.
func witnessFail(s State, in Inputs) bool {
	if in.Candidate.UID != s.Candidate.UID || in.Candidate.Digest != s.Candidate.Digest {
		return true
	}
	for _, e := range in.Evidence {
		ours := e.Epoch == s.Epoch(s.Seq) || ((s.Phase == PhaseSettling || s.Phase == PhaseHeld) && e.Epoch == s.Epoch(s.Judged))
		if !ours || e.Backend != s.Candidate.UID || !countsCanBe(e) {
			continue
		}
		// As a rate: more failures than the allowed share of the larger of what finished and the smallest cohort.
		if float64(e.Failed) > float64(s.Plan.MaxErrorPermille)/1000*float64(max(e.OK+e.Failed, s.Plan.MinSamples))+1e-9 {
			return true
		}
	}
	return false
}

func witnessProof(s State, in Inputs) bool {
	p := in.StableProof
	return p != nil && in.OtherBackends == 0 && p.Target.UID == s.Stable.UID && p.Target.Digest == s.Stable.Digest &&
		p.Target.Name == s.Stable.Name && p.Artifact == s.StableArtifact && p.Others == 0 && p.Covered &&
		p.Answering >= s.StableReplicas && !in.Now.Before(p.CheckedAt) && in.Now.Sub(p.CheckedAt) <= s.Plan.ProofMaxAge
}

// witnessCandidate says whether the inputs prove that the candidate's replicas answer with what the release began with.
func witnessCandidate(s State, in Inputs) bool {
	p := in.CandidateProof
	return p != nil && p.Target.UID == s.Candidate.UID && p.Target.Digest == s.Candidate.Digest && p.Target.Name == s.Candidate.Name &&
		p.Artifact == s.CandidateArtifact && p.Others == 0 && p.Covered && p.Answering >= 1 && !in.Now.Before(p.CheckedAt) &&
		in.Now.Sub(p.CheckedAt) <= s.Plan.ProofMaxAge
}

// oracle is the decision as a flat list of questions.
func oracle(s State, in Inputs) Action {
	// A freeze for want of evidence waits for a person, and an abort is one.
	over := s.Phase == PhaseRolledBack || s.Phase == PhaseCompleted || (s.Phase == PhaseFrozen && !s.RollbackDue && !in.Abort)
	if over || (in.Now.Before(s.Since) && s.Phase == PhaseFrozen) {
		return ActionWait
	}
	// A clock behind the record decides nothing, and what the look witnessed is still written.
	if in.Now.Before(s.Since) {
		if unwitnessed(s, in) || newFailures(s, in) {
			return ActionWitness
		}
		return ActionWait
	}
	read := allAnswered(in) && nothingLost(s, in)
	next, mayGoOn := ActionAdvance, in.Budget == BudgetOK && in.OtherBackends == 0 && !in.WeightsSetAside && read && witnessCandidate(s, in)
	if s.Step == len(s.Plan.Steps)-1 {
		next, mayGoOn = ActionComplete, in.Budget == BudgetOK && in.OtherBackends == 0 && !in.WeightsSetAside && read
	}
	// A look that would write nothing else writes the failures it read for the first time.
	quiet := ActionWait
	if newFailures(s, in) {
		quiet = ActionWitness
	}
	switch {
	case s.Phase == PhaseFrozen && witnessProof(s, in):
		return ActionRollBack
	case s.Phase == PhaseFrozen && !s.RollbackDue:
		return ActionFreeze
	case s.Phase == PhaseFrozen:
		return ActionWait
	case witnessFail(s, in) && witnessProof(s, in):
		return ActionRollBack
	case witnessFail(s, in):
		return ActionFreeze
	case in.Abort && witnessProof(s, in):
		return ActionRollBack
	case in.Abort:
		return ActionFreeze
	case unwitnessed(s, in):
		return ActionWitness
	case s.Phase == PhaseObserving && in.Now.Sub(s.Since) >= s.Plan.Steps[s.Step].Observe:
		return ActionCloseEpoch
	case s.Phase == PhaseObserving:
		return quiet
	case s.Phase == PhaseSettling && witnessPass(s, in) && mayGoOn:
		return next
	case s.Phase == PhaseSettling && witnessPass(s, in):
		return ActionHold
	case s.Phase == PhaseSettling && in.Now.Sub(s.Since) > s.Plan.Grace:
		return ActionFreeze
	case s.Phase == PhaseSettling:
		return quiet
	case mayGoOn:
		return next
	}
	return quiet
}

// allAnswered says whether the inputs name gateway processes and each of them gave its counts.
func allAnswered(in Inputs) bool {
	n := 0
	for _, id := range in.Gateways {
		if strings.HasSuffix(id, "@unread") {
			return false
		}
		n++
	}
	return n > 0
}

// unwitnessed says whether the inputs name a gateway process the record does not.
func unwitnessed(s State, in Inputs) bool {
	on := map[string]bool{}
	for _, id := range s.Gateways {
		on[id] = true
	}
	for _, id := range in.Gateways {
		if on[id] {
			continue
		}
		// A replica that gave no answer is known when the record names a process of its Pod.
		known := false
		if pod, unread := strings.CutSuffix(id, "@unread"); unread {
			for w := range on {
				known = known || strings.HasPrefix(w, pod+"@")
			}
		}
		if !known {
			return true
		}
	}
	return false
}

func randomPlan(r *rand.Rand) Plan {
	n := 1 + r.IntN(4)
	weights := map[int]bool{100: true}
	for len(weights) < n {
		weights[1+r.IntN(99)] = true
	}
	var steps []Step
	for w := 1; w <= 100; w++ {
		if weights[w] {
			steps = append(steps, Step{Weight: w, Observe: time.Duration(10+r.IntN(90)) * time.Second})
		}
	}
	return Plan{Steps: steps, MinSamples: int64(1 + r.IntN(30)), MaxErrorPermille: int64(r.IntN(200)),
		Grace: time.Duration(5+r.IntN(40)) * time.Second, ProofMaxAge: time.Duration(30+r.IntN(60)) * time.Second}
}

// mood steers a trace, so that enough of them reach each end.
type mood int

const (
	healthy mood = iota
	failing
	starved
	chaotic
)

func randomEvidence(r *rand.Rand, s State, m mood) []Evidence {
	var out []Evidence
	for range r.IntN(4) {
		e := Evidence{Backend: s.Candidate.UID, Left: true, CoveredSince: s.StepSince.Add(-time.Duration(1+r.IntN(100)) * time.Second)}
		// Which cohort the reading claims to be of: mostly one that matters now, sometimes one that must be refused.
		switch k := r.IntN(20); {
		case k < 8:
			e.Epoch = s.Epoch(s.Judged)
		case k < 15:
			e.Epoch = s.Epoch(s.Seq)
		case k < 17:
			e.Epoch = s.Epoch(max(0, s.Seq-2-r.IntN(3)))
		case k < 19:
			e.Epoch = State{Release: "r0", Candidate: s.Candidate}.Epoch(s.Seq)
		default:
			e.Epoch = s.Epoch(s.Seq + 1)
		}
		total := int64(r.IntN(400))
		if m == starved {
			total = int64(r.IntN(int(s.Plan.MinSamples) + 1))
		}
		var bad int64
		switch {
		case m == failing && r.IntN(3) > 0, m == chaotic && r.IntN(3) == 0:
			bad = total / int64(1+r.IntN(4))
		case r.IntN(4) == 0:
			bad = total * s.Plan.MaxErrorPermille / 1000
		}
		open := int64(0)
		if r.IntN(4) == 0 {
			open = int64(r.IntN(6))
		}
		unjudged := int64(r.IntN(3))
		e.Started, e.Failed, e.Unjudged = total+open+unjudged, bad, unjudged
		e.OK = total - bad
		odd := 12
		if m == chaotic {
			odd = 3
		}
		switch r.IntN(odd * 6) {
		case 0:
			e.Left = false
		case 1:
			e.Partial = true
		case 2:
			e.CoveredSince = s.StepSince.Add(time.Duration(1+r.IntN(30)) * time.Second)
		case 3:
			e.CoveredSince = time.Time{}
		case 4:
			e.Backend = s.Stable.UID
		case 5:
			e.OK = e.Started + 1
		case 6:
			e.Partial, e.Back = true, true
		}
		// The failures are told by process in most readings, by the two that are usually on record and now and then by another.
		if r.IntN(5) > 0 {
			first := e.Failed
			if r.IntN(3) == 0 {
				first = int64(r.IntN(int(e.Failed) + 1))
			}
			e.FailedBy = map[string]int64{"gw-a@1": first, "gw-b@" + string(rune('1'+len(s.Verdicts)%3+r.IntN(2))): e.Failed - first}
			if r.IntN(15) == 0 {
				delete(e.FailedBy, "gw-a@1")
			}
		}
		out = append(out, e)
	}
	// Most looks read both watched epochs, as the driver asks for them, so that enough traces can leave a step.
	for _, epoch := range watchedBy(s) {
		if r.IntN(4) > 0 && !slices.ContainsFunc(out, func(e Evidence) bool { return e.Epoch == epoch }) {
			e := Evidence{Epoch: epoch, Backend: s.Candidate.UID, Left: epoch != s.Epoch(s.Seq), CoveredSince: s.StepSince.Add(-time.Second),
				FailedBy: map[string]int64{"gw-a@1": 0}}
			if m != starved {
				e.Started, e.OK = 400, 400
			}
			out = append(out, e)
		}
	}
	return out
}

func randomProof(r *rand.Rand, s State, now time.Time, m mood) *Proof {
	p := &Proof{Target: s.Stable, Artifact: s.StableArtifact, Answering: s.StableReplicas + r.IntN(2), Covered: true,
		CheckedAt: now.Add(-time.Duration(r.IntN(int(s.Plan.ProofMaxAge/time.Second))) * time.Second)}
	// Nine of these are a proof that falls short in one part.
	odd := 27
	if m == chaotic {
		odd = 13
	}
	switch r.IntN(odd) {
	case 0:
		return nil
	case 1:
		p.Target.UID = "uid-other"
	case 2:
		p.Target.Digest = "d-other"
	case 3:
		p.Artifact = "rev-other"
	case 4:
		p.Others = 1
	case 5:
		p.Covered = false
	case 6:
		p.Answering = s.StableReplicas - 1
	case 7:
		p.CheckedAt = now.Add(-s.Plan.ProofMaxAge - time.Second)
	case 8:
		p.CheckedAt = now.Add(time.Second)
	}
	return p
}

func throughJSON(t *testing.T, s State) State {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var back State
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	return back
}

func asJSON(t *testing.T, s State) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestModelCheckAgainstTheOracle(t *testing.T) {
	const traces = 4000
	ends := map[string]int{}
	for seed := range uint64(traces) {
		r := rand.New(rand.NewPCG(seed, 1016))
		m := mood(r.IntN(4))
		plan := randomPlan(r)
		now := t0
		s, err := Begin("r1", plan, cand, stab, "rev-new", "rev-old", 1+r.IntN(3),
			&Proof{Target: cand, Artifact: "rev-new", Answering: 1, Covered: true, CheckedAt: now}, 0, now)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		// passWritten is set by the check itself when it saw the evidence for the pass that the record then carried.
		passWritten := map[int]bool{}
		// A release that is over is asked a few more times, to see that it stays over.
		for over := 0; over < 4; {
			if s.Phase == PhaseRolledBack || s.Phase == PhaseCompleted || (s.Phase == PhaseFrozen && !s.RollbackDue) || now.Sub(t0) > 30*time.Minute {
				over++
			}
			now = now.Add(time.Duration(r.IntN(25)) * time.Second)
			in := Inputs{Now: now, Candidate: s.Candidate, Budget: BudgetOK, Evidence: randomEvidence(r, s, m)}
			if r.IntN(12) == 0 {
				in.Now = now.Add(-time.Duration(r.IntN(200)) * time.Second)
			}
			if m != healthy || r.IntN(3) == 0 {
				in.StableProof = randomProof(r, s, in.Now, m)
			}
			if r.IntN(5) == 0 || (m == chaotic && r.IntN(2) == 0) {
				in.Budget = []BudgetState{BudgetSpent, BudgetUnknown, "", "fine"}[r.IntN(4)]
			}
			if m == chaotic && r.IntN(12) == 0 {
				in.Candidate = [...]Identity{{}, {Name: cand.Name, UID: cand.UID, Digest: "d-new"}, {Name: cand.Name, UID: "uid-new", Digest: cand.Digest}}[r.IntN(3)]
			}
			if m == chaotic && r.IntN(30) == 0 {
				in.OtherBackends = 1
			}
			in.WeightsSetAside = m == chaotic && r.IntN(30) == 0
			// The candidate is asked most of the time, and its answer falls short in one part now and then.
			if r.IntN(6) > 0 {
				in.CandidateProof = &Proof{Target: s.Candidate, Artifact: s.CandidateArtifact, Answering: 1 + r.IntN(2), Covered: true,
					CheckedAt: in.Now.Add(-time.Duration(r.IntN(int(s.Plan.ProofMaxAge/time.Second))) * time.Second)}
				switch r.IntN(40) {
				case 0:
					in.CandidateProof.Artifact = "rev-old"
				case 1:
					in.CandidateProof.Others = 1
				case 2:
					in.CandidateProof.Covered = false
				case 3:
					in.CandidateProof.Answering = 0
				case 4:
					in.CandidateProof.CheckedAt = in.Now.Add(-s.Plan.ProofMaxAge - time.Second)
				case 5:
					in.CandidateProof.Target = s.Stable
				}
			}
			// A person aborts now and then, in any phase.
			in.Abort = r.IntN(60) == 0
			// The gateways are replaced now and then, so a new process shows up in the middle of a step.
			if r.IntN(3) > 0 {
				in.Gateways = []string{"gw-a@1", "gw-b@" + string(rune('1'+len(s.Verdicts)%3+r.IntN(2)))}
				if r.IntN(10) == 0 {
					in.Gateways[1] = "gw-b@unread"
				}
			}

			before := asJSON(t, s)
			d := Decide(s, in)
			if after := asJSON(t, s); after != before {
				t.Fatalf("seed %d: Decide wrote into the record it was given", seed)
			}
			// A restart: the record as the annotation carries it gives the same decision.
			if again := Decide(throughJSON(t, s), in); again.Action != d.Action || asJSON(t, again.Next) != asJSON(t, d.Next) {
				t.Fatalf("seed %d: after a restart %s, before it %s", seed, again.Action, d.Action)
			}
			if want := oracle(s, in); d.Action != want {
				t.Fatalf("seed %d: Decide = %s (%s), the oracle says %s\nrecord %s\ninputs %+v", seed, d.Action, d.Reason, want, before, in)
			}
			n := d.Next
			fail := func(format string, args ...any) {
				t.Helper()
				t.Fatalf("seed %d: "+format+"\nrecord %s\nnext %s\ninputs %+v", append(append([]any{seed}, args...), before, asJSON(t, n), in)...)
			}
			if d.Action == ActionWait && asJSON(t, n) != before {
				fail("a wait changed the record")
			}
			// Putting a process on record changes nothing else, and never loses a name.
			if d.Action == ActionWitness {
				was := s
				was.Gateways, was.Failures, was.Lost = n.Gateways, n.Failures, n.Lost
				if asJSON(t, was) != asJSON(t, n) || unwitnessed(n, Inputs{Gateways: s.Gateways}) || unwitnessed(n, in) {
					fail("a witness changed more than the names, the failures and the losses on record, or lost a name")
				}
				if !unwitnessed(s, in) && !newFailures(s, in) {
					fail("a witness with nothing to put on record")
				}
			}
			// A cohort is opened before the processes the reading named, and no step ends while one of them is off the record.
			if d.Action == ActionAdvance && (unwitnessed(n, in) || len(n.Gateways) != len(in.Gateways)) {
				fail("the next cohort was opened before other processes than the reading named")
			}
			if d.Action == ActionCloseEpoch && unwitnessed(s, in) {
				fail("a step ended with a process off the record")
			}
			if asJSON(t, State{Plan: n.Plan, Candidate: n.Candidate, Stable: n.Stable, CandidateArtifact: n.CandidateArtifact, StableArtifact: n.StableArtifact, StableReplicas: n.StableReplicas, Release: n.Release}) !=
				asJSON(t, State{Plan: s.Plan, Candidate: s.Candidate, Stable: s.Stable, CandidateArtifact: s.CandidateArtifact, StableArtifact: s.StableArtifact, StableReplicas: s.StableReplicas, Release: s.Release}) {
				fail("what the release began with changed")
			}
			if s.Phase == PhaseSettling && (d.Action == ActionHold || d.Action == ActionAdvance || d.Action == ActionComplete) {
				passWritten[s.Step] = witnessPass(s, in)
			}
			// Failures that were read stay on record for as long as their epoch is watched.
			// The step goes on in these three, and the others end it or the release.
			if d.Action == ActionWitness || d.Action == ActionCloseEpoch || d.Action == ActionHold {
				for _, epoch := range watchedBy(s) {
					for _, process := range reporters(s, in, epoch) {
						// A process is on record before its failures are, and both are written by the look that first read it.
						known := s
						known.Gateways = n.Gateways
						if n.Failures[epoch][process] < mostFailures(known, in, epoch, process) {
							fail("the failures of %s in %s on record are %d, and %d were read", process, epoch, n.Failures[epoch][process], mostFailures(known, in, epoch, process))
						}
						if n.Failures[epoch][process] > 0 && !slices.Contains(n.Gateways, process) {
							fail("the failures of %s are on record and the process is not", process)
						}
					}
					if lostBy(s, in, epoch) && !slices.Contains(n.Lost, epoch) {
						fail("a loss in %s was seen and is not on record", epoch)
					}
				}
			}
			// Never promote without enough evidence.
			if n.Weight() > s.Weight() || (n.Phase == PhaseCompleted && s.Phase != PhaseCompleted) {
				if !allAnswered(in) || !nothingLost(s, in) || unwitnessed(s, in) {
					fail("promoted on a reading that lost counts, or beside a process off the record")
				}
				if !passWritten[s.Step] || in.Budget != BudgetOK || (s.Phase != PhaseSettling && s.Phase != PhaseHeld) {
					fail("promoted without a pass on a closed cohort and an ok budget")
				}
				if n.Weight() > s.Weight() && !witnessCandidate(s, in) {
					fail("the weight went up for a candidate nobody proved")
				}
				last := n.Verdicts[len(n.Verdicts)-1]
				if last.Verdict != VerdictPass || last.Step != s.Step || last.OK+last.Failed < s.Plan.MinSamples {
					fail("promoted on the record %+v", last)
				}
			}
			// Never skip a step.
			if n.Step != s.Step && (n.Step != s.Step+1 || d.Action != ActionAdvance || n.Weight() != s.Plan.Steps[s.Step+1].Weight) {
				fail("step %d followed step %d", n.Step, s.Step)
			}
			if n.Seq < s.Seq || n.Seq > s.Seq+1 || len(n.Verdicts) < len(s.Verdicts) || len(n.Verdicts) > len(s.Verdicts)+3 {
				fail("the epoch moved by more than one, or the verdicts by more than a failure and the readings of the two cohorts")
			}
			// A weight that changes always takes a new epoch, so no cohort spans two weights.
			if n.Weight() != s.Weight() && n.Seq == s.Seq {
				fail("the weight moved inside one epoch")
			}
			// Never roll back to an unproven revision, and never lower a weight any other way.
			if n.Weight() < s.Weight() || (n.Phase == PhaseRolledBack && s.Phase != PhaseRolledBack) {
				if n.Phase != PhaseRolledBack || n.Weight() != 0 || !witnessProof(s, in) {
					fail("the weight went down without a proof of the old revision")
				}
				if !s.RollbackDue && !witnessFail(s, in) && !in.Abort {
					fail("rolled back with no failure and no abort")
				}
			}
			if d.Verdict == VerdictNotEnough && (n.Weight() != s.Weight() || n.Phase != PhaseFrozen || n.RollbackDue) {
				fail("not enough evidence did more than freeze")
			}
			if (s.Phase == PhaseRolledBack || s.Phase == PhaseCompleted || (s.Phase == PhaseFrozen && !s.RollbackDue && !in.Abort)) && d.Action != ActionWait {
				fail("a release that was over moved")
			}
			// An abort never raises a weight, and without a failure beside it the record names it as the cause.
			// With the clock behind the record nothing is decided, an abort neither, and only the witnesses of the look are written.
			if in.Abort && d.Action != ActionWait && s.Phase != PhaseRolledBack && s.Phase != PhaseCompleted && !s.RollbackDue && !in.Now.Before(s.Since) {
				if n.Weight() > s.Weight() || (n.Phase != PhaseRolledBack && !n.RollbackDue) || (!witnessFail(s, in) && n.Cause != ReasonAborted) {
					fail("an abort did something else than roll back or owe a rollback")
				}
			}
			// Whatever Decide writes is a record the driver reads back after a restart.
			if !n.coherent() {
				fail("Decide wrote a record ReadState would refuse")
			}
			if d.Action != ActionWait {
				ends["action "+string(d.Action)]++
			}
			if d.Action == ActionFreeze && n.RollbackDue {
				ends["freeze that owes a rollback"]++
			}
			if d.Action == ActionRollBack && s.RollbackDue {
				ends["rollback that was owed"]++
			}
			// The controller dies between the decision and the write: the record stays, and the next round decides again.
			if r.IntN(6) == 0 {
				ends["decision lost"]++
				continue
			}
			s = n
		}
		ends[string(s.Phase)+" "+s.Reason]++
	}
	// A check that never reached an end would pass on anything.
	for _, want := range []string{"completed ", "rolled-back " + ReasonErrorRate, "rolled-back " + ReasonCandidateChanged, "rolled-back " + ReasonAborted, "frozen " + ReasonNotEnough,
		"freeze that owes a rollback", "rollback that was owed", "action " + string(ActionHold), "action " + string(ActionAdvance), "action " + string(ActionCloseEpoch), "action " + string(ActionWitness), "decision lost"} {
		if ends[want] < 20 {
			t.Errorf("only %d traces reached %q of %v", ends[want], want, ends)
		}
	}
	t.Logf("%d traces: %v", traces, ends)
}
