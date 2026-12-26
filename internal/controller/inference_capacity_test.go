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

// The rows with evidence are one for each kind, and the others are what must never be read as evidence.
// Mutations that turn a row with evidence red: drop its kind from failureEvidence, or its reason from cannotStart.
// Mutations that turn a row without evidence red: count a Ready engine, a missing one, one without a place, or one without the time of its place.
func TestOnlyWhatIsSeenMakesARolloutAFailedOne(t *testing.T) {
	const deadline = 10 * time.Minute
	now := time.Now()
	engine := func(placed time.Duration, ready corev1.ConditionStatus) corev1.Pod {
		return corev1.Pod{CreationTimestamp: metav1.NewTime(now.Add(-2 * time.Hour)), Spec: corev1.PodSpec{NodeName: "a"},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(-placed))},
				{Type: corev1.PodReady, Status: ready}}}}
	}
	inTime, tooLong, ready := engine(9*time.Minute, corev1.ConditionFalse), engine(deadline, corev1.ConditionFalse), engine(time.Hour, corev1.ConditionTrue)
	unplaced := corev1.Pod{CreationTimestamp: inTime.CreationTimestamp}
	untimed := *unplaced.DeepCopy()
	untimed.Spec.NodeName = "a"
	refused := *unplaced.DeepCopy()
	refused.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable,
		LastTransitionTime: inTime.CreationTimestamp}}
	waiting := func(reason string, init bool) corev1.Pod {
		p := *inTime.DeepCopy()
		st := []corev1.ContainerStatus{{Name: "server", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "words"}}}}
		if init {
			p.Status.InitContainerStatuses = st
		} else {
			p.Status.ContainerStatuses = st
		}
		return p
	}
	blinked := *tooLong.DeepCopy()
	blinked.Status.Conditions[1].LastTransitionTime = metav1.NewTime(now.Add(-time.Second))
	pods := func(p ...corev1.Pod) []corev1.Pod { return p }
	for name, c := range map[string]struct {
		fresh   []corev1.Pod
		refusal string
		want    string
	}{
		"placed too long":                 {pods(tooLong), "", "has had its place for 10m0s and has not been Ready in that time"},
		"placed too long, another Ready":  {pods(ready, tooLong), "", "has had its place"},
		"placed too long, another waits":  {pods(refused, tooLong), "", "has had its place"},
		"no image":                        {pods(waiting("ErrImagePull", false)), "", "cannot start: server: ErrImagePull: words"},
		"no image, backing off":           {pods(waiting("ImagePullBackOff", false)), "", "ImagePullBackOff"},
		"no such image name":              {pods(waiting("InvalidImageName", false)), "", "InvalidImageName"},
		"no image and none to be pulled":  {pods(waiting("ErrImageNeverPull", false)), "", "ErrImageNeverPull"},
		"no configuration":                {pods(waiting("CreateContainerConfigError", false)), "", "CreateContainerConfigError"},
		"not created":                     {pods(waiting("CreateContainerError", false)), "", "CreateContainerError"},
		"not run":                         {pods(waiting("RunContainerError", false)), "", "RunContainerError"},
		"a crash loop":                    {pods(waiting("CrashLoopBackOff", false)), "", "CrashLoopBackOff"},
		"a crash loop of the download":    {pods(waiting("CrashLoopBackOff", true)), "", "CrashLoopBackOff"},
		"admission refuses":               {nil, "denied", "cannot be made: denied"},
		"admission refuses, one is Ready": {pods(ready), "denied", "cannot be made: denied"},

		"no engine":                         {nil, "", ""},
		"Ready":                             {pods(ready), "", ""},
		"starting":                          {pods(inTime), "", ""},
		"starting its container":            {pods(waiting("ContainerCreating", false)), "", ""},
		"starting after its download":       {pods(waiting("PodInitializing", false)), "", ""},
		"without a place":                   {pods(unplaced), "", ""},
		"refused a place":                   {pods(refused), "", ""},
		"on a node, the time still to come": {pods(untimed), "", ""},
		"Ready until a moment ago":          {pods(blinked), "", ""},
		"Ready, starting and refused":       {pods(ready, inTime, refused), "", ""},
	} {
		ro := &engineRollout{at: now, fresh: c.fresh, createRefusal: c.refusal}
		if got := ro.failureEvidence(deadline); !strings.Contains(got, c.want) || (got == "") != (c.want == "") {
			t.Errorf("%s: evidence %q, want %q", name, got, c.want)
		}
	}
}
