package controller

import (
	"context"
	"fmt"
	"maps"
	"strings"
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
		gpus := corev1.ResourceList{nvidiaGPUResource: *resource.NewQuantity(n, resource.DecimalSI),
			corev1.ResourceMemory: resource.MustParse("64Gi"), corev1.ResourcePods: resource.MustParse("110")}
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

	// workload is what Kueue makes for one Pod.
	workload := func(p *corev1.Pod) *kueuev1beta1.Workload {
		GinkgoHelper()
		wl := &kueuev1beta1.Workload{Name: "pod-" + p.Name, Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(p, corev1.SchemeGroupVersion.WithKind("Pod"))},
			Spec: kueuev1beta1.WorkloadSpec{PodSets: []kueuev1beta1.PodSet{{Name: "main", Count: 1, Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "c", Image: "example/c:1"}}}}}}}}
		Expect(k8sClient.Create(ctx, wl)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, wl)).To(Succeed()) })
		return wl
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

			// Mutations that turn this red: leave the GPU out of the rendered engine's requests, drop the count, or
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
				Expect(c.Message).To(And(ContainSubstring("may not fit"), ContainSubstring("have 1 of 1 requested")))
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

	// The strategy is the owner's choice, so it is there before anything is refused and a refusal does not move it.
	// Mutations that turn this red: leave ReplaceOne out of engineStrategy, or count while the old engines hold their GPUs.
	It("replaces one engine at a time under ReplaceOne, whatever room there is, and says when the new one has none", func() {
		setGPUs(2)
		running(object("triton", 2, map[string]any{"capacityPolicy": "ReplaceOne"}), 2)
		oneAtATime := func() {
			GinkgoHelper()
			s := deployment().Spec.Strategy
			Expect(s.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
			Expect(s.RollingUpdate.MaxSurge.String()).To(Equal("0"))
			Expect(s.RollingUpdate.MaxUnavailable.String()).To(Equal("1"))
			// An engine that is stopped first has streams to finish as one that is stopped last.
			Expect(deployment().Spec.Template.Spec.Containers[0].Lifecycle.PreStop.Sleep.Seconds).To(Equal(int64(surgeDrainSeconds)))
		}
		oneAtATime()
		release("triton")
		look()
		oneAtATime()
		Expect(condition(blocked).Status).NotTo(Equal(metav1.ConditionTrue), "a node its own engines fill was called full")
		refused(engine(replicaSet("new")))
		observed(2, 1, 1, gaveUp)
		ahead = time.Hour
		look()
		oneAtATime()
		Expect(condition(blocked).Message).To(ContainSubstring(noGPU))
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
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

	// Mutation that turns this red: keep the last rollout's refusal in startOver.
	It("starts a new release without the refusal of the last one", func() {
		setGPUs(2)
		running(object("vllm", 1, nil), 1)
		release("vllm")
		look()
		overQuota(replicaSet("new"))
		observed(1, 0, 1)
		look()
		Expect(condition(blocked).Reason).To(Equal("QuotaExceeded"))
		releaseAs("vllm", "cc8e72537993ba99e69dfaafa59ed015b17504d1")
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionFalse))
	})

	// Mutations that turn this red: report the refusal only while no engine is starting, or let it excuse the one that is overdue.
	It("reports the refusal of one engine while another starts, and still judges that other one", func() {
		setGPUs(1)
		Expect(k8sClient.Create(ctx, object("vllm", 2, nil))).To(Succeed())
		look()
		rs := replicaSet("first")
		bind(engine(rs))
		refused(engine(rs))
		observed(2, 2, 0, gaveUp)
		look()
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionTrue))
		Expect(condition("Available").Reason).To(Equal("CapacityBlocked"))
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Pending"))
		ahead = 601 * time.Second
		look()
		Expect(condition("Available").Reason).To(Equal("ProgressDeadlineExceeded"))
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"))
	})

	// Mutations that turn this red: drop readLetThrough, or leave out an engine whose Workload has no time.
	It("does not count a wait for quota against an engine Kueue has just let through", func() {
		setGPUs(2)
		running(object("vllm", 1, nil), 1)
		release("vllm")
		look()
		p := engine(replicaSet("new"), corev1.PodSchedulingGate{Name: "kueue.x-k8s.io/admission"})
		wl := workload(p)
		p.Spec.SchedulingGates = nil
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		observed(2, 1, 1, gaveUp)
		ahead = 2 * time.Hour
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"), "its deadline began before anything says the gate went")
		// The Workload is admitted an hour after the Pod was made, which the clock and the stamp stand in for.
		wl.Status.Conditions = []metav1.Condition{{Type: kueuev1beta1.WorkloadAdmitted, Status: metav1.ConditionTrue, Reason: "Admitted",
			LastTransitionTime: metav1.NewTime(time.Now().Add(time.Hour))}}
		Expect(k8sClient.Status().Update(ctx, wl)).To(Succeed())
		ahead = time.Hour + time.Second
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
		ahead = time.Hour + 601*time.Second
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"), "nobody placed or refused it for a whole deadline")
	})

	// Mutations that turn this red: read every failure to create an engine as a lack of quota, or none of them.
	It("calls a rollout failed when admission refuses the rest of it for another reason than room", func() {
		setGPUs(2)
		Expect(k8sClient.Create(ctx, object("vllm", 2, nil))).To(Succeed())
		look()
		rs := replicaSet("first")
		serving(engine(rs))
		rs.Status.Conditions = []appsv1.ReplicaSetCondition{{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
			Message: `admission webhook "pods.example.com" denied the request: no`, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, rs)).To(Succeed())
		observed(1, 1, 1)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"), "it was judged before the deadline")
		observed(1, 1, 1, gaveUp)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Degraded"))
		Expect(condition(blocked).Status).NotTo(Equal(metav1.ConditionTrue))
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
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"), "a Ready engine was judged by a deadline the Deployment has yet to take back")
		observed(1, 1, 1)
		look()
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Ready"))
		Expect(condition(blocked).Status).To(Equal(metav1.ConditionFalse))
	})

	// Mutation that turns an entry red: drop its case from refusedPlace, or addKueueWord for the second.
	DescribeTable("tells a lack of quota from a lack of GPUs", func(reason, words string, block func(rs *appsv1.ReplicaSet)) {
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
		Expect(c.Message).To(ContainSubstring(words))
		Expect(mustGet(ctx, key).Status.Phase).To(Equal("Progressing"))
	},
		Entry("a ResourceQuota", "QuotaExceeded", "exceeded quota: gpu", func(rs *appsv1.ReplicaSet) {
			overQuota(rs)
			observed(1, 0, 1, gaveUp)
		}),
		Entry("Kueue", "AwaitingQuotaAdmission", "1 more needed", func(rs *appsv1.ReplicaSet) {
			p := engine(rs, corev1.PodSchedulingGate{Name: "kueue.x-k8s.io/admission"})
			// The longest message Kueue may write, less a little, would not fit into this object's own condition beside other words.
			wl := workload(p)
			wl.Status.Conditions = []metav1.Condition{{Type: kueuev1beta1.WorkloadQuotaReserved, Status: metav1.ConditionFalse, Reason: "Pending", LastTransitionTime: metav1.Now(),
				Message: "couldn't assign flavors to pod set main: insufficient unused quota for nvidia.com/gpu in flavor gpu, 1 more needed" + strings.Repeat("x", 32650)}}
			Expect(k8sClient.Status().Update(ctx, wl)).To(Succeed())
			observed(2, 1, 1, gaveUp)
		}),
	)

	// Mutation that turns this red: count for Recreate while the old engine still holds its GPU.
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

	// Mutation that turns an entry red: delete its rule's marker in api/v1 and regenerate the CRD.
	DescribeTable("refuses ReplaceOne where it could stop the only engine serving", func(message string, replicas int64, edit func(spec map[string]any)) {
		o := object("vllm", replicas, map[string]any{"capacityPolicy": "ReplaceOne"})
		edit(o.Object["spec"].(map[string]any))
		err := k8sClient.Create(ctx, o)
		if message == "" {
			Expect(err).NotTo(HaveOccurred())
			return
		}
		Expect(err).To(MatchError(ContainSubstring(message)))
	},
		Entry("not with two replicas", "", int64(2), func(map[string]any) {}),
		// Scaling to zero is asked for in so many words, and there is no engine to replace.
		Entry("not with none", "", int64(0), func(map[string]any) {}),
		Entry("not with an autoscaler that keeps two", "", int64(1), func(s map[string]any) {
			s["autoscaling"] = map[string]any{"minReplicas": int64(2), "maxReplicas": int64(3)}
		}),
		Entry("one replica", "use capacityPolicy Wait to keep it, or rollout Recreate", int64(1), func(map[string]any) {}),
		Entry("an autoscaler that may leave one", "autoscaling.minReplicas of two or more", int64(2), func(s map[string]any) {
			s["autoscaling"] = map[string]any{"maxReplicas": int64(3)}
		}),
		Entry("an outside autoscaler", "replicasOwner External refuses engine.capacityPolicy ReplaceOne", int64(2), func(s map[string]any) {
			s["replicasOwner"] = "External"
		}),
		Entry("a Recreate rollout", "engine.capacityPolicy ReplaceOne requires engine.rollout Surge", int64(2), func(s map[string]any) {
			s["engine"].(map[string]any)["rollout"] = "Recreate"
		}),
	)
})
