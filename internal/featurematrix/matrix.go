// Package featurematrix says, for every pair of serving features, whether they work together.
//
// What is refused is not written down here.
// It is asked of the CRD's own validation rules and of the gateway's own checks, so a rule that is removed changes the page.
package featurematrix

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway"
)

const (
	// CRDPath, EvidencePath and PagePath are relative to the repository's root.
	CRDPath      = "config/crd/bases/platform.lkhun9311.github.io_inferencedeployments.yaml"
	EvidencePath = "internal/featurematrix/evidence.json"
	PagePath     = "docs/21_FEATURE_COMPATIBILITY.md"
)

// Feature is one choice a deployment or a gateway makes.
type Feature struct {
	Name string
	// Field is what the choice sets; two choices of one field exclude each other by being one value.
	Field string
	// set writes the choice into an InferenceDeployment's spec; nil for a gateway's own choice.
	set func(spec map[string]any)
	// backend is what the gateway reads of a deployment that made this choice.
	admission gateway.AdmissionMode
	routing   string
	// The gateway's own choices.
	redis, perProcess, memoryMany bool
}

func routing(policy string) Feature {
	return Feature{Name: policy, Field: "routing.policy", routing: policy, set: func(s map[string]any) { s["routing"] = map[string]any{"policy": policy} }}
}

// Features returns the choices in the order the page shows them.
func Features() []Feature {
	return []Feature{
		{Name: "HoldCap", Field: "admission.mode", admission: gateway.AdmissionHoldCap, set: func(s map[string]any) {
			s["admission"] = map[string]any{"mode": platformv1.AdmissionModeHoldCap, "maxHold": "25s"}
		}},
		routing(platformv1.RoutingPolicyRoundRobin),
		routing(platformv1.RoutingPolicyLeastQueue),
		routing(platformv1.RoutingPolicyPrefixAffinity),
		routing(platformv1.RoutingPolicyPendingPrefill),
		{Name: "2+ engine replicas", Field: "replicas", set: func(s map[string]any) { s["replicas"] = int64(2) }},
		{Name: "autoscaling", Field: "autoscaling", set: func(s map[string]any) {
			s["autoscaling"] = map[string]any{"minReplicas": int64(1), "maxReplicas": int64(4)}
		}},
		{Name: "external replica owner", Field: "replicasOwner", set: func(s map[string]any) { s["replicasOwner"] = platformv1.ReplicasOwnerExternal }},
		{Name: "delegated endpoint selection", Field: "endpointSelection", set: func(s map[string]any) { s["endpointSelection"] = "Delegated" }},
		{Name: "surge rollout", Field: "engine.rollout", set: func(s map[string]any) { s["engine"].(map[string]any)["rollout"] = "Surge" }},
		{Name: "KServe backend", Field: "backend", set: func(s map[string]any) { s["backend"] = platformv1.BackendKServe }},
		{Name: "Triton engine", Field: "engine", set: func(s map[string]any) {
			// Only the engine is swapped, so a rollout another feature chose stays.
			engine := s["engine"].(map[string]any)
			delete(engine, "vllm")
			engine["triton"] = map[string]any{"profile": platformv1.TritonProfile2610VLLMA10G,
				"modelRevision": "aa8e72537993ba99e69dfaafa59ed015b17504d1", "defaultMaxTokens": int64(1024)}
			s["image"] = platformv1.TritonV2610Image
		}},
		{Name: "gateway Redis store", Field: "gateway store", redis: true},
		{Name: "gateway admission mode", Field: "gateway --admission-mode", perProcess: true},
		{Name: "2+ gateways, memory store", Field: "gateway store", memoryMany: true},
	}
}

// Pair is two features and what is known of them together.
type Pair struct {
	A, B   Feature
	Status Status
	// Why is the refusing rule's own message, or what the tests or the documents say.
	Why string
	// Where is the test or the run that shows it; every refused and every tested pair has one.
	Where string
}

// Status is one of the page's answers.
type Status string

const (
	RefusedByCRD     Status = "refused by the CRD"
	RefusedAtStart   Status = "refused at gateway start"
	RefusedByRequest Status = "refused per request"
	Ignored          Status = "one is ignored"
	Tested           Status = "tested together"
	NotSupported     Status = "possible, not supported"
	NotTested        Status = "not tested"
	oneField         Status = "one field"
)

var marks = map[Status]string{RefusedByCRD: "R", RefusedAtStart: "S", RefusedByRequest: "Q", Ignored: "I", Tested: "T", NotSupported: "N", NotTested: "?", oneField: "="}

// Test names a test by its file and either its Go function or the text of its Ginkgo case, or a run by its folder.
type Test struct {
	File string `json:"file"`
	Name string `json:"name,omitempty"`
}

func (t Test) String() string {
	if t.Name == "" {
		return "`" + t.File + "`"
	}
	return fmt.Sprintf("%q in `%s`", t.Name, t.File)
}

// find fails when the repository does not hold the test or the run.
func (t Test) find(root string) error {
	path := filepath.Join(root, filepath.FromSlash(t.File))
	if t.File == "" {
		return errors.New("a test or a run is named by nothing")
	}
	if t.Name == "" {
		_, err := os.Stat(path)
		return err
	}
	src, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	q := regexp.QuoteMeta(t.Name)
	if !regexp.MustCompile(`(?m)^\s*It\("` + q + `", func|^func ` + q + `\(`).Match(src) {
		return fmt.Errorf("%s holds no test named %q", t.File, t.Name)
	}
	return nil
}

// evidence is what cannot be asked of the code: which test sends a refused pair, and which pairs were run together.
type evidence struct {
	// CRD is the one test that sends every pair the CRD refuses.
	CRD Test `json:"crd"`
	// Start is the test that starts the gateway with the refused flags.
	Start Test `json:"start"`
	// Request holds, by feature name, the test that sends a request the gateway on the shared store refuses.
	Request map[string]Test `json:"request"`
	// Ignored is the test that shows HoldCap leaving a routing policy out of force.
	Ignored Test `json:"ignored"`
	// Replaced is the test that shows HoldCap admitting a request the gateway's own admission mode would refuse.
	Replaced Test `json:"replaced"`
	Tested   []struct {
		A    string `json:"a"`
		B    string `json:"b"`
		What string `json:"what"`
		Test Test   `json:"test"`
	} `json:"tested"`
}

// Validator applies a CRD's validation rules to an object, as the API server does on create.
type Validator struct {
	schema *schema.Structural
	rules  *cel.Validator
}

// NewValidator reads the rules of the CRD's storage version.
func NewValidator(crd []byte) (*Validator, error) {
	var v1 apiextensionsv1.CustomResourceDefinition
	if err := yaml.UnmarshalStrict(crd, &v1); err != nil {
		return nil, err
	}
	for _, v := range v1.Spec.Versions {
		if !v.Storage {
			continue
		}
		var internal apiextensions.JSONSchemaProps
		if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(v.Schema.OpenAPIV3Schema, &internal, nil); err != nil {
			return nil, err
		}
		s, err := schema.NewStructural(&internal)
		if err != nil {
			return nil, err
		}
		rules := cel.NewValidator(s, true, celconfig.PerCallLimit)
		if rules == nil {
			return nil, errors.New("the CRD holds no validation rule")
		}
		return &Validator{schema: s, rules: rules}, nil
	}
	return nil, errors.New("the CRD has no storage version")
}

// Refusals returns the message of every rule that refuses the object.
func (v *Validator) Refusals(obj map[string]any) []string {
	errs, _ := v.rules.Validate(context.Background(), field.NewPath(""), v.schema, obj, nil, celconfig.RuntimeCELCostBudget)
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		out = append(out, e.Detail)
	}
	return out
}

// Object returns an InferenceDeployment that made these choices, on one card with the measured engine.
func Object(name string, choices ...Feature) map[string]any {
	spec := map[string]any{
		"model":    map[string]any{"name": "qwen", "storageUri": "hf://Qwen/Qwen2.5-3B-Instruct"},
		"image":    platformv1.VLLMV0271Image,
		"gpuCount": int64(1),
		"replicas": int64(1),
		"engine": map[string]any{"vllm": map[string]any{
			"profile": platformv1.VLLMProfileV0271A10G, "modelRevision": "aa8e72537993ba99e69dfaafa59ed015b17504d1"}},
	}
	for _, f := range choices {
		if f.set != nil {
			f.set(spec)
		}
	}
	return map[string]any{
		"apiVersion": platformv1.GroupVersion.String(), "kind": "InferenceDeployment",
		"metadata": map[string]any{"name": name}, "spec": spec,
	}
}

// Build reads the CRD and the evidence under root and answers every pair.
func Build(root string, crd []byte) ([]Pair, error) {
	rules, err := NewValidator(crd)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", CRDPath, err)
	}
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(EvidencePath)))
	if err != nil {
		return nil, err
	}
	var ev evidence
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ev); err != nil {
		return nil, fmt.Errorf("%s: %w", EvidencePath, err)
	}
	fs := Features()
	for _, f := range fs {
		// A choice the CRD refuses by itself would make every pair of it look refused.
		if bad := rules.Refusals(Object("alone", f)); len(bad) > 0 {
			return nil, fmt.Errorf("%s alone is refused: %s", f.Name, strings.Join(bad, "; "))
		}
	}
	var pairs []Pair
	used := map[int]bool{}
	for i, a := range fs {
		for _, b := range fs[i+1:] {
			p := answer(rules, a, b, ev)
			for n, t := range ev.Tested {
				if t.A != a.Name || t.B != b.Name {
					continue
				}
				used[n] = true
				if p.Status != NotTested {
					return nil, fmt.Errorf("%s and %s are listed as tested and are %s", a.Name, b.Name, p.Status)
				}
				p.Status, p.Why, p.Where = Tested, t.What, t.Test.String()
				if err := t.Test.find(root); err != nil {
					return nil, fmt.Errorf("%s with %s: %w", a.Name, b.Name, err)
				}
			}
			pairs = append(pairs, p)
		}
	}
	for n, t := range ev.Tested {
		if !used[n] {
			return nil, fmt.Errorf("%s lists %q with %q, which is no pair of this page in that order", EvidencePath, t.A, t.B)
		}
	}
	tests := []Test{ev.CRD, ev.Start, ev.Ignored, ev.Replaced}
	for _, t := range ev.Request {
		tests = append(tests, t)
	}
	for _, t := range tests {
		// Only a test can send a refused pair; a folder of a run cannot.
		if t.Name == "" {
			return nil, fmt.Errorf("%s: %q names no test", EvidencePath, t.File)
		}
		if err := t.find(root); err != nil {
			return nil, err
		}
	}
	for _, p := range pairs {
		if (p.Status == RefusedByCRD || p.Status == RefusedAtStart || p.Status == RefusedByRequest) && p.Where == "" {
			return nil, fmt.Errorf("%s with %s is %s and no test is named for it", p.A.Name, p.B.Name, p.Status)
		}
	}
	return pairs, nil
}

func answer(rules *Validator, a, b Feature, ev evidence) Pair {
	p := Pair{A: a, B: b, Status: NotTested}
	if a.Field == b.Field {
		p.Status, p.Why = oneField, "both set "+a.Field
		return p
	}
	if bad := rules.Refusals(Object("pair", a, b)); len(bad) > 0 {
		p.Status, p.Why, p.Where = RefusedByCRD, strings.Join(bad, "; "), ev.CRD.String()
		return p
	}
	// Every pair names the deployment's choice first, since the gateway's choices come last in the list.
	if b.memoryMany {
		p.Status = NotSupported
		p.Why = "each gateway keeps its own limits and queues, and nothing stops the Deployment from being scaled"
		return p
	}
	if a.redis && b.perProcess {
		if err := gateway.CheckSharedStoreAdmission(gateway.AdmissionStaticCap); err != nil {
			p.Status, p.Why, p.Where = RefusedAtStart, "every mode but off keeps its state in one gateway process", ev.Start.String()
		}
		return p
	}
	both := &gateway.BackendRef{Admission: a.admission + b.admission, Routing: a.routing + b.routing}
	if both.Routing != "" && gateway.RoutingPolicyInForce([]*gateway.BackendRef{both, both}) == "" {
		p.Status, p.Why, p.Where = Ignored, "the gateway keeps its own order for a model with a HoldCap backend, so "+both.Routing+" has no effect", ev.Ignored.String()
		return p
	}
	if a.admission == gateway.AdmissionHoldCap && b.perProcess {
		p.Status, p.Why, p.Where = Ignored, "HoldCap replaces the gateway's own mode for the requests of its backend, and the two never stack", ev.Replaced.String()
		return p
	}
	if b.redis {
		target := &gateway.BackendRef{Name: "one", Admission: a.admission, Routing: a.routing}
		if feature := gateway.SharedStoreRefusal([]*gateway.BackendRef{target, {Name: "two", Admission: a.admission, Routing: a.routing}}); feature != "" {
			p.Status, p.Why = RefusedByRequest, "503 `single_gateway_required`, counted as `"+feature+"`"
			if t, ok := ev.Request[a.Name]; ok {
				p.Where = t.String()
			}
		}
	}
	return p
}

// Render writes the page.
func Render(pairs []Pair) string {
	fs := Features()
	status := map[[2]string]Status{}
	for _, p := range pairs {
		status[[2]string{p.A.Name, p.B.Name}] = p.Status
	}
	var b strings.Builder
	b.WriteString(`# Which serving features work together

This page is written by ` + "`go run ./cmd/featurematrix -write`" + ` and not by hand; a test fails when it differs.
The refusals are asked of the CRD's validation rules and of the gateway's own checks.
What was tested together is listed in ` + "`" + EvidencePath + "`" + `, and each entry names its test or its run.

| Mark | Meaning |
|---|---|
| R | refused by the CRD on create |
| S | refused when the gateway starts |
| Q | refused per request with 503 |
| I | accepted, and one of the two has no effect |
| T | tested together |
| N | possible, not supported |
| ? | not tested: nothing refuses it and nothing shows that it works |
| = | two values of one field |

Each pair is judged on an ` + "`InferenceDeployment`" + ` with the measured engine on one card, and on nothing else set.
A pair without a refusal says nothing about three features at once.
The Triton engine takes the vLLM engine's place in its pairs.
The CRD accepts it and the controller does not render it yet, which the deployment's status says with the reason ` + "`" + platformv1.ReasonEngineNotRendered + "`" + `, so a pair of it that is not refused has never run.

What the gateway does with HoldCap holds while HoldCap is in force, which is when the controller's status reports it for the current generation.
Until then the gateway treats the deployment as one without HoldCap: its own admission mode and the routing policy apply, and the shared store refuses nothing because of HoldCap.
What the CRD refuses does not wait for the status.

`)
	b.WriteString("| |")
	for i := range fs {
		fmt.Fprintf(&b, " %d |", i+1)
	}
	b.WriteString("\n|---|" + strings.Repeat("---|", len(fs)) + "\n")
	for i, a := range fs {
		fmt.Fprintf(&b, "| %d %s |", i+1, a.Name)
		for j, c := range fs {
			switch {
			case i == j:
				b.WriteString(" |")
			case i < j:
				fmt.Fprintf(&b, " %s |", marks[status[[2]string{a.Name, c.Name}]])
			default:
				fmt.Fprintf(&b, " %s |", marks[status[[2]string{c.Name, a.Name}]])
			}
		}
		b.WriteString("\n")
	}
	for _, s := range []Status{RefusedByCRD, RefusedAtStart, RefusedByRequest, Ignored, Tested, NotSupported} {
		var rows []string
		for _, p := range pairs {
			if p.Status == s {
				row := fmt.Sprintf("| %s | %s | %s |", p.A.Name, p.B.Name, p.Why)
				if s == RefusedByRequest || s == Ignored || s == Tested {
					row += " " + p.Where + " |"
				}
				rows = append(rows, row)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n## %s\n\n", strings.ToUpper(string(s[:1]))+string(s[1:]))
		if s == RefusedByCRD || s == RefusedAtStart {
			for _, p := range pairs {
				if p.Status == s {
					fmt.Fprintf(&b, "Each row is sent by the test %s.\n\n", p.Where)
					break
				}
			}
		}
		if s == RefusedByRequest || s == Ignored || s == Tested {
			b.WriteString("| One | Other | What happens | Shown by |\n|---|---|---|---|\n")
		} else {
			b.WriteString("| One | Other | Reason |\n|---|---|---|\n")
		}
		b.WriteString(strings.Join(rows, "\n") + "\n")
	}
	return b.String()
}
