package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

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
)

// podListCounter counts the reads of Pods by node that go past the cache, and the Pods they return.
// Those are the reads the spare GPU count makes; the reads of one deployment's own Pods name a namespace and are left out.
type podListCounter struct {
	client.Reader
	mu sync.Mutex
	// lists is how many reads were made, and pods how many Pods they returned.
	lists, pods int
	// hold, when set, is called inside each counted read, so a test can keep one open.
	hold func()
}

func (c *podListCounter) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	pods, isPods := list.(*corev1.PodList)
	var o client.ListOptions
	o.ApplyOptions(opts)
	byNode := isPods && o.Namespace == "" && o.FieldSelector != nil
	if byNode && c.hold != nil {
		c.hold()
	}
	err := c.Reader.List(ctx, list, opts...)
	if byNode {
		c.mu.Lock()
		c.lists++
		c.pods += len(pods.Items)
		c.mu.Unlock()
	}
	return err
}

// take returns the counts since the last call and starts again from zero.
func (c *podListCounter) take() (lists, pods int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	lists, pods = c.lists, c.pods
	c.lists, c.pods = 0, 0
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
	at := time.Now()
	r := &InferenceDeploymentReconciler{Client: cl, Scheme: scheme, APIReader: counter, Now: func() time.Time { return at }}
	return r, counter, keys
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

// TestSpareGPUCountCost reports what one poll of waiting rollouts reads from the API server to count spare GPUs.
//
// The numbers are reads of Pods by node and the Pods those reads return, through Reconcile, on a fake API.
// They are counts and not times, so they are the same on any machine.
// The order of the nodes is the fake's, by name; a real cache lists them in no fixed order.
func TestSpareGPUCountCost(t *testing.T) {
	for _, c := range []struct {
		name                  string
		rollouts, nodes, held int
	}{
		{"10 rollouts, 20 nodes, every GPU held", 10, 20, 20},
		{"10 rollouts, 20 nodes, the last by name free", 10, 20, 19},
		{"10 rollouts, 20 nodes, every GPU free", 10, 20, 0},
		{"10 rollouts, 2 nodes, every GPU held", 10, 2, 2},
		{"1 rollout, 20 nodes, every GPU held", 1, 20, 20},
	} {
		r, counter, keys := waitingRollouts(t, c.rollouts, gpuFleet(c.nodes, c.held))
		// The first look renders each Deployment, and the second is a poll of a rollout already under way.
		poll(t, r, keys)
		first, firstPods := counter.take()
		said := poll(t, r, keys)
		lists, pods := counter.take()
		blocked := 0
		for _, s := range said {
			if s != "" && s[:4] == "True" {
				blocked++
			}
		}
		t.Logf("COST | %s | first look: %d lists, %d pods | next poll in the same %v: %d lists, %d pods | %d of %d report a block",
			c.name, first, firstPods, capacityPoll, lists, pods, blocked, c.rollouts)
	}
}
