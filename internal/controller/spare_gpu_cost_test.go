package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gpumeter"
)

// podListCounter counts the reads of Pods by node that go past the cache, and the Pods they return.
// Those are the reads the spare GPU count makes; the reads of one deployment's own Pods name a namespace and are left out.
type podListCounter struct {
	client.Reader
	mu sync.Mutex
	// lists is how many reads were made, and pods how many Pods they returned.
	lists, pods int
	// order is the node of each read, in the order they were made.
	order []string
	// hold, when set, is called inside each counted read, so a test can keep one open.
	hold func()
	// failNext makes the next counted read fail, once.
	failNext error
}

func (c *podListCounter) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	pods, isPods := list.(*corev1.PodList)
	var o client.ListOptions
	o.ApplyOptions(opts)
	byNode := isPods && o.Namespace == "" && o.FieldSelector != nil
	if !byNode {
		return c.Reader.List(ctx, list, opts...)
	}
	if c.hold != nil {
		c.hold()
	}
	c.mu.Lock()
	fail := c.failNext
	c.failNext = nil
	c.lists++
	node, _ := o.FieldSelector.RequiresExactMatch("spec.nodeName")
	c.order = append(c.order, node)
	c.mu.Unlock()
	if fail != nil {
		return fail
	}
	err := c.Reader.List(ctx, list, opts...)
	c.mu.Lock()
	c.pods += len(pods.Items)
	c.mu.Unlock()
	return err
}

// take returns the counts since the last call and starts again from zero.
func (c *podListCounter) take() (lists, pods int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lists, pods = c.lists, c.pods
	c.lists, c.pods, c.order = 0, 0, nil
	return lists, pods
}

// gpuFleet is nodes of one GPU each that take the engine, and the Pods on them.
// The first held nodes have their GPU requested by a running Pod, and every node carries two Pods that ask for none,
// as a node's own agents do.
func gpuFleet(nodes, held int) []client.Object {
	var objs []client.Object
	for i := range nodes {
		name := fmt.Sprintf("gpu-%02d", i)
		n := &corev1.Node{Name: name, Labels: map[string]string{corev1.LabelInstanceTypeStable: "g5.xlarge", exclusiveGPULabel: "true"}}
		n.Status.Allocatable = corev1.ResourceList{nvidiaGPUResource: resource.MustParse("1")}
		objs = append(objs, n)
		for _, agent := range []string{"cni", "exporter"} {
			objs = append(objs, &corev1.Pod{Name: agent + "-" + name, Namespace: "kube-system",
				Spec:   corev1.PodSpec{NodeName: name, Containers: []corev1.Container{{Name: "c"}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning}})
		}
		if i < held {
			objs = append(objs, &corev1.Pod{Name: "holder-" + name, Namespace: "other", Status: corev1.PodStatus{Phase: corev1.PodRunning},
				Spec: corev1.PodSpec{NodeName: name, Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{nvidiaGPUResource: resource.MustParse("1")}}}}}})
		}
	}
	return objs
}

// waitingRollouts is a reconciler over fleet with n engine deployments that have no engine yet, and the keys of those.
// One reconciler serves them all, as the manager's one does.
func waitingRollouts(t *testing.T, n int, fleet []client.Object) (*InferenceDeploymentReconciler, *podListCounter, []types.NamespacedName) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, platformv1.AddToScheme, kueuev1beta1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	var keys []types.NamespacedName
	for i := range n {
		infd := engineInfD("")
		infd.Name = fmt.Sprintf("chat-%02d", i)
		fleet = append(fleet, infd)
		keys = append(keys, client.ObjectKeyFromObject(infd))
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fleet...).
		WithStatusSubresource(&platformv1.InferenceDeployment{}).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).Build()
	counter := &podListCounter{Reader: cl}
	return &InferenceDeploymentReconciler{Client: cl, Scheme: scheme, APIReader: counter}, counter, keys
}

// poll reconciles each deployment once, which is what one capacityPoll brings, and returns each one's CapacityBlocked message.
func poll(t *testing.T, r *InferenceDeploymentReconciler, keys []types.NamespacedName) []string {
	t.Helper()
	var said []string
	for _, key := range keys {
		res, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key})
		if err != nil {
			t.Fatalf("reconcile %s: %v", key, err)
		}
		if res.RequeueAfter <= 0 || res.RequeueAfter > capacityPoll {
			t.Fatalf("%s is looked at again after %v, want within %v", key, res.RequeueAfter, capacityPoll)
		}
		var infd platformv1.InferenceDeployment
		if err := r.Get(t.Context(), key, &infd); err != nil {
			t.Fatal(err)
		}
		c := meta.FindStatusCondition(infd.Status.Conditions, platformv1.ConditionCapacityBlocked)
		if c == nil {
			said = append(said, "")
			continue
		}
		said = append(said, string(c.Status)+" "+c.Message)
	}
	return said
}

// TestSpareGPUCountCost reports what waiting rollouts read from the API server to count spare GPUs, and holds
// the count to one read of each node per capacityPoll however many rollouts wait.
//
// The numbers are reads of Pods by node and the Pods those reads return, through Reconcile, on a fake API.
// They are counts and not times, so they are the same on any machine.
// The order of the nodes is the fake's, by name; a real cache lists them in no fixed order.
//
// Mutations that turn a row red: make gpuUses.on read whatever it remembers, or end the count on a known node that has no room.
func TestSpareGPUCountCost(t *testing.T) {
	for _, c := range []struct {
		name                  string
		rollouts, nodes, held int
		// first is the reads of the first look, and blocked how many rollouts report a block.
		first, blocked int
	}{
		{"10 rollouts, 20 nodes, every GPU held", 10, 20, 20, 20, 10},
		// Every node before the free one is read once, by the first rollout, and the nine after it read nothing.
		{"10 rollouts, 20 nodes, the last by name free", 10, 20, 19, 20, 0},
		{"10 rollouts, 20 nodes, every GPU free", 10, 20, 0, 1, 0},
		{"10 rollouts, 2 nodes, every GPU held", 10, 2, 2, 2, 10},
		{"1 rollout, 20 nodes, every GPU held", 1, 20, 20, 20, 1},
	} {
		r, counter, keys := waitingRollouts(t, c.rollouts, gpuFleet(c.nodes, c.held))
		at, ahead := time.Now(), time.Duration(0)
		r.Now = func() time.Time { return at.Add(ahead) }
		// The first look renders each Deployment, and the second is a poll of a rollout already under way.
		poll(t, r, keys)
		first, firstPods := counter.take()
		said := poll(t, r, keys)
		lists, pods := counter.take()
		blocked := 0
		for _, s := range said {
			if strings.HasPrefix(s, "True ") {
				blocked++
			}
		}
		// One nanosecond short of a poll is still the same poll, and a whole one later every node is read again.
		ahead = capacityPoll - time.Nanosecond
		poll(t, r, keys)
		late, _ := counter.take()
		ahead = capacityPoll
		poll(t, r, keys)
		next, nextPods := counter.take()
		t.Logf("COST | %s | first look: %d lists, %d pods | next poll in the same %v: %d lists, %d pods | %d of %d report a block | the poll after %v: %d lists, %d pods",
			c.name, first, firstPods, capacityPoll, lists, pods, blocked, c.rollouts, capacityPoll, next, nextPods)
		if first != c.first || lists != 0 || late != 0 || next != c.first {
			t.Errorf("%s: %d reads on the first look, %d and %d within the same poll, %d on the next poll; want %d, 0, 0, %d",
				c.name, first, lists, late, next, c.first, c.first)
		}
		if blocked != c.blocked {
			t.Errorf("%s: %d rollouts report a block, want %d", c.name, blocked, c.blocked)
		}
	}
}

// spareByDirectScan is the count as it was before answers were shared: every node's Pods read for every question.
// It is the oracle the shared count is compared with, so it must not call anything the shared count calls to read.
func spareByDirectScan(ctx context.Context, c client.Reader, tmpl *corev1.PodTemplateSpec) (*capacityBlock, error) {
	want := &corev1.Pod{Spec: tmpl.Spec}
	need := gpumeter.EffectiveGPURequest(want, nvidiaGPUResource)
	if need == 0 {
		return nil, nil
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return nil, err
	}
	admitting, total, held := 0, int64(0), int64(0)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		gpus := node.Status.Allocatable[nvidiaGPUResource]
		if gpus.Value() == 0 || !nodeAdmits(ctx, want, node) {
			continue
		}
		var pods corev1.PodList
		if err := c.List(ctx, &pods, client.MatchingFields{"spec.nodeName": node.Name}); err != nil {
			return nil, err
		}
		var used int64
		for j := range pods.Items {
			if p := &pods.Items[j]; p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
				used += gpumeter.EffectiveGPURequest(p, nvidiaGPUResource)
			}
		}
		if gpus.Value()-used >= need {
			return nil, nil
		}
		admitting, total, held = admitting+1, total+gpus.Value(), held+used
	}
	if admitting == 0 {
		return &capacityBlock{reason: capacityReasonNoSpareGPU,
			message: "the new engine may not fit: no node with a GPU takes it, by its labels, taints or cordon"}, nil
	}
	return &capacityBlock{reason: capacityReasonNoSpareGPU, message: fmt.Sprintf(
		"the new engine may not fit: it needs %d on one node, and the %d GPU node(s) that take it have %d of %d requested",
		need, admitting, held, total)}, nil
}

// engineTemplate is the Pod template the controller renders for an engine that asks for need GPUs.
func engineTemplate(need int64) *corev1.PodTemplateSpec {
	dep := &appsv1.Deployment{}
	(&InferenceDeploymentReconciler{}).mutateDeployment(tritonInfD(), dep, "", engineCache{})
	dep.Spec.Template.Spec.Containers[0].Resources.Requests[nvidiaGPUResource] = *resource.NewQuantity(need, resource.DecimalSI)
	return &dep.Spec.Template
}

// podFleetClient is a fake API holding objs, with the index the API server has on a Pod's node.
func podFleetClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).Build()
}

// The shared count must say what the direct one says: a block or none, and the same words.
// The fleets are drawn at random from a fixed seed, so a failure names a case that can be run again.
// Each is asked cold and then again from what the first question left behind.
// Mutations that turn this red: count a finished Pod in gpuRequestedOn, add up nodes that do not take the engine, or
// return on the first known node whether or not it has room.
func TestTheSharedSpareCountSaysWhatADirectScanSays(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261229, 4))
	phases := []corev1.PodPhase{corev1.PodRunning, corev1.PodPending, corev1.PodSucceeded, corev1.PodFailed}
	blocked := 0
	const cases = 300
	for n := range cases {
		var objs []client.Object
		for i := range rng.IntN(7) {
			name := fmt.Sprintf("n%d", i)
			node := &corev1.Node{Name: name, Labels: map[string]string{corev1.LabelInstanceTypeStable: "g5.xlarge", exclusiveGPULabel: "true"}}
			gpus := int64(rng.IntN(4))
			node.Status.Allocatable = corev1.ResourceList{nvidiaGPUResource: *resource.NewQuantity(gpus, resource.DecimalSI)}
			switch rng.IntN(8) {
			case 0:
				node.Spec.Unschedulable = true
			case 1:
				node.Labels[corev1.LabelInstanceTypeStable] = "g4dn.xlarge"
			case 2:
				ensureUnhealthyTaint(node)
			}
			objs = append(objs, node)
			for j := range rng.IntN(5) {
				p := &corev1.Pod{Name: fmt.Sprintf("p%d-%d", i, j), Namespace: "other", Status: corev1.PodStatus{Phase: phases[rng.IntN(len(phases))]},
					Spec: corev1.PodSpec{NodeName: name, Containers: []corev1.Container{{Name: "c"}}}}
				if ask := int64(rng.IntN(3)); ask > 0 {
					p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{nvidiaGPUResource: *resource.NewQuantity(ask, resource.DecimalSI)}
				}
				objs = append(objs, p)
			}
		}
		cl := podFleetClient(t, objs...)
		tmpl := engineTemplate(int64(1 + rng.IntN(2)))
		want, err := spareByDirectScan(t.Context(), cl, tmpl)
		if err != nil {
			t.Fatal(err)
		}
		if want != nil {
			blocked++
		}
		r := &InferenceDeploymentReconciler{Client: cl}
		for _, asked := range []string{"cold", "again"} {
			got, err := r.countSpareGPU(t.Context(), tmpl)
			if err != nil {
				t.Fatal(err)
			}
			if (got == nil) != (want == nil) || (got != nil && *got != *want) {
				t.Fatalf("case %d, asked %s: the shared count says %+v, a direct scan says %+v", n, asked, got, want)
			}
		}
	}
	// A draw that never blocks, or always does, would compare nothing.
	if blocked < cases/5 || blocked > cases*4/5 {
		t.Fatalf("%d of %d random fleets were blocked, so the cases do not cover both answers", blocked, cases)
	}
}

// Two reconciles that need the same node at the same time make one read of it.
// The first read is held open until the second reconcile has had time to reach the same node.
// Mutation that turns this red: store the answer in gpuUses.on only after the read has ended.
func TestReconcilesThatAskTogetherShareOneRead(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(3, 3)...)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	counter := &podListCounter{Reader: cl, hold: func() {
		once.Do(func() {
			close(started)
			<-release
		})
	}}
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: counter}
	tmpl := engineTemplate(1)
	var wg sync.WaitGroup
	ask := func() {
		wg.Go(func() {
			if b, err := r.countSpareGPU(t.Context(), tmpl); err != nil || b == nil {
				t.Errorf("got %+v %v, want a block", b, err)
			}
		})
	}
	ask()
	<-started
	ask()
	// The second reconcile cannot be seen to wait, so it is given time to get there.
	// Were it slower than this it would find the answer already stored, and the count below would still be three.
	time.Sleep(200 * time.Millisecond)
	close(release)
	wg.Wait()
	if lists, _ := counter.take(); lists != 3 {
		t.Errorf("two reconciles at once made %d reads of 3 nodes, want 3", lists)
	}
}

// reversedNodes lists Nodes last name first, as a cache may, and passes everything else through.
type reversedNodes struct{ client.Client }

func (c reversedNodes) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := c.Client.List(ctx, list, opts...)
	if nodes, ok := list.(*corev1.NodeList); ok {
		slices.Reverse(nodes.Items)
	}
	return err
}

// The nodes not yet known are read in the order of their names, whatever order the cache lists them in.
// Reconciles that run together then meet on the same read, and a rollout that follows another reads on from where
// the first one stopped.
// Mutation that turns this red: drop the sort from countSpareGPU.
func TestUnknownNodesAreReadInNameOrder(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(6, 6)...)
	counter := &podListCounter{Reader: cl}
	r := &InferenceDeploymentReconciler{Client: reversedNodes{cl}, APIReader: counter}
	if b, err := r.countSpareGPU(t.Context(), engineTemplate(1)); err != nil || b == nil {
		t.Fatalf("got %+v %v, want a block", b, err)
	}
	if want := []string{"gpu-00", "gpu-01", "gpu-02", "gpu-03", "gpu-04", "gpu-05"}; !slices.Equal(counter.order, want) {
		t.Errorf("the nodes were read in the order %v, want %v", counter.order, want)
	}
}

// A spare GPU seen within this poll answers the next question without a read, though a node before it by name is not known yet.
// That node joined after the first count here; a rollout whose engine fits other nodes than the last one's meets the same.
// Mutation that turns this red: make gpuUses.known answer false.
func TestASpareGPUAlreadySeenEndsTheCountWithoutARead(t *testing.T) {
	fleet := gpuFleet(2, 1)
	late, rest := fleet[:4], fleet[4:]
	cl := podFleetClient(t, rest...)
	counter := &podListCounter{Reader: cl}
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: counter}
	tmpl := engineTemplate(1)
	if b, err := r.countSpareGPU(t.Context(), tmpl); err != nil || b != nil {
		t.Fatalf("got %+v %v, want room on gpu-01", b, err)
	}
	if lists, _ := counter.take(); lists != 1 {
		t.Fatalf("%d reads for one node, want 1", lists)
	}
	// gpu-00, its two agents and its holder arrive: a full node that sorts before the free one.
	for _, o := range late {
		if err := cl.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := r.countSpareGPU(t.Context(), tmpl); err != nil || b != nil {
		t.Fatalf("got %+v %v, want room on gpu-01", b, err)
	}
	if lists, _ := counter.take(); lists != 0 {
		t.Errorf("%d reads though a spare GPU was already known in this poll, want 0: %v", lists, counter.order)
	}
}

// A GPU that is freed is seen at the next poll and not before, which is the price of sharing and its whole extent.
// Mutation that turns this red: remember an answer for longer than capacityPoll.
func TestAFreedGPUIsSeenByTheNextPoll(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(2, 2)...)
	counter := &podListCounter{Reader: cl}
	at, ahead := time.Now(), time.Duration(0)
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: counter, Now: func() time.Time { return at.Add(ahead) }}
	tmpl := engineTemplate(1)
	block := func() bool {
		t.Helper()
		b, err := r.countSpareGPU(t.Context(), tmpl)
		if err != nil {
			t.Fatal(err)
		}
		return b != nil
	}
	if !block() {
		t.Fatal("two held GPUs read as room")
	}
	if err := cl.Delete(t.Context(), &corev1.Pod{Name: "holder-gpu-01", Namespace: "other"}); err != nil {
		t.Fatal(err)
	}
	ahead = capacityPoll - time.Nanosecond
	if !block() {
		t.Error("the freed GPU was seen inside the poll that read it held, so the answer was not shared")
	}
	ahead = capacityPoll
	if block() {
		t.Error("the freed GPU was not seen one capacityPoll after the read that found it held")
	}
	// And the other way: a GPU taken again is seen held one poll later.
	holder := gpuFleet(2, 2)[7].(*corev1.Pod)
	if holder.Name != "holder-gpu-01" {
		t.Fatalf("the fixture's eighth object is %s", holder.Name)
	}
	if err := cl.Create(t.Context(), holder); err != nil {
		t.Fatal(err)
	}
	ahead = 2 * capacityPoll
	if !block() {
		t.Error("the GPU taken again was not seen held one capacityPoll later")
	}
}

// A read that failed is no answer: the reconcile that made it fails, and the next one reads again.
// Mutation that turns this red: keep a failed read in gpuUses.on.
func TestAFailedReadOfANodeIsNotRemembered(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(1, 1)...)
	counter := &podListCounter{Reader: cl, failNext: errors.New("the API server is away")}
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: counter}
	tmpl := engineTemplate(1)
	if b, err := r.countSpareGPU(t.Context(), tmpl); err == nil {
		t.Fatalf("got %+v from a read that failed, want its error", b)
	}
	if b, err := r.countSpareGPU(t.Context(), tmpl); err != nil || b == nil {
		t.Errorf("after the failure: got %+v %v, want a block from a new read", b, err)
	}
	if lists, _ := counter.take(); lists != 2 {
		t.Errorf("%d reads, want the failed one and one more", lists)
	}
}

// Answers of nodes that are gone do not stay: what is remembered is bounded by the nodes read in the last poll.
// Mutation that turns this red: drop the sweep from gpuUses.on.
func TestAnswersOfNodesThatLeftAreForgotten(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(5, 5)...)
	at, ahead := time.Now(), time.Duration(0)
	r := &InferenceDeploymentReconciler{Client: cl, Now: func() time.Time { return at.Add(ahead) }}
	tmpl := engineTemplate(1)
	if _, err := r.countSpareGPU(t.Context(), tmpl); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gpu-01", "gpu-02", "gpu-03", "gpu-04"} {
		if err := cl.Delete(t.Context(), &corev1.Node{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	ahead = capacityPoll
	if _, err := r.countSpareGPU(t.Context(), tmpl); err != nil {
		t.Fatal(err)
	}
	if n := len(r.gpuUse.byNode); n != 1 {
		t.Errorf("%d nodes are remembered after four of five left, want 1", n)
	}
}

// A poll that finds what the last one found writes no status, so sharing the count adds no write of its own.
// Mutation that turns this red: put the time of the read into the CapacityBlocked message.
func TestAPollThatFindsTheSameWritesNoStatus(t *testing.T) {
	r, _, keys := waitingRollouts(t, 3, gpuFleet(2, 2))
	at, ahead := time.Now(), time.Duration(0)
	r.Now = func() time.Time { return at.Add(ahead) }
	version := func() map[types.NamespacedName]string {
		out := map[types.NamespacedName]string{}
		for _, key := range keys {
			var infd platformv1.InferenceDeployment
			if err := r.Get(t.Context(), key, &infd); err != nil {
				t.Fatal(err)
			}
			out[key] = infd.ResourceVersion
		}
		return out
	}
	poll(t, r, keys)
	poll(t, r, keys)
	before := version()
	for _, step := range []time.Duration{capacityPoll / 2, capacityPoll, 2 * capacityPoll} {
		ahead = step
		for _, said := range poll(t, r, keys) {
			if !strings.HasPrefix(said, "True ") {
				t.Fatalf("a rollout stopped reporting its block: %q", said)
			}
		}
	}
	if after := version(); !maps.Equal(before, after) {
		t.Errorf("three polls that found the same fleet wrote the objects again: %v then %v", before, after)
	}
}

// slowReads is a reader whose every read of a node's Pods takes a fixed time on the test's clock.
func slowReads(cl client.Reader, ahead *time.Duration, each time.Duration) *podListCounter {
	return &podListCounter{Reader: cl, hold: func() { *ahead += each }}
}

// A read is stamped with the time it began, not the time the count that made it began.
// A count over many nodes can take seconds, and an answer stamped at its start would be taken for older than it is
// and thrown away by the next rollout though it was just read.
// Mutation that turns this red: stamp every read of one count with the time the count began.
func TestAReadIsStampedWhenItBegins(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(3, 3)...)
	at, ahead := time.Now(), time.Duration(0)
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: slowReads(cl, &ahead, 4*time.Second), Now: func() time.Time { return at.Add(ahead) }}
	if b, err := r.countSpareGPU(t.Context(), engineTemplate(1)); err != nil || b == nil {
		t.Fatalf("got %+v %v, want a block", b, err)
	}
	for i, name := range []string{"gpu-00", "gpu-01", "gpu-02"} {
		if got, want := r.gpuUse.byNode[name].asked.Sub(at), time.Duration(i)*4*time.Second; got != want {
			t.Errorf("the read of %s is stamped %v after the count began, want %v", name, got, want)
		}
	}
}

// Whether an answer is still of this poll is judged when it is used, not when the count that uses it began.
// Here the count begins nine seconds after gpu-01 was read and spends two on gpu-00 first, so gpu-01's answer is
// eleven seconds old by the time it is wanted and must be read again.
// Mutation that turns this red: judge every answer by the time the count began.
func TestAnAnswerIsJudgedWhenItIsUsed(t *testing.T) {
	fleet := gpuFleet(2, 2)
	first, second := fleet[:4], fleet[4:]
	cl := podFleetClient(t, second...)
	at, ahead := time.Now(), time.Duration(0)
	counter := slowReads(cl, &ahead, 2*time.Second)
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: counter, Now: func() time.Time { return at.Add(ahead) }}
	tmpl := engineTemplate(1)
	if b, err := r.countSpareGPU(t.Context(), tmpl); err != nil || b == nil {
		t.Fatalf("got %+v %v, want a block", b, err)
	}
	counter.take()
	for _, o := range first {
		if err := cl.Create(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	ahead = 9 * time.Second
	if b, err := r.countSpareGPU(t.Context(), tmpl); err != nil || b == nil {
		t.Fatalf("got %+v %v, want a block", b, err)
	}
	if want := []string{"gpu-00", "gpu-01"}; !slices.Equal(counter.order, want) {
		t.Errorf("the second count read %v, want %v: gpu-01's answer was eleven seconds old when it was used", counter.order, want)
	}
}

// Answers of an earlier poll are looked for once per poll, not at every node a count has to read.
// A count that reads every node would otherwise go through everything remembered once per node.
// Mutation that turns this red: sweep on every read.
func TestOldAnswersAreSweptOncePerPoll(t *testing.T) {
	cl := podFleetClient(t, gpuFleet(5, 5)...)
	at, ahead := time.Now(), time.Duration(0)
	r := &InferenceDeploymentReconciler{Client: cl, APIReader: slowReads(cl, &ahead, time.Second), Now: func() time.Time { return at.Add(ahead) }}
	tmpl := engineTemplate(1)
	if _, err := r.countSpareGPU(t.Context(), tmpl); err != nil {
		t.Fatal(err)
	}
	if got := r.gpuUse.swept.Sub(at); got != 0 {
		t.Errorf("a count of five nodes last swept %v after it began, want only at its first read", got)
	}
	ahead = 5*time.Second + capacityPoll
	if _, err := r.countSpareGPU(t.Context(), tmpl); err != nil {
		t.Fatal(err)
	}
	if got := r.gpuUse.swept.Sub(at); got != 5*time.Second+capacityPoll {
		t.Errorf("the next poll's count last swept %v after the first began, want %v", got, 5*time.Second+capacityPoll)
	}
}
