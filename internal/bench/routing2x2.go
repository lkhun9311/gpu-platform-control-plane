package bench

import (
	"strconv"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Routing2x2Budgets are the engine's max_num_batched_tokens levels StudyRouting2x2 crosses with the two policies.
// 512 is what every engine of the 2026-12-08 run logged; 2048 is the base manifest's value the pilot replaced.
var Routing2x2Budgets = []int{512, 2048}

// Routing2x2Policies are the routing policies StudyRouting2x2 compares.
// LeastQueue is left out: the 2026-12-08 run already compared it with PrefixAffinity, and the question now is
// whether pricing pending prefill changes the tail PrefixAffinity left.
var Routing2x2Policies = []string{platformv1.RoutingPolicyPrefixAffinity, platformv1.RoutingPolicyPendingPrefill}

// Routing2x2Arm names one cell's treatment as "<policy>-mbt<budget>", the form the runner splits back into the
// InferenceDeployment's routing policy and engine profile.
func Routing2x2Arm(policy string, budget int) string {
	return policy + "-mbt" + strconv.Itoa(budget)
}

// Routing2x2Arms lists the four arms, policy-major.
// The runner names its arms in bash and has each one admitted by gen-trace before any engine starts, so a name that
// drifts from this list stops the study before a card is spent on it.
func Routing2x2Arms() []string {
	out := make([]string, 0, len(Routing2x2Policies)*len(Routing2x2Budgets))
	for _, p := range Routing2x2Policies {
		for _, b := range Routing2x2Budgets {
			out = append(out, Routing2x2Arm(p, b))
		}
	}
	return out
}
