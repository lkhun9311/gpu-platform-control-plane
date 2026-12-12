package controller

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// flagValue reads one --name=value argument from a rendered list.
func flagValue(t *testing.T, args []string, name string) string {
	t.Helper()
	var found []string
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			found = append(found, v)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s appears %d times in %v", name, len(found), args)
	}
	return found[0]
}

// The co-host profiles claim two engines fit one A10G, so the arithmetic is rerun on the arguments they actually render.
// Reading the rendered list, not the constants, means a hand edit of either profile's flags is checked too.
// Mutation that turns this red: raise --kv-cache-memory to 4 GiB, raise --max-num-seqs to 32, or lower the startup fraction to 0.40.
func TestCohostProfilesFitTwoEnginesOnOneA10G(t *testing.T) {
	for _, name := range []string{platformv1.VLLMProfileV0271A10GCohost, platformv1.VLLMProfileV0271A10GCohostSeqs2} {
		p, ok := vllmProfiles[name]
		if !ok {
			t.Fatalf("no rendering for %s", name)
		}
		kv, err := strconv.ParseInt(flagValue(t, p.args, "--kv-cache-memory"), 10, 64)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		seqs, err := strconv.Atoi(flagValue(t, p.args, "--max-num-seqs"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := flagValue(t, p.args, "--max-model-len"); got != strconv.Itoa(cohostMaxModelLen) {
			t.Fatalf("%s renders --max-model-len=%s, the sizing assumes %d", name, got, cohostMaxModelLen)
		}
		if got := flagValue(t, p.args, "--gpu-memory-utilization"); got != strconv.FormatFloat(cohostUtilization, 'f', -1, 64) {
			t.Fatalf("%s renders --gpu-memory-utilization=%s, the sizing assumes %v", name, got, cohostUtilization)
		}
		s := cohostArithmetic(kv, seqs)
		if err := s.check(kv); err != nil {
			t.Fatalf("%s does not fit two engines on one A10G: %v", name, err)
		}
		t.Logf("%s: engine %.0f MiB, card %.0f of %.0f MiB, cache %d tokens against a worst case of %d, startup asks %.0f of %.0f MiB free",
			name, s.EngineMiB, s.CardUsedMiB, float64(a10gVisibleMiB), s.KVTokensPerEngine, s.WorstCaseTokens, s.StartupAskMiB, s.FreeForSecondMiB)
	}
}

// The arithmetic must be able to say no, or the test above would pass for any profile.
// Each case moves one input past its limit and expects the reason that limit gives.
func TestCohostArithmeticRefusesWhatDoesNotFit(t *testing.T) {
	cases := map[string]struct {
		kv   int64
		seqs int
		want string
	}{
		"cache too large for two":            {kv: 4 << 30, seqs: cohostMaxNumSeqs, want: "exceeds"},
		"sequences outgrow the cache":        {kv: cohostKVCacheBytes, seqs: 32, want: "preempt"},
		"the startup check under the engine": {kv: 36 << 30 / 10, seqs: cohostMaxNumSeqs, want: "less than the engine's own"},
	}
	for name, c := range cases {
		err := cohostArithmetic(c.kv, c.seqs).check(c.kv)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q", name, err, c.want)
		}
	}
}

// The release drill attributes the regressed candidate's latency to the sequence limit alone.
// Mutation that turns this red: change any other argument of the seqs2 profile.
func TestCohostSeqs2DiffersOnlyInTheSequenceLimit(t *testing.T) {
	good, bad := vllmProfiles[platformv1.VLLMProfileV0271A10GCohost], vllmProfiles[platformv1.VLLMProfileV0271A10GCohostSeqs2]
	if len(good.args) != len(bad.args) {
		t.Fatalf("the profiles render %d and %d arguments", len(good.args), len(bad.args))
	}
	var diff []string
	for i := range good.args {
		if good.args[i] != bad.args[i] {
			diff = append(diff, good.args[i]+" -> "+bad.args[i])
		}
	}
	if len(diff) != 1 || diff[0] != "--max-num-seqs=16 -> --max-num-seqs=2" {
		t.Fatalf("the profiles differ in %v, want only the sequence limit", diff)
	}
	if good.nodeLabel != bad.nodeLabel {
		t.Fatalf("the profiles are placed on %s and %s", good.nodeLabel, bad.nodeLabel)
	}
}

// A profile sized for half a card must land only where one card is advertised as two devices, and a whole-card profile never there.
// Mutation that turns this red: give a co-host profile exclusiveGPULabel, or render the affinity from a fixed label again.
func TestEachProfileIsPlacedOnTheNodeGroupItWasSizedFor(t *testing.T) {
	want := map[string]string{
		platformv1.VLLMProfileV0271A10G:                   exclusiveGPULabel,
		platformv1.VLLMProfileV0271A10GPrefixCache:        exclusiveGPULabel,
		platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048: exclusiveGPULabel,
		platformv1.VLLMProfileV0271A10GCohost:             sharingGPULabel,
		platformv1.VLLMProfileV0271A10GCohostSeqs2:        sharingGPULabel,
	}
	if len(want) != len(vllmProfiles) {
		t.Fatalf("the table has %d profiles and this test names %d", len(vllmProfiles), len(want))
	}
	for name, label := range want {
		infd := engineInfD("")
		infd.Spec.Engine.VLLM.Profile = name
		dep := &appsv1.Deployment{}
		if !mutateEngineDeployment(infd, dep, engineCache{}) {
			t.Fatalf("%s has no rendering", name)
		}
		var keys []string
		for _, term := range dep.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			for _, e := range term.MatchExpressions {
				keys = append(keys, e.Key)
			}
		}
		other := exclusiveGPULabel
		if label == exclusiveGPULabel {
			other = sharingGPULabel
		}
		if !slices.Contains(keys, label) || slices.Contains(keys, other) {
			t.Errorf("%s requires %v, want %s and not %s", name, keys, label, other)
		}
	}
}

// A co-host engine restarts in place on a promotion, so it must drain the streams it holds, as a surge does.
// Mutation that turns this red: drop the co-host case from applyDrain, or make cohosted report false.
func TestCohostEngineDrainsOnRecreate(t *testing.T) {
	for _, name := range []string{platformv1.VLLMProfileV0271A10GCohost, platformv1.VLLMProfileV0271A10GCohostSeqs2} {
		infd := engineInfD("")
		infd.Spec.Engine.VLLM.Profile = name
		if got := engineStrategy(infd).Type; got != appsv1.RecreateDeploymentStrategyType {
			t.Fatalf("%s rolls out by %s, want Recreate: the card has no third device for a surge", name, got)
		}
		dep := &appsv1.Deployment{}
		dep.Spec.Template.Spec.Containers = []corev1.Container{{Name: "server"}}
		applyDrain(infd, dep)
		pre := dep.Spec.Template.Spec.Containers[0].Lifecycle
		if pre == nil || pre.PreStop == nil || pre.PreStop.Sleep == nil || pre.PreStop.Sleep.Seconds != surgeDrainSeconds {
			t.Fatalf("%s: lifecycle = %+v, want a %d-second preStop sleep", name, pre, surgeDrainSeconds)
		}
	}
}
