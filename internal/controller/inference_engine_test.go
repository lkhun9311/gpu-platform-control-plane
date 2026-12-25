package controller

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/engineargs"
)

const measuredRevision = "aa8e72537993ba99e69dfaafa59ed015b17504d1"

func engineInfD(mode string) *platformv1.InferenceDeployment {
	infd := &platformv1.InferenceDeployment{}
	infd.Name, infd.Namespace = "qwen", "default"
	infd.Spec = platformv1.InferenceDeploymentSpec{
		Model:    platformv1.InferenceModel{Name: "qwen", StorageURI: "hf://Qwen/Qwen2.5-3B-Instruct"},
		Image:    platformv1.VLLMV0271Image,
		GPUCount: 1, Replicas: 1, Port: 8000,
		Engine: &platformv1.InferenceEngine{VLLM: &platformv1.VLLMEngine{
			Profile: platformv1.VLLMProfileV0271A10G, ModelRevision: measuredRevision}},
	}
	if mode != "" {
		infd.Spec.Admission = &platformv1.InferenceAdmission{Mode: mode}
	}
	return infd
}

// pilotExpected runs the pilot's own registration for the hold-cap arm and returns its key=value lines.
// The shell function is the reference, not a Go copy of it, so the two cannot drift apart unnoticed.
func pilotExpected(t *testing.T, cap int) map[string]string {
	t.Helper()
	lib := filepath.Join("..", "..", "hack", "lib", "prospective-pilot.sh")
	out, err := exec.Command("bash", "-c", `source "$1" && pp_expected_args "$2"`, "_", lib, strconv.Itoa(cap)).Output()
	if err != nil {
		t.Fatalf("pp_expected_args: %v", err)
	}
	want := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("pp_expected_args printed %q, not key=value", line)
		}
		want[k] = strings.Trim(v, "'")
	}
	return want
}

// asEngineKeys turns rendered flags into the names vLLM prints in its non-default args line.
func asEngineKeys(t *testing.T, args []string) map[string]string {
	t.Helper()
	got := map[string]string{"model_tag": args[0], "model": args[0]}
	for _, a := range args[1:] {
		name, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if !hasVal {
			n, ok := strings.CutPrefix(name, "no-")
			if !ok {
				t.Fatalf("flag %q has no value and is not a --no- flag", a)
			}
			name, val = n, "False"
		}
		key := strings.ReplaceAll(name, "-", "_")
		if _, dup := got[key]; dup {
			t.Fatalf("flag %s rendered twice", key)
		}
		got[key] = val
	}
	return got
}

// The engine is the one the measurement ran, less the two entries that only instrumented it. port and served_model_name are infrastructure:
// the pilot's validator exempts the port, and the served name is what the gateway routes on.
// The cap is passed as the literal 384, not the constant under test, so changing the constant turns this red.
func TestRenderedArgsAreTheMeasuredHoldCapEngine(t *testing.T) {
	want := pilotExpected(t, 384)
	delete(want, "enable_logging_iteration_details")
	delete(want, "scheduler_cls")
	got := asEngineKeys(t, vllmArgs(engineInfD(platformv1.AdmissionModeHoldCap), vllmProfiles[platformv1.VLLMProfileV0271A10G]))
	if got["port"] != "8000" || got["served_model_name"] != "qwen" {
		t.Fatalf("port %q and served name %q, want 8000 and qwen", got["port"], got["served_model_name"])
	}
	delete(got, "port")
	delete(got, "served_model_name")
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("%s=%s was measured and is not rendered", k, w)
			continue
		}
		if gf, err1 := strconv.ParseFloat(g, 64); err1 == nil {
			if wf, err2 := strconv.ParseFloat(w, 64); err2 == nil && gf == wf {
				continue
			}
		}
		if g != w {
			t.Errorf("%s rendered %q, measured %q", k, g, w)
		}
	}
	for k, g := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("%s=%s is rendered and was not measured", k, g)
		}
	}
}

// Off renders the same engine without the cap, which is the measurement's own "off" arm.
func TestOffRendersNoCap(t *testing.T) {
	for _, mode := range []string{"", platformv1.AdmissionModeOff} {
		for _, a := range vllmArgs(engineInfD(mode), vllmProfiles[platformv1.VLLMProfileV0271A10G]) {
			if strings.HasPrefix(a, "--long-prefill-token-threshold") {
				t.Fatalf("mode %q rendered %s", mode, a)
			}
		}
	}
}

// crdEnum returns the enum the generated CRD puts under the first property named field, the Triton engine's own properties left out.
// Triton has a profile as well, whose values have no vLLM rendering, and its schema comes before the vLLM engine's.
func crdEnum(t *testing.T, field string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "platform.lkhun9311.github.io_inferencedeployments.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	before, rest, ok := strings.Cut(string(raw), "\n                  triton:\n")
	_, after, ok2 := strings.Cut(rest, "\n                  vllm:\n")
	if !ok || !ok2 {
		t.Fatal("no engine.triton before engine.vllm in the generated CRD")
	}
	m := regexp.MustCompile(`(?s)\n(\s*)` + field + `:\n.*?enum:\n((?:\s*- \S+\n)+)`).FindStringSubmatch(before + "\n" + after)
	if m == nil {
		t.Fatalf("no enum under %s in the generated CRD", field)
	}
	var vals []string
	for line := range strings.SplitSeq(strings.TrimSpace(m[2]), "\n") {
		vals = append(vals, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-")))
	}
	if len(vals) == 0 {
		t.Fatalf("the %s enum parsed as empty", field)
	}
	return vals
}

// A profile added to the enum without a rendering would panic in the reconciler, so the two are compared here first.
// The experimental profile renders from the release table, which TestEveryReleaseInTheCRDHasAReviewedRow covers.
func TestEveryProfileInTheCRDHasARendering(t *testing.T) {
	for _, p := range crdEnum(t, "profile") {
		if p == platformv1.VLLMProfileExperimentalA10G {
			continue
		}
		if _, ok := vllmProfiles[p]; !ok {
			t.Errorf("profile %s is accepted by the CRD and has no rendering", p)
		}
	}
}

// A release the CRD accepts without a reviewed row would panic in the reconciler, and a row the CRD refuses is review nobody can use.
// Mutation that turns this red: add a release to the enum on VLLMExperimental.Release without a row, or a row without the enum.
func TestEveryReleaseInTheCRDHasAReviewedRow(t *testing.T) {
	enum := crdEnum(t, "release")
	for _, r := range enum {
		if _, ok := experimentalReleases[r]; !ok {
			t.Errorf("release %s is accepted by the CRD and has no reviewed argument set", r)
		}
	}
	for r := range experimentalReleases {
		if !slices.Contains(enum, r) {
			t.Errorf("release %s has a reviewed argument set and the CRD refuses it", r)
		}
	}
}

// The CEL rule pins spec.image to each release's digest, and the controller renders that release's flags, so the two must name the same digest.
// The marker is read rather than the generated CRD, because the YAML folds the rule across lines; the CRD is regenerated from it.
// Mutation that turns this red: change a row's digest, or the digest in the experimental CEL rule.
func TestEveryReleaseDigestIsTheOneTheCRDPins(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "api", "v1", "inferencedeployment_types.go"))
	if err != nil {
		t.Fatal(err)
	}
	for r, rel := range experimentalReleases {
		pair := "self.engine.vllm.experimental.release == '" + r + "' && self.image.endsWith('@" + rel.Digest + "')"
		if !strings.Contains(string(raw), pair) {
			t.Errorf("the CEL rule does not pin release %s to %s", r, rel.Digest)
		}
	}
}

// The Triton digest lives in the Go constant, the CEL literal and the committed sessions' pins, and the profile's evidence is only about that image.
// Mutation that turns this red: change the digest in any one of the three.
func TestTheTritonImageIsTheOneTheSessionsRan(t *testing.T) {
	pins, err := os.ReadFile(filepath.Join("..", "..", "hack", "eks-serve", "rollback-case", "pins.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pins), "\nTRITON_IMAGE="+platformv1.TritonV2610Image+"\n") {
		t.Errorf("pins.sh does not pin %s", platformv1.TritonV2610Image)
	}
	markers, err := os.ReadFile(filepath.Join("..", "..", "api", "v1", "inferencedeployment_types.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(markers), "!has(self.engine.triton) || self.image.endsWith('@"+platformv1.TritonV2610Digest+"')") {
		t.Errorf("the CEL rule does not pin engine.triton to %s", platformv1.TritonV2610Digest)
	}
}

// The renderer knows only vLLM, so a Triton spec that reached it must get no arguments rather than vLLM's.
// Mutation that turns this red: drop the nil check from engineProfile.
func TestATritonEngineHasNoVLLMRendering(t *testing.T) {
	o := engineInfD("")
	o.Spec.Image = platformv1.TritonV2610Image
	o.Spec.Engine = &platformv1.InferenceEngine{Triton: &platformv1.TritonEngine{
		Profile: platformv1.TritonProfile2610VLLMA10G, ModelRevision: measuredRevision, DefaultMaxTokens: 1024}}
	if p, ok := engineProfile(o); ok {
		t.Errorf("a Triton engine rendered %v", p.args)
	}
}

func experimentalInfD(async string) *platformv1.InferenceDeployment {
	infd := engineInfD("")
	infd.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileExperimentalA10G
	infd.Spec.Engine.VLLM.Experimental = &platformv1.VLLMExperimental{
		Release: platformv1.VLLMReleaseV0271, AsyncScheduling: async}
	return infd
}

// The version study's arms B and C claim to differ from A only in the release, so v0.32.0 must render A's settings flag for flag.
// The review record names each flag's source line at the image's build commit, and the study registers that record's sha256.
// Mutation that turns this red: change, drop or reorder any argument of the v0.32.0 row, or edit a record's argument list.
func TestExperimentalV0320RendersItsReviewedRecord(t *testing.T) {
	for async, file := range map[string]string{
		platformv1.AsyncSchedulingDisabled: "vllm-v0.32.0-async-off.json",
		platformv1.AsyncSchedulingEnabled:  "vllm-v0.32.0-async-on.json",
	} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "hack", "engine-flag-reviews", file))
		if err != nil {
			t.Fatal(err)
		}
		var rec struct {
			Release             string   `json:"release"`
			Image               string   `json:"image"`
			AsyncScheduling     string   `json:"asyncScheduling"`
			RenderedProfileArgs []string `json:"renderedProfileArgs"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if rec.Release != platformv1.VLLMReleaseV0320 || rec.Image != platformv1.VLLMV0320Image || rec.AsyncScheduling != async {
			t.Fatalf("%s reviews %s %s async %s, not %s %s async %s", file, rec.Release, rec.Image, rec.AsyncScheduling,
				platformv1.VLLMReleaseV0320, platformv1.VLLMV0320Image, async)
		}
		infd := experimentalInfD(async)
		infd.Spec.Image = platformv1.VLLMV0320Image
		infd.Spec.Engine.VLLM.Experimental.Release = platformv1.VLLMReleaseV0320
		got, ok := engineProfile(infd)
		if !ok {
			t.Fatalf("v0.32.0 with async %s has no rendering", async)
		}
		if !slices.Equal(got.args, rec.RenderedProfileArgs) {
			t.Fatalf("v0.32.0 async %s renders %v, its review record %v", async, got.args, rec.RenderedProfileArgs)
		}
		v0271 := experimentalInfD(async)
		want, _ := engineProfile(v0271)
		if !slices.Equal(got.args, want.args) {
			t.Fatalf("v0.32.0 async %s renders %v, v0.27.1 renders %v; the release may be the only difference", async, got.args, want.args)
		}
	}
}

// A study arm on the experimental profile is comparable with the validated engine only if, on the same release with async off, it is that engine.
// Mutation that turns this red: change any argument of the v0.27.1 release row.
func TestExperimentalV0271WithAsyncOffRendersTheValidatedEngine(t *testing.T) {
	got, ok := engineProfile(experimentalInfD(platformv1.AsyncSchedulingDisabled))
	if !ok {
		t.Fatal("the reviewed release with async off has no rendering")
	}
	want := vllmProfiles[platformv1.VLLMProfileV0271A10G]
	if !slices.Equal(got.args, want.args) {
		t.Fatalf("rendered %v, the validated profile renders %v", got.args, want.args)
	}
	if !slices.Equal(got.instanceTypes, want.instanceTypes) {
		t.Fatalf("instance types %v, the validated profile has %v", got.instanceTypes, want.instanceTypes)
	}
}

// The async arm's registration claims one changed setting, so the rendering may differ in nothing else.
// Mutation that turns this red: render the same flag for both choices, or let Enabled touch another argument.
func TestExperimentalAsyncChoiceChangesOnlyAsyncScheduling(t *testing.T) {
	off, ok1 := engineProfile(experimentalInfD(platformv1.AsyncSchedulingDisabled))
	on, ok2 := engineProfile(experimentalInfD(platformv1.AsyncSchedulingEnabled))
	if !ok1 || !ok2 {
		t.Fatal("a reviewed async choice has no rendering")
	}
	if len(off.args) != len(on.args) {
		t.Fatalf("the choices render %d and %d arguments", len(off.args), len(on.args))
	}
	var diff []string
	for i := range off.args {
		if off.args[i] != on.args[i] {
			diff = append(diff, off.args[i]+" -> "+on.args[i])
		}
	}
	if len(diff) != 1 || diff[0] != "--no-async-scheduling -> --async-scheduling" {
		t.Fatalf("the choices differ in %v, want only the async-scheduling flag", diff)
	}
}

// The CRD refuses each of these, and the controller refuses them too, so a CRD that drifts from the table renders nothing rather than guessed flags.
// Mutation that turns this red: drop any one check from engineProfile.
func TestEngineProfileRefusesCombinationsNobodyReviewed(t *testing.T) {
	cases := map[string]func(*platformv1.InferenceDeployment){
		"unreviewed release": func(o *platformv1.InferenceDeployment) { o.Spec.Engine.VLLM.Experimental.Release = "v0.28.0" },
		"other digest": func(o *platformv1.InferenceDeployment) {
			o.Spec.Image = "vllm/vllm-openai@sha256:" + "00" + platformv1.VLLMV0271Digest[9:]
		},
		"tag, not digest":              func(o *platformv1.InferenceDeployment) { o.Spec.Image = "vllm/vllm-openai:v0.27.1" },
		"no async choice":              func(o *platformv1.InferenceDeployment) { o.Spec.Engine.VLLM.Experimental.AsyncScheduling = "" },
		"bool-like async":              func(o *platformv1.InferenceDeployment) { o.Spec.Engine.VLLM.Experimental.AsyncScheduling = "true" },
		"profile without experimental": func(o *platformv1.InferenceDeployment) { o.Spec.Engine.VLLM.Experimental = nil },
		"experimental on a validated profile": func(o *platformv1.InferenceDeployment) {
			o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10G
		},
		"HoldCap on experimental": func(o *platformv1.InferenceDeployment) {
			o.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap}
		},
		"HoldCap on prefix cache": func(o *platformv1.InferenceDeployment) {
			o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCache
			o.Spec.Engine.VLLM.Experimental = nil
			o.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap}
		},
		"HoldCap on prefix cache at 2048": func(o *platformv1.InferenceDeployment) {
			o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048
			o.Spec.Engine.VLLM.Experimental = nil
			o.Spec.Admission = &platformv1.InferenceAdmission{Mode: platformv1.AdmissionModeHoldCap}
		},
	}
	for name, mutate := range cases {
		o := experimentalInfD(platformv1.AsyncSchedulingEnabled)
		mutate(o)
		if p, ok := engineProfile(o); ok {
			t.Errorf("%s rendered %v", name, p.args)
		}
	}
}

// A benchmark row is traced to its engine through this annotation, so it must be exactly what the container runs, for every profile.
// Mutation that turns this red: record the profile's args without the per-deployment ones, or omit the image.
func TestRenderedEngineAnnotationIsWhatTheContainerRuns(t *testing.T) {
	prefix := engineInfD("")
	prefix.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCache
	prefix2048 := engineInfD("")
	prefix2048.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048
	for name, infd := range map[string]*platformv1.InferenceDeployment{
		"holdcap":              engineInfD(platformv1.AdmissionModeHoldCap),
		"prefix-cache":         prefix,
		"prefix-cache-mbt2048": prefix2048,
		"async-on":             experimentalInfD(platformv1.AsyncSchedulingEnabled),
	} {
		dep := &appsv1.Deployment{}
		if !mutateEngineDeployment(infd, dep, engineCache{}) {
			t.Fatalf("%s has no rendering", name)
		}
		raw, ok := dep.Spec.Template.Annotations[renderedEngineAnnotation]
		if !ok {
			t.Fatalf("%s: no %s on the Pod template", name, renderedEngineAnnotation)
		}
		var got renderedEngine
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("%s: %s is not JSON: %v", name, raw, err)
		}
		c := dep.Spec.Template.Spec.Containers[0]
		if got.Image != c.Image || !slices.Equal(got.Args, c.Args) {
			t.Errorf("%s: annotation records %s %v, the container runs %s %v", name, got.Image, got.Args, c.Image, c.Args)
		}
	}
}

// The validated profiles resolve exactly as before, HoldCap included, so the experimental path loosened nothing for them.
func TestEngineProfileKeepsTheValidatedProfiles(t *testing.T) {
	for _, mode := range []string{"", platformv1.AdmissionModeOff, platformv1.AdmissionModeHoldCap} {
		p, ok := engineProfile(engineInfD(mode))
		if !ok || !slices.Equal(p.args, vllmProfiles[platformv1.VLLMProfileV0271A10G].args) {
			t.Errorf("v0.27.1-a10g in mode %q resolved to %v, %v", mode, p.args, ok)
		}
	}
	o := engineInfD("")
	o.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCache
	p, ok := engineProfile(o)
	if !ok || !slices.Equal(p.args, vllmProfiles[platformv1.VLLMProfileV0271A10GPrefixCache].args) {
		t.Errorf("the prefix-cache profile resolved to %v, %v", p.args, ok)
	}
}

// The gateway binds a tier on every backend whose engine this controller renders, in Off as well as HoldCap
// (internal/gateway BackendRef.PriorityScheduled), on the strength of this one fact.
// A profile without priority scheduling would be sent priorities it may refuse.
// Mutation that turns this red: drop --scheduling-policy=priority from a profile.
func TestEveryRenderedProfileSchedulesByPriority(t *testing.T) {
	for name, p := range vllmProfiles {
		if !slices.Contains(p.args, "--scheduling-policy=priority") {
			t.Errorf("profile %s does not schedule by priority, and the gateway binds a tier on every rendered engine", name)
		}
	}
	for name, rel := range experimentalReleases {
		if !slices.Contains(rel.Args, "--scheduling-policy=priority") {
			t.Errorf("release %s does not schedule by priority, and the gateway binds a tier on every rendered engine", name)
		}
	}
}

// The prefix-cache profile is the measured engine with caching on and nothing else moved, which is all the routing
// study's registration claims for it.
// Mutation that turns this red: change any other argument of one profile and leave the other as it is.
func TestPrefixCacheProfileDiffersOnlyInCaching(t *testing.T) {
	base := vllmProfiles[platformv1.VLLMProfileV0271A10G]
	pc, ok := vllmProfiles[platformv1.VLLMProfileV0271A10GPrefixCache]
	if !ok {
		t.Fatal("no rendering for the prefix-cache profile")
	}
	if len(base.args) != len(pc.args) {
		t.Fatalf("the profiles render %d and %d arguments", len(base.args), len(pc.args))
	}
	var diff []string
	for i := range base.args {
		if base.args[i] != pc.args[i] {
			diff = append(diff, base.args[i]+" -> "+pc.args[i])
		}
	}
	if len(diff) != 1 || diff[0] != "--no-enable-prefix-caching -> --enable-prefix-caching" {
		t.Fatalf("the profiles differ in %v, want only the caching flag", diff)
	}
	if !slices.Equal(base.instanceTypes, pc.instanceTypes) {
		t.Fatalf("instance types %v and %v differ", base.instanceTypes, pc.instanceTypes)
	}
}

// The routing 2x2 study attributes its engine factor to the step budget alone, so the 2048 profile must be the
// prefix-cache profile with that one argument moved.
// Mutation that turns this red: change any other argument of the 2048 profile, or render it with 512.
func TestPrefixCacheMBT2048ProfileDiffersOnlyInTheBudget(t *testing.T) {
	pc := vllmProfiles[platformv1.VLLMProfileV0271A10GPrefixCache]
	big, ok := vllmProfiles[platformv1.VLLMProfileV0271A10GPrefixCacheMBT2048]
	if !ok {
		t.Fatal("no rendering for the 2048-token prefix-cache profile")
	}
	if len(pc.args) != len(big.args) {
		t.Fatalf("the profiles render %d and %d arguments", len(pc.args), len(big.args))
	}
	var diff []string
	for i := range pc.args {
		if pc.args[i] != big.args[i] {
			diff = append(diff, pc.args[i]+" -> "+big.args[i])
		}
	}
	if len(diff) != 1 || diff[0] != "--max-num-batched-tokens=512 -> --max-num-batched-tokens=2048" {
		t.Fatalf("the profiles differ in %v, want only the step budget", diff)
	}
	if !slices.Equal(pc.instanceTypes, big.instanceTypes) {
		t.Fatalf("instance types %v and %v differ", pc.instanceTypes, big.instanceTypes)
	}
}

// A docker engine renders its container's arguments from internal/engineargs, so the Pod's must be that same list.
// Mutation that turns this red: render the Pod's arguments by any path other than engineargs.Command.
func TestPodArgsAreTheSharedRendererOutput(t *testing.T) {
	for _, async := range []string{platformv1.AsyncSchedulingDisabled, platformv1.AsyncSchedulingEnabled} {
		infd := experimentalInfD(async)
		infd.Spec.Image = platformv1.VLLMV0320Image
		infd.Spec.Engine.VLLM.Experimental.Release = platformv1.VLLMReleaseV0320
		dep := &appsv1.Deployment{}
		if !mutateEngineDeployment(infd, dep, engineCache{}) {
			t.Fatalf("async %s rendered nothing", async)
		}
		profile, err := engineargs.ProfileArgs(platformv1.VLLMReleaseV0320, async == platformv1.AsyncSchedulingEnabled)
		if err != nil {
			t.Fatal(err)
		}
		want := engineargs.Command(profile, engineargs.Deployment{
			Model: strings.TrimPrefix(infd.Spec.Model.StorageURI, "hf://"), Port: servingPort(infd),
			ServedName: infd.Spec.Model.Name, Revision: infd.Spec.Engine.VLLM.ModelRevision,
		})
		if got := dep.Spec.Template.Spec.Containers[0].Args; !slices.Equal(got, want) {
			t.Fatalf("async %s: Pod args %v, the shared renderer gives %v", async, got, want)
		}
	}
}

// The cache is a hostPath only with the flag, an administrator's opt-in label and a Pod Security level that admits hostPath.
// Every other case keeps the per-Pod emptyDir every registered study measured with, and says why.
func TestEngineCacheFor(t *testing.T) {
	const dir = "/var/lib/gpuaas/hf-cache"
	ns := func(name, uid string, labels map[string]string) *corev1.Namespace {
		n := &corev1.Namespace{}
		n.Name, n.UID, n.Labels = name, types.UID(uid), labels
		return n
	}
	optIn := map[string]string{weightCacheOptInLabel: weightCacheOptInHostPath}
	with := func(k, v string) map[string]string {
		return map[string]string{weightCacheOptInLabel: weightCacheOptInHostPath, k: v}
	}
	for _, tc := range []struct {
		name     string
		dir      string
		ns       *corev1.Namespace
		hostPath string
		why      string
	}{
		{"no flag", "", ns("serve-a", "u1", optIn), "", "without --engine-weight-cache-dir"},
		{"no opt-in", dir, ns("serve-a", "u1", nil), "", "is not labelled"},
		{"opt-in with another value", dir, ns("serve-a", "u1", map[string]string{weightCacheOptInLabel: "true"}), "", "is not labelled"},
		{"baseline", dir, ns("serve-a", "u1", with(podSecurityEnforceLabel, "baseline")), "", `Pod Security "baseline"`},
		{"restricted", dir, ns("serve-a", "u1", with(podSecurityEnforceLabel, "restricted")), "", `Pod Security "restricted"`},
		{"unknown level", dir, ns("serve-a", "u1", with(podSecurityEnforceLabel, "Baseline")), "", `Pod Security "Baseline"`},
		{"privileged", dir, ns("serve-a", "u1", with(podSecurityEnforceLabel, "privileged")), dir + "/serve-a-u1", ""},
		{"no level", dir, ns("serve-a", "u1", optIn), dir + "/serve-a-u1", ""},
		{"same name, new namespace", dir, ns("serve-a", "u2", optIn), dir + "/serve-a-u2", ""},
	} {
		c := engineCacheFor(tc.dir, tc.ns)
		if c.hostPath != tc.hostPath {
			t.Errorf("%s: hostPath %q, want %q", tc.name, c.hostPath, tc.hostPath)
		}
		v := c.volume()
		if tc.hostPath == "" {
			if v.EmptyDir == nil || v.HostPath != nil || !strings.Contains(c.describe(), tc.why) || !strings.HasPrefix(c.describe(), "emptyDir: ") {
				t.Errorf("%s: volume %+v, annotation %q, want an emptyDir saying %q", tc.name, v.VolumeSource, c.describe(), tc.why)
			}
			continue
		}
		if v.HostPath == nil || v.EmptyDir != nil || v.HostPath.Path != tc.hostPath || c.describe() != "hostPath "+tc.hostPath {
			t.Errorf("%s: volume %+v, annotation %q, want only a hostPath at %s", tc.name, v.VolumeSource, c.describe(), tc.hostPath)
		}
		if v.HostPath.Type == nil || *v.HostPath.Type != corev1.HostPathDirectoryOrCreate {
			t.Errorf("%s: type %v, want DirectoryOrCreate so the first engine on a node can create it", tc.name, v.HostPath.Type)
		}
	}
}

// A hostPath reaches the node's own files, so the flag accepts only a directory below the platform's own root.
func TestValidateEngineWeightCacheDir(t *testing.T) {
	for _, dir := range []string{"", "/var/lib/gpuaas/hf-cache", "/var/lib/gpuaas/a/b"} {
		if err := ValidateEngineWeightCacheDir(dir); err != nil {
			t.Errorf("%q refused: %v", dir, err)
		}
	}
	for _, dir := range []string{
		"/", "/var/lib", "/var/lib/gpuaas", "/var/lib/gpuaas/", "/var/lib/kubelet/hf", "/var/lib/gpuaas-other/hf",
		"/var/lib/gpuaas/../kubelet", "/var/lib/gpuaas/./hf", "var/lib/gpuaas/hf", "/etc/gpuaas/hf",
	} {
		if err := ValidateEngineWeightCacheDir(dir); err == nil {
			t.Errorf("%q accepted", dir)
		}
	}
}

// The rollout field changes how serving behaves during every release, so each value and each refusal is pinned here.
// Mutation that turns this red: return the RollingUpdate strategy without the HoldCap or KServe check, or swap maxSurge and maxUnavailable.
func TestEngineStrategyFollowsRolloutAndKeepsRecreateWhereOneEngineIsRequired(t *testing.T) {
	surge := func(mode, backend string) *platformv1.InferenceDeployment {
		infd := engineInfD(mode)
		infd.Spec.Engine.Rollout = platformv1.EngineRolloutSurge
		infd.Spec.Backend = backend
		return infd
	}
	recreate := func(mode string) *platformv1.InferenceDeployment {
		infd := engineInfD(mode)
		infd.Spec.Engine.Rollout = platformv1.EngineRolloutRecreate
		return infd
	}
	for name, tc := range map[string]struct {
		infd  *platformv1.InferenceDeployment
		surge bool
	}{
		"absent is Recreate":                 {engineInfD(platformv1.AdmissionModeOff), false},
		"Recreate is Recreate":               {recreate(platformv1.AdmissionModeOff), false},
		"Surge is a one-engine surge":        {surge(platformv1.AdmissionModeOff, ""), true},
		"Surge with no admission surges":     {surge("", ""), true},
		"Surge under HoldCap stays Recreate": {surge(platformv1.AdmissionModeHoldCap, ""), false},
		"Surge on KServe stays Recreate":     {surge(platformv1.AdmissionModeOff, platformv1.BackendKServe), false},
	} {
		t.Run(name, func(t *testing.T) {
			got := engineStrategy(tc.infd)
			if !tc.surge {
				if got.Type != appsv1.RecreateDeploymentStrategyType || got.RollingUpdate != nil {
					t.Fatalf("strategy %+v, want Recreate", got)
				}
				return
			}
			ru := got.RollingUpdate
			if got.Type != appsv1.RollingUpdateDeploymentStrategyType || ru == nil || ru.MaxSurge == nil || ru.MaxUnavailable == nil {
				t.Fatalf("strategy %+v, want RollingUpdate with both bounds set", got)
			}
			// maxUnavailable 0 is what keeps the old engine while the new one is not Ready; 1 more engine is what the second card holds.
			if ru.MaxSurge.String() != "1" || ru.MaxUnavailable.String() != "0" {
				t.Fatalf("maxSurge %s maxUnavailable %s, want 1 and 0", ru.MaxSurge.String(), ru.MaxUnavailable.String())
			}
		})
	}
}

// A rollout the CRD accepts and the controller does not know would render Recreate silently, which is the outage the field exists to avoid.
// Mutation that turns this red: add a value to the enum on InferenceEngine.Rollout without handling it, or drop Surge from the enum.
func TestEveryRolloutInTheCRDIsOneTheControllerRenders(t *testing.T) {
	got := crdEnum(t, "rollout")
	want := []string{platformv1.EngineRolloutRecreate, platformv1.EngineRolloutSurge}
	if !slices.Equal(got, want) {
		t.Fatalf("the CRD's rollout enum is %v, want %v", got, want)
	}
}

// A namespace LimitRange fills in only what a container leaves unset, so an engine without its own memory took the
// tenant's default, 4 GiB in config/tenants, as its whole host memory with /dev/shm inside it.
// Mutation that turns this red: drop the memory request or limit from the rendered container, or size /dev/shm past the
// limit's headroom.
func TestEveryRenderedEngineCarriesItsOwnMemory(t *testing.T) {
	prefix := engineInfD("")
	prefix.Spec.Engine.VLLM.Profile = platformv1.VLLMProfileV0271A10GPrefixCache
	for name, infd := range map[string]*platformv1.InferenceDeployment{
		"holdcap":      engineInfD(platformv1.AdmissionModeHoldCap),
		"prefix-cache": prefix,
		"async-on":     experimentalInfD(platformv1.AsyncSchedulingEnabled),
	} {
		dep := &appsv1.Deployment{}
		if !mutateEngineDeployment(infd, dep, engineCache{}) {
			t.Fatalf("%s has no rendering", name)
		}
		res := dep.Spec.Template.Spec.Containers[0].Resources
		req, hasReq := res.Requests[corev1.ResourceMemory]
		lim, hasLim := res.Limits[corev1.ResourceMemory]
		if !hasReq || !hasLim {
			t.Fatalf("%s: the engine sets memory request %v and limit %v, so a namespace default would fill the rest", name, hasReq, hasLim)
		}
		if req.Cmp(lim) > 0 {
			t.Errorf("%s: memory request %s is above its limit %s", name, req.String(), lim.String())
		}
		// The smallest one-A10G node the profiles allow is a g5.xlarge with 16 GiB, so the request must leave room for
		// the node's own daemons, or the engine could never be placed there.
		if req.Cmp(resource.MustParse("12Gi")) > 0 {
			t.Errorf("%s: memory request %s does not fit a g5.xlarge beside its daemons", name, req.String())
		}
		var shm *resource.Quantity
		for _, v := range dep.Spec.Template.Spec.Volumes {
			if v.Name == "dshm" && v.EmptyDir != nil {
				shm = v.EmptyDir.SizeLimit
			}
		}
		if shm == nil {
			t.Fatalf("%s: /dev/shm has no size limit", name)
		}
		// A memory-backed emptyDir is charged to the container, so the limit must hold it and still leave the request.
		room := lim.DeepCopy()
		room.Sub(*shm)
		if room.Cmp(req) < 0 {
			t.Errorf("%s: limit %s less /dev/shm %s leaves less than the request %s", name, lim.String(), shm.String(), req.String())
		}
	}
}

// A KServe predictor keeps what KServe's webhook defaulted, but never in place of a resource the rendering sets.
// Mutation that turns this red: copy only the GPU from the rendering in mergeGPUResources.
func TestKServeResourcesTakeTheRenderedMemoryOverAStoredDefault(t *testing.T) {
	pred := map[string]any{"containers": []any{map[string]any{"resources": map[string]any{
		"requests": map[string]any{"cpu": "1", "memory": "2Gi"},
		"limits":   map[string]any{"cpu": "1", "memory": "2Gi"},
	}}}}
	want := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{nvidiaGPUResource: resource.MustParse("1"), corev1.ResourceMemory: engineMemoryRequest},
		Limits:   corev1.ResourceList{nvidiaGPUResource: resource.MustParse("1"), corev1.ResourceMemory: engineMemoryLimit},
	}
	got := mergeGPUResources(pred, want, false)
	for side, mem := range map[string]string{"requests": engineMemoryRequest.String(), "limits": engineMemoryLimit.String()} {
		m, _ := got[side].(map[string]any)
		if m["memory"] != mem {
			t.Errorf("%s memory is %v, not the rendered %s", side, m["memory"], mem)
		}
		if m[string(nvidiaGPUResource)] != "1" {
			t.Errorf("%s GPU is %v, not the rendered 1", side, m[string(nvidiaGPUResource)])
		}
		// The rendering names no cpu, so KServe's default stays and a second reconcile writes nothing.
		if m["cpu"] != "1" {
			t.Errorf("%s cpu is %v, not KServe's stored default 1", side, m["cpu"])
		}
	}
}

// The KServe call site must replace webhook-defaulted memory with the engine rendering while retaining unrelated defaults.
func TestKServeEngineCallSiteMergesRenderedResources(t *testing.T) {
	infd := engineInfD("")
	infd.Spec.Backend = platformv1.BackendKServe
	u := newInferenceService()
	u.Object["spec"] = map[string]any{"predictor": map[string]any{"containers": []any{map[string]any{
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "1", "memory": "2Gi"},
			"limits":   map[string]any{"cpu": "1", "memory": "2Gi"},
		},
	}}}}
	mutateInferenceService(&InferenceDeploymentReconciler{}, infd, u, "")
	pred, _, err := unstructured.NestedMap(u.Object, "spec", "predictor")
	if err != nil {
		t.Fatalf("read predictor: %v", err)
	}
	cs := pred["containers"].([]any)
	resources := cs[0].(map[string]any)["resources"].(map[string]any)
	for side, memory := range map[string]string{"requests": engineMemoryRequest.String(), "limits": engineMemoryLimit.String()} {
		got := resources[side].(map[string]any)
		if got["memory"] != memory || got["cpu"] != "1" || got[string(nvidiaGPUResource)] != "1" {
			t.Errorf("%s resources are %v, want memory %s, cpu 1 and GPU 1", side, got, memory)
		}
	}
}

func TestKServeDroppedEngineRemovesMarkedEngineMemory(t *testing.T) {
	infd := engineInfD("")
	infd.Spec.Backend = platformv1.BackendKServe
	infd.Spec.Engine = nil
	u := newInferenceService()
	u.Object["spec"] = map[string]any{"predictor": map[string]any{
		"annotations": map[string]any{renderedEngineAnnotation: "stored rendering"},
		"containers": []any{map[string]any{"resources": map[string]any{
			"requests": map[string]any{"memory": engineMemoryRequest.String()},
			"limits":   map[string]any{"memory": engineMemoryLimit.String()},
		}}},
	}}
	mutateInferenceService(&InferenceDeploymentReconciler{}, infd, u, "")
	pred, _, err := unstructured.NestedMap(u.Object, "spec", "predictor")
	if err != nil {
		t.Fatalf("read predictor: %v", err)
	}
	resources := pred["containers"].([]any)[0].(map[string]any)["resources"].(map[string]any)
	for _, side := range []string{"requests", "limits"} {
		values, _ := resources[side].(map[string]any)
		if _, present := values["memory"]; present {
			t.Errorf("%s retained engine memory in %v", side, resources)
		}
	}
}

func TestKServeEngineLessPredictorKeepsCoincidentalEngineSizedMemory(t *testing.T) {
	infd := engineInfD("")
	infd.Spec.Backend = platformv1.BackendKServe
	infd.Spec.Engine = nil
	u := newInferenceService()
	u.Object["spec"] = map[string]any{"predictor": map[string]any{
		"containers": []any{map[string]any{"resources": map[string]any{
			"requests": map[string]any{"memory": engineMemoryRequest.String()},
			"limits":   map[string]any{"memory": engineMemoryLimit.String()},
		}}},
	}}
	mutateInferenceService(&InferenceDeploymentReconciler{}, infd, u, "")
	pred, _, err := unstructured.NestedMap(u.Object, "spec", "predictor")
	if err != nil {
		t.Fatalf("read predictor: %v", err)
	}
	resources := pred["containers"].([]any)[0].(map[string]any)["resources"].(map[string]any)
	for side, memory := range map[string]string{"requests": engineMemoryRequest.String(), "limits": engineMemoryLimit.String()} {
		values := resources[side].(map[string]any)
		if values["memory"] != memory {
			t.Errorf("%s memory is %v, want stored %s", side, values["memory"], memory)
		}
	}
}
