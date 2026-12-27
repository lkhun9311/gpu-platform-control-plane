package controller

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Envtest runs no node controller, no Deployment controller and no kubelet, so these specs write what the three would.
var _ = Describe("an engine on a node that stopped answering", func() {
	ctx := context.Background()
	const (
		ns          = "silent-node"
		condType    = "EngineOnSilentNode"
		unreachable = "node.kubernetes.io/unreachable"
	)
	key := client.ObjectKey{Namespace: ns, Name: "chat"}

	object := func(edit func(spec map[string]any)) *unstructured.Unstructured {
		spec := map[string]any{
			"model": map[string]any{"name": "qwen", "storageUri": "hf://Qwen/Qwen2.5-3B-Instruct"},
			"image": platformv1.VLLMV0271Image, "gpuCount": int64(1), "replicas": int64(1),
			"engine": map[string]any{"silentNodeSeconds": int64(60),
				"vllm": map[string]any{"profile": platformv1.VLLMProfileV0271A10G, "modelRevision": measuredRevision}},
		}
		if edit != nil {
			edit(spec)
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": platformv1.GroupVersion.String(), "kind": "InferenceDeployment",
			"metadata": map[string]any{"name": key.Name, "namespace": ns}, "spec": spec}}
	}
	look := func() reconcile.Result {
		GinkgoHelper()
		res, err := (&InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}).Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	silent := func() *metav1.Condition {
		GinkgoHelper()
		return meta.FindStatusCondition(mustGet(ctx, key).Status.Conditions, condType)
	}
	observed := func(ready int32) {
		GinkgoHelper()
		var dep appsv1.Deployment
		Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
		want := *dep.Spec.Replicas
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: want, UpdatedReplicas: want, ReadyReplicas: ready, AvailableReplicas: ready}
		Expect(k8sClient.Status().Update(ctx, &dep)).To(Succeed())
	}
	// nodeIs writes the Ready condition and, with a taint key, the taint the node controller adds for eviction.
	nodeIs := func(name string, ready corev1.ConditionStatus, taint string, at time.Time) {
		GinkgoHelper()
		var node corev1.Node
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name}, &node)).To(Succeed())
		node.Spec.Taints = nil
		if taint != "" {
			node.Spec.Taints = []corev1.Taint{{Key: taint, Effect: corev1.TaintEffectNoExecute, TimeAdded: new(metav1.NewTime(at))}}
		}
		Expect(k8sClient.Update(ctx, &node)).To(Succeed())
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready, LastTransitionTime: metav1.NewTime(at)}}
		Expect(k8sClient.Status().Update(ctx, &node)).To(Succeed())
	}
	var engines []*corev1.Pod
	// running renders o and puts one Ready engine on each of its nodes, silent-0 upwards.
	running := func(o *unstructured.Unstructured) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		look()
		var dep appsv1.Deployment
		Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
		labels := dep.Spec.Template.DeepCopy().Labels
		labels[appsv1.DefaultDeploymentUniqueLabelKey] = "one"
		tmpl := *dep.Spec.Template.DeepCopy()
		tmpl.Labels = labels
		rs := &appsv1.ReplicaSet{Name: "chat-one", Namespace: ns, Labels: labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			Spec:            appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: tmpl}}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		engines = nil
		for i := range *dep.Spec.Replicas {
			p := &corev1.Pod{Name: fmt.Sprintf("chat-one-%d", i), Namespace: ns, Labels: labels,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
				Spec:            *tmpl.Spec.DeepCopy()}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			Expect(k8sClient.SubResource("binding").Create(ctx, p, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: fmt.Sprintf("silent-%d", i)}})).To(Succeed())
			engines = append(engines, p)
		}
		observed(*dep.Spec.Replicas)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
		Expect(silent()).To(BeNil(), "an engine that was never on a silent node has no condition")
	}
	// evict is what the taint eviction controller does; the Pod stays, terminating, because its kubelet is gone.
	evict := func(p *corev1.Pod, at time.Time) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), p)).To(Succeed())
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue,
			Reason: "DeletionByTaintManager", LastTransitionTime: metav1.NewTime(at)})
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		Expect(k8sClient.Delete(ctx, p)).To(Succeed())
	}

	BeforeEach(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
		for i := range 3 {
			node := &corev1.Node{Name: fmt.Sprintf("silent-%d", i)}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			nodeIs(node.Name, corev1.ConditionTrue, "", time.Now())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, node)).To(Succeed()) })
		}
		DeferCleanup(func() {
			for _, o := range []client.Object{&corev1.Pod{}, &appsv1.ReplicaSet{}, &appsv1.Deployment{}, &corev1.Service{}, &platformv1.InferenceDeployment{}} {
				Expect(k8sClient.DeleteAllOf(ctx, o, client.InNamespace(ns), client.GracePeriodSeconds(0))).To(Succeed())
			}
		})
	})

	// The times are whole seconds, because that is what the API server keeps.
	at := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)

	// Mutation that turns this red: leave the unreachable toleration out of the rendering.
	It("says until when the engine stays, and drops that when the node answers again", func() {
		running(object(nil))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		observed(0)
		res := look()
		Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", capacityPoll)))
		c := silent()
		Expect(c).NotTo(BeNil())
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("WaitingForNode"))
		Expect(c.Message).To(And(ContainSubstring("chat-one-0"), ContainSubstring("silent-0"), ContainSubstring("has not answered"),
			ContainSubstring("60 s"), ContainSubstring("2026-12-28T01:01:00Z")))

		nodeIs("silent-0", corev1.ConditionTrue, "", at)
		observed(1)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
		Expect(silent().Status).To(Equal(metav1.ConditionFalse))
		Expect(silent().Reason).To(Equal("NothingWaiting"))
	})

	// Without the field the wait is the API server's 300 s, which only the Pod shows.
	It("reports Kubernetes' own wait when the spec names none, and a kubelet that answers not Ready as that", func() {
		running(object(func(s map[string]any) { delete(s["engine"].(map[string]any), "silentNodeSeconds") }))
		nodeIs("silent-0", corev1.ConditionFalse, "node.kubernetes.io/not-ready", at)
		observed(0)
		look()
		Expect(silent().Message).To(And(ContainSubstring("300 s"), ContainSubstring("2026-12-28T01:05:00Z"), ContainSubstring("reports that it is not Ready")))
		Expect(silent().Message).NotTo(ContainSubstring("has not answered"))
	})

	// Mutations that turn this red: call a node without the eviction taint a running wait, or leave the count out.
	It("says that Kubernetes holds the eviction back when a silent node has no eviction taint", func() {
		running(object(func(s map[string]any) { s["replicas"] = int64(2) }))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		nodeIs("silent-1", corev1.ConditionUnknown, "", at)
		observed(0)
		look()
		c := silent()
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal("EvictionNotStarted"))
		Expect(c.Message).To(And(ContainSubstring("chat-one-0"), ContainSubstring("chat-one-1"), ContainSubstring("has not marked node silent-1 for eviction"),
			MatchRegexp(`2 of \d+ nodes are not Ready`)))
	})

	// Mutations that turn this red: take any terminating Pod for a moved engine, or forget the move once the replacement is Ready.
	It("says why an engine was moved and what it waited for, and keeps saying it", func() {
		running(object(nil))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		observed(0)
		look()
		evict(engines[0], at.Add(61*time.Second))
		look()
		c := silent()
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("EngineMoved"))
		Expect(c.Message).To(And(ContainSubstring("chat-one-0"), ContainSubstring("silent-0"), ContainSubstring("2026-12-28T01:00:00Z"),
			ContainSubstring("60 s"), ContainSubstring("2026-12-28T01:01:01Z")))
		observed(1)
		look()
		Expect(silent().Reason).To(Equal("EngineMoved"))
	})

	// The replacement can be Ready before the operator looks again, and the old Pod is then all that shows the move.
	// Mutation that turns this red: do not look into a deployment that is Ready while its condition is still True.
	It("still says that an engine was moved when its replacement is already Ready", func() {
		running(object(nil))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		observed(0)
		look()
		evict(engines[0], at.Add(61*time.Second))
		observed(1)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
		Expect(silent().Reason).To(Equal("EngineMoved"))
	})

	// Mutation that turns this red: ask only whether some engine of the deployment was waiting.
	It("claims no move for an engine evicted from a healthy node while another one waits", func() {
		running(object(func(s map[string]any) { s["replicas"] = int64(2) }))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		observed(1)
		look()
		evict(engines[1], at.Add(30*time.Second))
		look()
		Expect(silent().Reason).To(Equal("WaitingForNode"))
		Expect(silent().Message).To(ContainSubstring("engine chat-one-0 waits"))
		Expect(silent().Message).NotTo(ContainSubstring("chat-one-1"))
	})

	// Mutation that turns this red: do not look at the node's other taints.
	It("claims no move while the silent node carries another taint that evicts the engine", func() {
		running(object(nil))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		var node corev1.Node
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "silent-0"}, &node)).To(Succeed())
		node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: "example.com/drained", Effect: corev1.TaintEffectNoExecute})
		Expect(k8sClient.Update(ctx, &node)).To(Succeed())
		observed(0)
		look()
		evict(engines[0], at.Add(5*time.Second))
		look()
		Expect(silent().Reason).To(Equal("NothingWaiting"))
	})

	It("claims no move for an engine that somebody else deleted", func() {
		running(object(nil))
		nodeIs("silent-0", corev1.ConditionUnknown, unreachable, at)
		observed(0)
		look()
		Expect(k8sClient.Delete(ctx, engines[0])).To(Succeed())
		look()
		Expect(silent().Status).To(Equal(metav1.ConditionFalse))
		Expect(silent().Reason).To(Equal("NothingWaiting"))
	})

	// Mutation that turns an entry red: delete its marker in api/v1 and regenerate the CRD.
	DescribeTable("the field's bounds and what it is refused with", func(message string, edit func(spec map[string]any)) {
		err := k8sClient.Create(ctx, object(edit))
		if message == "" {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("the minimum", "", func(s map[string]any) { s["engine"].(map[string]any)["silentNodeSeconds"] = int64(30) }),
		Entry("the maximum", "", func(s map[string]any) { s["engine"].(map[string]any)["silentNodeSeconds"] = int64(3600) }),
		Entry("below the floor", "should be greater than or equal to 30", func(s map[string]any) { s["engine"].(map[string]any)["silentNodeSeconds"] = int64(29) }),
		Entry("zero", "should be greater than or equal to 30", func(s map[string]any) { s["engine"].(map[string]any)["silentNodeSeconds"] = int64(0) }),
		Entry("above the maximum", "should be less than or equal to 3600", func(s map[string]any) { s["engine"].(map[string]any)["silentNodeSeconds"] = int64(3601) }),
		Entry("KServe", "engine.silentNodeSeconds refuses backend KServe", func(s map[string]any) { s["backend"] = "KServe" }),
		Entry("not HoldCap", "", func(s map[string]any) {
			s["admission"] = map[string]any{"mode": "HoldCap", "maxHold": "5s"}
		}),
		Entry("not delegated selection", "", func(s map[string]any) { s["endpointSelection"] = "Delegated" }),
	)
})
