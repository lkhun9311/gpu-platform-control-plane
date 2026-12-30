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
package sloledger

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// The three answers an objective can have over a record set.
const (
	Met      = "MET"
	Missed   = "MISSED"
	NoResult = "NO RESULT"
)

// The budget states a release policy reads.
const (
	StateOK      = "ok"
	StateSpent   = "spent"
	StateUnknown = "unknown"
)

// BudgetSchema names the format of Budget; a reader that meets another name must not guess.
const BudgetSchema = "gpuaas.slo.budget/v1"

// Budget is the machine-readable state of the objectives over one record set.
//
// The window is the record set that was scored, and whoever asks chooses that set.
// Unknown is a state of its own and not a kind of ok: a release policy freezes on it.
type Budget struct {
	Schema string `json:"schema"`
	// State is spent if any objective is, else unknown if any is, else ok.
	State string `json:"state"`
	// Freeze is true unless State is ok, so a reader that only wants the decision reads one field.
	Freeze     bool              `json:"freeze"`
	Objectives []BudgetObjective `json:"objectives"`
	// EvidenceMissing lists why no bound can be given at all; it is empty or every objective is unknown.
	EvidenceMissing []string `json:"evidence_missing"`
	// Requests is how many requests the record set holds, the unknown ones included.
	Requests int `json:"requests"`
	// Reasons counts the requests by why they got their verdicts, and Outside what the records hold that is no streaming request.
	Reasons map[string]int `json:"reasons"`
	Outside map[string]int `json:"outside"`
	Models  []string       `json:"models"`
}

// BudgetObjective is one objective's counts, bounds and state.
type BudgetObjective struct {
	Name           string `json:"name"`
	TargetPermille int    `json:"target_permille"`
	Good           int    `json:"good"`
	Bad            int    `json:"bad"`
	Excluded       int    `json:"excluded"`
	Unknown        int    `json:"unknown"`
	// LossLower counts every unknown as good and LossUpper as bad; both are null when nothing was counted.
	LossLower *float64 `json:"loss_lower"`
	LossUpper *float64 `json:"loss_upper"`
	Result    string   `json:"result"`
	State     string   `json:"state"`
}

// decide compares the bounds of the loss with the objective, in integers.
//
// An unknown request could have been good, bad or excluded.
// Counted as good it gives the smallest loss and counted as bad the largest, and excluded lies between the two.
// The answer is MET only when even the largest is within the budget, and MISSED only when even the smallest is over it.
func decide(c Counts, targetPermille int, evidenceMissing bool) string {
	n := c.Good + c.Bad + c.Unknown
	allowed := (1000 - targetPermille) * n
	switch {
	case evidenceMissing || n == 0:
		// An empty set is not a perfect one.
		return NoResult
	case (c.Bad+c.Unknown)*1000 <= allowed:
		return Met
	case c.Bad*1000 > allowed:
		return Missed
	}
	return NoResult
}

// bounds are the smallest and the largest loss the counts allow, or nil when they allow none to be named.
func bounds(c Counts, evidenceMissing bool) (lower, upper *float64) {
	n := c.Good + c.Bad + c.Unknown
	// With evidence missing the counts are of what was read, and a bound over them would be a bound on nothing.
	if n == 0 || evidenceMissing {
		return nil, nil
	}
	lo, hi := float64(c.Bad)/float64(n), float64(c.Bad+c.Unknown)/float64(n)
	return &lo, &hi
}

func stateOf(result string) string {
	switch result {
	case Met:
		return StateOK
	case Missed:
		return StateSpent
	}
	return StateUnknown
}

func overall(objectives []BudgetObjective) string {
	state := StateOK
	for _, o := range objectives {
		switch {
		case o.State == StateSpent:
			return StateSpent
		case o.State != StateOK:
			state = StateUnknown
		}
	}
	return state
}

// Budget is the budget state of the result.
func (r *Result) Budget() Budget {
	b := Budget{Schema: BudgetSchema, EvidenceMissing: append([]string{}, r.Missing...), Requests: len(r.Requests),
		Reasons: r.Why, Outside: r.Outside, Models: append([]string{}, r.Models...)}
	for i, o := range Objectives {
		c := r.Counts[i]
		bo := BudgetObjective{Name: o.Name, TargetPermille: o.TargetPermille, Good: c.Good, Bad: c.Bad, Excluded: c.Excluded, Unknown: c.Unknown}
		bo.LossLower, bo.LossUpper = bounds(c, len(r.Missing) > 0)
		bo.Result = decide(c, o.TargetPermille, len(r.Missing) > 0)
		bo.State = stateOf(bo.Result)
		b.Objectives = append(b.Objectives, bo)
	}
	b.State = overall(b.Objectives)
	b.Freeze = b.State != StateOK
	return b
}

// maxCount keeps every product of a count and a thousand far inside an int, so no count can wrap a comparison around.
const maxCount = 1 << 40

func sameBound(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// ReadBudget reads a budget state for a consumer that will act on it.
//
// It trusts the counts and nothing derived from them: every result and state is computed again and must equal what is written.
// So a file edited to say ok, cut short, or written under another schema is an error, and an error is a reason to freeze.
func ReadBudget(data []byte) (Budget, error) {
	var b Budget
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return Budget{}, fmt.Errorf("budget state: %w", err)
	}
	// More reports nothing after a stray closing bracket, so the next token itself must be the end of the input.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Budget{}, errors.New("budget state: something follows the object")
	}
	if b.Schema != BudgetSchema {
		return Budget{}, fmt.Errorf("budget state: schema %q, want %q", b.Schema, BudgetSchema)
	}
	if len(b.Objectives) != len(Objectives) {
		return Budget{}, fmt.Errorf("budget state: %d objectives, want %d", len(b.Objectives), len(Objectives))
	}
	for i, o := range b.Objectives {
		want := Objectives[i]
		if o.Name != want.Name || o.TargetPermille != want.TargetPermille {
			return Budget{}, fmt.Errorf("budget state: objective %d is %s at %d, want %s at %d", i, o.Name, o.TargetPermille, want.Name, want.TargetPermille)
		}
		if min(o.Good, o.Bad, o.Excluded, o.Unknown) < 0 || max(o.Good, o.Bad, o.Excluded, o.Unknown) > maxCount {
			return Budget{}, fmt.Errorf("budget state: %s has a count below zero or above %d", o.Name, maxCount)
		}
		if o.Good+o.Bad+o.Excluded+o.Unknown != b.Requests {
			return Budget{}, fmt.Errorf("budget state: the counts of %s do not add up to the %d requests", o.Name, b.Requests)
		}
		result := decide(Counts{o.Good, o.Bad, o.Excluded, o.Unknown}, o.TargetPermille, len(b.EvidenceMissing) > 0)
		lower, upper := bounds(Counts{o.Good, o.Bad, o.Excluded, o.Unknown}, len(b.EvidenceMissing) > 0)
		if !sameBound(o.LossLower, lower) || !sameBound(o.LossUpper, upper) {
			return Budget{}, fmt.Errorf("budget state: the bounds of %s are not those of its counts", o.Name)
		}
		if o.Result != result || o.State != stateOf(result) {
			return Budget{}, fmt.Errorf("budget state: %s says %s and %s, and its counts give %s", o.Name, o.Result, o.State, result)
		}
	}
	if state := overall(b.Objectives); b.State != state || b.Freeze != (state != StateOK) {
		return Budget{}, fmt.Errorf("budget state: says %s with freeze %t, and its objectives give %s", b.State, b.Freeze, state)
	}
	return b, nil
}
