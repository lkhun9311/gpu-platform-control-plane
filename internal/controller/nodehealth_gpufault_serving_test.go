/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"flag"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// servingGrace is the surge grace the serving tests run with.
const servingGrace = 10 * time.Minute

// engine builds a Deployment, its ReplicaSet and one Pod on node, the chain a rendered InferenceDeployment has.
// surge selects RollingUpdate with maxSurge 1 and maxUnavailable 0, the engine.rollout Surge rendering; otherwise Recreate.
func engine(name, node string, surge bool, gpus string) []client.Object {
	// Converged: the last rollout finished, which is the state a fault normally finds a serving engine in.
	dep := &appsv1.Deployment{Name: name, Namespace: "t", UID: types.UID("dep-" + name), Generation: 1,
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)),
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1}}
	if surge {
		one, zero := intstr.FromInt32(1), intstr.FromInt32(0)
		dep.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: &one, MaxUnavailable: &zero}}
	}
	rs := &appsv1.ReplicaSet{Name: name + "-rs", Namespace: "t", UID: types.UID("rs-" + name),
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: name, UID: dep.UID, Controller: new(true)}}}
	p := &corev1.Pod{Name: name + "-pod", Namespace: "t", Spec: corev1.PodSpec{NodeName: node,
		Containers: []corev1.Container{{Name: "c"}}},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: new(true)}},
		Status:          corev1.PodStatus{Phase: corev1.PodRunning}}
	if gpus != "" {
		p.Spec.Containers[0].Resources.Limits = corev1.ResourceList{gpuResourceName: resource.MustParse(gpus)}
	}
	return []client.Object{dep, rs, p}
}

func servingRig(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) *gfRig {
	t.Helper()
	node := &corev1.Node{Name: "gpu-1", Status: corev1.NodeStatus{
		Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	nh := &platformv1.NodeHealth{Name: "nh-1", Finalizers: []string{nodeHealthFinalizer},
		Spec: platformv1.NodeHealthSpec{NodeName: "gpu-1"}}
	b := fake.NewClientBuilder().WithScheme(gfScheme(t)).
		WithIndex(&platformv1.NodeHealth{}, NodeNameIndex, indexNodeHealthByNodeName).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		WithStatusSubresource(&platformv1.NodeHealth{}, &kueuev1beta1.Workload{}).
		WithObjects(append([]client.Object{node, nh}, objs...)...)
	if funcs != nil {
		b = b.WithInterceptorFuncs(*funcs)
	}
	c := b.Build()
	g := &gfRig{t: t, c: c, store: NewGPUFaultStore(), now: gfT0}
	g.r = &NodeHealthReconciler{Client: c, Scheme: c.Scheme(), GPUFault: &GPUFaultConfig{
		Store: g.store, StaleAfter: 5 * time.Second, EvictServing: true, ServingSurgeGrace: servingGrace, APIReader: c,
		Now: func() time.Time { return g.now },
	}}
	return g
}

func (g *gfRig) pod(name string) (*corev1.Pod, bool) {
	g.t.Helper()
	var p corev1.Pod
	err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "t", Name: name}, &p)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		g.t.Fatal(err)
	}
	return &p, true
}

func (g *gfRig) deployment(name string) *appsv1.Deployment {
	g.t.Helper()
	var d appsv1.Deployment
	if err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "t", Name: name}, &d); err != nil {
		g.t.Fatal(err)
	}
	return &d
}

func (g *gfRig) reconcileResult() ctrl.Result {
	g.t.Helper()
	res, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"})
	if err != nil {
		g.t.Fatalf("reconcile: %v", err)
	}
	return res
}

func objs(groups ...[]client.Object) []client.Object {
	var all []client.Object
	for _, g := range groups {
		all = append(all, g...)
	}
	return all
}

// A Recreate engine on the faulted node is evicted, so its ReplicaSet recreates it where the taint allows.
// Only that Pod is touched: an engine elsewhere, a CPU Pod on the node and a GPU Pod no Deployment owns all stay.
func TestGPUFaultEvictsARecreateEngineOnTheFaultedNode(t *testing.T) {
	bare := gpuPod("bare", "gpu-1", "", "1")
	g := servingRig(t, nil, objs(
		engine("eng", "gpu-1", false, "1"),
		engine("other", "gpu-2", false, "1"),
		engine("cpu", "gpu-1", false, ""),
		[]client.Object{bare})...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()

	if _, ok := g.pod("eng-pod"); ok {
		t.Fatalf("the engine on the faulted node was not evicted")
	}
	for _, n := range []string{"other-pod", "cpu-pod", "bare"} {
		if _, ok := g.pod(n); !ok {
			t.Fatalf("%s was evicted", n)
		}
	}
	nh, _ := g.state()
	if nh.Annotations[annServingDisplacedAt] == "" {
		t.Fatalf("no serving-displaced-at after an eviction: %v", nh.Annotations)
	}
	if v := g.deployment("eng").Spec.Template.Annotations[annServingFailover]; v != "" {
		t.Fatalf("a Recreate engine was also rolled: %q", v)
	}
}

// A Surge engine is rolled, not evicted: the new engine is created first and the taint keeps it off the faulted card.
// A second pass does not roll it again.
func TestGPUFaultSurgesASurgeEngineInsteadOfEvicting(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", true, "1")...)
	g.scrape(faultAssessment(0, 1))
	g.reconcile()

	if _, ok := g.pod("eng-pod"); !ok {
		t.Fatalf("a Surge engine was evicted before its replacement existed")
	}
	dep := g.deployment("eng")
	v := dep.Spec.Template.Annotations[annServingFailover]
	if !strings.Contains(v, "gpu-1") {
		t.Fatalf("no failover annotation naming the node: %q", v)
	}
	rv := dep.ResourceVersion
	g.now = g.now.Add(time.Second)
	if res := g.reconcileResult(); res.RequeueAfter == 0 {
		t.Fatalf("no poll while the old engine waits on the faulted node")
	}
	if got := g.deployment("eng"); got.ResourceVersion != rv {
		t.Fatalf("the second pass rolled the engine again: %q", got.Spec.Template.Annotations[annServingFailover])
	}
	nh, _ := g.state()
	if nh.Annotations[annServingDisplacedAt] == "" {
		t.Fatalf("no serving-displaced-at after a surge")
	}
}

// A surge that has not taken the engine off the faulted node within the grace falls back to eviction.
// That is the case of a card that is really gone and a spare that never fits the new engine.
func TestGPUFaultFallsBackToEvictionWhenTheSurgeDoesNotLand(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", true, "1")...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	g.now = g.now.Add(servingGrace - time.Second)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("eng-pod"); !ok {
		t.Fatalf("evicted before the grace ran out")
	}
	g.now = g.now.Add(2 * time.Second)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("eng-pod"); ok {
		t.Fatalf("not evicted after the grace ran out")
	}
}

// With the flag off, which is the control arm, the fault taints and the engine stays on the faulted card.
func TestGPUFaultLeavesServingAloneUnlessAskedTo(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", false, "1")...)
	g.r.GPUFault.EvictServing = false
	g.r.GPUFault.EvictWorkloads = true
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("eng-pod"); !ok {
		t.Fatalf("evicted without --gpu-fault-evict-serving")
	}
	nh, node := g.state()
	if nh.Annotations[annServingDisplacedAt] != "" {
		t.Fatalf("serving-displaced-at written with the flag off")
	}
	if len(node.Spec.Taints) == 0 {
		t.Fatalf("the control lost its taint, so it would not show the stimulus was seen")
	}
}

// An eviction a PodDisruptionBudget refuses is not forced: the Pod stays and the NodeHealth looks again.
func TestGPUFaultEvictionRefusedByABudgetIsRetried(t *testing.T) {
	refused := 0
	funcs := &interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
		subObj client.Object, opts ...client.SubResourceCreateOption) error {
		if sub == "eviction" {
			refused++
			return apierrors.NewTooManyRequests("Cannot evict pod as it would violate the pod's disruption budget.", 10)
		}
		return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
	}}
	g := servingRig(t, funcs, engine("eng", "gpu-1", false, "1")...)
	g.scrape(faultAssessment(79, 0))
	res := g.reconcileResult()
	if refused == 0 {
		t.Fatalf("no eviction was attempted")
	}
	if _, ok := g.pod("eng-pod"); !ok {
		t.Fatalf("the Pod was removed despite the refusal")
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("a refused eviction is not retried")
	}
	nh, _ := g.state()
	if nh.Annotations[annServingDisplacedAt] != "" {
		t.Fatalf("serving-displaced-at written for an eviction that did not happen")
	}
}

// A fault cleared and raised again on the same node rolls the engine again, because each latch names its own failover.
func TestGPUFaultASecondLatchRollsAgain(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", true, "1")...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	first := g.deployment("eng").Spec.Template.Annotations[annServingFailover]
	g.now = g.now.Add(time.Minute)
	g.scrape(faultAssessment(0, 0))
	g.reconcile()
	nh, _ := g.state()
	if nh.Annotations[annServingDisplacedAt] != "" {
		t.Fatalf("serving-displaced-at outlived the latch it belongs to")
	}
	g.now = g.now.Add(time.Minute)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	second := g.deployment("eng").Spec.Template.Annotations[annServingFailover]
	if second == "" || second == first {
		t.Fatalf("the second latch did not roll the engine: %q then %q", first, second)
	}
}

// The InferenceDeployment controller must keep the failover annotation, or its next sync would roll the engine back
// onto whatever the scheduler allows, and a rollout in progress would be undone.
func TestEngineRenderKeepsTheFailoverAnnotation(t *testing.T) {
	infd := &platformv1.InferenceDeployment{Name: "eng", Namespace: "t", Spec: platformv1.InferenceDeploymentSpec{
		Image: "i", Replicas: 1, GPUCount: 1,
		Model: platformv1.InferenceModel{Name: "m", StorageURI: "s3://m"}}}
	dep := &appsv1.Deployment{}
	dep.Spec.Template.Annotations = map[string]string{annServingFailover: "x"}
	(&InferenceDeploymentReconciler{}).mutateDeployment(infd, dep, "", engineCache{})
	if dep.Spec.Template.Annotations[annServingFailover] != "x" {
		t.Fatalf("rendering dropped the failover annotation: %v", dep.Spec.Template.Annotations)
	}
}

// Serving eviction without a fault source would never act, so it is refused at start like workload eviction.
func TestEvictServingNeedsAFaultSource(t *testing.T) {
	var f GPUFaultFlags
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	f.Bind(fs)
	if err := fs.Parse([]string{"--gpu-fault-evict-serving"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Setup(nil); err == nil || !strings.Contains(err.Error(), "--gpu-fault-evict-serving") {
		t.Fatalf("Setup accepted serving eviction with no source: %v", err)
	}
}

// A double-bit count that keeps rising changes the fingerprint while the taint stays.
// Rolling again on each change would restart the new engine before it could become Ready, so it must not.
func TestGPUFaultRisingECCDoesNotRollTheSurgeAgain(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", true, "1")...)
	g.scrape(faultAssessment(0, 1))
	g.reconcile()
	first := g.deployment("eng").Spec.Template.Annotations[annServingFailover]
	g.now = g.now.Add(time.Second)
	g.scrape(faultAssessment(0, 2))
	g.reconcile()
	nh, _ := g.state()
	if !strings.Contains(nh.Annotations[annGPUFaultFingerprint], "2") {
		t.Fatalf("the rising count did not change the fingerprint, so this test shows nothing: %q", nh.Annotations[annGPUFaultFingerprint])
	}
	if got := g.deployment("eng").Spec.Template.Annotations[annServingFailover]; got != first {
		t.Fatalf("a rising count rolled the engine again: %q then %q", first, got)
	}
}

// A surging Deployment with more than one replica, or with a rollout in progress, has only its faulted Pod evicted.
// Rolling it would restart healthy replicas, or replace the release the rollout is delivering.
func TestGPUFaultEvictsInsteadOfRollingWhenARollWouldReachFurther(t *testing.T) {
	for _, tc := range []struct {
		name string
		bend func(*appsv1.Deployment)
	}{
		{"two replicas", func(d *appsv1.Deployment) {
			d.Spec.Replicas = new(int32(2))
			d.Status.Replicas, d.Status.UpdatedReplicas = 2, 2
		}},
		{"rollout in progress", func(d *appsv1.Deployment) { d.Generation = 2 }},
		{"old replicas still up", func(d *appsv1.Deployment) { d.Status.Replicas = 2 }},
		// A paused Deployment does not roll when its template changes, so a roll would start no replacement.
		{"paused", func(d *appsv1.Deployment) { d.Spec.Paused = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := engine("eng", "gpu-1", true, "1")
			tc.bend(e[0].(*appsv1.Deployment))
			g := servingRig(t, nil, e...)
			g.scrape(faultAssessment(79, 0))
			g.reconcile()
			if _, ok := g.pod("eng-pod"); ok {
				t.Fatalf("the faulted Pod was not evicted")
			}
			if v := g.deployment("eng").Spec.Template.Annotations[annServingFailover]; v != "" {
				t.Fatalf("the Deployment was rolled: %q", v)
			}
		})
	}
}

// After the roll, the Deployment's generation runs ahead of its status until the rollout ends.
// The wait for the new engine must not read that as a rollout in progress and evict the old engine early.
func TestGPUFaultWaitsOutItsOwnRollout(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", true, "1")...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	dep := g.deployment("eng")
	dep.Generation = 2
	dep.Status.Replicas = 2
	if err := g.c.Update(context.Background(), dep); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("eng-pod"); !ok {
		t.Fatalf("the old engine was evicted while its own surge was under way")
	}
}

// A Pod whose ReplicaSet was replaced under the same name is not followed to the new one's Deployment.
// Acting on it would roll or evict on behalf of an owner the Pod never had.
func TestGPUFaultFollowsOwnersByUID(t *testing.T) {
	e := engine("eng", "gpu-1", false, "1")
	e[2].(*corev1.Pod).OwnerReferences[0].UID = "rs-gone"
	g := servingRig(t, nil, e...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("eng-pod"); !ok {
		t.Fatalf("a Pod was evicted through an owner it does not have")
	}
}

// A roll whose start was never recorded, because the NodeHealth write after it failed or the operator restarted
// between the two, still gets a grace that ends: the first pass that finds the roll records the start.
func TestGPUFaultRecordsTheGraceOfARollItFindsUnrecorded(t *testing.T) {
	g := servingRig(t, nil, engine("eng", "gpu-1", true, "1")...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	nh, _ := g.state()
	if nh.Annotations[annServingDisplacedAt] == "" {
		t.Fatalf("the surge recorded no start")
	}
	base := nh.DeepCopy()
	delete(nh.Annotations, annServingDisplacedAt)
	if err := g.c.Patch(context.Background(), nh, client.MergeFrom(base)); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Second)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if nh, _ = g.state(); nh.Annotations[annServingDisplacedAt] == "" {
		t.Fatalf("the roll found without a recorded start was given none, so its grace would never end")
	}
	g.now = g.now.Add(servingGrace + time.Second)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("eng-pod"); ok {
		t.Fatalf("not evicted after the recovered grace ran out")
	}
}

// An eviction refused with a Conflict, which a disruption budget being updated also returns, is retried on the poll
// rather than taken as done, because nothing else would bring the NodeHealth back while the reading stays the same.
func TestGPUFaultEvictionConflictIsRetried(t *testing.T) {
	conflicts := 0
	funcs := &interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
		subObj client.Object, opts ...client.SubResourceCreateOption) error {
		if sub == "eviction" {
			conflicts++
			return apierrors.NewConflict(schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}, "pdb",
				errors.New("the object has been modified"))
		}
		return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
	}}
	g := servingRig(t, funcs, engine("eng", "gpu-1", false, "1")...)
	g.scrape(faultAssessment(79, 0))
	res := g.reconcileResult()
	if conflicts == 0 {
		t.Fatalf("no eviction was attempted")
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("an eviction refused with a Conflict is not retried")
	}
}

// A roll that succeeded keeps its recorded start even when another Pod on the node then fails, because a start that
// is never written is a grace that never ends, and the failing Pod can fail on every pass.
func TestGPUFaultRecordsTheSurgeStartWhenAnotherPodFails(t *testing.T) {
	funcs := &interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
		subObj client.Object, opts ...client.SubResourceCreateOption) error {
		if sub == "eviction" {
			return apierrors.NewInternalError(errors.New("the eviction endpoint is failing"))
		}
		return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
	}}
	// eng-pod sorts before eng2-pod, so the surge lands before the failing eviction.
	g := servingRig(t, funcs, objs(engine("eng", "gpu-1", true, "1"), engine("eng2", "gpu-1", false, "1"))...)
	g.scrape(faultAssessment(79, 0))
	if _, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"}); err == nil {
		t.Fatalf("the failing eviction was not reported")
	}
	if v := g.deployment("eng").Spec.Template.Annotations[annServingFailover]; v == "" {
		t.Fatalf("the surgeable engine was not rolled first, so this test shows nothing")
	}
	if nh, _ := g.state(); nh.Annotations[annServingDisplacedAt] == "" {
		t.Fatalf("the roll's start was lost with the other Pod's error")
	}
}

// Two engines on one node can be rolled at different times, here because the second one's Pod reaches the node later.
// The later surge gets a whole grace of its own; counted from the first action on the node, it would be evicted before
// its replacement could be Ready.
func TestGPUFaultGivesEachSurgeItsOwnGrace(t *testing.T) {
	g := servingRig(t, nil, objs(engine("eng", "gpu-1", true, "1"), engine("late", "gpu-2", true, "1"))...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	late, _ := g.pod("late-pod")
	if err := g.c.Delete(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	late.ResourceVersion, late.Spec.NodeName = "", "gpu-1"
	if err := g.c.Create(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	pass := func(d time.Duration) {
		g.now = g.now.Add(d)
		g.scrape(faultAssessment(79, 0))
		g.reconcile()
	}
	pass(servingGrace - time.Second)
	if v := g.deployment("late").Spec.Template.Annotations[annServingFailover]; v == "" {
		t.Fatalf("the later engine was not rolled")
	}
	pass(2 * time.Second)
	if _, ok := g.pod("eng-pod"); ok {
		t.Fatalf("the first engine was kept past its own grace")
	}
	if _, ok := g.pod("late-pod"); !ok {
		t.Fatalf("the later engine was evicted two seconds into its own grace")
	}
	pass(servingGrace)
	if _, ok := g.pod("late-pod"); ok {
		t.Fatalf("the later engine was kept past its own grace")
	}
}

// An engine that comes to the node after the first grace ran out is still rolled first, not evicted at once.
func TestGPUFaultRollsAnEngineItFindsAfterTheFirstGrace(t *testing.T) {
	g := servingRig(t, nil, objs(engine("eng", "gpu-1", true, "1"), engine("late", "gpu-2", true, "1"))...)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	late, _ := g.pod("late-pod")
	if err := g.c.Delete(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	late.ResourceVersion, late.Spec.NodeName = "", "gpu-1"
	if err := g.c.Create(context.Background(), late); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(servingGrace + time.Second)
	g.scrape(faultAssessment(79, 0))
	g.reconcile()
	if _, ok := g.pod("late-pod"); !ok {
		t.Fatalf("an engine nothing had rolled yet was evicted on another engine's grace")
	}
}

// The pass goes on after a Pod that cannot be moved, whichever call fails for it, and the error names every such Pod.
// The Pod that failed is moved by a later pass once its call answers.
//
// Mutation that turns it red: leave the loop at the first error.
func TestGPUFaultMovesTheOtherPodsWhenOneFails(t *testing.T) {
	broken := func(name string) bool { return strings.HasPrefix(name, "a-") || strings.HasPrefix(name, "b-") }
	failing := true
	down := func(name string) error {
		if failing && broken(name) {
			return apierrors.NewInternalError(errors.New(name + " cannot be changed"))
		}
		return nil
	}
	cases := map[string]struct {
		surge bool
		funcs interceptor.Funcs
	}{
		"eviction": {false, interceptor.Funcs{SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			subObj client.Object, opts ...client.SubResourceCreateOption) error {
			if err := down(obj.GetName()); err != nil {
				return err
			}
			return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
		}}},
		"owner read": {false, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.ReplicaSet); ok {
				if err := down(key.Name); err != nil {
					return err
				}
			}
			return c.Get(ctx, key, obj, opts...)
		}}},
		"deployment patch": {true, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			if _, ok := obj.(*appsv1.Deployment); ok {
				if err := down(obj.GetName() + "-"); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		}}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			failing = true
			g := servingRig(t, &tc.funcs, objs(engine("a", "gpu-1", tc.surge, "1"), engine("b", "gpu-1", tc.surge, "1"), engine("z", "gpu-1", tc.surge, "1"))...)
			moved := func(eng string) bool {
				if tc.surge {
					return g.deployment(eng).Spec.Template.Annotations[annServingFailover] != ""
				}
				_, there := g.pod(eng + "-pod")
				return !there
			}
			g.scrape(faultAssessment(79, 0))
			_, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"})
			if err == nil || !strings.Contains(err.Error(), "a-") || !strings.Contains(err.Error(), "b-") {
				t.Errorf("the error does not name both Pods that failed: %v", err)
			}
			if moved("a") || moved("b") || !moved("z") {
				t.Fatalf("moved a=%v b=%v z=%v, want only z", moved("a"), moved("b"), moved("z"))
			}
			failing = false
			g.reconcileResult()
			if !moved("a") || !moved("b") {
				t.Errorf("moved a=%v b=%v once the calls answer, want both", moved("a"), moved("b"))
			}
		})
	}
}

// A Workload that cannot be stopped keeps neither the next training job nor an engine on the faulted card.
//
// Mutations that turn it red: return from displaceGPUWork at the first error; return its error before displaceServing.
func TestGPUFaultMovesTheRestWhenOneWorkloadFails(t *testing.T) {
	failing := true
	funcs := &interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
		opts ...client.PatchOption) error {
		if _, ok := obj.(*kueuev1beta1.Workload); ok && failing && obj.GetName() == "wl-a" {
			return apierrors.NewInternalError(errors.New("the workload cannot be changed"))
		}
		return c.Patch(ctx, obj, patch, opts...)
	}}
	g := servingRig(t, funcs, append(engine("eng", "gpu-1", false, "1"),
		gpuPod("a", "gpu-1", "uid-a", "1"), gpuPod("b", "gpu-1", "uid-b", "1"),
		workload("wl-a", "uid-a"), workload("wl-b", "uid-b"))...)
	g.r.GPUFault.EvictWorkloads = true
	stopped := func(name string) bool {
		var wl kueuev1beta1.Workload
		if err := g.c.Get(context.Background(), types.NamespacedName{Namespace: "t", Name: name}, &wl); err != nil {
			t.Fatal(err)
		}
		return wl.Spec.Active != nil && !*wl.Spec.Active
	}
	g.scrape(faultAssessment(79, 0))
	if _, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"}); err == nil || !strings.Contains(err.Error(), "wl-a") {
		t.Errorf("the Workload that failed is not reported: %v", err)
	}
	if stopped("wl-a") || !stopped("wl-b") {
		t.Errorf("stopped wl-a=%v wl-b=%v, want only wl-b", stopped("wl-a"), stopped("wl-b"))
	}
	if _, there := g.pod("eng-pod"); there {
		t.Errorf("the engine stayed on the faulted card because a training job could not be stopped")
	}
	failing = false
	if _, err := g.r.Reconcile(context.Background(), ctrl.Request{Name: "nh-1"}); err != nil {
		t.Fatal(err)
	}
	if !stopped("wl-a") {
		t.Errorf("wl-a was not stopped once it could be changed")
	}
}
