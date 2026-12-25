package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The goldens were written by the renderer as it stood before spec.engine could name anything but vLLM.
// So they record what every committed InferenceDeployment rendered then, and a second engine must not move a byte of it.
// Mutation that turns this red: change any rendered field of the generic container or of a vLLM profile.
func TestCommittedInferenceDeploymentsRenderAsBefore(t *testing.T) {
	var files []string
	for _, dir := range []string{"samples", "serving"} {
		found, err := filepath.Glob(filepath.Join("..", "..", "config", dir, "*.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, found...)
	}
	compared := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var infd platformv1.InferenceDeployment
		if err := yaml.Unmarshal(raw, &infd); err != nil || infd.Kind != "InferenceDeployment" {
			continue
		}
		compared++
		r := &InferenceDeploymentReconciler{}
		dep, svc := &appsv1.Deployment{}, &corev1.Service{}
		r.mutateDeployment(&infd, dep, "", engineCache{})
		writeContainerDefaults(dep.Spec.Template.Spec.Containers)
		r.mutateService(&infd, svc)
		got, err := json.MarshalIndent(map[string]any{"deployment": dep, "service": svc}, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, '\n')
		name := filepath.Base(filepath.Dir(file)) + "-" + strings.TrimSuffix(filepath.Base(file), ".yaml")
		path := filepath.Join("testdata", "inference-"+name+".golden.json")
		if *updateGolden {
			if err := os.WriteFile(path, got, 0o600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read golden: %v", err)
		}
		if string(got) != string(want) {
			t.Errorf("rendering changed for %s\n--- golden %s\n%s\n--- now\n%s", file, path, want, got)
		}
	}
	// A sample that stopped parsing would otherwise drop out of the comparison unseen.
	if compared < 3 {
		t.Fatalf("compared %d committed InferenceDeployments, want at least the 3 there were", compared)
	}
}
