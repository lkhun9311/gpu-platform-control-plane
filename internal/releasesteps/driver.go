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
	Evidence(ctx context.Context, namespace, model, backendUID string, epochs, witnessed []string) (Reading, error)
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

// ErrNotOwned is a release on an object that no longer carries the label admission holds its weight by.
var ErrNotOwned = errors.New("the release is not the release identity's to drive")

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

// setsWeightsAside reports whether the deployment asks for HoldCap admission, with which a gateway applies no weight to its model.
// The spec alone is read: a gateway follows it once the engine is capped, so this holds a release a little before the weights stop and never after.
func setsWeightsAside(d *platformv1.InferenceDeployment) bool {
	return d.Spec.Admission != nil && d.Spec.Admission.Mode == platformv1.AdmissionModeHoldCap
}

// others counts the model's backends in the namespace that are neither of the two.
// An object made again under the old revision's name is another backend, and so is the old revision once its image or model was changed in place.
// Nobody asked either what it serves, and it takes the requests that the candidate does not get.
func (dr *Driver) others(ctx context.Context, cand *platformv1.InferenceDeployment, stable Identity) (int, error) {
	var list platformv1.InferenceDeploymentList
	if err := dr.Client.List(ctx, &list, client.InNamespace(cand.Namespace)); err != nil {
		return 0, err
	}
	n := 0
	for i := range list.Items {
		d := &list.Items[i]
		if d.Spec.Model.Name == cand.Spec.Model.Name && d.UID != cand.UID && IdentityOf(d) != stable {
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
	if err := dr.Client.Get(ctx, types.NamespacedName{Namespace: candidate.Namespace, Name: stableName}, &stable); err != nil {
		return State{}, err
	}
	for _, d := range []*platformv1.InferenceDeployment{&cand, &stable} {
		// A record is a release that began on the object, running or over, and a weight was given by one.
		// On the candidate either would be replaced, and on the old revision a weight would take its percent before the candidate's.
		if _, has := d.Annotations[RecordAnnotation]; has {
			return State{}, fmt.Errorf("%s already carries a release record", d.Name)
		}
		if _, weighted := d.Annotations[WeightAnnotation]; weighted {
			return State{}, fmt.Errorf("%s still carries a traffic weight of an earlier release", d.Name)
		}
		if d.Labels[OwnerLabel] != OwnerValue {
			return State{}, fmt.Errorf("%s does not carry the label %s=%s, so its weight would not be held for the release identity", d.Name, OwnerLabel, OwnerValue)
		}
		if setsWeightsAside(d) {
			return State{}, fmt.Errorf("%s asks for HoldCap admission, and the gateways apply no weight to a model with such a deployment", d.Name)
		}
	}
	// The candidate is the younger of the two.
	// Of two releases that name each other's object as the old revision at most one meets this, so they cannot both begin.
	if !Older(&stable, &cand) {
		return State{}, fmt.Errorf("%s is not older than %s, and a release moves traffic from the older deployment to the younger", stable.Name, cand.Name)
	}
	if stable.Spec.Model.Name != cand.Spec.Model.Name {
		return State{}, fmt.Errorf("%s serves %q and %s serves %q", cand.Name, cand.Spec.Model.Name, stable.Name, stable.Spec.Model.Name)
	}
	n, err := dr.others(ctx, &cand, IdentityOf(&stable))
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
	// The first cohort is opened before the gateway processes that run now.
	// With one of them unread it could never be found whole, so the release would start only to freeze.
	var gateways []string
	if dr.Evidence != nil {
		reading, err := dr.Evidence.Evidence(ctx, cand.Namespace, cand.Spec.Model.Name, string(cand.UID), nil, nil)
		if err != nil || !reading.Whole {
			return State{}, fmt.Errorf("not every gateway replica could be read, so the first step could not be judged: %v", err)
		}
		gateways, _ = witnessOf(nil, reading.Gateways)
	}
	// The clock is read after every source answered, so the step is not stamped before its weight could be written.
	// The proofs are then no older than allowed at the write.
	now := dr.Now()
	// With no artifact named, the old revision is whatever every one of its replicas answers with now.
	if stableArtifact == "" && stableProof != nil {
		stableArtifact = stableProof.Artifact
	}
	// An artifact with no name agrees with any other that has none, so nothing could be held to it at a rollback.
	if stableArtifact == "" {
		return State{}, errors.New("no proof that every replica of the old revision answers with its artifact: they name none, so nothing could be rolled back to")
	}
	if !stableProof.holds(IdentityOf(&stable), stableArtifact, 1, now, plan.ProofMaxAge) {
		return State{}, errors.New("no proof that every replica of the old revision answers with its artifact, so nothing could be rolled back to")
	}
	s, err := Begin(release, plan, IdentityOf(&cand), IdentityOf(&stable), candidateArtifact, stableArtifact,
		stableProof.Answering, candProof, n, now)
	if err != nil {
		return State{}, err
	}
	s.Gateways = gateways
	return s, dr.write(ctx, &cand, s)
}

// Older reports whether a was created before b, by the order the gateway gives a model's deployments.
func Older(a, b *platformv1.InferenceDeployment) bool {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.Name < b.Name
	}
	return a.CreationTimestamp.Before(&b.CreationTimestamp)
}

// Abort takes the candidate's traffic away because a person asked, by the one way a weight goes down.
//
// The old revision is asked first, as for a failure.
// When it cannot be proven the release freezes with the rollback owed, and Step rolls back once the proof holds.
// A release that is over, or that owes a rollback already, is not changed.
func (dr *Driver) Abort(ctx context.Context, candidate types.NamespacedName) (Decision, error) {
	return dr.step(ctx, candidate, true)
}

// Close takes the weight and the record off a candidate whose release completed, so that it can be the old revision of the next.
//
// It needs the candidate to be the model's only deployment.
// Without its weight the oldest deployment is the first choice again, and an old revision still there would take the traffic back unjudged.
func (dr *Driver) Close(ctx context.Context, candidate types.NamespacedName) error {
	var cand platformv1.InferenceDeployment
	if err := dr.Client.Get(ctx, candidate, &cand); err != nil {
		return err
	}
	s, has, err := ReadState(&cand)
	if err != nil {
		return err
	}
	if !has || s.Phase != PhaseCompleted {
		return fmt.Errorf("%s carries no release that completed", candidate)
	}
	// With nothing as the second to leave out, so every other deployment of the model is counted.
	n, err := dr.others(ctx, &cand, Identity{})
	if err != nil {
		return err
	}
	if n != 0 {
		return fmt.Errorf("%d other deployments serve the model, and the oldest of them would be the first choice again", n)
	}
	out := cand.DeepCopy()
	delete(out.Annotations, RecordAnnotation)
	delete(out.Annotations, WeightAnnotation)
	return dr.Client.Update(ctx, out)
}

// Step reads the record, decides once and writes what was decided.
//
// An error is a record that could not be read or written, and then nothing changed.
// A source that fails is not an error: its part of the inputs is missing, which the decision counts as no evidence, an unknown budget or no proof.
func (dr *Driver) Step(ctx context.Context, candidate types.NamespacedName) (Decision, error) {
	return dr.step(ctx, candidate, false)
}

func (dr *Driver) step(ctx context.Context, candidate types.NamespacedName, abort bool) (Decision, error) {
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
	// The weight is held for the release identity only on an object that carries the label, and the old revision's likewise.
	// Once an operator has taken either back, anybody who may edit it can write a weight, so nothing more is decided here.
	var stable platformv1.InferenceDeployment
	if err := dr.Client.Get(ctx, types.NamespacedName{Namespace: cand.Namespace, Name: s.Stable.Name}, &stable); client.IgnoreNotFound(err) != nil {
		return Decision{Action: ActionWait, Next: s}, err
	}
	for _, d := range []*platformv1.InferenceDeployment{&cand, &stable} {
		// An old revision that is gone has no label to miss, and the proof it cannot give is what stops a rollback to it.
		if d.Name != "" && d.Labels[OwnerLabel] != OwnerValue {
			return Decision{Action: ActionWait, Next: s}, fmt.Errorf("%w: %s does not carry the label %s=%s", ErrNotOwned, d.Name, OwnerLabel, OwnerValue)
		}
	}
	in := Inputs{Candidate: IdentityOf(&cand), Budget: BudgetUnknown, Abort: abort,
		WeightsSetAside: setsWeightsAside(&cand) || setsWeightsAside(&stable)}
	if in.OtherBackends, err = dr.others(ctx, &cand, s.Stable); err != nil {
		return Decision{Action: ActionWait, Next: s}, err
	}
	if dr.Evidence != nil {
		epochs := []string{s.Epoch(s.Seq)}
		if s.Judged != 0 {
			epochs = append(epochs, s.Epoch(s.Judged))
		}
		// An error leaves the evidence empty, which can freeze a release and can never move its weight.
		// Rows that came back beside the error are dropped too: the source says it could not read everything.
		if reading, err := dr.Evidence.Evidence(ctx, cand.Namespace, cand.Spec.Model.Name, s.Candidate.UID, epochs, s.Gateways); err == nil {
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
		if stable.Name != "" {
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
