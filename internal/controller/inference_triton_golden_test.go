package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The Pod template a Triton deployment gets, as the API server stores it but for the defaults it adds.
//
// The control API proves a replica's revision from exactly this shape, and its tests build their Pods from this file.
// So a rendering that moves the evidence fails there and not first on a cluster, where every Triton release would stop being READY.
// The revision is a placeholder those tests replace.
func TestTritonPodTemplateIsTheOneTheControlAPIReads(t *testing.T) {
	infd := &platformv1.InferenceDeployment{
		Name: "chat", Namespace: "serving-a", Generation: 1,
		Spec: platformv1.InferenceDeploymentSpec{
			Model: platformv1.InferenceModel{Name: "chat", StorageURI: "hf://org/model"},
			Image: platformv1.TritonV2610Image, GPUCount: 1,
			Engine: &platformv1.InferenceEngine{Triton: &platformv1.TritonEngine{
				Profile: platformv1.TritonProfile2610VLLMA10G, ModelRevision: strings.Repeat("a", 40), DefaultMaxTokens: 1024}},
		},
	}
	dep := &appsv1.Deployment{}
	(&InferenceDeploymentReconciler{}).mutateDeployment(infd, dep, "", engineCache{})
	got, err := json.MarshalIndent(dep.Spec.Template, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "triton-pod-template.golden.json")
	if *updateGolden {
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("the Triton rendering changed; the control API's reading of it (TritonRepository) has to follow\n--- golden\n%s\n--- now\n%s", want, got)
	}
}
