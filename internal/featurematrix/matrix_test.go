package featurematrix

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

var root = filepath.Join("..", "..")

func crd(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(CRDPath)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The page is what a reader trusts, so it must be what its sources say today.
func TestThePageIsWhatTheSourcesSay(t *testing.T) {
	pairs, err := Build(root, crd(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(PagePath)))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != Render(pairs) {
		t.Fatalf("%s differs from its sources; run go run ./cmd/featurematrix -write", PagePath)
	}
}

// Removing any one rule that refuses a pair must change the page, or the page would go on calling the pair refused.
func TestRemovingARefusalRuleChangesThePage(t *testing.T) {
	src := crd(t)
	pairs, err := Build(root, src)
	if err != nil {
		t.Fatal(err)
	}
	page := Render(pairs)
	messages := map[string]bool{}
	for _, p := range pairs {
		if p.Status == RefusedByCRD {
			messages[p.Why] = true
		}
	}
	if len(messages) < 10 {
		t.Fatalf("only %d rules refuse a pair, so this test would show little", len(messages))
	}
	for message := range messages {
		var c apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(src, &c); err != nil {
			t.Fatal(err)
		}
		spec := c.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
		kept := spec.XValidations[:0]
		for _, r := range spec.XValidations {
			if r.Message != message {
				kept = append(kept, r)
			}
		}
		if len(kept) != len(spec.XValidations)-1 {
			t.Fatalf("%d rules say %q", len(spec.XValidations)-len(kept), message)
		}
		spec.XValidations = kept
		c.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
		scratch, err := yaml.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		pairs, err := Build(root, scratch)
		if err != nil {
			t.Fatal(err)
		}
		if Render(pairs) == page {
			t.Errorf("the page is the same without the rule %q", message)
		}
	}
}

// A page that names a test nobody can find is a claim without evidence.
func TestATestThatIsNotThereIsRefused(t *testing.T) {
	for name, tt := range map[string]Test{
		"a missing file":     {File: "internal/gateway/none_test.go", Name: "TestX"},
		"a missing function": {File: "internal/gateway/routing_pending_test.go", Name: "TestPendingPrefillIsSelect"},
		"a missing case":     {File: "internal/gateway/ratelimit_shared_pipeline_test.go", Name: "refuses a HoldCap backend"},
		"a missing run":      {File: "results/none"},
		"nothing":            {},
	} {
		if err := tt.find(root); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for _, tt := range []Test{
		{File: "internal/gateway/routing_pending_test.go", Name: "TestPendingPrefillIsSelectable"},
		{File: "results/INDEX.md"},
	} {
		if err := tt.find(root); err != nil {
			t.Errorf("%s was refused: %v", tt, err)
		}
	}
}

// An entry of the evidence file that matches no pair, or a pair that is refused, would silently say nothing.
func TestEvidenceThatFitsNoPairIsRefused(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(EvidencePath)))
	if err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"a pair in the other order": {`"a": "RoundRobin", "b": "gateway Redis store"`, `"a": "gateway Redis store", "b": "RoundRobin"`},
		"a refused pair":            {`"a": "RoundRobin", "b": "gateway Redis store"`, `"a": "HoldCap", "b": "autoscaling"`},
		"a refusal shown by a run":  {`"name": "refuses PendingPrefill with 503 under the shared store"`, `"name": ""`},
		"an unnamed refusal":        {`"PendingPrefill": {`, `"PendingPrefil": {`},
	} {
		text := strings.Replace(string(raw), edit[0], edit[1], 1)
		if text == string(raw) {
			t.Fatalf("%s: the edit changed nothing", name)
		}
		// The scratch root holds the edited list and links to everything else the page reads.
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "internal", "featurematrix"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(EvidencePath)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, link := range []string{"cmd", "results", "internal/gateway", "internal/controller"} {
			if err := os.Symlink(filepath.Join(abs, link), filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Build(dir, crd(t)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
