package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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
	for line := range strings.SplitSeq(strings.TrimSpace(dep.Spec.Template.Annotations[tritonConfigAnnotation]), "\n") {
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
		b, err := r.countSpareGPU(t.Context(), &dep.Spec.Template)
		if err != nil {
			t.Fatal(err)
		}
		if (b == nil) != c.spare {
			t.Errorf("%s: blocked %+v, want spare %v", name, b, c.spare)
		}
	}
}

// Each row names the mutation of candidateFailed that turns it red.
func TestWhatEvidenceAFailedCandidateNeeds(t *testing.T) {
	const deadline = 10 * time.Minute
	now := time.Now()
	engine := func(placed time.Duration, ready corev1.ConditionStatus) corev1.Pod {
		return corev1.Pod{Spec: corev1.PodSpec{NodeName: "a"}, Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-placed))},
			{Type: corev1.PodReady, Status: ready}}}}
	}
	inTime, tooLong := engine(9*time.Minute, corev1.ConditionFalse), engine(deadline, corev1.ConditionFalse)
	ready, unplaced := engine(time.Hour, corev1.ConditionTrue), corev1.Pod{CreationTimestamp: metav1.NewTime(now.Add(-deadline))}
	unplaced.UID = "unplaced"
	bound := corev1.Pod{CreationTimestamp: metav1.NewTime(now.Add(-time.Hour)), Spec: corev1.PodSpec{NodeName: "a"}}
	justMade := corev1.Pod{CreationTimestamp: metav1.NewTime(now)}
	refusal := &capacityBlock{proven: true}
	pods := func(p ...corev1.Pod) []corev1.Pod { return p }
	for name, c := range map[string]struct {
		fresh  []corev1.Pod
		block  *capacityBlock
		create bool
		target int32
		// admitted is how long ago Kueue let the engine without a place through; zero when it never held it.
		admitted time.Duration
		failed   bool
	}{
		// return false with no engine
		"no engine and no refusal": {nil, nil, false, 1, 0, true},
		// drop the block's case
		"missing, create refused for quota": {nil, refusal, false, 1, 0, false},
		// drop the createRefused case, with the block set beside it
		"missing, create refused otherwise": {nil, nil, true, 1, 0, true},
		// drop the ready case
		"Ready, the Deployment behind": {pods(ready), nil, false, 1, 0, false},
		// set the verdict aside for any Ready engine
		"Ready, another missing and nobody saying why": {pods(ready), nil, false, 2, 0, true},
		// let a Ready engine within the deadline explain nothing
		"just Ready, the next not made yet": {pods(engine(time.Minute, corev1.ConditionTrue)), nil, false, 2, 0, false},
		// let the block's case ask for no Ready engine
		"Ready, another refused for quota": {pods(ready), refusal, false, 2, 0, false},
		// drop the createRefused case
		"just Ready, another refused otherwise": {pods(engine(time.Minute, corev1.ConditionTrue)), nil, true, 2, 0, true},
		// ask for the createRefused case after the block's
		"one without room, another refused otherwise": {pods(unplaced), refusal, true, 2, 0, true},
		// call every engine that is not Ready overdue
		"starting in time": {pods(inTime), nil, false, 1, 0, false},
		// drop the overdue case
		"starting too long": {pods(tooLong), nil, false, 1, 0, true},
		// take the creation time where the condition has none yet
		"on a node, the condition still to come": {pods(bound), nil, false, 1, 0, false},
		// look at the engines without a place before the refusal
		"refused": {pods(unplaced), refusal, false, 1, 0, false},
		// let an engine within its deadline excuse one without a place too long
		"without a place too long, another in time": {pods(unplaced, inTime), nil, false, 2, 0, true},
		// leave letThrough out
		"let through by Kueue late": {pods(unplaced), nil, false, 1, time.Second, false},
		// let an engine through without end
		"let through by Kueue too long ago": {pods(unplaced), nil, false, 1, deadline, true},
		// judge an engine without a place whatever its age
		"just made": {pods(justMade), nil, false, 1, 0, false},
		// let a refusal excuse one that is overdue
		"refused and starting too long": {pods(tooLong, unplaced), refusal, false, 2, 0, true},
		// let a refusal condemn one that is in time
		"refused and starting in time": {pods(inTime, unplaced), refusal, false, 2, 0, false},
		// let one in time excuse one that is overdue
		"starting in time and too long": {pods(inTime, tooLong), nil, false, 2, 0, true},
		// let a Ready engine excuse one that is overdue
		"just Ready and starting too long": {pods(engine(time.Minute, corev1.ConditionTrue), tooLong), nil, false, 2, 0, true},
		// let a Ready engine past the deadline hide one in time
		"Ready and starting in time": {pods(inTime, ready), nil, false, 2, 0, false},
	} {
		ro := &engineRollout{at: now, fresh: c.fresh, block: c.block, createRefused: c.create}
		if c.admitted > 0 {
			ro.letThrough = map[types.UID]time.Time{unplaced.UID: now.Add(-c.admitted)}
		}
		if got := ro.candidateFailed(c.target, deadline); got != c.failed {
			t.Errorf("%s: failed = %v, want %v", name, got, c.failed)
		}
	}
}
