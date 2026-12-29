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
	"encoding/json"
	"strings"
	"testing"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTheBudgetStateIsSpentUnknownOrOK(t *testing.T) {
	healthy := &set{}
	for range 200 {
		healthy.add(stories[0])
	}
	if b := healthy.score(t, -1).Budget(); b.State != StateOK || b.Freeze {
		t.Fatalf("200 good requests are %s with freeze %t, want ok and not frozen", b.State, b.Freeze)
	}

	// Three cut streams of 203 are over the one percent, whatever anything else was.
	cut := &set{}
	for range 200 {
		cut.add(stories[0])
	}
	for range 3 {
		cut.add(stories[1])
	}
	b := cut.score(t, -1).Budget()
	if b.Objectives[Completion].State != StateSpent || b.State != StateSpent || !b.Freeze {
		t.Fatalf("completion is %s and the state %s, want spent", b.Objectives[Completion].State, b.State)
	}
	// Refusals are beside the objective and cannot improve it.
	refused := &set{}
	*refused = *cut
	for range 500 {
		refused.add(stories[5])
	}
	r := refused.score(t, -1).Budget().Objectives[Completion]
	if r.State != StateSpent || r.Excluded != 500 || *r.LossLower != 3.0/203 {
		t.Fatalf("with 500 refusals completion is %s over %v with %d excluded, want still spent over 3/203", r.State, *r.LossLower, r.Excluded)
	}

	// A spent objective is spent although another is unknown, and an unknown one keeps the rest from being ok.
	mixed := &set{}
	for range 200 {
		mixed.add(stories[0])
	}
	mixed.add(story{gw: "inflight"})
	mixed.add(story{gw: "inflight"})
	mixed.add(story{gw: "inflight"})
	if b := mixed.score(t, -1).Budget(); b.State != StateUnknown || !b.Freeze || b.Objectives[Completion].Result != NoResult {
		t.Fatalf("three requests in flight of 203 give %s, want unknown: they straddle the one percent", b.State)
	}
}

func TestAReaderOfTheBudgetStateTrustsOnlyTheCounts(t *testing.T) {
	s := &set{}
	for range 200 {
		s.add(stories[0])
	}
	for range 3 {
		s.add(stories[1])
	}
	good := string(mustJSON(t, s.score(t, -1).Budget()))
	if b, err := ReadBudget([]byte(good)); err != nil || b.State != StateSpent {
		t.Fatalf("got %v and %q, want the state read back", err, b.State)
	}
	for name, edit := range map[string]func(string) string{
		"a state edited to ok": func(s string) string {
			return strings.Replace(s, `"state":"spent","freeze":true`, `"state":"ok","freeze":false`, 1)
		},
		"an objective edited to ok": func(s string) string {
			return strings.Replace(s, `"result":"MISSED","state":"spent"`, `"result":"MET","state":"ok"`, 1)
		},
		"freeze switched off":             func(s string) string { return strings.Replace(s, `"freeze":true`, `"freeze":false`, 1) },
		"losses edited away":              func(s string) string { return strings.Replace(s, `"bad":3`, `"bad":0`, 1) },
		"a total its counts do not reach": func(s string) string { return strings.Replace(s, `"requests":203`, `"requests":999`, 1) },
		"bounds edited to nothing lost": func(s string) string {
			return strings.Replace(s, `"loss_lower":0.014778325123152709`, `"loss_lower":0`, 1)
		},
		"bounds removed": func(s string) string {
			return strings.Replace(s, `"loss_upper":0.014778325123152709`, `"loss_upper":null`, 1)
		},
		"another schema":           func(s string) string { return strings.Replace(s, BudgetSchema, "gpuaas.slo.budget/v2", 1) },
		"another target":           func(s string) string { return strings.Replace(s, `"target_permille":990`, `"target_permille":900`, 1) },
		"a field it does not know": func(s string) string { return strings.Replace(s, `{"schema"`, `{"override":"ok","schema"`, 1) },
		"a file cut short":         func(s string) string { return s[:len(s)/2] },
		"an objective left out":    func(s string) string { return strings.Replace(s, `{"name":"completion"`, `{"name":"gap"`, 1) },
		"missing evidence ignored": func(s string) string {
			return strings.Replace(s, `"evidence_missing":[]`, `"evidence_missing":["x"]`, 1)
		},
		"a bracket after the object": func(s string) string { return s + "]" },
		"two objects":                func(s string) string { return s + s },
		"an empty file":              func(string) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			edited := edit(good)
			if edited == good {
				t.Fatal("the edit changed nothing, so it tested nothing")
			}
			if _, err := ReadBudget([]byte(edited)); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

// Counts large enough to wrap the comparison around must not read as a budget that is met.
func TestAReaderRefusesCountsThatWouldOverflow(t *testing.T) {
	huge, all := 1<<55, 1.0
	b := Budget{Schema: BudgetSchema, State: StateOK, Requests: huge, EvidenceMissing: []string{}}
	for _, o := range Objectives {
		b.Objectives = append(b.Objectives, BudgetObjective{Name: o.Name, TargetPermille: o.TargetPermille, Bad: huge, LossLower: &all, LossUpper: &all, Result: Met, State: StateOK})
	}
	if _, err := ReadBudget(mustJSON(t, b)); err == nil {
		t.Fatal("a budget of 2^55 losses that says ok was read without an error")
	}
}

// One objective edited to ok while another is still spent leaves the state as it was, so only the objective's own check can see it.
func TestAReaderRecomputesEachObjectiveAndNotOnlyTheState(t *testing.T) {
	s := &set{}
	for range 200 {
		s.add(stories[0])
	}
	for range 3 {
		s.add(stories[1])
	}
	// Twenty stalls put the gap over its budget too.
	for range 20 {
		s.add(stories[8])
	}
	good := string(mustJSON(t, s.score(t, -1).Budget()))
	edited := strings.Replace(good, `"result":"MISSED","state":"spent"`, `"result":"MET","state":"ok"`, 1)
	if strings.Count(good, `"result":"MISSED","state":"spent"`) < 2 || edited == good {
		t.Fatalf("the fixture does not have two spent objectives:\n%s", good)
	}
	if _, err := ReadBudget([]byte(edited)); err == nil {
		t.Fatal("no error")
	}
}
