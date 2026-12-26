package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

func tritonInfD() *platformv1.InferenceDeployment {
	o := engineInfD("")
	o.Spec.Image = platformv1.TritonV2610Image
	o.Spec.Engine = &platformv1.InferenceEngine{Triton: &platformv1.TritonEngine{
		Profile: platformv1.TritonProfile2610VLLMA10G, ModelRevision: measuredRevision, DefaultMaxTokens: 1024}}
	return o
}

// The value is written once and the replica count may move before the next look, so it is resolved the way the Deployment controller does.
// Mutation that turns this red: return the integer 1 for every count.
func TestOneUnavailableIsOneEngineAndNeverTheLast(t *testing.T) {
	for n := int32(2); n <= 300; n++ {
		v := oneUnavailableOf(n)
		if got, err := intstr.GetScaledValueFromIntOrPercent(&v, int(n), false); err != nil || got != 1 {
			t.Errorf("%s of %d replicas is %d engines (%v), want 1", v.String(), n, got, err)
		}
		if n > 100 {
			continue
		}
		if got, err := intstr.GetScaledValueFromIntOrPercent(&v, 1, false); err != nil || got != 0 {
			t.Errorf("%s, written for %d replicas, lets the last engine go (%d, %v)", v.String(), n, got, err)
		}
	}
}

// The model settings are the sessions' own, read from the script that ran them.
// Mutation that turns this red: change any setting tritonModelOf renders.
func TestTheTritonModelIsTheOneTheSessionsRan(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "hack", "eks-serve", "gpu-case", "triton.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(raw), "model.json: |\n")
	body, _, ended := strings.Cut(rest, "\nEOF")
	if !ok || !ended {
		t.Fatal("triton.sh no longer holds model.json inline")
	}
	body = strings.NewReplacer("$MODEL", "Qwen/Qwen2.5-3B-Instruct", "$REVISION", measuredRevision).Replace(body)
	var want, got map[string]any
	if err := json.Unmarshal([]byte(body), &want); err != nil {
		t.Fatalf("model.json in triton.sh: %v\n%s", err, body)
	}
	dep := &appsv1.Deployment{}
	(&InferenceDeploymentReconciler{}).mutateDeployment(tritonInfD(), dep, "", engineCache{})
	if err := json.Unmarshal([]byte(dep.Spec.Template.Annotations[tritonModelAnnotation]), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rendered %v\nmeasured %v", got, want)
	}
	for _, line := range strings.Split(strings.TrimSpace(dep.Spec.Template.Annotations[tritonConfigAnnotation]), "\n") {
		if !strings.Contains(string(raw), "    "+line+"\n") {
			t.Errorf("config.pbtxt line %q is not in triton.sh", line)
		}
	}
}

// Mutations that turn a row red: drop the cordon, the affinity or the taint check from nodeAdmits, count a finished Pod,
// or add the free GPUs of two nodes together.
func TestASpareGPUIsOnOneNodeThatTakesTheEngine(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := func(name string, gpus string, edit func(*corev1.Node)) *corev1.Node {
		n := &corev1.Node{Name: name, Labels: map[string]string{corev1.LabelInstanceTypeStable: "g5.xlarge", exclusiveGPULabel: "true"}}
		n.Status.Allocatable = corev1.ResourceList{nvidiaGPUResource: resource.MustParse(gpus)}
		if edit != nil {
			edit(n)
		}
		return n
	}
	pod := func(on string, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{Name: "holder-" + on, Namespace: "other", Status: corev1.PodStatus{Phase: phase},
			Spec: corev1.PodSpec{NodeName: on, Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{nvidiaGPUResource: resource.MustParse("1")}}}}}}
	}
	for name, c := range map[string]struct {
		need  int64
		objs  []client.Object
		spare bool
	}{
		"a free card":                     {1, []client.Object{node("a", "1", nil)}, true},
		"a card a running Pod holds":      {1, []client.Object{node("a", "1", nil), pod("a", corev1.PodRunning)}, false},
		"a card a starting Pod holds":     {1, []client.Object{node("a", "1", nil), pod("a", corev1.PodPending)}, false},
		"a card a finished Pod gave back": {1, []client.Object{node("a", "1", nil), pod("a", corev1.PodSucceeded)}, true},
		"a cordoned node":                 {1, []client.Object{node("a", "1", func(n *corev1.Node) { n.Spec.Unschedulable = true })}, false},
		"another instance type":           {1, []client.Object{node("a", "1", func(n *corev1.Node) { n.Labels[corev1.LabelInstanceTypeStable] = "g4dn.xlarge" })}, false},
		"a quarantined node":              {1, []client.Object{node("a", "1", func(n *corev1.Node) { ensureUnhealthyTaint(n) })}, false},
		"the GPU nodes' own taint": {1, []client.Object{node("a", "1", func(n *corev1.Node) {
			n.Spec.Taints = []corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}}
		})}, true},
		"one free card on each of two":     {2, []client.Object{node("a", "1", nil), node("b", "1", nil)}, false},
		"the second node after a full one": {1, []client.Object{node("a", "1", nil), pod("a", corev1.PodRunning), node("b", "1", nil)}, true},
	} {
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(c.objs...).
			WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).Build()
		dep := &appsv1.Deployment{}
		r := &InferenceDeploymentReconciler{Client: cl}
		r.mutateDeployment(tritonInfD(), dep, "", engineCache{})
		dep.Spec.Template.Spec.Containers[0].Resources.Requests[nvidiaGPUResource] = *resource.NewQuantity(c.need, resource.DecimalSI)
		b, err := r.predictBlock(t.Context(), &dep.Spec.Template)
		if err != nil {
			t.Fatal(err)
		}
		if (b == nil) != c.spare {
			t.Errorf("%s: blocked %+v, want spare %v", name, b, c.spare)
		}
	}
}
