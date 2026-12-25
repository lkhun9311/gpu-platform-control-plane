package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// The objects are written as maps and not as Go structs, so these cases compile against an API without the Triton
// engine and fail there on what the API server answers.
var _ = Describe("InferenceDeployment Triton contract", func() {
	ctx := context.Background()
	const (
		ns = "triton-contract"
		// The image of the committed Triton sessions, hack/eks-serve/rollback-case/pins.sh.
		tritonDigest = "sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b"
		tritonImage  = "nvcr.io/nvidia/tritonserver@" + tritonDigest
	)

	BeforeEach(func() {
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, &corev1.Namespace{Name: ns}))).To(Succeed())
	})
	AfterEach(func() {
		Expect(k8sClient.DeleteAllOf(ctx, &platformv1.InferenceDeployment{}, client.InNamespace(ns))).To(Succeed())
		// Envtest runs no garbage collector, so what a reconcile rendered is removed here.
		Expect(k8sClient.DeleteAllOf(ctx, &appsv1.Deployment{}, client.InNamespace(ns))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Service{Name: "switched", Namespace: ns}))).To(Succeed())
	})

	triton := func(spec map[string]any) map[string]any {
		return spec["engine"].(map[string]any)["triton"].(map[string]any)
	}
	object := func(name string, edit func(spec map[string]any)) *unstructured.Unstructured {
		spec := map[string]any{
			"model":    map[string]any{"name": "qwen", "storageUri": "hf://Qwen/Qwen2.5-3B-Instruct"},
			"image":    tritonImage,
			"gpuCount": int64(1),
			"replicas": int64(1),
			"engine": map[string]any{"triton": map[string]any{
				"profile": "26.10-vllm-a10g", "modelRevision": measuredRevision, "defaultMaxTokens": int64(1024)}},
		}
		if edit != nil {
			edit(spec)
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": platformv1.GroupVersion.String(), "kind": "InferenceDeployment",
			"metadata": map[string]any{"name": name, "namespace": ns}, "spec": spec,
		}}
	}

	DescribeTable("accepts what the controller can honour once it renders Triton",
		func(edit func(spec map[string]any)) {
			o := object("accepted", edit)
			Expect(k8sClient.Create(ctx, o)).To(Succeed())
			// A field the schema does not know is dropped without an error, so the stored object is what shows it was taken.
			got, found, err := unstructured.NestedString(o.Object, "spec", "engine", "triton", "modelRevision")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue())
			Expect(got).To(Equal(measuredRevision))
		},
		Entry("the measured configuration", nil),
		Entry("the same digest from a mirror", func(s map[string]any) { s["image"] = "registry.example/mirror/tritonserver@" + tritonDigest }),
		Entry("the default backend by name", func(s map[string]any) { s["backend"] = "Native" }),
		Entry("the Service's own endpoint selection by name", func(s map[string]any) { s["endpointSelection"] = "Service" }),
		Entry("admission Off", func(s map[string]any) { s["admission"] = map[string]any{"mode": "Off"} }),
		Entry("a Surge rollout", func(s map[string]any) { s["engine"].(map[string]any)["rollout"] = "Surge" }),
		Entry("a Recreate rollout", func(s map[string]any) { s["engine"].(map[string]any)["rollout"] = "Recreate" }),
		Entry("two replicas", func(s map[string]any) { s["replicas"] = int64(2) }),
		Entry("an external replica owner", func(s map[string]any) { s["replicasOwner"] = "External" }),
		Entry("RoundRobin", func(s map[string]any) { s["routing"] = map[string]any{"policy": "RoundRobin"} }),
		Entry("LeastQueue", func(s map[string]any) { s["routing"] = map[string]any{"policy": "LeastQueue"} }),
		Entry("PrefixAffinity", func(s map[string]any) { s["routing"] = map[string]any{"policy": "PrefixAffinity"} }),
		Entry("PendingPrefill", func(s map[string]any) { s["routing"] = map[string]any{"policy": "PendingPrefill"} }),
		Entry("the smallest default answer", func(s map[string]any) { triton(s)["defaultMaxTokens"] = int64(1) }),
		Entry("a default answer as long as the model's window", func(s map[string]any) { triton(s)["defaultMaxTokens"] = int64(16384) }),
		Entry("a model name of every character a repository directory may hold", func(s map[string]any) {
			s["model"].(map[string]any)["name"] = "Qwen2.5_3B-Instruct"
		}),
	)

	// Mutation that turns an entry red: delete its rule's marker in api/v1 and regenerate the CRD.
	DescribeTable("refuses what the controller could not honour, each with its own message",
		func(message string, edit func(spec map[string]any)) {
			err := k8sClient.Create(ctx, object("refused", edit))
			Expect(err).To(HaveOccurred(), "the apiserver accepted an object the rule exists to refuse")
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "%v", err)
			Expect(err.Error()).To(ContainSubstring(message))
		},
		Entry("two engines", "spec.engine names exactly one of vllm and triton", func(s map[string]any) {
			s["engine"].(map[string]any)["vllm"] = map[string]any{"profile": "v0.27.1-a10g", "modelRevision": measuredRevision}
		}),
		Entry("no engine inside engine", "spec.engine names exactly one of vllm and triton", func(s map[string]any) {
			s["engine"] = map[string]any{"rollout": "Recreate"}
		}),
		Entry("the KServe backend", "engine.triton refuses backend KServe", func(s map[string]any) { s["backend"] = "KServe" }),
		Entry("HoldCap", "engine.triton refuses admission.mode HoldCap", func(s map[string]any) {
			s["admission"] = map[string]any{"mode": "HoldCap", "maxHold": "25s"}
		}),
		Entry("autoscaling", "engine.triton refuses autoscaling", func(s map[string]any) {
			s["autoscaling"] = map[string]any{"minReplicas": int64(1), "maxReplicas": int64(2)}
		}),
		Entry("delegated endpoint selection", "engine.triton refuses endpointSelection Delegated", func(s map[string]any) {
			s["endpointSelection"] = "Delegated"
		}),
		Entry("the image by tag", "engine.triton requires spec.image pinned", func(s map[string]any) {
			s["image"] = "nvcr.io/nvidia/tritonserver:26.10-vllm-python-py3"
		}),
		Entry("the vLLM profile's image", "engine.triton requires spec.image pinned", func(s map[string]any) {
			s["image"] = platformv1.VLLMV0271Image
		}),
		Entry("a model name that is a path", "engine.triton requires model.name", func(s map[string]any) {
			s["model"].(map[string]any)["name"] = "Qwen/Qwen2.5-3B-Instruct"
		}),
		Entry("a model name that is the parent directory", "engine.triton requires model.name", func(s map[string]any) {
			s["model"].(map[string]any)["name"] = ".."
		}),
		Entry("two GPUs", "spec.engine requires gpuCount 1", func(s map[string]any) { s["gpuCount"] = int64(2) }),
		Entry("a model that is not on the Hub", "hf://<org>/<repo>", func(s map[string]any) {
			s["model"].(map[string]any)["storageUri"] = "s3://models/qwen"
		}),
		Entry("a profile nobody measured", "spec.engine.triton.profile", func(s map[string]any) { triton(s)["profile"] = "26.10-trtllm-a10g" }),
		Entry("a revision that is not a commit", "spec.engine.triton.modelRevision", func(s map[string]any) { triton(s)["modelRevision"] = "main" }),
		Entry("no revision", "spec.engine.triton.modelRevision", func(s map[string]any) { delete(triton(s), "modelRevision") }),
		// The frontend's own default is 16 tokens, which would cut an answer short with nothing in the spec to say so.
		Entry("no default answer length", "spec.engine.triton.defaultMaxTokens", func(s map[string]any) { delete(triton(s), "defaultMaxTokens") }),
		Entry("a default answer of no tokens", "spec.engine.triton.defaultMaxTokens", func(s map[string]any) { triton(s)["defaultMaxTokens"] = int64(0) }),
		Entry("a default answer past the model's window", "spec.engine.triton.defaultMaxTokens", func(s map[string]any) {
			triton(s)["defaultMaxTokens"] = int64(16385)
		}),
	)

	reconciled := func(name string) *platformv1.InferenceDeployment {
		GinkgoHelper()
		key := client.ObjectKey{Namespace: ns, Name: name}
		r := &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		var got platformv1.InferenceDeployment
		Expect(k8sClient.Get(ctx, key, &got)).To(Succeed())
		return &got
	}
	expectNotRendered := func(got *platformv1.InferenceDeployment) {
		GinkgoHelper()
		Expect(got.Status.Phase).To(Equal(infdPhaseDegraded))
		Expect(got.Status.ObservedGeneration).To(Equal(got.Generation))
		available := meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionAvailable)
		Expect(available).NotTo(BeNil())
		Expect(available.Status).To(Equal(metav1.ConditionFalse))
		Expect(available.Reason).To(Equal("EngineNotRendered"))
		Expect(available.Message).To(ContainSubstring("engine.triton is accepted and not yet rendered"))
		inForce := meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionEngineInForce)
		Expect(inForce).NotTo(BeNil())
		Expect(inForce.Status).To(Equal(metav1.ConditionFalse))
	}

	// Nothing is rendered for Triton yet, so the object has to say so itself.
	// Mutation that turns this red: skip the tritonRequested check in reconcileServing.
	It("reports on status that a Triton engine is not yet rendered, and renders nothing", func() {
		Expect(k8sClient.Create(ctx, object("unrendered", nil))).To(Succeed())
		expectNotRendered(reconciled("unrendered"))
		key := client.ObjectKey{Namespace: ns, Name: "unrendered"}
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &corev1.Service{}))).To(BeTrue())
	})

	// The vLLM engine stays up, and a scale-down is still applied, because it is the one change that gives a GPU back.
	// Mutation that turns this red: return before shrinkRefused, or let the refused spec reach mutateDeployment.
	It("leaves a running vLLM engine as it was when its spec turns to Triton, and still scales it down", func() {
		o := object("switched", func(s map[string]any) {
			s["replicas"] = int64(2)
			s["image"] = platformv1.VLLMV0271Image
			s["engine"] = map[string]any{"vllm": map[string]any{"profile": "v0.27.1-a10g", "modelRevision": measuredRevision}}
		})
		Expect(k8sClient.Create(ctx, o)).To(Succeed())
		reconciled("switched")
		key := client.ObjectKeyFromObject(o)
		var before, after appsv1.Deployment
		Expect(k8sClient.Get(ctx, key, &before)).To(Succeed())

		Expect(k8sClient.Get(ctx, key, o)).To(Succeed())
		o.Object["spec"] = object("switched", nil).Object["spec"]
		Expect(k8sClient.Update(ctx, o)).To(Succeed())
		expectNotRendered(reconciled("switched"))
		Expect(k8sClient.Get(ctx, key, &after)).To(Succeed())
		Expect(after.Spec.Template).To(Equal(before.Spec.Template))
		Expect(*after.Spec.Replicas).To(Equal(int32(1)))
	})
})
