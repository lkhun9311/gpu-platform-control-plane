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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Reading is the gateway's counts as one look at every gateway process found them.
type Reading struct {
	Rows []Evidence
	// Gateways names every gateway process that was read.
	Gateways []string
	// Whole says there was a gateway replica and every one that runs was read.
	Whole bool
}

// EvidenceSource reads the gateway's counts of one backend for the named epochs.
// It sets Left, Partial and CoveredSince from every gateway process, and holds the cohort to the processes witnessed for it.
type EvidenceSource interface {
	Evidence(ctx context.Context, namespace, backendUID string, epochs, witnessed []string) (Reading, error)
}

// BudgetSource is the error budget of the model's service objective.
// It answers BudgetUnknown whenever it cannot tell, and the driver treats every answer but BudgetOK the same way.
type BudgetSource interface {
	BudgetState(ctx context.Context, namespace, model string) BudgetState
}

// Prover asks each replica of a deployment what it serves.
type Prover interface {
	Prove(ctx context.Context, d *platformv1.InferenceDeployment) (*Proof, error)
}

// ErrForeignWeight is a weight annotation that is not the one the record wrote.
var ErrForeignWeight = errors.New("the traffic weight on the candidate is not the one its release record wrote")

// Driver moves one release by one decision at a time, and keeps nothing between two calls.
type Driver struct {
	Client   client.Client
	Evidence EvidenceSource
	Budget   BudgetSource
	Prover   Prover
	// Now is the clock every deadline is read from.
	Now func() time.Time
}

// IdentityOf is the identity of a deployment as it is now.
func IdentityOf(d *platformv1.InferenceDeployment) Identity {
	return Identity{Name: d.Name, UID: string(d.UID), Digest: ArtifactDigest(&d.Spec)}
}

// ReadState returns the record on a candidate, and false when it has none.
func ReadState(d *platformv1.InferenceDeployment) (State, bool, error) {
	raw, ok := d.Annotations[RecordAnnotation]
	if !ok {
		return State{}, false, nil
	}
	var s State
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return State{}, true, fmt.Errorf("release record of %s/%s: %w", d.Namespace, d.Name, err)
	}
	// A record that could not have been written here is not acted on, because Weight would index past its plan.
	if s.Plan.Validate() != nil || s.Step < 0 || s.Step >= len(s.Plan.Steps) || s.Seq < 1 || s.Candidate.UID != string(d.UID) || !s.coherent() {
		return State{}, true, fmt.Errorf("release record of %s/%s does not describe a release of this object", d.Namespace, d.Name)
	}
	return s, true, nil
}

// coherent reports whether the phase is one Decide could have written with the rest of the record.
// A phase that claims a pass has to carry it, so a record edited into a later phase is not taken for one that earned it.
func (s State) coherent() bool {
	passed := len(s.Verdicts) > 0 && s.Verdicts[len(s.Verdicts)-1].Verdict == VerdictPass && s.Verdicts[len(s.Verdicts)-1].Step == s.Step
	switch s.Phase {
	case PhaseObserving, PhaseFrozen, PhaseRolledBack:
		return true
	case PhaseSettling:
		return s.Judged >= 1 && s.Judged == s.Seq-1
	case PhaseHeld:
		return s.Judged >= 1 && s.Judged == s.Seq-1 && passed
	case PhaseCompleted:
		return s.Step == len(s.Plan.Steps)-1 && passed
	}
	return false
}

// write puts the record and the weight that belongs to it on the candidate in one update.
// The update carries the resourceVersion that was read, so of two writers that decided on the same record one is refused.
func (dr *Driver) write(ctx context.Context, cand *platformv1.InferenceDeployment, s State) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	out := cand.DeepCopy()
	if out.Annotations == nil {
		out.Annotations = map[string]string{}
	}
	out.Annotations[RecordAnnotation] = string(raw)
	out.Annotations[WeightAnnotation] = s.Share().String()
	return dr.Client.Update(ctx, out)
}

// others counts the model's backends in the namespace that are neither of the two.
func (dr *Driver) others(ctx context.Context, cand *platformv1.InferenceDeployment, stable string) (int, error) {
	var list platformv1.InferenceDeploymentList
	if err := dr.Client.List(ctx, &list, client.InNamespace(cand.Namespace)); err != nil {
		return 0, err
	}
	n := 0
	for i := range list.Items {
		d := &list.Items[i]
		if d.Spec.Model.Name == cand.Spec.Model.Name && d.Name != cand.Name && d.Name != stable {
			n++
		}
	}
	return n, nil
}

// Begin starts a release of the candidate beside the named old revision, at the plan's first weight.
//
// Both are asked what they serve first.
// The replicas of the old revision that answer now are the ones a rollback will need to answer again.
func (dr *Driver) Begin(ctx context.Context, candidate types.NamespacedName, stableName, release string, plan Plan,
	candidateArtifact, stableArtifact string) (State, error) {
	var cand, stable platformv1.InferenceDeployment
	if err := dr.Client.Get(ctx, candidate, &cand); err != nil {
		return State{}, err
	}
	if _, has := cand.Annotations[RecordAnnotation]; has {
		return State{}, fmt.Errorf("%s already carries a release record", candidate)
	}
	if err := dr.Client.Get(ctx, types.NamespacedName{Namespace: candidate.Namespace, Name: stableName}, &stable); err != nil {
		return State{}, err
	}
	// A weight left on the old revision by an earlier release would take its percent first and leave the candidate less than its own.
	if _, weighted := stable.Annotations[WeightAnnotation]; weighted {
		return State{}, fmt.Errorf("%s still carries a traffic weight of an earlier release", stable.Name)
	}
	if stable.Spec.Model.Name != cand.Spec.Model.Name {
		return State{}, fmt.Errorf("%s serves %q and %s serves %q", cand.Name, cand.Spec.Model.Name, stable.Name, stable.Spec.Model.Name)
	}
	n, err := dr.others(ctx, &cand, stableName)
	if err != nil {
		return State{}, err
	}
	candProof, err := dr.Prover.Prove(ctx, &cand)
	if err != nil {
		return State{}, fmt.Errorf("ask the candidate what it serves: %w", err)
	}
	stableProof, err := dr.Prover.Prove(ctx, &stable)
	if err != nil {
		return State{}, fmt.Errorf("ask the old revision what it serves: %w", err)
	}
	now := dr.Now()
	if !stableProof.holds(IdentityOf(&stable), stableArtifact, 1, now, plan.ProofMaxAge) {
		return State{}, errors.New("no proof that every replica of the old revision answers with its artifact, so nothing could be rolled back to")
	}
	s, err := Begin(release, plan, IdentityOf(&cand), IdentityOf(&stable), candidateArtifact, stableArtifact,
		stableProof.Answering, candProof, n, now)
	if err != nil {
		return State{}, err
	}
	// The first cohort is opened before the gateway processes that run now.
	// With one of them unread it could never be found whole, so the release would start only to freeze.
	if dr.Evidence != nil {
		reading, err := dr.Evidence.Evidence(ctx, cand.Namespace, s.Candidate.UID, nil, nil)
		if err != nil || !reading.Whole {
			return State{}, fmt.Errorf("not every gateway replica could be read, so the first step could not be judged: %v", err)
		}
		s.Gateways, _ = witnessOf(nil, reading.Gateways)
	}
	return s, dr.write(ctx, &cand, s)
}

// Step reads the record, decides once and writes what was decided.
//
// An error is a record that could not be read or written, and then nothing changed.
// A source that fails is not an error: its part of the inputs is missing, which the decision counts as no evidence, an unknown budget or no proof.
func (dr *Driver) Step(ctx context.Context, candidate types.NamespacedName) (Decision, error) {
	var cand platformv1.InferenceDeployment
	if err := dr.Client.Get(ctx, candidate, &cand); err != nil {
		return Decision{}, err
	}
	s, has, err := ReadState(&cand)
	if err != nil || !has {
		return Decision{Action: ActionWait}, err
	}
	// The record and the weight are written together, so a weight that differs was written by somebody else.
	// Nothing is decided on top of it, because the cohorts the record names were not routed at the weight it names.
	if cand.Annotations[WeightAnnotation] != s.Share().String() {
		return Decision{Action: ActionWait, Next: s}, fmt.Errorf("%w: found %q, the record says %q", ErrForeignWeight,
			cand.Annotations[WeightAnnotation], s.Share().String())
	}
	in := Inputs{Candidate: IdentityOf(&cand), Budget: BudgetUnknown}
	if in.OtherBackends, err = dr.others(ctx, &cand, s.Stable.Name); err != nil {
		return Decision{Action: ActionWait, Next: s}, err
	}
	if dr.Evidence != nil {
		epochs := []string{s.Epoch(s.Seq)}
		if s.Judged != 0 {
			epochs = append(epochs, s.Epoch(s.Judged))
		}
		// An error leaves the evidence empty, which can freeze a release and can never move its weight.
		// Rows that came back beside the error are dropped too: the source says it could not read everything.
		if reading, err := dr.Evidence.Evidence(ctx, cand.Namespace, s.Candidate.UID, epochs, s.Gateways); err == nil {
			in.Evidence, in.Gateways = reading.Rows, reading.Gateways
		}
	}
	if dr.Budget != nil {
		in.Budget = dr.Budget.BudgetState(ctx, cand.Namespace, cand.Spec.Model.Name)
	}
	// The clock is read after the sources answered.
	// A time read before them would start the next step in the past by however long they took, and shorten its observation.
	in.Now = dr.Now()
	d := Decide(s, in)
	// The replicas are asked only when a rollback is owed, because asking costs a request to each of them.
	if d.Next.RollbackDue && dr.Prover != nil {
		var stable platformv1.InferenceDeployment
		if err := dr.Client.Get(ctx, types.NamespacedName{Namespace: cand.Namespace, Name: s.Stable.Name}, &stable); err == nil {
			if proof, err := dr.Prover.Prove(ctx, &stable); err == nil {
				// The clock is read again, because asking took time and the proof is stamped after the first reading.
				in.StableProof, in.Now = proof, dr.Now()
				d = Decide(s, in)
			}
		}
	}
	// The candidate's replicas are asked only when nothing else keeps the weight from going up.
	if d.Reason == ReasonCandidateUnproven && dr.Prover != nil {
		if proof, err := dr.Prover.Prove(ctx, &cand); err == nil {
			in.CandidateProof, in.Now = proof, dr.Now()
			d = Decide(s, in)
		}
	}
	if d.Action == ActionWait {
		return d, nil
	}
	if err := dr.write(ctx, &cand, d.Next); err != nil {
		return Decision{Action: ActionWait, Next: s}, err
	}
	return d, nil
}
