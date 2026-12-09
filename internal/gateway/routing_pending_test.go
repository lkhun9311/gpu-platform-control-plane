package gateway

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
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

const (
	// studyInput is a study prompt's RequestMeta.EstInputTokens, ceil(41,000 / 4), and so the charge of one cold
	// study prompt.
	studyInput = (41000 + 3) / 4
	// groupTokens is the 156 chunks a study prompt shares with its group, at 64 estimated tokens each.
	groupTokens = 156 * 64
	// wholeTokens is all 160 chunks of a study prompt.
	wholeTokens = 160 * 64
)

// routingState is the load a decision sees, injected rather than built so each case states exactly what the
// 2026-12-08 rows say was in flight.
type routingState struct {
	outstanding, pending map[string]int
	// heldOn records the prompt's group, under another request, on this backend first, so 156 chunks match there.
	heldOn string
	// heldWhole records the arriving prompt itself on this backend first, so all 160 chunks match there.
	heldWhole string
	// tieTurn is the tie rotation's position, which decides LeastQueue's and PrefixAffinity's ties.
	tieTurn uint64
}

func (s routingState) router(t *testing.T, refs []*BackendRef) *router {
	t.Helper()
	r := newRouter(DefaultRoutingConfig())
	if s.heldOn != "" {
		r.index.record("ns/"+s.heldOn, prefixChain("t", "m", studyPrompt(1, 0), r.cfg.ChunkChars, r.cfg.MaxChunks))
	}
	if s.heldWhole != "" {
		r.index.record("ns/"+s.heldWhole, prefixChain("t", "m", studyPrompt(1, 99), r.cfg.ChunkChars, r.cfg.MaxChunks))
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
// Mutations that turn this red: place an unmatched prompt by outstanding requests alone, cost a backend as though it
// held none of the prompt, break an exact cost tie by anything before the longer match, or let PrefixAffinity read
// pending.
func TestPendingPrefillDecisions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		backends []string
		state    routingState
		// prompt is the group and request of the arriving prompt; group 1 is the one heldOn and heldWhole recorded.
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
			pending: map[string]int{"a": studyInput, "b": 3 * studyInput}, tieTurn: 1},
		group:   2,
		pending: policyWant{"a", routePrefixNone},
		pa:      policyWant{"b", routePrefixNone},
		lq:      policyWant{"b", routeLeastQueue},
	}, {
		// shared-942 request 18: 156 of 160 chunks matched on b, load 4/3, two cold prefills pending on b and none on a.
		// One request of queue gap is 512 tokens against 9,984 matched, so PrefixAffinity stayed.
		// PendingPrefill costs b at 20,500 pending plus 266 uncached, and a at 0 plus the whole 10,250.
		name:     "request 18 leaves two cold prefills",
		backends: []string{"a", "b"},
		state: routingState{outstanding: map[string]int{"a": 3, "b": 4},
			pending: map[string]int{"b": 2 * studyInput}, heldOn: "b"},
		group:   1,
		pending: policyWant{"a", routePrefixEscape},
		pa:      policyWant{"b", routePrefixMatch},
		lq:      policyWant{"a", routeLeastQueue},
		matched: 156,
	}, {
		// The boundary: b costs 9,984 + 266 and a costs 10,250, an exact tie.
		// b has more outstanding, so only the tie going to the longer match keeps it.
		name:     "an exact cost tie goes to the longer match before fewer outstanding",
		backends: []string{"a", "b"},
		state:    routingState{outstanding: map[string]int{"b": 3}, pending: map[string]int{"b": groupTokens}, heldOn: "b"},
		group:    1,
		pending:  policyWant{"b", routePrefixMatch},
		pa:       policyWant{"b", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}, {
		name:     "one token past the tie leaves the match",
		backends: []string{"a", "b"},
		state: routingState{outstanding: map[string]int{"b": 3}, pending: map[string]int{"b": groupTokens + 1},
			heldOn: "b"},
		group:   1,
		pending: policyWant{"a", routePrefixEscape},
		pa:      policyWant{"b", routePrefixMatch},
		lq:      policyWant{"a", routeLeastQueue},
		matched: 156,
	}, {
		// a holds all 160 chunks with 300 pending, so it costs 310; b holds 156 with nothing pending, so it costs 266.
		// Comparing a's pending with the matched tokens as though b held nothing kept the request on a.
		name:     "a shorter match with less waiting beats the longest match",
		backends: []string{"a", "b"},
		state:    routingState{pending: map[string]int{"a": 300}, heldWhole: "a", heldOn: "b"},
		group:    1,
		pending:  policyWant{"b", routePrefixEscape},
		pa:       policyWant{"a", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  160,
	}, {
		name:     "a match stays when every backend has as much waiting",
		backends: []string{"a", "b"},
		state:    routingState{pending: map[string]int{"a": 5 * studyInput, "b": 5 * studyInput}, heldOn: "b"},
		group:    1,
		pending:  policyWant{"b", routePrefixMatch},
		pa:       policyWant{"b", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}, {
		name:     "an unmatched prompt breaks a pending tie by outstanding requests",
		backends: []string{"a", "b"},
		state: routingState{outstanding: map[string]int{"a": 3, "b": 1},
			pending: map[string]int{"a": studyInput, "b": studyInput}},
		group:   2,
		pending: policyWant{"b", routePrefixNone},
		pa:      policyWant{"b", routePrefixNone},
		lq:      policyWant{"b", routeLeastQueue},
	}, {
		name:     "a match is left for the cheapest of three",
		backends: []string{"a", "b", "c"},
		state: routingState{pending: map[string]int{"a": 4 * studyInput, "b": 2 * studyInput, "c": studyInput},
			heldOn: "a"},
		group:   1,
		pending: policyWant{"c", routePrefixEscape},
		pa:      policyWant{"a", routePrefixMatch},
		lq:      policyWant{"a", routeLeastQueue},
		matched: 156,
	}, {
		name:     "one backend keeps its match",
		backends: []string{"a"},
		state:    routingState{pending: map[string]int{"a": 10 * studyInput}, heldOn: "a"},
		group:    1,
		pending:  policyWant{"a", routePrefixMatch},
		pa:       policyWant{"a", routePrefixMatch},
		lq:       policyWant{"a", routeLeastQueue},
		matched:  156,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := textOf(studyPrompt(tc.group, 99))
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
				_, dec := r.route(refs, p.policy, "t", "m", studyInput, prompt)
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
			maps.Copy(r.pending, skew)
			rng := rand.New(rand.NewPCG(7, 7))
			var held []routingDecision
			var went []string
			for i := range 200 {
				prompt := studyPrompt(rng.IntN(5), i)
				_, d := r.route(refsOf(policy, "a", "b", "c"), policy, "t", "m", studyInput, textOf(prompt))
				went = append(went, fmt.Sprintf("%s/%s/%d/%d/%d", d.backend.Name, d.reason, d.matched, d.load, d.least))
				held = append(held, d)
				if rng.IntN(3) == 0 {
					j := rng.IntN(len(held))
					held[j].move(refsOf(policy, "c")[0])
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
		skewed := run(map[string]int{"ns/a": 50 * studyInput, "ns/b": 7})
		for i := range clean {
			if clean[i] != skewed[i] {
				t.Fatalf("%s decision %d changed with prefill pending: %s, then %s", policy, i, clean[i], skewed[i])
			}
		}
	}
}

// A request's charge is released exactly once, by whichever of first content and the end comes first, and a retry
// before first content recharges it on the backend serving it.
// Cancellation, an upstream error and a stream with no content all end through done without first content; the
// pipeline specs check that each really reaches done.
// Mutations that turn this red: skip the pending release in done, release it again after first content, drop the
// pending in move, or move a charge after the request ended.
func TestPendingPrefillChargeReleasedOnce(t *testing.T) {
	type step string
	const (
		first step = "first"
		done  step = "done"
		toB   step = "move-b"
		toA   step = "move-a"
	)
	type want struct{ a, b int }
	// a holds the whole prompt once the request is recorded there, so a request moved back is charged only the 10
	// tokens of input past the last whole chunk.
	const back = studyInput - wholeTokens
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
		{"retried to b, then first content", []step{toB, first, done}, []want{{0, studyInput}, {0, 0}, {0, 0}}},
		{"retried to b, then ended without content", []step{toB, done}, []want{{0, studyInput}, {0, 0}}},
		{"retried to b and back", []step{toB, toA, done}, []want{{0, studyInput}, {back, 0}, {0, 0}}},
		{"moved after first content", []step{first, toB, done}, []want{{0, 0}, {0, 0}, {0, 0}}},
		{"moved after the end", []step{done, toB}, []want{{0, 0}, {0, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRouter(DefaultRoutingConfig())
			refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
			_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", studyInput,
				textOf(studyPrompt(1, 0)))
			if d.backend.Name != "a" || d.charge != studyInput || r.pending["ns/a"] != studyInput {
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

// A retry is charged what the fallback lacks, not what the first choice lacked: here b holds the group's prefix, so
// a cold charge on a becomes 266 tokens on b.
// Mutation that turns this red: carry the old charge to the fallback unchanged.
func TestPendingPrefillRetryRechargesOnTheFallback(t *testing.T) {
	s := routingState{pending: map[string]int{"b": 3 * studyInput}, heldOn: "b"}
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	r := s.router(t, refs)
	_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", studyInput, textOf(studyPrompt(1, 99)))
	if d.backend.Name != "a" || d.charge != studyInput {
		t.Fatalf("routed to %s with charge %d", d.backend.Name, d.charge)
	}
	d.move(refs[1])
	if r.pending["ns/a"] != 0 || r.pending["ns/b"] != 3*studyInput+studyInput-groupTokens {
		t.Fatalf("after the retry: pending %v", r.pending)
	}
	d.firstContent()
	d.done()
	if r.pending["ns/a"] != 0 || r.pending["ns/b"] != 3*studyInput {
		t.Fatalf("after the end: pending %v", r.pending)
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
			chain   []uint64
			prompt  string
			input   int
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
				input := (len(prompt) + 3) / 4
				_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", input, textOf(prompt))
				reqs = append(reqs, &live{d: d, chain: prefixChain("t", "m", prompt, r.cfg.ChunkChars, r.cfg.MaxChunks),
					prompt: prompt, input: input, on: d.backend.Name, holds: d.charge})
				check("route")
			default:
				q := reqs[rng.IntN(len(reqs))]
				switch op {
				case 1:
					q.d.firstContent()
					q.holds, q.content = 0, true
				case 2:
					to := refs[rng.IntN(len(refs))]
					// A move after the end changes nothing, as the gateway never retries once the request is over.
					if !q.ended && to.Name != q.on {
						q.on = to.Name
						if !q.content {
							q.holds = uncached(r.index.matched(routeKey(to), q.chain), routingText{text: q.prompt}.chunkCredits(r.cfg.ChunkChars, len(q.chain)), q.input)
						}
					}
					q.d.move(to)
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

// The charge is the whole estimated input less what the chosen backend holds, so input the chain does not cover is
// charged too: a prompt shorter than one chunk, and the part of a long prompt past MaxChunks.
// The escape case shows the chosen backend, not the best match, sets what is subtracted.
// Mutations that turn this red: charge from the chain's chunks instead of the input, or subtract the best match's
// tokens instead of the chosen backend's.
func TestPendingPrefillChargesWhatTheChosenBackendLacks(t *testing.T) {
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	short := newRouter(DefaultRoutingConfig())
	_, d := short.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", 50, textOf(strings.Repeat("x", 200)))
	if d.total != 0 || d.charge != 50 {
		t.Fatalf("a 200-character prompt hashed to %d chunks was charged %d, want 50", d.total, d.charge)
	}

	capped := DefaultRoutingConfig()
	capped.MaxChunks = 4
	long := newRouter(capped)
	long.index.record("ns/a", prefixChain("t", "m", studyPrompt(1, 99), capped.ChunkChars, capped.MaxChunks))
	_, d = long.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", studyInput, textOf(studyPrompt(1, 99)))
	if d.backend.Name != "a" || d.matched != 4 || d.charge != studyInput-4*64 {
		t.Fatalf("a long prompt matching its 4 hashed chunks on %s was charged %d, want %d", d.backend.Name, d.charge,
			studyInput-4*64)
	}

	s := routingState{pending: map[string]int{"b": 2 * studyInput}, heldOn: "b"}
	r := s.router(t, refs)
	_, d = r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", studyInput, textOf(studyPrompt(1, 99)))
	if d.reason != routePrefixEscape || d.charge != studyInput {
		t.Fatalf("a request leaving its match was charged %d for %s, want %d", d.charge, d.reason, studyInput)
	}
	s.pending = nil
	r = s.router(t, refs)
	_, d = r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", studyInput, textOf(studyPrompt(1, 99)))
	if d.reason != routePrefixMatch || d.charge != studyInput-groupTokens {
		t.Fatalf("a match was charged %d for %s, want %d", d.charge, d.reason, studyInput-groupTokens)
	}
}

// chatBody is a request whose history is n one-character user messages followed by last.
func chatBody(n int, last string) []byte {
	var b strings.Builder
	b.WriteString(`{"model":"m","messages":[`)
	for range n {
		b.WriteString(`{"role":"user","content":"x"},`)
	}
	b.WriteString(`{"role":"user","content":"` + last + `"}]}`)
	return []byte(b.String())
}

// A matched prefix is credited in the bytes the input estimate counts: content, not the roles and separators the
// chain hashes with it.
// 256 one-character messages are 1,792 routing bytes, seven whole chunks, but 256 bytes of input.
// So a backend holding that history saves 64 tokens of the new request's 192, and the new 512-byte message is charged
// its 128, where crediting every matched byte saved 448 and charged nothing.
// Mutation that turns this red: credit every matched byte, roles and separators included.
func TestPendingPrefillCreditsOnlyMatchedInput(t *testing.T) {
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	r := newRouter(DefaultRoutingConfig())
	old := routingPromptText(chatBody(256, strings.Repeat("o", 512)))
	r.index.record("ns/a", prefixChain("t", "m", old.text, r.cfg.ChunkChars, r.cfg.MaxChunks))
	body := chatBody(256, strings.Repeat("n", 512))
	_, meta, err := readRequestMeta(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body)), false)
	if err != nil {
		t.Fatal(err)
	}
	if meta.EstInputTokens != (256+512+3)/4 {
		t.Fatalf("the gateway estimated %d input tokens", meta.EstInputTokens)
	}
	r.pending["ns/b"] = 1000
	_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", meta.EstInputTokens,
		func() routingText { return routingPromptText(body) })
	if d.backend.Name != "a" || d.matched != 7 || d.charge != 512/4 {
		t.Fatalf("the cached history on %s matched %d chunks and left a charge of %d, want 7 and %d", d.backend.Name,
			d.matched, d.charge, 512/4)
	}
}

// The framing is found where routingPrompt writes it, and a prefix ending inside a role or separator counts only the
// content before it.
// Mutation that turns this red: subtract a framing range whole when the prefix ends inside it.
func TestRoutingTextCountsInputWithinAPrefix(t *testing.T) {
	text := routingPromptText([]byte(`{"messages":[{"role":"system","content":"ab"},{"role":"user","content":"cde"}]}`))
	if text.text != "system\x00ab\x00user\x00cde\x00" {
		t.Fatalf("routing text %q", text.text)
	}
	for _, tc := range []struct{ n, want int }{
		{0, 0}, {3, 0}, {7, 0}, {8, 1}, {9, 2}, {10, 2}, {12, 2}, {15, 2}, {16, 3}, {18, 5}, {19, 5}, {100, 5},
	} {
		if got := text.inputWithin(tc.n); got != tc.want {
			t.Errorf("inputWithin(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
}

// The credit table taken before the lock gives, for every held chunk count, what inputWithin gives at that chunk's end.
// The chunk sizes are chosen so roles and separators straddle chunk ends, where a one-pass walk can miscount.
// Mutation that turns this red: count a framing range straddling a chunk end whole, or not at all.
func TestChunkCreditsMatchInputWithin(t *testing.T) {
	bodies := []string{
		`{"messages":[{"role":"system","content":"ab"},{"role":"user","content":"cde"}]}`,
		string(chatBody(256, strings.Repeat("n", 512))),
		`{"messages":[{"role":"user","content":"` + strings.Repeat("x", 1000) + `"}]}`,
		`{"messages":[]}`,
	}
	for _, body := range bodies {
		text := routingPromptText([]byte(body))
		for _, chunk := range []int{1, 3, 5, 7, 64, 256} {
			chunks := len(text.text) / chunk
			credits := text.chunkCredits(chunk, chunks)
			if len(credits) != chunks+1 {
				t.Fatalf("chunk %d: %d credits for %d chunks", chunk, len(credits), chunks)
			}
			for k := 0; k <= chunks; k++ {
				if want := text.inputWithin(k*chunk) / 4; credits[k] != want {
					t.Fatalf("chunk %d, %d held: credit %d, want %d (body %.40q)", chunk, k, credits[k], want, body)
				}
			}
		}
	}
}

// Two idle backends, each prompt sent twice and each request finished before the next: the cold prompts alternate,
// because a repeat that matches one backend outright takes no turn from the next tie.
// Mutation that turns this red: advance the tie turn on every pick.
func TestPendingPrefillTurnAdvancesOnlyOnTies(t *testing.T) {
	r := newRouter(DefaultRoutingConfig())
	refs := refsOf(platformv1.RoutingPolicyPendingPrefill, "a", "b")
	var went []string
	for i := range 6 {
		prompt := studyPrompt(10+i/2, 0)
		_, d := r.route(refs, platformv1.RoutingPolicyPendingPrefill, "t", "m", studyInput, textOf(prompt))
		d.firstContent()
		d.done()
		went = append(went, d.backend.Name+"/"+d.reason)
	}
	want := "a/prefix_none a/prefix_match b/prefix_none b/prefix_match a/prefix_none a/prefix_match"
	if got := strings.Join(went, " "); got != want {
		t.Fatalf("went %s, want %s", got, want)
	}
}

// A retry under PendingPrefill records the prompt on the fallback that now computes it, so the next request of the
// group is priced there as held.
// PrefixAffinity records only its first choice, as it did when it was measured.
// Mutations that turn this red: skip the record in move, or record a fallback under PrefixAffinity too.
func TestRetryIsIndexedOnlyUnderPendingPrefill(t *testing.T) {
	for _, tc := range []struct {
		policy string
		onB    int
	}{{platformv1.RoutingPolicyPendingPrefill, 160}, {platformv1.RoutingPolicyPrefixAffinity, 0}} {
		r := newRouter(DefaultRoutingConfig())
		refs := refsOf(tc.policy, "a", "b")
		_, d := r.route(refs, tc.policy, "t", "m", studyInput, textOf(studyPrompt(1, 0)))
		d.move(refs[1])
		d.done()
		chain := prefixChain("t", "m", studyPrompt(1, 0), r.cfg.ChunkChars, r.cfg.MaxChunks)
		if got := r.index.matched("ns/b", chain); got != tc.onB {
			t.Errorf("%s: the fallback holds %d chunks after the retry, want %d", tc.policy, got, tc.onB)
		}
		if got := r.index.matched("ns/a", chain); got != 160 {
			t.Errorf("%s: the first choice holds %d chunks, want 160", tc.policy, got)
		}
	}
}

// The pending estimate travels on the response and in its gauge only under PendingPrefill.
func TestPendingPrefillReported(t *testing.T) {
	h := http.Header{}
	routingDecision{policy: platformv1.RoutingPolicyPendingPrefill, backend: routeRef("a", ""), reason: routePrefixNone,
		total: 160, pending: 30750, leastPending: 10250, charge: 10250}.setHeaders(h)
	if h.Get(HeaderRoutingPending) != "30750/10250/10250" || h.Get(HeaderRoutingMatch) != "0/160" {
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
		studyInput, textOf(studyPrompt(3, 0)))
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
