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
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Step is one weight and the fixed time it is observed for.
type Step struct {
	Weight  int           `json:"weight"`
	Observe time.Duration `json:"observe"`
}

// Plan is fixed when a release begins and is never changed by a verdict.
type Plan struct {
	// Steps rise strictly and end at 100, whose observation time is the watch period.
	Steps []Step `json:"steps"`
	// MinSamples is the fewest judged picks a pass needs.
	MinSamples int64 `json:"minSamples"`
	// MaxErrorPermille is the highest share of failed picks a pass allows, in thousandths.
	MaxErrorPermille int64 `json:"maxErrorPermille"`
	// Grace is how long after a step ends the controller waits for its cohort to pass before it freezes.
	Grace time.Duration `json:"grace"`
	// ProofMaxAge is how old a proof of a revision may be when it is used.
	ProofMaxAge time.Duration `json:"proofMaxAge"`
}

// maxMinSamples keeps the products of the error rule far from the end of an int64, where a healthy release would read as failed.
const maxMinSamples = 1_000_000_000

// Validate refuses a plan under which a rule would be empty or its arithmetic would wrap.
func (p Plan) Validate() error {
	if len(p.Steps) == 0 || p.Steps[len(p.Steps)-1].Weight != 100 {
		return errors.New("the steps must end at weight 100")
	}
	last := 0
	for _, s := range p.Steps {
		if s.Weight <= last || s.Weight > 100 || s.Observe <= 0 {
			return fmt.Errorf("step %+v: weights rise strictly from 1 to 100 and every step is observed for some time", s)
		}
		last = s.Weight
	}
	if p.MinSamples > maxMinSamples {
		return fmt.Errorf("minSamples is at most %d, got %d", maxMinSamples, p.MinSamples)
	}
	if p.MinSamples < 1 || p.MaxErrorPermille < 0 || p.MaxErrorPermille >= 1000 || p.Grace <= 0 || p.ProofMaxAge <= 0 {
		return fmt.Errorf("minSamples, grace and proofMaxAge must be positive and maxErrorPermille in 0..999, got %+v", p)
	}
	return nil
}

// Identity tells an object and what it serves from a later one of the same name.
type Identity struct {
	Name   string `json:"name"`
	UID    string `json:"uid"`
	Digest string `json:"digest"`
}

// Phase is where a release stands.
type Phase string

// The phases of a release.
const (
	// PhaseObserving has the step's cohort open.
	PhaseObserving Phase = "observing"
	// PhaseSettling has closed the cohort and waits for its replies and for every gateway to leave it.
	PhaseSettling Phase = "settling"
	// PhaseHeld has a passed cohort and a budget that does not allow the next weight.
	PhaseHeld Phase = "held"
	// PhaseFrozen keeps the weight until a person acts, or until the old revision is proven when RollbackDue is set.
	PhaseFrozen Phase = "frozen"
	// PhaseRolledBack has given the candidate weight zero.
	PhaseRolledBack Phase = "rolled-back"
	// PhaseCompleted has passed the watch at 100.
	PhaseCompleted Phase = "completed"
)

// Verdict is what a cohort showed.
type Verdict string

// The verdicts.
const (
	VerdictNone      Verdict = ""
	VerdictPass      Verdict = "pass"
	VerdictFail      Verdict = "fail"
	VerdictNotEnough Verdict = "not-enough-evidence"
)

// The reasons a record and a decision carry.
const (
	ReasonErrorRate        = "error-rate"
	ReasonCandidateChanged = "candidate-changed"
	ReasonNotEnough        = "not-enough-evidence"
	ReasonUnproven         = "rollback-target-unproven"
	ReasonBudgetSpent      = "budget-spent"
	ReasonBudgetUnknown    = "budget-unknown"
	// ReasonOtherBackend holds a release while the model has a deployment that is neither its candidate nor its old revision.
	ReasonOtherBackend = "other-backend"
	// ReasonWeightsSetAside holds a release while the candidate or the old revision asks for HoldCap admission.
	// A gateway then keeps the old order of the backends and applies no weight, so the next weight would be a number on the object only.
	ReasonWeightsSetAside = "weights-set-aside"
	// ReasonEvidenceUnread keeps a held release where it is while a gateway replica cannot be read.
	ReasonEvidenceUnread = "evidence-unread"
	// ReasonCandidateUnproven holds a passed step whose candidate was not shown to answer with its artifact still.
	ReasonCandidateUnproven = "candidate-unproven"
	ReasonObserving         = "observing"
	ReasonSettling          = "settling"
	ReasonClockBehind       = "clock-behind-record"
	ReasonOver              = "over"
	// ReasonAborted is the cause of a rollback a person asked for.
	ReasonAborted = "aborted"
	// ReasonSeen marks a reading that was put on record beside another cohort's failure.
	ReasonSeen = "seen-at-failure"
)

// VerdictRecord is one verdict with the counts it was read from.
type VerdictRecord struct {
	Step     int       `json:"step"`
	Weight   int       `json:"weight"`
	Epoch    string    `json:"epoch,omitempty"`
	Verdict  Verdict   `json:"verdict"`
	Reason   string    `json:"reason,omitempty"`
	Started  int64     `json:"started"`
	OK       int64     `json:"ok"`
	Failed   int64     `json:"failed"`
	Unjudged int64     `json:"unjudged"`
	At       time.Time `json:"at"`
}

// State is the whole record of a release.
// Decide reads nothing else of the past, so a restart loses nothing that is in it.
type State struct {
	Release   string   `json:"release"`
	Plan      Plan     `json:"plan"`
	Candidate Identity `json:"candidate"`
	Stable    Identity `json:"stable"`
	// CandidateArtifact is what the candidate's replicas answered with when the release began, and must answer with before each higher weight.
	CandidateArtifact string `json:"candidateArtifact"`
	// StableArtifact is what the old revision's replicas answered with before the release began.
	StableArtifact string `json:"stableArtifact"`
	// StableReplicas is how many of them served then, which is what a rollback needs to answer again.
	StableReplicas int   `json:"stableReplicas"`
	Phase          Phase `json:"phase"`
	Step           int   `json:"step"`
	// Seq numbers the epoch picks are credited to now.
	Seq int `json:"seq"`
	// Judged numbers the closed epoch of this step, while settling or held.
	Judged int `json:"judged,omitempty"`
	// Gateways names every gateway process that could have counted a pick of this step's cohort.
	// A cohort is whole only while each of them can still be read.
	Gateways []string `json:"gateways,omitempty"`
	// Failures is the most failed picks each gateway process ever reported, for each epoch that is watched now.
	// A count only rises while its process lives, so a process that reports fewer has lost failures that happened, whoever remembers the earlier reading.
	Failures map[string]map[string]int64 `json:"failures,omitempty"`
	// Lost names the watched epochs of which a process once reported fewer counts than it had before.
	// What went missing is in no later reading, and new failures would fill the gap, so such an epoch is never read whole again.
	Lost []string `json:"lost,omitempty"`
	// StepSince is when this step's cohort was opened, and Since when the phase began.
	StepSince time.Time `json:"stepSince"`
	Since     time.Time `json:"since"`
	Reason    string    `json:"reason,omitempty"`
	// RollbackDue says a failure was found and the old revision was not proven yet.
	RollbackDue bool `json:"rollbackDue,omitempty"`
	// Cause is the failure a due rollback answers.
	Cause    string          `json:"cause,omitempty"`
	Verdicts []VerdictRecord `json:"verdicts,omitempty"`
}

// Epoch names the cohort of one sequence number of this release.
//
// The candidate object is part of the name.
// A deployment that is made again after a rollback can be released under the same id, and a gateway that remembers the first release's epochs must not take the second's for them.
func (s State) Epoch(seq int) string {
	sum := sha256.Sum256([]byte(s.Candidate.UID))
	return fmt.Sprintf("%s-%x.%d", s.Release, sum[:4], seq)
}

// Weight is the candidate's percent under this record.
func (s State) Weight() int {
	if s.Phase == PhaseRolledBack {
		return 0
	}
	return s.Plan.Steps[s.Step].Weight
}

// Share is the weight annotation that belongs to this record.
func (s State) Share() Share {
	return Share{Weight: s.Weight(), Digest: s.Candidate.Digest, Epoch: s.Epoch(s.Seq)}
}

// Affected is the picks of the candidate that failed, and those still open when a failure was found.
// A cohort that was read twice, once for its pass and once for a later failure, is counted once, by its last reading.
func (s State) Affected() int64 {
	last := map[string]VerdictRecord{}
	for _, v := range s.Verdicts {
		last[v.Epoch] = v
	}
	var n int64
	for _, v := range last {
		n += v.Failed
		if v.Verdict == VerdictFail {
			n += v.Started - v.OK - v.Failed - v.Unjudged
		}
	}
	return n
}

// Evidence is the gateway's counts of the picks of one backend in one epoch.
type Evidence struct {
	Epoch   string
	Backend string
	// Started counts picks, and the other three how they ended.
	Started, OK, Failed, Unjudged int64
	// Left says every gateway process reported, in the reading that carried these counts, that it credits this epoch no more.
	Left bool
	// Partial says a process did not answer or a count went back.
	Partial bool
	// Back says a process gave a lower count than it gave before, which no later reading undoes.
	Back bool
	// FailedBy is the failed picks of this epoch that each process that was read reported, with an entry for one that reported none.
	FailedBy map[string]int64
	// CoveredSince is the latest start of a process that contributed, and zero when that is not known.
	CoveredSince time.Time
}

// BudgetState is the error budget of the service objective, as its calculator reports it.
type BudgetState string

// The budget states; anything but BudgetOK holds a release.
const (
	BudgetOK      BudgetState = "ok"
	BudgetSpent   BudgetState = "spent"
	BudgetUnknown BudgetState = "unknown"
)

// Proof is what the replicas of one object answered when each was asked what it serves.
// It has no field for a condition, because a Ready object says nothing of what it serves or how many serve it.
type Proof struct {
	Target Identity
	// Artifact is what the Answering replicas reported.
	Artifact  string
	Answering int
	// Others counts replicas that reported something else or could not be asked.
	Others int
	// Covered says every way a request can reach the object was asked.
	Covered   bool
	CheckedAt time.Time
}

// Inputs is everything Decide reads besides the record.
type Inputs struct {
	Now time.Time
	// Candidate is the candidate object as it is now, and zero when it is gone.
	Candidate Identity
	Evidence  []Evidence
	Budget    BudgetState
	// StableProof is nil until somebody asked.
	StableProof *Proof
	// CandidateProof is nil until somebody asked, which is before a weight goes up.
	CandidateProof *Proof
	// OtherBackends counts the model's backends that are neither the candidate nor the old revision as it was when the release began.
	OtherBackends int
	// WeightsSetAside says the candidate or the old revision asks for what makes a gateway apply no weight.
	WeightsSetAside bool
	// Gateways names every gateway process the evidence was read from.
	Gateways []string
	// Abort says a person asked for the candidate's traffic to be taken away.
	Abort bool
}

// Action is what a decision writes.
type Action string

// The actions; only ActionWait writes nothing.
const (
	ActionWait       Action = "wait"
	ActionCloseEpoch Action = "close-epoch"
	// ActionWitness puts on record a gateway process first seen in a step or a hold, or failures first read and counts first found lost in a look that writes nothing else.
	ActionWitness  Action = "witness"
	ActionAdvance  Action = "advance"
	ActionHold     Action = "hold"
	ActionComplete Action = "complete"
	ActionFreeze   Action = "freeze"
	ActionRollBack Action = "roll-back"
)

// maxWitnessed bounds the processes a record names, so the annotation that carries it stays small.
const maxWitnessed = 64

// WitnessOverflow stands in a record for the processes past that bound.
// No process has this name, so a cohort that carries it is never found whole.
const WitnessOverflow = "more"

// witnessOf is have and seen as one sorted list, and whether seen added to it.
func witnessOf(have, seen []string) ([]string, bool) {
	all := slices.Clone(have)
	for _, id := range seen {
		// A replica that gave no answer is a process the record names already, when it names one of that Pod.
		// Should it have started again, the new process goes on record by its own name once it is read.
		if pod, unread := strings.CutSuffix(id, "@"+UnreadProcess); unread && slices.ContainsFunc(have, func(w string) bool { return strings.HasPrefix(w, pod+"@") }) {
			continue
		}
		if !slices.Contains(all, id) {
			all = append(all, id)
		}
	}
	if len(all) == len(have) {
		return have, false
	}
	slices.Sort(all)
	if len(all) > maxWitnessed {
		all = append(slices.DeleteFunc(all, func(id string) bool { return id == WitnessOverflow })[:maxWitnessed-1], WitnessOverflow)
		// A record that was full already has not grown by more names it cannot hold.
		if slices.Equal(all, have) {
			return have, false
		}
	}
	return all, true
}

// Decision is one step of the record.
type Decision struct {
	Action  Action
	Verdict Verdict
	Reason  string
	// Next is the record to write, and the record read when the action is ActionWait.
	Next State
}

var releaseID = regexp.MustCompile(`\A[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?\z`)

// Begin is the record of a release that starts now at its first weight.
//
// It needs a proof that the candidate's own replicas answer with the candidate's artifact.
// Without it a rollout that has not finished would be judged by what the old Pods answer.
func Begin(release string, plan Plan, candidate, stable Identity, candidateArtifact, stableArtifact string,
	stableReplicas int, candidateProof *Proof, otherBackends int, now time.Time) (State, error) {
	if !releaseID.MatchString(release) {
		return State{}, fmt.Errorf("release id %q: lower-case letters, digits and dashes, at most 40", release)
	}
	if err := plan.Validate(); err != nil {
		return State{}, err
	}
	if candidate.UID == "" || stable.UID == "" || candidate.UID == stable.UID {
		return State{}, errors.New("the candidate and the old revision must be two objects that exist")
	}
	if stableReplicas < 1 {
		return State{}, errors.New("the old revision serves with no replica, so nothing could be rolled back to")
	}
	if otherBackends != 0 {
		return State{}, fmt.Errorf("%d other backends serve the model, and the traffic the candidate does not get would go to them unjudged", otherBackends)
	}
	if !candidateProof.holds(candidate, candidateArtifact, 1, now, plan.ProofMaxAge) {
		return State{}, errors.New("no proof that every replica of the candidate answers with the candidate's artifact")
	}
	return State{Release: release, Plan: plan, Candidate: candidate, Stable: stable, CandidateArtifact: candidateArtifact, StableArtifact: stableArtifact,
		StableReplicas: stableReplicas, Phase: PhaseObserving, Step: 0, Seq: 1, StepSince: now, Since: now}, nil
}

// holds reports whether the proof says that target answers with artifact from at least need replicas.
func (p *Proof) holds(target Identity, artifact string, need int, now time.Time, maxAge time.Duration) bool {
	if p == nil || p.Target != target || target.UID == "" || p.Artifact != artifact {
		return false
	}
	if p.Others != 0 || !p.Covered || p.Answering < need {
		return false
	}
	// A proof from the future is a clock nobody can reason about, so it is refused like an old one.
	return !p.CheckedAt.After(now) && now.Sub(p.CheckedAt) <= maxAge
}

// readings returns the counts of the candidate in one epoch of this release that can be counts at all.
// There can be more than one, when two readers answered, and then no one of them is preferred.
func (s State) readings(in Inputs, seq int) []Evidence {
	var out []Evidence
	for _, e := range in.Evidence {
		if e.Epoch != s.Epoch(seq) || e.Backend != s.Candidate.UID {
			continue
		}
		if e.Started < 0 || e.OK < 0 || e.Failed < 0 || e.Unjudged < 0 || e.OK+e.Failed+e.Unjudged > e.Started {
			continue
		}
		out = append(out, e)
	}
	return out
}

// failed reports whether the failures already exceed what any cohort that could still pass may hold.
// The smallest passing cohort is the divisor until more than that have finished, so a few picks that all fail do not have to wait for a sample that never comes.
func (p Plan) failed(e Evidence) bool {
	return e.Failed*1000 > p.MaxErrorPermille*max(e.OK+e.Failed, p.MinSamples)
}

// whole reports whether a reading lost none of the counts of its epoch.
//
// Every process read has to be older than the step, because a younger one took the place of a process nobody can ask any more.
// Every process whose failures are on record has to be read with all of them, because the reader's own memory of them does not outlive the controller.
func (s State) whole(e Evidence) bool {
	if e.Partial || e.Back || e.CoveredSince.IsZero() || e.CoveredSince.After(s.StepSince) || slices.Contains(s.Lost, e.Epoch) {
		return false
	}
	for process, most := range s.Failures[e.Epoch] {
		if now, read := e.FailedBy[process]; !read || now < most {
			return false
		}
	}
	return true
}

// passedWith is the failed picks a cohort was read with when its pass was written, and zero for an epoch without one.
// A record of the version before the failures were kept by process has this number and no other.
func (s State) passedWith(epoch string) int64 {
	for _, v := range slices.Backward(s.Verdicts) {
		if v.Epoch == epoch && v.Verdict == VerdictPass {
			return v.Failed
		}
	}
	return 0
}

// wholeWatch reports whether every watched epoch was read, and by whole readings only.
func (s State) wholeWatch(in Inputs) bool {
	for _, seq := range s.watched() {
		read := s.readings(in, seq)
		if len(read) == 0 || slices.ContainsFunc(read, func(e Evidence) bool { return !s.whole(e) }) {
			return false
		}
	}
	return true
}

// lossSeen is the epochs on record as lost with those this look shows a loss in, and whether it added one.
//
// A loss is a count the reader saw go back in its process, a process that reports fewer failures than the record holds for it,
// or a reading of every process with fewer failures than the cohort passed with.
// A process that was not read says nothing of a loss, and the reading it is missing from is not whole for that reason.
// The loss is kept because the look that shows it may be the only one: the picks that follow raise the count past it again.
func (s State) lossSeen(in Inputs) []string {
	lost := s.Lost
	add := func(epoch string) {
		if !slices.Contains(lost, epoch) {
			// Copied, so a decision never writes into the record it was given.
			lost = append(slices.Clone(lost), epoch)
		}
	}
	for _, seq := range s.watched() {
		// What the reader saw is taken from every row of the epoch, also from one whose counts cannot be and that is read for nothing else.
		for _, e := range in.Evidence {
			if e.Back && e.Epoch == s.Epoch(seq) && e.Backend == s.Candidate.UID {
				add(e.Epoch)
			}
		}
		for _, e := range s.readings(in, seq) {
			back := !e.Partial && e.Failed < s.passedWith(e.Epoch)
			for process, now := range e.FailedBy {
				back = back || now < s.Failures[e.Epoch][process]
			}
			if back {
				add(e.Epoch)
			}
		}
	}
	return lost
}

// failuresSeen is the failures on record raised to what the processes report in the readings of the watched epochs, and whether any rose.
//
// Only the processes named count, which are those on record, so the record stays as small as its list of processes.
// The maps on record are never written into, so a decision that is not written leaves them as they were.
func (s State) failuresSeen(in Inputs, named []string) (map[string]map[string]int64, bool) {
	seen, rose := s.Failures, false
	for _, seq := range s.watched() {
		for _, e := range s.readings(in, seq) {
			for process, now := range e.FailedBy {
				if now <= seen[e.Epoch][process] || !slices.Contains(named, process) {
					continue
				}
				if !rose {
					seen, rose = make(map[string]map[string]int64, len(s.Failures)+1), true
					for epoch, by := range s.Failures {
						seen[epoch] = maps.Clone(by)
					}
				}
				if seen[e.Epoch] == nil {
					seen[e.Epoch] = map[string]int64{}
				}
				seen[e.Epoch][process] = now
			}
		}
	}
	return seen, rose
}

// passed reports whether a closed cohort shows enough, with every pick still open counted as a failure.
func (s State) passed(e Evidence) bool {
	if !e.Left || !s.whole(e) {
		return false
	}
	finished := e.OK + e.Failed
	open := e.Started - finished - e.Unjudged
	return finished >= s.Plan.MinSamples && (e.Failed+open)*1000 <= s.Plan.MaxErrorPermille*(finished+open)
}

// watched is the epochs a failure is looked for in: the open one, and the closed cohort while it is being judged or held.
func (s State) watched() []int {
	seqs := []int{s.Seq}
	if s.Phase == PhaseSettling || s.Phase == PhaseHeld {
		seqs = append(seqs, s.Judged)
	}
	return seqs
}

// failure looks for a reason to take the candidate's traffic away, in everything that can show one.
func (s State) failure(in Inputs) (string, Evidence, bool) {
	if in.Candidate.UID != s.Candidate.UID || in.Candidate.Digest != s.Candidate.Digest {
		return ReasonCandidateChanged, Evidence{}, true
	}
	for _, seq := range s.watched() {
		// Any reading that shows a failure is one, because a second reading does not take the failed requests back.
		for _, e := range s.readings(in, seq) {
			if s.Plan.failed(e) {
				return ReasonErrorRate, e, true
			}
		}
	}
	return "", Evidence{}, false
}

func (s State) record(v Verdict, reason string, e Evidence, now time.Time) State {
	// Copied, so a decision never writes into the record it was given.
	s.Verdicts = append(append([]VerdictRecord(nil), s.Verdicts...), VerdictRecord{Step: s.Step, Weight: s.Weight(),
		Epoch: e.Epoch, Verdict: v, Reason: reason, Started: e.Started, OK: e.OK, Failed: e.Failed, Unjudged: e.Unjudged, At: now})
	return s
}

// rollBackOrFreeze is the only place a weight goes down.
func (s State) rollBackOrFreeze(in Inputs, cause string, v Verdict) Decision {
	if in.OtherBackends == 0 && in.StableProof.holds(s.Stable, s.StableArtifact, s.StableReplicas, in.Now, s.Plan.ProofMaxAge) {
		s.Phase, s.Seq, s.Since, s.Reason, s.RollbackDue, s.Cause = PhaseRolledBack, s.Seq+1, in.Now, cause, false, cause
		return Decision{Action: ActionRollBack, Verdict: v, Reason: cause, Next: s}
	}
	// A rollback that is owed already is on record, and one that a person asks for in a freeze is put there.
	if s.Phase == PhaseFrozen && s.RollbackDue {
		return Decision{Action: ActionWait, Reason: ReasonUnproven, Next: s}
	}
	s.Phase, s.Since, s.Reason, s.RollbackDue, s.Cause = PhaseFrozen, in.Now, ReasonUnproven, true, cause
	return Decision{Action: ActionFreeze, Verdict: v, Reason: ReasonUnproven, Next: s}
}

// goOn moves a passed step to the next weight, or ends the release after the watch.
// whole says the watched epochs were read whole, as the record stood before this look wrote a pass into it.
func (s State) goOn(in Inputs, v Verdict, whole bool) Decision {
	reason, last := "", s.Step == len(s.Plan.Steps)-1
	switch {
	// The requests that the candidate does not get may go to a deployment nobody judged, and a completed release would say that the model is served by what passed.
	case in.OtherBackends != 0:
		reason = ReasonOtherBackend
	// The cohort may hold enough requests from before the weights were set aside, and still the candidate gets none now.
	case in.WeightsSetAside:
		reason = ReasonWeightsSetAside
	case in.Budget == BudgetSpent:
		reason = ReasonBudgetSpent
	case in.Budget != BudgetOK:
		reason = ReasonBudgetUnknown
	// The picks made since the cohort was closed are judged by the look for a failure alone, which finds nothing in counts that were lost.
	// So a step is left only in a look that read every process and lost nothing of either watched epoch.
	// It is asked before the candidate is, so its replicas are not sent a request in every look of a release that cannot go on yet.
	case !everyProcessRead(in.Gateways) || !whole:
		reason = ReasonEvidenceUnread
	// The cohort says how the requests went, and not what answered them.
	// A replica that came up since with another artifact would take the larger share unjudged, so each replica is asked again before the weight goes up.
	case !last && !in.CandidateProof.holds(s.Candidate, s.CandidateArtifact, 1, in.Now, s.Plan.ProofMaxAge):
		reason = ReasonCandidateUnproven
	}
	if reason != "" {
		if s.Phase == PhaseHeld {
			return Decision{Action: ActionWait, Reason: reason, Next: s}
		}
		s.Phase, s.Since, s.Reason = PhaseHeld, in.Now, reason
		return Decision{Action: ActionHold, Verdict: v, Reason: reason, Next: s}
	}
	// Only this step's epochs were watched, and the next step watches another.
	s.Reason, s.Judged, s.Since, s.Failures, s.Lost = "", 0, in.Now, nil, nil
	if last {
		s.Phase = PhaseCompleted
		return Decision{Action: ActionComplete, Verdict: v, Next: s}
	}
	s.Phase, s.Step, s.Seq, s.StepSince = PhaseObserving, s.Step+1, s.Seq+1, in.Now
	// The next cohort is opened before these processes, which are the ones the pass was just read from.
	s.Gateways, _ = witnessOf(nil, in.Gateways)
	return Decision{Action: ActionAdvance, Verdict: v, Next: s}
}

// Over reports whether nothing but a person's abort or close changes the release any more.
// A freeze that owes a rollback is not over, because the rollback is paid once the old revision is proven.
func (s State) Over() bool {
	return s.Phase == PhaseRolledBack || s.Phase == PhaseCompleted || (s.Phase == PhaseFrozen && !s.RollbackDue)
}

// Decide is the one rule of what a release does next.
//
// It reads the record and the inputs and nothing else, so the same call after a restart gives the same answer.
// A failure is looked for first in every phase that still moves, because it is the only finding that may follow a pass.
func Decide(s State, in Inputs) Decision {
	switch s.Phase {
	case PhaseObserving, PhaseSettling, PhaseHeld:
	case PhaseFrozen:
		if in.Now.Before(s.Since) {
			return Decision{Action: ActionWait, Reason: ReasonOver, Next: s}
		}
		if s.RollbackDue {
			return s.rollBackOrFreeze(in, s.Cause, VerdictNone)
		}
		// A freeze for want of evidence waits for a person, and an abort is that person.
		if in.Abort {
			return s.rollBackOrFreeze(in, ReasonAborted, VerdictNone)
		}
		return Decision{Action: ActionWait, Reason: ReasonOver, Next: s}
	default:
		return Decision{Action: ActionWait, Reason: ReasonOver, Next: s}
	}
	// What this look adds to the record is read before the record is changed, so a loss is measured against the failures of earlier looks.
	seen := s
	seen.Lost = s.lossSeen(in)
	names, grew := witnessOf(s.Gateways, in.Gateways)
	failures, rose := s.failuresSeen(in, names)
	seen.Gateways, seen.Failures = names, failures
	more := grew || rose || len(seen.Lost) != len(s.Lost)
	// Every deadline below is counted from a time in the record, and a clock behind it would put them all in the future or the past at once.
	// Nothing is decided then, and what the look witnessed is written all the same, because the next look may not show it again.
	if in.Now.Before(s.Since) {
		if more {
			return Decision{Action: ActionWitness, Reason: ReasonClockBehind, Next: seen}
		}
		return Decision{Action: ActionWait, Reason: ReasonClockBehind, Next: s}
	}
	if cause, e, found := s.failure(in); found {
		// The other cohort's reading goes on record beside the failure, so the affected requests are all that was known.
		for _, seq := range s.watched() {
			if read := s.readings(in, seq); len(read) > 0 && read[0].Epoch != e.Epoch {
				s = s.record(VerdictNone, ReasonSeen, read[0], in.Now)
			}
		}
		return s.record(VerdictFail, cause, e, in.Now).rollBackOrFreeze(in, cause, VerdictFail)
	}
	// An abort takes the same way down as a failure, so the old revision has to be proven for it as well.
	// A failure found in the same look is named first, because it is what the record should say happened.
	if in.Abort {
		return s.rollBackOrFreeze(in, ReasonAborted, VerdictNone)
	}
	// A gateway process that appears while an epoch is watched counts picks of it, in a step and in a hold alike.
	// It may also have counted them while nobody could read it.
	// It goes on record before anything else is decided, so that no reading is found whole after that process is gone.
	if grew {
		return Decision{Action: ActionWitness, Reason: s.waitingFor(), Next: seen}
	}
	d := seen.move(in)
	// A wait writes nothing, so failures first read and a loss first seen in a look that decides nothing else are written by themselves.
	if more && d.Action == ActionWait {
		d.Action = ActionWitness
	}
	return d
}

// waitingFor is the reason a look that changes neither phase nor weight gives.
func (s State) waitingFor() string {
	switch s.Phase {
	case PhaseObserving:
		return ReasonObserving
	case PhaseSettling:
		return ReasonSettling
	}
	return s.Reason
}

// move is the decision of a phase that still moves, once no failure and no abort was found and every process read is on record.
func (s State) move(in Inputs) Decision {
	switch s.Phase {
	case PhaseObserving:
		if in.Now.Sub(s.Since) < s.Plan.Steps[s.Step].Observe {
			return Decision{Action: ActionWait, Reason: ReasonObserving, Next: s}
		}
		// The cohort is closed by giving the next picks another epoch at the same weight.
		// Only then can its last reply be waited for, because nothing new joins it.
		s.Phase, s.Judged, s.Seq, s.Since, s.Reason = PhaseSettling, s.Seq, s.Seq+1, in.Now, ""
		return Decision{Action: ActionCloseEpoch, Reason: ReasonSettling, Next: s}
	case PhaseSettling:
		// Every reading of the cohort has to pass, so two readers that disagree are not enough evidence.
		read := s.readings(in, s.Judged)
		e := Evidence{Epoch: s.Epoch(s.Judged)}
		if len(read) > 0 {
			e = read[0]
		}
		if len(read) > 0 && !slices.ContainsFunc(read, func(e Evidence) bool { return !s.passed(e) }) {
			return s.record(VerdictPass, "", e, in.Now).goOn(in, VerdictPass, s.wholeWatch(in))
		}
		if in.Now.Sub(s.Since) <= s.Plan.Grace {
			return Decision{Action: ActionWait, Reason: ReasonSettling, Next: s}
		}
		// Not a failure: nothing showed the candidate to be bad, so its traffic is not moved, and nothing showed it to be good either.
		s = s.record(VerdictNotEnough, ReasonNotEnough, e, in.Now)
		s.Phase, s.Since, s.Reason = PhaseFrozen, in.Now, ReasonNotEnough
		return Decision{Action: ActionFreeze, Verdict: VerdictNotEnough, Reason: ReasonNotEnough, Next: s}
	default:
		return s.goOn(in, VerdictNone, s.wholeWatch(in))
	}
}

// everyProcessRead reports whether the reading names a gateway process and none of those it lists gave no answer.
func everyProcessRead(gateways []string) bool {
	return len(gateways) > 0 && !slices.ContainsFunc(gateways, func(id string) bool { return strings.HasSuffix(id, "@"+UnreadProcess) })
}
