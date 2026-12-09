package gateway

import (
	"maps"
	"slices"
	"strings"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// ReplayRouter lets the counterfactual replay ask the router's own decision code what a policy would choose on a
// state reconstructed from a run's rows.
// The replay regenerates the run's prompts with package bench, which imports this package, so it lives in package
// gateway_test and reaches the router only through this file.
type ReplayRouter struct {
	r     *router
	names []string
}

// ReplayChain is a prompt's chunk chain and its input credit per held chunk count, opaque to the replay.
// The credits are taken once here, as the gateway takes them once per request, rather than per order and turn tried.
type ReplayChain struct {
	chain   []uint64
	credits []int
}

// Len is the chain's length in chunks.
func (c ReplayChain) Len() int { return len(c.chain) }

// NewReplayRouter is a router at the default configuration over backends named "namespace/name".
func NewReplayRouter(backends ...string) *ReplayRouter {
	return &ReplayRouter{r: newRouter(DefaultRoutingConfig()), names: backends}
}

// Chain hashes a request body's prompt as the gateway does.
func (x *ReplayRouter) Chain(tenant, model string, body []byte) ReplayChain {
	text := routingPromptText(body)
	chain := prefixChain(tenant, model, text.text, x.r.cfg.ChunkChars, x.r.cfg.MaxChunks)
	return ReplayChain{chain: chain, credits: text.chunkCredits(x.r.cfg.ChunkChars, len(chain))}
}

// Held is how many leading chunks of c the index believes backend holds.
func (x *ReplayRouter) Held(backend string, c ReplayChain) int {
	return x.r.index.matched(backend, c.chain)
}

// Record notes c as sent to backend, as a routing decision does.
func (x *ReplayRouter) Record(backend string, c ReplayChain) { x.r.index.record(backend, c.chain) }

// Charge is PendingPrefill's charge for a request of input estimated tokens and chain c placed on backend.
func (x *ReplayRouter) Charge(backend string, c ReplayChain, input int) int {
	return uncached(x.Held(backend, c), c.credits, input)
}

// Choices is every backend policy could choose for c on the given load, with its reason and longest match.
//
// The run's tie rotation positions and backend order are not in its rows, so every order of the backends and every
// rotation position is tried, and a decision that depends on them comes back with more than one choice.
func (x *ReplayRouter) Choices(policy string, c ReplayChain, input int, outstanding, pending map[string]int) (string, int, []string) {
	r := x.r
	r.outstanding, r.pending = maps.Clone(outstanding), maps.Clone(pending)
	var reasons []string
	var got []string
	bestN := 0
	for _, order := range orders(x.names) {
		refs := make([]*BackendRef, 0, len(order))
		for _, n := range order {
			ns, name, _ := strings.Cut(n, "/")
			refs = append(refs, &BackendRef{Namespace: ns, Name: name})
		}
		for turn := range uint64(len(refs)) {
			r.next = map[string]uint64{"tie/" + refs[0].Namespace + "/m": turn}
			var pick int
			var reason string
			switch policy {
			case platformv1.RoutingPolicyLeastQueue:
				pick, reason = r.leastLoaded(refs, "m"), routeLeastQueue
			case platformv1.RoutingPolicyPrefixAffinity:
				pick, reason, bestN = r.prefixPick(refs, "m", c.chain)
			case platformv1.RoutingPolicyPendingPrefill:
				pick, reason, bestN, _ = r.pendingPick(refs, "m", c.chain, c.credits, input)
			default:
				panic("no replay for policy " + policy)
			}
			got = append(got, routeKey(refs[pick]))
			reasons = append(reasons, reason)
		}
	}
	slices.Sort(got)
	slices.Sort(reasons)
	return strings.Join(slices.Compact(reasons), "|"), bestN, slices.Compact(got)
}

// orders is every ordering of names.
func orders(names []string) [][]string {
	if len(names) <= 1 {
		return [][]string{slices.Clone(names)}
	}
	var out [][]string
	for i := range names {
		rest := slices.Concat(names[:i:i], names[i+1:])
		for _, o := range orders(rest) {
			out = append(out, append([]string{names[i]}, o...))
		}
	}
	return out
}
