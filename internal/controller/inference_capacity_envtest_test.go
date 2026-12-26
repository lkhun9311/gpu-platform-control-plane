package controller

import (
	"context"
	"fmt"
	"maps"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueuev1beta1 "sigs.k8s.io/kueue/apis/kueue/v1beta1"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// Envtest runs neither a Deployment controller nor a scheduler, so these specs write what the two would.
// They name the new field and the new condition as strings, so the file compiles without the feature and fails there on an assertion.
var _ = Describe("a rollout that needs a spare GPU", func() {
	ctx := context.Background()
	const (
		ns       = "capacity-rollout"
		nodeName = "capacity-a10g"
		blocked  = "CapacityBlocked"
		nextRev  = "bb8e72537993ba99e69dfaafa59ed015b17504d1"
		noGPU    = "0/1 nodes are available: 1 Insufficient nvidia.com/gpu."
	)
	key := client.ObjectKey{Namespace: ns, Name: "chat"}
	var (
		// ahead moves the reconciler's clock, because the API server stamps conditions with its own.
		ahead time.Duration
		pods  int
	)

	object := func(engine string, replicas int64, extra map[string]any) *unstructured.Unstructured {
		e := map[string]any{"rollout": "Surge"}
		image := platformv1.VLLMV0271Image
		if engine == "triton" {
			image = platformv1.TritonV2610Image
			e[engine] = map[string]any{"profile": platformv1.TritonProfile2610VLLMA10G, "modelRevision": measuredRevision, "defaultMaxTokens": int64(1024)}
		} else {
			e[engine] = map[string]any{"profile": platformv1.VLLMProfileV0271A10G, "modelRevision": measuredRevision}
		}
		maps.Copy(e, extra)
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": platformv1.GroupVersion.String(), "kind": "InferenceDeployment",
			"metadata": map[string]any{"name": key.Name, "namespace": ns},
			"spec": map[string]any{
				"model": map[string]any{"name": "qwen", "storageUri": "hf://Qwen/Qwen2.5-3B-Instruct"},
				"image": image, "gpuCount": int64(1), "replicas": replicas, "engine": e,
			},
		}}
	}
	look := func() reconcile.Result {
		GinkgoHelper()
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Now: func() time.Time { return time.Now().Add(ahead) }}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	condition := func(kind string) metav1.Condition {
		GinkgoHelper()
		if c := meta.FindStatusCondition(mustGet(ctx, key).Status.Conditions, kind); c != nil {
			return *c
		}
		return metav1.Condition{}
	}
	deployment := func() *appsv1.Deployment {
		GinkgoHelper()
		var dep appsv1.Deployment
		Expect(k8sClient.Get(ctx, key, &dep)).To(Succeed())
		return &dep
	}
	maxUnavailable := func() string {
		GinkgoHelper()
		s := deployment().Spec.Strategy
		Expect(s.RollingUpdate).NotTo(BeNil())
		Expect(s.RollingUpdate.MaxSurge.String()).To(Equal("1"))
		return s.RollingUpdate.MaxUnavailable.String()
	}
	// replicaSet makes what the Deployment controller makes of the current template.
	replicaSet := func(name string) *appsv1.ReplicaSet {
		GinkgoHelper()
		dep := deployment()
		tmpl := dep.Spec.Template.DeepCopy()
		tmpl.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = name
		rs := &appsv1.ReplicaSet{
			Name: "chat-" + name, Namespace: ns, Labels: tmpl.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(dep, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			Spec: appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{
				instanceLabel: key.Name, appsv1.DefaultDeploymentUniqueLabelKey: name}}, Template: *tmpl},
		}
		Expect(k8sClient.Create(ctx, rs)).To(Succeed())
		return rs
	}
	engine := func(rs *appsv1.ReplicaSet, gates ...corev1.PodSchedulingGate) *corev1.Pod {
		GinkgoHelper()
		pods++
		p := &corev1.Pod{
			Name: fmt.Sprintf("%s-%d", rs.Name, pods), Namespace: ns, Labels: rs.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
			Spec:            *rs.Spec.Template.Spec.DeepCopy(),
		}
		p.Spec.SchedulingGates = gates
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		return p
	}
	// bind is the scheduler's own call, and the API server marks the Pod scheduled for it.
	bind := func(p *corev1.Pod) {
		GinkgoHelper()
		Expect(k8sClient.SubResource("binding").Create(ctx, p, &corev1.Binding{Target: corev1.ObjectReference{Kind: "Node", Name: nodeName}})).To(Succeed())
	}
	mark := func(p *corev1.Pod, c corev1.PodCondition) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), p)).To(Succeed())
		c.LastTransitionTime = metav1.Now()
		p.Status.Conditions = append(p.Status.Conditions, c)
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
	}
	refused := func(p *corev1.Pod) {
		mark(p, corev1.PodCondition{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: noGPU})
	}
	serving := func(p *corev1.Pod) {
		bind(p)
		mark(p, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
	}
	observed := func(replicas, updated, ready int32, conditions ...appsv1.DeploymentCondition) {
		GinkgoHelper()
		dep := deployment()
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: replicas, UpdatedReplicas: updated,
			ReadyReplicas: ready, AvailableReplicas: ready, Conditions: conditions}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}
	gaveUp := appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}
	setGPUs := func(n int64) {
		GinkgoHelper()
		var node corev1.Node
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, &node)).To(Succeed())
		gpus := corev1.ResourceList{nvidiaGPUResource: *resource.NewQuantity(n, resource.DecimalSI)}
		node.Status.Capacity, node.Status.Allocatable = gpus, gpus
		Expect(k8sClient.Status().Update(ctx, &node)).To(Succeed())
	}
	// running has every replica Ready on the node and the status settled.
	running := func(o *unstructured.Unstructured, replicas int32) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		look()
		var dep appsv1.Deployment
		Expect(client.IgnoreNotFound(k8sClient.Get(ctx, key, &dep))).To(Succeed())
		Expect(dep.Name).To(Equal(key.Name), "the engine was not rendered: %s", condition("Available").Message)
		rs := replicaSet("old")
		for range replicas {
			serving(engine(rs))
		}
		observed(replicas, replicas, replicas)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
	}
	releaseAs := func(engineName, revision string) {
		GinkgoHelper()
		var o unstructured.Unstructured
		o.SetAPIVersion(platformv1.GroupVersion.String())
		o.SetKind("InferenceDeployment")
		Expect(k8sClient.Get(ctx, key, &o)).To(Succeed())
		Expect(unstructured.SetNestedField(o.Object, revision, "spec", "engine", engineName, "modelRevision")).To(Succeed())
		Expect(k8sClient.Update(ctx, &o)).To(Succeed())
	}
	release := func(engineName string) {
		GinkgoHelper()
		releaseAs(engineName, nextRev)
	}
	overQuota := func(rs *appsv1.ReplicaSet) {
		GinkgoHelper()
		rs.Status.Conditions = []appsv1.ReplicaSetCondition{{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
			Message:            `pods "chat-x" is forbidden: exceeded quota: gpu, requested: requests.nvidia.com/gpu=1, used: requests.nvidia.com/gpu=1, limited: requests.nvidia.com/gpu=1`,
			LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, rs)).To(Succeed())
	}

	BeforeEach(func() {
		ahead = 0
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
		node := &corev1.Node{Name: nodeName, Labels: map[string]string{
			corev1.LabelInstanceTypeStable: "g5.xlarge", "platform.lkhun9311.github.io/gpu": "true"}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		// The API server taints a new node not-ready, and no node controller runs here to lift it.
		node.Spec.Taints = []corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}}
		Expect(k8sClient.Update(ctx, node)).To(Succeed())
	})
	AfterEach(func() {
		for _, o := range []client.Object{&platformv1.InferenceDeployment{}, &appsv1.Deployment{}, &appsv1.ReplicaSet{}, &corev1.Service{}} {
			Expect(k8sClient.DeleteAllOf(ctx, o, client.InNamespace(ns))).To(Succeed())
		}
		// No kubelet confirms a deletion here, so a bound Pod goes only without a grace period.
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns), client.GracePeriodSeconds(0))).To(Succeed())
		Expect(k8sClient.Delete(ctx, &corev1.Node{Name: nodeName})).To(Succeed())
	})

	for _, name := range []string{"vllm", "triton"} {
		Context("on "+name, func() {
			It("completes with a spare GPU and never reports a block", func() {
				setGPUs(2)
				running(object(name, 1, nil), 1)
				release(name)
				look()
				Expect(condition(blocked).Status).NotTo(Equal(metav1.ConditionTrue))
				Expect(maxUnavailable()).To(Equal("0"))
				serving(engine(replicaSet("new")))
				observed(1, 1, 1)
				look()
				Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
				Expect(condition(blocked).Status).NotTo(Equal(metav1.ConditionTrue))
			})

			// Mutations that turn this red: leave the GPU out of the rendered engine's requests, drop the prediction, or
			// let the deadline's Degraded stand while the scheduler refuses the engine.
			It("reports a full node at once, and again on the scheduler's word, and is not a failed release", func() {
				setGPUs(1)
				running(object(name, 1, nil), 1)
				release(name)
				res := look()
				// Nobody has made the new Pod yet, so this is the check before the rollout.
				c := condition(blocked)
				Expect(c.Status).To(Equal(metav1.ConditionTrue))
				Expect(c.Reason).To(Equal("NoSpareGPU"))
				Expect(c.Message).To(ContainSubstring("have 1 of 1 requested"))
				Expect(c.ObservedGeneration).To(Equal(mustGet(ctx, key).Generation))
				// The stated bound rests on this second look, because no watch reports a Pending Pod.
				Expect(res.RequeueAfter).To(And(BeNumerically(">", 0), BeNumerically("<=", 10*time.Second)))

				refused(engine(replicaSet("new")))
				observed(2, 1, 1, gaveUp)
				ahead = time.Hour
				look()
				Expect(condition(blocked).Message).To(ContainSubstring(noGPU))
				Expect(condition("Available").Reason).To(Equal("CapacityBlocked"))
				Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
				Expect(maxUnavailable()).To(Equal("0"))
			})
		})
	}

	// Mutations that turn this red: drop the 30 s wait, never write maxUnavailable, or drop the starting check from whyKeepOldEngines.
	It("replaces one engine at a time where the spec says so, only after the refusal has stood", func() {
		setGPUs(2)
		running(object("triton", 2, map[string]any{"capacityPolicy": "ReplaceOne"}), 2)
		release("triton")
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionTrue))
		Expect(maxUnavailable()).To(Equal("0"), "a prediction gave up an engine")
		fresh := engine(replicaSet("new"))
		refused(fresh)
		observed(3, 1, 2)
		look()
		Expect(maxUnavailable()).To(Equal("0"), "an engine was given up at the first refusal")
		ahead = 31 * time.Second
		look()
		// Half of two rounds down to one engine, and half of one to none.
		Expect(maxUnavailable()).To(Equal("50%"))
		Expect(condition(blocked).Message).To(ContainSubstring("replacing one old engine at a time"))

		bind(fresh)
		observed(2, 1, 1)
		look()
		Expect(maxUnavailable()).To(Equal("0"), "a second engine could go before the first new one is Ready")
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionFalse))

		// The next new engine finds no room either, and says so, while the first one is still starting.
		refused(engine(&appsv1.ReplicaSet{Name: fresh.OwnerReferences[0].Name, UID: fresh.OwnerReferences[0].UID,
			Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: fresh.Labels}, Spec: deployment().Spec.Template.Spec}}}))
		observed(3, 2, 1)
		ahead = 2 * time.Minute
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionTrue))
		Expect(maxUnavailable()).To(Equal("0"), "a second engine was given up while the first new one starts")
		mark(fresh, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
		observed(3, 2, 2)
		look()
		Expect(maxUnavailable()).To(Equal("50%"))

		// Another release has been refused nothing yet, so it starts without giving up an engine.
		releaseAs("triton", "cc8e72537993ba99e69dfaafa59ed015b17504d1")
		look()
		Expect(maxUnavailable()).To(Equal("0"), "the last release's refusal was taken for the new one's")
	})

	// Mutation that turns this red: keep the condition in markDegraded.
	It("drops the condition when the object is refused and nothing is rendered", func() {
		setGPUs(1)
		running(object("vllm", 1, nil), 1)
		release("vllm")
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionTrue))
		dep := deployment()
		dep.OwnerReferences = nil
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		look()
		Expect(condition("Available").Reason).To(Equal("DeploymentConflict"))
		Expect(condition(blocked)).To(Equal(metav1.Condition{}))
	})

	// The Deployment controller copies an old ReplicaSet's failure when the current one has none.
	// Mutation that turns this red: read the failure from any ReplicaSet of the Deployment.
	It("does not take an earlier engine's quota refusal for the new one's", func() {
		setGPUs(2)
		running(object("vllm", 1, nil), 1)
		var old appsv1.ReplicaSet
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: "chat-old"}, &old)).To(Succeed())
		overQuota(&old)
		release("vllm")
		look()
		bind(engine(replicaSet("new")))
		observed(2, 1, 1, appsv1.DeploymentCondition{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
			Message: old.Status.Conditions[0].Message, LastTransitionTime: metav1.Now()})
		look()
		Expect(condition(blocked).Status).NotTo(Equal(metav1.ConditionTrue))
	})

	// Mutation that turns the first entry red: drop the target check from applyCapacityPolicy; the second: the node check from whyKeepOldEngines.
	DescribeTable("keeps the old engine under ReplaceOne", func(replicas int32, why string, before func()) {
		setGPUs(int64(replicas))
		running(object("triton", int64(replicas), map[string]any{"capacityPolicy": "ReplaceOne"}), replicas)
		release("triton")
		look()
		refused(engine(replicaSet("new")))
		observed(replicas+1, 1, replicas)
		before()
		ahead = time.Hour
		look()
		Expect(condition(blocked).Message).To(ContainSubstring(why))
		Expect(maxUnavailable()).To(Equal("0"))
	},
		Entry("when it is the last one serving", int32(1), "it is the last one serving", func() {}),
		Entry("when its node would not take the new one", int32(2), "its node does not take the new engine", func() {
			var node corev1.Node
			Expect(k8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, &node)).To(Succeed())
			node.Spec.Unschedulable = true
			Expect(k8sClient.Update(ctx, &node)).To(Succeed())
		}),
	)

	// Mutation that turns this red: judge a late engine by the Deployment's deadline alone, or never end its extra time.
	It("goes on once a GPU is freed, gives the late engine its own deadline, and then judges it", func() {
		setGPUs(2)
		other := &corev1.Pod{Name: "someone-else", Namespace: ns, Spec: corev1.PodSpec{NodeName: nodeName, Containers: []corev1.Container{{
			Name: "c", Image: "example/c:1", Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{nvidiaGPUResource: resource.MustParse("1")}}}}}}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		running(object("triton", 1, nil), 1)
		release("triton")
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionTrue))
		Expect(k8sClient.Delete(ctx, other, client.GracePeriodSeconds(0))).To(Succeed())
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionFalse), "the freed GPU was not seen")

		fresh := engine(replicaSet("new"))
		bind(fresh)
		observed(2, 1, 1, gaveUp)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
		ahead = 601 * time.Second
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"), "an engine that had its GPU for the whole deadline is a failed candidate")
		ahead = 0
		mark(fresh, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
		observed(1, 1, 1)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionFalse))
	})

	// Mutation that turns an entry red: drop its case from refusedPlace.
	DescribeTable("tells a lack of quota from a lack of GPUs", func(reason string, block func(rs *appsv1.ReplicaSet)) {
		setGPUs(2)
		running(object("vllm", 1, nil), 1)
		release("vllm")
		look()
		block(replicaSet("new"))
		ahead = 11 * time.Second
		look()
		c := condition(blocked)
		Expect(c.Status).To(Equal(metav1.ConditionTrue))
		Expect(c.Reason).To(Equal(reason))
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
	},
		Entry("a ResourceQuota", "QuotaExceeded", func(rs *appsv1.ReplicaSet) {
			overQuota(rs)
			observed(1, 0, 1, gaveUp)
		}),
		Entry("Kueue", "AwaitingQuotaAdmission", func(rs *appsv1.ReplicaSet) {
			engine(rs, corev1.PodSchedulingGate{Name: "kueue.x-k8s.io/admission"})
			observed(2, 1, 1, gaveUp)
		}),
	)

	// Mutation that turns this red: predict for Recreate while the old engine still holds its GPU.
	It("waits for a Recreate rollout to free its own GPU before it calls the node full", func() {
		setGPUs(1)
		running(object("vllm", 1, map[string]any{"rollout": "Recreate"}), 1)
		release("vllm")
		look()
		Expect(condition(blocked).Status).NotTo(Equal(metav1.ConditionTrue))
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns), client.GracePeriodSeconds(0))).To(Succeed())
		refused(engine(replicaSet("new")))
		observed(1, 1, 0, gaveUp)
		look()
		Expect(condition(blocked).Reason).To(Equal("NoSpareGPU"))
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Pending"))
	})

	// A quota that fits what runs gives its room to the new engine, and one lowered below it does not.
	// Mutations that turn an entry red: skip quotaStaysFull, or drop any one check inside it.
	DescribeTable("gives up an engine only for a quota that would then take the new one", func(limit int64, queue metav1.ConditionStatus, want, why string) {
		setGPUs(3)
		kueue := queue != ""
		if kueue {
			Expect(k8sClient.Create(ctx, &platformv1.GPUQuotaPolicy{Name: "capacity-rollout", Spec: platformv1.GPUQuotaPolicySpec{
				Tenant: "capacity", TargetNamespace: ns, GPUClass: "a10g", TrainingQuota: true, Limits: platformv1.GPUQuotaLimits{GPUCount: 2}}})).To(Succeed())
			DeferCleanup(func() {
				Expect(k8sClient.DeleteAllOf(ctx, &platformv1.GPUQuotaPolicy{})).To(Succeed())
				Expect(k8sClient.DeleteAllOf(ctx, &kueuev1beta1.LocalQueue{}, client.InNamespace(ns))).To(Succeed())
				Expect(k8sClient.Delete(ctx, &kueuev1beta1.ClusterQueue{Name: "gpu-capacity"})).To(Succeed())
			})
			quota := kueuev1beta1.ResourceQuota{Name: nvidiaGPUResource, NominalQuota: *resource.NewQuantity(limit, resource.DecimalSI)}
			cq := &kueuev1beta1.ClusterQueue{Name: "gpu-capacity", Spec: kueuev1beta1.ClusterQueueSpec{ResourceGroups: []kueuev1beta1.ResourceGroup{{
				CoveredResources: []corev1.ResourceName{nvidiaGPUResource},
				Flavors:          []kueuev1beta1.FlavorQuotas{{Name: "gpu", Resources: []kueuev1beta1.ResourceQuota{quota}}}}}}}
			Expect(k8sClient.Create(ctx, cq)).To(Succeed())
			cq.Status.Conditions = []metav1.Condition{{Type: kueuev1beta1.ClusterQueueActive, Status: queue, Reason: "Ready", LastTransitionTime: metav1.Now()}}
			cq.Status.FlavorsReservation = []kueuev1beta1.FlavorUsage{{Name: "gpu", Resources: []kueuev1beta1.ResourceUsage{{Name: nvidiaGPUResource, Total: resource.MustParse("2")}}}}
			Expect(k8sClient.Status().Update(ctx, cq)).To(Succeed())
			Expect(k8sClient.Create(ctx, &kueuev1beta1.LocalQueue{Name: "gpu-capacity", Namespace: ns,
				Spec: kueuev1beta1.LocalQueueSpec{ClusterQueue: "gpu-capacity"}})).To(Succeed())
		}
		running(object("triton", 2, map[string]any{"capacityPolicy": "ReplaceOne"}), 2)
		release("triton")
		look()
		rs := replicaSet("new")
		if kueue {
			engine(rs, corev1.PodSchedulingGate{Name: "kueue.x-k8s.io/admission"})
			observed(3, 1, 2)
		} else {
			// No quota controller runs here, so its status is written, and only after the Pods it would have refused.
			q := &corev1.ResourceQuota{Name: "gpu", Namespace: ns}
			Expect(k8sClient.Create(ctx, q)).To(Succeed())
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, q)).To(Succeed()) })
			q.Status.Hard = corev1.ResourceList{"requests.nvidia.com/gpu": *resource.NewQuantity(limit, resource.DecimalSI), "services": resource.MustParse("0")}
			q.Status.Used = corev1.ResourceList{"requests.nvidia.com/gpu": resource.MustParse("2"), "services": resource.MustParse("1")}
			Expect(k8sClient.Status().Update(ctx, q)).To(Succeed())
			overQuota(rs)
			observed(2, 0, 2)
		}
		ahead = time.Minute
		look()
		Expect(condition(blocked).Message).To(ContainSubstring(why))
		Expect(maxUnavailable()).To(Equal(want))
	},
		Entry("a ResourceQuota that fits what runs", int64(2), metav1.ConditionStatus(""), "50%", "replacing one old engine at a time"),
		Entry("a ResourceQuota lowered below it", int64(1), metav1.ConditionStatus(""), "0", "ResourceQuota gpu would still be over its requests.nvidia.com/gpu"),
		Entry("a queue that fits what runs", int64(2), metav1.ConditionTrue, "50%", "replacing one old engine at a time"),
		Entry("a queue lowered below it", int64(1), metav1.ConditionTrue, "0", "the ClusterQueue gpu-capacity would still be over its GPUs"),
		Entry("a queue that is stopped", int64(2), metav1.ConditionFalse, "0", "the ClusterQueue gpu-capacity admits nothing"),
	)

	It("refuses ReplaceOne where an outside autoscaler owns the count", func() {
		o := object("vllm", 2, map[string]any{"capacityPolicy": "ReplaceOne"})
		Expect(unstructured.SetNestedField(o.Object, "External", "spec", "replicasOwner")).To(Succeed())
		Expect(k8sClient.Create(ctx, o)).To(MatchError(ContainSubstring("replicasOwner External refuses engine.capacityPolicy ReplaceOne")))
	})

	It("refuses ReplaceOne without Surge", func() {
		o := object("vllm", 2, map[string]any{"rollout": "Recreate", "capacityPolicy": "ReplaceOne"})
		Expect(k8sClient.Create(ctx, o)).To(MatchError(ContainSubstring("engine.capacityPolicy ReplaceOne requires engine.rollout Surge")))
	})
})
