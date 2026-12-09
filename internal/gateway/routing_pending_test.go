package gateway

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/metrics"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// studyPrompt is shaped like the 2026-12-08 run's prompts: 41,000 characters, the first 40,000 shared by every
// request of its group, so at the default 256-character chunk it hashes to 160 chunks of which 156 are the group's.
func studyPrompt(group, request int) string {
	head := fmt.Sprintf("group %d\n", group)
	own := fmt.Sprintf("request %d\n", request)
	return head + strings.Repeat("s", 40000-len(head)) + own + strings.Repeat("o", 1000-len(own))
}

// coldTokens is one unmatched study prompt's charge at the default configuration: 160 chunks of 64 estimated tokens.
const coldTokens = 160 * 64

// routingState is the load a decision sees, injected rather than built so each case states exactly what the
// 2026-12-08 rows say was in flight.
type routingState struct {
	outstanding, pending map[string]int
	// heldOn records the prompt's group, under another request, on this backend first, so it matches there.
	heldOn string
	// tieTurn is the tie rotation's position, which decides LeastQueue's and PrefixAffinity's ties.
	tieTurn uint64
}

func (s routingState) router(t *testing.T, refs []*BackendRef) *router {
	t.Helper()
	r := newRouter(DefaultRoutingConfig())
	if s.heldOn != "" {
		r.index.record("ns/"+s.heldOn, prefixChain("t", "m", studyPrompt(1, 0), r.cfg.ChunkChars, r.cfg.MaxChunks))
	}
	for k, v := range s.outstanding {
		r.outstanding["ns/"+k] = v
	}
	for k, v := range s.pending {
		r.pending["ns/"+k] = v
	}
	r.next["tie/"+refs[0].Namespace+"/m"] = s.tieTurn
	return r
}

func refsOf(policy string, names ...string) []*BackendRef {
	refs := make([]*BackendRef, 0, len(names))
	for _, n := range names {
		refs = append(refs, routeRef(n, policy))
	}
	return refs
}

type policyWant struct{ backend, reason string }

// The two decisions the 2026-12-08 run got wrong, and the edges of the rule that replaces them, under all three
// policies on the same state.
// LeastQueue and PrefixAffinity are given the pending prefill too, and must decide exactly as the run's rows say they
// did, because they never read it.
// Mutations that turn this red: place an unmatched prompt by outstanding requests alone, compare outstanding rather
// than pending in the escape, use >= for the escape's bound, or let PrefixAffinity read pending.
func TestPendingPrefillDecisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		backends []string
		state    routingState
		// prompt is the group and request of the arriving prompt; group 1 is the one heldOn recorded.
		group   int
		pending policyWant
		pa, lq  policyWant
		matched int
	}{{
		// shared-942 request 13: a 5/5 tie of outstanding requests, b holding three cold prefills (9, 11, 12) and a one
		// (10); both old policies took b on the tie.
		name:     "request 13 goes where one cold prefill waits, not three",
		backends: []string{"a", "b"},
		state: routingState{outstanding: map[string]int{"a": 5, "b": 5},
			pending: map[string]int{"a": coldTokens, "b": 3 * coldTokens}, tieTurn: 1},
		group:   2,
		pending: policyWant{"a", routePrefixNone},
		pa:      policyWant{"b", routePrefixNone},
		lq:      policyWant{"b", routeLeastQueue},
	}, {
		// shared-942 request 18: 156 of 160 chunks matched on b, load 4/3, two cold prefills pending on b and none on a.
		// One request of queue gap is 512 tokens against 9,984 matched, so PrefixAffinity stayed; the two prefills are
		// 20,480 estimated tokens against the same 9,984.
		name:     "request 18 escapes two cold prefills",
		backends: []string{"a", "b"},
		state: routingState{outstanding: map[string]int{"a": 3, "b": 4},
			pending: map[string]int{"b": 2 * coldTokens}, heldOn: "b"},
		group:   1,
		pending: policyWant{"a", routePrefixEscape},
		pa:      policyWant{"b", routePrefixMatch},
		lq:      policyWant{"a", routeLeastQueue},
		matched: 156,
	}, {
		name:     "a match stays when the pending gap equals the matched tokens",
		backends: []string{"a", "b"},
		state:    routingState{pending: map[string]int{"b": 156 * 64}, heldOn: "b"},
		group:    1,
		pending:  policyWant{"b", routePrefixMatch},
		pa:       policyWant{"b", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}, {
		name:     "a match escapes one token past the matched tokens",
		backends: []string{"a", "b"},
		state:    routingState{pending: map[string]int{"b": 156*64 + 1}, heldOn: "b"},
		group:    1,
		pending:  policyWant{"a", routePrefixEscape},
		pa:       policyWant{"b", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}, {
		// The gap is measured against the least pending of the others, so prefill waiting everywhere does not move it.
		name:     "a match stays when every backend has as much waiting",
		backends: []string{"a", "b"},
		state:    routingState{pending: map[string]int{"a": 5 * coldTokens, "b": 5 * coldTokens}, heldOn: "b"},
		group:    1,
		pending:  policyWant{"b", routePrefixMatch},
		pa:       policyWant{"b", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}, {
		name:     "an unmatched prompt breaks a pending tie by outstanding requests",
		backends: []string{"a", "b"},
		state: routingState{outstanding: map[string]int{"a": 3, "b": 1},
			pending: map[string]int{"a": coldTokens, "b": coldTokens}},
		group:   2,
		pending: policyWant{"b", routePrefixNone},
		pa:      policyWant{"b", routePrefixNone},
		lq:      policyWant{"b", routeLeastQueue},
	}, {
		// An escape leaves the match for the backend with the least prefill waiting, not the first other one.
		name:     "an escape goes to the least pending of three",
		backends: []string{"a", "b", "c"},
		state:    routingState{pending: map[string]int{"a": 4 * coldTokens, "b": 2 * coldTokens, "c": coldTokens}, heldOn: "a"},
		group:    1,
		pending:  policyWant{"c", routePrefixEscape},
		pa:       policyWant{"a", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}, {
		name:     "one backend never escapes",
		backends: []string{"a"},
		state:    routingState{pending: map[string]int{"a": 10 * coldTokens}, heldOn: "a"},
		group:    1,
		pending:  policyWant{"a", routePrefixMatch},
		pa:       policyWant{"a", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := func() string { return studyPrompt(tc.group, 99) }
			for _, p := range []struct {
				policy string
				want   policyWant
			}{
				{platformv1.RoutingPolicyPendingPrefill, tc.pending},
				{platformv1.RoutingPolicyPrefixAffinity, tc.pa},
				{platformv1.RoutingPolicyLeastQueue, tc.lq},
			} {
				refs := refsOf(p.policy, tc.backends...)
				r := tc.state.router(t, refs)
				_, dec := r.route(refs, p.policy, "t", "m", prompt)
				if dec.backend.Name != p.want.backend || dec.reason != p.want.reason {
					t.Errorf("%s chose %s for %s, want %s for %s", p.policy, dec.backend.Name, dec.reason, p.want.backend, p.want.reason)
				}
				if p.policy != platformv1.RoutingPolicyLeastQueue && dec.matched != tc.matched {
					t.Errorf("%s matched %d chunks, want %d", p.policy, dec.matched, tc.matched)
				}
			}
		})
	}
}

// LeastQueue and PrefixAffinity decide byte for byte as they did before PendingPrefill existed: the same sequence of
// prompts and releases gives the same backends, reasons and matches whether or not prefill is pending.
// Mutation that turns this red: let either old policy read r.pending, or charge it.
func TestOldPoliciesIgnorePendingPrefill(t *testing.T) {
	for _, policy := range []string{platformv1.RoutingPolicyLeastQueue, platformv1.RoutingPolicyPrefixAffinity} {
		run := func(skew map[string]int) []string {
			r := newRouter(DefaultRoutingConfig())
			for k, v := range skew {
				r.pending[k] = v
			}
			rng := rand.New(rand.NewPCG(7, 7))
			var held []routingDecision
			var went []string
			for i := range 200 {
				prompt := studyPrompt(rng.IntN(5), i)
				_, d := r.route(refsOf(policy, "a", "b", "c"), policy, "t", "m", func() string { return prompt })
				went = append(went, fmt.Sprintf("%s/%s/%d/%d/%d", d.backend.Name, d.reason, d.matched, d.load, d.least))
				held = append(held, d)
				if rng.IntN(3) == 0 {
					j := rng.IntN(len(held))
					held[j].firstContent()
					held[j].done()
				}
			}
			for k, v := range skew {
				if r.pending[k] != v {
					t.Fatalf("%s moved pending on %s from %d to %d", policy, k, v, r.pending[k])
				}
			}
			return went
		}
		clean := run(nil)
		skewed := run(map[string]int{"ns/a": 50 * coldTokens, "ns/b": 7})
		for i := range clean {
			if clean[i] != skewed[i] {
				t.Fatalf("%s decision %d changed with prefill pending: %s, then %s", policy, i, clean[i], skewed[i])
			}
		}
	}
}

// A request's charge is released exactly once, by whichever of first content and the end comes first, and follows a
// retry to the backend serving it.
// Cancellation, an upstream error and a stream with no content all end through done without first content; the
// pipeline specs check that each really reaches done.
// Mutations that turn this red: skip the pending release in done, release it again after first content, drop the
// transfer in move, or move a charge after the request ended.
func TestPendingPrefillChargeReleasedOnce(t *testing.T) {
	type step string
	const (
		first step = "first"
		done  step = "done"
		toB   step = "move-b"
		toA   step = "move-a"
	)
	type want struct{ a, b int }
	charge := coldTokens
	for _, tc := range []struct {
		name  string
		steps []step
		// after is the pending on a and b after each step, the charge first landing on a.
		after []want
	}{
		{"first content, then the end", []step{first, done}, []want{{0, 0}, {0, 0}}},
		{"first content twice", []step{first, first, done}, []want{{0, 0}, {0, 0}, {0, 0}}},
		{"cancelled, errored or ended without content", []step{done}, []want{{0, 0}}},
		{"done twice", []step{done, done, first}, []want{{0, 0}, {0, 0}, {0, 0}}},
		{"retried to b, then first content", []step{toB, first, done}, []want{{0, charge}, {0, 0}, {0, 0}}},
		{"retried to b, then ended without content", []step{toB, done}, []want{{0, charge}, {0, 0}}},
		{"retried to b and back", []step{toB, toA, done}, []want{{0, charge}, {charge, 0}, {0, 0}}},
		{"moved after first content", []step{first, toB, done}, []want{{0, 0}, {0, 0}, {0, 0}}},
		{"moved after the end", []step{done, toB}, []want{{0, 0}, {0, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRouter(DefaultRoutingConfig())
			refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
			_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", func() string { return studyPrompt(1, 0) })
			if d.backend.Name != "a" || d.charge != charge || r.pending["ns/a"] != charge {
				t.Fatalf("routed to %s with charge %d, pending %v", d.backend.Name, d.charge, r.pending)
			}
			for i, s := range tc.steps {
				switch s {
				case first:
					d.firstContent()
				case done:
					d.done()
				case toB:
					d.move(refs[1])
				case toA:
					d.move(refs[0])
				}
				if got := (want{r.pending["ns/a"], r.pending["ns/b"]}); got != tc.after[i] {
					t.Fatalf("after %v: pending %+v, want %+v", tc.steps[:i+1], got, tc.after[i])
				}
			}
			if r.outstanding["ns/a"] != 0 || r.outstanding["ns/b"] != 0 {
				t.Fatalf("outstanding left at %v", r.outstanding)
			}
		})
	}
}

// Many requests in flight, each taking its own random path through first content, retries and the end, in a random
// interleaving: the pending prefill on every backend always equals the charges the live requests still hold, never
// goes negative, and is zero once every request ended.
// Mutation that turns this red: any release that runs twice or not at all, or a transfer that loses or doubles a charge.
func TestPendingPrefillNeverLeaksOrGoesNegative(t *testing.T) {
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b", "c")
	for seed := range uint64(20) {
		rng := rand.New(rand.NewPCG(seed, 99))
		r := newRouter(DefaultRoutingConfig())
		type live struct {
			d       routingDecision
			on      string
			holds   int
			content bool
			ended   bool
		}
		var reqs []*live
		check := func(op string) {
			want := map[string]int{}
			for _, q := range reqs {
				want["ns/"+q.on] += q.holds
			}
			for _, b := range refs {
				k := routeKey(b)
				if r.pending[k] < 0 || r.pending[k] != want[k] {
					t.Fatalf("seed %d after %s: pending on %s is %d, live charges hold %d", seed, op, k, r.pending[k], want[k])
				}
			}
		}
		for range 2000 {
			switch op := rng.IntN(5); {
			case op == 0 || len(reqs) == 0:
				prompt := studyPrompt(rng.IntN(4), len(reqs))
				if rng.IntN(4) == 0 {
					prompt = "short"
				}
				_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", func() string { return prompt })
				reqs = append(reqs, &live{d: d, on: d.backend.Name, holds: d.charge})
				check("route")
			default:
				q := reqs[rng.IntN(len(reqs))]
				switch op {
				case 1:
					q.d.firstContent()
					q.holds, q.content = 0, true
				case 2:
					to := refs[rng.IntN(len(refs))]
					q.d.move(to)
					// A move after the end changes nothing, as the gateway never retries once the request is over.
					if !q.ended {
						q.on = to.Name
					}
				case 3, 4:
					q.d.done()
					q.holds, q.ended = 0, true
				}
				check(fmt.Sprintf("op %d", op))
			}
		}
		for _, q := range reqs {
			q.d.done()
		}
		reqs = nil
		check("the end")
		for k, v := range r.outstanding {
			if v != 0 {
				t.Fatalf("seed %d: outstanding on %s left at %d", seed, k, v)
			}
		}
	}
}

// The charge is what the chosen backend lacks, so a request escaping its match is charged its whole prompt.
// Mutation that turns this red: charge the best match's complement instead of the chosen backend's.
func TestPendingPrefillChargesWhatTheChosenBackendLacks(t *testing.T) {
	s := routingState{pending: map[string]int{"b": 2 * coldTokens}, heldOn: "b"}
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	r := s.router(t, refs)
	_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", func() string { return studyPrompt(1, 99) })
	if d.reason != routePrefixEscape || d.charge != coldTokens {
		t.Fatalf("an escape was charged %d for %s, want %d", d.charge, d.reason, coldTokens)
	}
	s.pending = nil
	r = s.router(t, refs)
	_, d = r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", func() string { return studyPrompt(1, 99) })
	if d.reason != routePrefixMatch || d.charge != 4*64 {
		t.Fatalf("a match was charged %d for %s, want %d", d.charge, d.reason, 4*64)
	}
}

// An escape never lands back on the match it is leaving.
// At a chunk size that is not a multiple of four the token estimate rounds, and the matched backend's cost can tie the
// least pending other's, so without the exclusion the tie could send an escape to the backend it escaped.
// Mutation that turns this red: let leastPrefill consider the matched backend after an escape.
func TestPendingPrefillEscapeLeavesTheMatch(t *testing.T) {
	r := newRouter(RoutingConfig{ChunkChars: 6, CapacityChunks: 100, MaxBackends: 8, MaxChunks: 64, StepBudgetTokens: 512})
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	// Two chunks, the first held on a: one matched chunk is 6/4 = 1 token.
	// a's cost is its 2 pending plus 1 for the unmatched chunk, and b's is 0 plus 3 for the whole prompt, a tie.
	r.index.record("ns/a", prefixChain("t", "m", "aaaaaaxxxxxx", 6, 64))
	r.pending["ns/a"] = 2
	// The rotation would take a, the earlier backend, on a tie of cost and outstanding.
	_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", func() string { return "aaaaaayyyyyy" })
	if d.reason != routePrefixEscape || d.backend.Name != "b" {
		t.Fatalf("an escape went to %s for %s", d.backend.Name, d.reason)
	}
}

// The pending estimate travels on the response and in its gauge only under PendingPrefill.
func TestPendingPrefillReported(t *testing.T) {
	h := http.Header{}
	routingDecision{policy: platformv1.RoutingPolicyPendingPrefill, backend: routeRef("a", ""), reason: routePrefixNone,
		total: 160, pending: 30720, leastPending: 10240, charge: 10240}.setHeaders(h)
	if h.Get(HeaderRoutingPending) != "30720/10240/10240" || h.Get(HeaderRoutingMatch) != "0/160" {
		t.Fatalf("headers %v", h)
	}
	for _, p := range []string{platformv1.RoutingPolicyPrefixAffinity, platformv1.RoutingPolicyLeastQueue} {
		h = http.Header{}
		routingDecision{policy: p, backend: routeRef("a", ""), reason: routePrefixNone}.setHeaders(h)
		if h.Get(HeaderRoutingPending) != "" {
			t.Fatalf("a pending header under %s", p)
		}
	}
	r := newRouter(DefaultRoutingConfig())
	_, d := r.route(refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b"), platformv1.RoutingPolicyPendingPrefill, "t", "m",
		func() string { return studyPrompt(3, 0) })
	d.done()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() == "gpuaas_gateway_routing_pending_prefill_tokens" {
			return
		}
	}
	t.Fatal("gpuaas_gateway_routing_pending_prefill_tokens is not registered")
}

// PendingPrefill is a policy routingPolicyFor accepts, and a shared store refuses it as a per-process feature.
func TestPendingPrefillIsSelectable(t *testing.T) {
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	if p := routingPolicyFor(refs); p != platformv1.RoutingPolicyPendingPrefill {
		t.Fatalf("routingPolicyFor gave %q", p)
	}
	s := &Server{sharedStore: true}
	if f := s.singleGatewayFeature(refs); f != singleGatewayPendingPrefill {
		t.Fatalf("the shared store saw feature %q", f)
	}
}
