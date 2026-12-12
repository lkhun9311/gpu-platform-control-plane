package controller

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The release harness tells which revision a Pod runs from its container arguments, and computes those arguments in
// Python from the model reference (hack/model-release/modelref.py expected_args).
// So every committed engine reference must name a profile this controller renders, list exactly that profile's
// flags, pin the image the CRD allows, and make Python compute the very list the controller writes into the Pod.
// Mutation that turns this red: change one flag in a reference's profileArgs or in the profile table, change the
// port or the flag order in expected_args, or name a profile that does not exist.
func TestEngineModelReferencesMatchWhatTheControllerRenders(t *testing.T) {
	refs, err := filepath.Glob(filepath.Join("..", "..", "config", "model-release", "models", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, path := range refs {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var ref struct {
			Name       string `json:"name"`
			StorageURI string `json:"storageUri"`
			Engine     *struct {
				Profile       string   `json:"profile"`
				ModelRevision string   `json:"modelRevision"`
				Image         string   `json:"image"`
				ProfileArgs   []string `json:"profileArgs"`
			} `json:"engine"`
		}
		if err := json.Unmarshal(raw, &ref); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if ref.Engine == nil {
			continue
		}
		checked++
		p, ok := vllmProfiles[ref.Engine.Profile]
		if !ok {
			t.Errorf("%s names profile %q, which has no rendering", path, ref.Engine.Profile)
			continue
		}
		if !slices.Equal(p.args, ref.Engine.ProfileArgs) {
			t.Errorf("%s lists %v, the profile renders %v", path, ref.Engine.ProfileArgs, p.args)
		}
		if ref.Engine.Image != platformv1.VLLMV0271Image {
			t.Errorf("%s pins %s, the profiles run %s", path, ref.Engine.Image, platformv1.VLLMV0271Image)
		}
		// The harness renders the object and computes the arguments it expects; both come from Python.
		out, err := exec.Command("python3", "-I", "-c", `import json, sys
sys.path.insert(0, sys.argv[1])
import modelref, render
ref = modelref.load(sys.argv[2])
obj = render.render(ref, "stable", ref["name"], "serving", "", sys.argv[2])
print(json.dumps({"args": modelref.expected_args(ref), "spec": obj["spec"]}))`,
			filepath.Join("..", "..", "hack", "model-release"), path).Output()
		if err != nil {
			t.Fatalf("render and expected_args for %s: %v", path, err)
		}
		var py struct {
			Args []string                           `json:"args"`
			Spec platformv1.InferenceDeploymentSpec `json:"spec"`
		}
		if err := json.Unmarshal(out, &py); err != nil {
			t.Fatalf("the harness printed %q for %s: %v", out, path, err)
		}
		infd := &platformv1.InferenceDeployment{Spec: py.Spec}
		got, ok := engineProfile(infd)
		if !ok {
			t.Fatalf("the harness renders %+v for %s, which has no engine rendering", py.Spec, path)
		}
		want := vllmArgs(infd, got)
		if !slices.Equal(py.Args, want) {
			t.Errorf("for %s the harness expects %v, the controller renders %v", path, py.Args, want)
		}
		if want[0] != strings.TrimPrefix(ref.StorageURI, "hf://") || !slices.Contains(want, "--revision="+ref.Engine.ModelRevision) {
			t.Errorf("for %s the controller renders %v, which does not serve the reference's model at its revision", path, want)
		}
	}
	if checked == 0 {
		t.Fatal("no engine reference was found, so nothing was checked")
	}
}
