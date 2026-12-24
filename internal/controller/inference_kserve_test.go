package controller

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// These specs run against KServe v0.21.0's own InferenceService CRD (config/kserve-crds), so pruning and defaulting are KServe's.
// KServe's controller and webhooks do not run here: the specs write the status and the predictor Deployment KServe would.
var _ = Describe("the KServe backend", func() {
	ctx := context.Background()
	var nsSeq atomic.Int32

	newNS := func() string {
		name := fmt.Sprintf("kserve-%d", nsSeq.Add(1))
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: name})).To(Succeed())
		return name
	}
	stubInfD := func(ns string) *platformv1.InferenceDeployment {
		return &platformv1.InferenceDeployment{
			Name: "stub", Namespace: ns,
			Spec: platformv1.InferenceDeploymentSpec{
				Backend: platformv1.BackendKServe,
				Model:   platformv1.InferenceModel{Name: "stub-v1", StorageURI: "stub://profile?tokens=4"},
				Image:   "benchharness:kserve", GPUCount: 1, Replicas: 1, Port: 8090,
			},
		}
	}
	reconciler := func() *InferenceDeploymentReconciler {
		return &InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), KServeEnabled: true}
	}
	reconcileOnce := func(r *InferenceDeploymentReconciler, key types.NamespacedName) {
		GinkgoHelper()
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}
	getISVC := func(key types.NamespacedName) *unstructured.Unstructured {
		GinkgoHelper()
		u := newInferenceService()
		Expect(k8sClient.Get(ctx, key, u)).To(Succeed())
		return u
	}
	getInfD := func(key types.NamespacedName) *platformv1.InferenceDeployment {
		GinkgoHelper()
		got := &platformv1.InferenceDeployment{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		return got
	}
	trainingPolicy := func(name, ns string) *platformv1.GPUQuotaPolicy {
		return &platformv1.GPUQuotaPolicy{
			Name: name, Namespace: ns,
			Spec: platformv1.GPUQuotaPolicySpec{
				Tenant: ns, TargetNamespace: ns, TrainingQuota: true, Limits: platformv1.GPUQuotaLimits{GPUCount: 4},
			},
		}
	}
	// setISVCStatus writes what KServe's controller would: the generation it observed, Ready, the address and any model failure.
	setISVCStatus := func(key types.NamespacedName, observed int64, ready string, failure map[string]any) {
		GinkgoHelper()
		u := getISVC(key)
		status := map[string]any{
			"observedGeneration": observed,
			"address":            map[string]any{"url": "http://" + key.Name + "-predictor." + key.Namespace + ".svc.cluster.local"},
			"conditions": []any{map[string]any{
				"type": "Ready", "status": ready, "reason": "MinimumReplicasUnavailable", "message": "kserve says so",
				"lastTransitionTime": "2026-12-04T00:00:00Z",
			}},
		}
		if failure != nil {
			status["modelStatus"] = failure
		}
		u.Object["status"] = status
		Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
	}
	// predictor writes the Deployment KServe would, controlled by the InferenceService, converged on one ready replica.
	// Its container is the InferenceService's own, with image replaced when one is given, as a Deployment still on an earlier spec would be.
	predictor := func(key types.NamespacedName, image string) *appsv1.Deployment {
		GinkgoHelper()
		isvc := getISVC(key)
		dep := &appsv1.Deployment{Name: key.Name + kservePredictorSuffix, Namespace: key.Namespace}
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep); apierrors.IsNotFound(err) {
			dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "isvc." + dep.Name}}
			dep.Spec.Template.Labels = map[string]string{"app": "isvc." + dep.Name}
			Expect(controllerutil.SetControllerReference(isvc, dep, k8sClient.Scheme())).To(Succeed())
		}
		var pod corev1.PodSpec
		pred, _, _ := unstructured.NestedMap(isvc.Object, "spec", "predictor")
		Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(pred, &pod)).To(Succeed())
		if image != "" {
			pod.Containers[0].Image = image
		}
		dep.Spec.Template.Spec.Containers = pod.Containers
		dep.Spec.Template.Spec.Volumes = pod.Volumes
		dep.Spec.Template.Spec.Tolerations = pod.Tolerations
		dep.Spec.Template.Spec.Affinity = pod.Affinity
		dep.Spec.Template.Spec.TerminationGracePeriodSeconds = pod.TerminationGracePeriodSeconds
		// KServe carries the InferenceService's labels and the predictor's annotations onto the Pod template.
		labels := map[string]string{"app": "isvc." + dep.Name}
		maps.Copy(labels, isvc.GetLabels())
		dep.Spec.Template.Labels = labels
		ann, _, _ := unstructured.NestedStringMap(isvc.Object, "spec", "predictor", "annotations")
		dep.Spec.Template.Annotations = ann
		dep.Spec.Replicas = new(int32(1))
		if dep.ResourceVersion == "" {
			Expect(k8sClient.Create(ctx, dep)).To(Succeed())
		} else {
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		}
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		return dep
	}

	It("renders the native Pod into a Standard-mode InferenceService and no native Deployment", func() {
		ns := newNS()
		Expect(k8sClient.Create(ctx, trainingPolicy("quota-"+ns, ns))).To(Succeed())
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)

		isvc := getISVC(key)
		owner := getInfD(key)
		Expect(metav1.IsControlledBy(isvc, owner)).To(BeTrue(), "the InferenceService must be garbage collected with its InferenceDeployment")
		Expect(isvc.GetAnnotations()).To(HaveKeyWithValue(kserveDeploymentModeAnnotation, "Standard"))
		Expect(isvc.GetAnnotations()).To(HaveKeyWithValue(kserveAutoscalerClassAnnotation, "none"))
		// KServe copies these onto the predictor's Pods: the Service selects the first, Kueue charges the second.
		Expect(isvc.GetLabels()).To(HaveKeyWithValue(instanceLabel, "stub"))
		Expect(isvc.GetLabels()).To(HaveKeyWithValue(kueueQueueLabel, kueueQueueName(ns)))
		// Mutation that turns this red: drop the visibility label in mutateInferenceService.
		Expect(isvc.GetLabels()).To(HaveKeyWithValue(kserveVisibilityLabel, kserveVisibilityClusterLocal),
			"KServe would publish an external route around the gateway")
		minR, _, _ := unstructured.NestedInt64(isvc.Object, "spec", "predictor", "minReplicas")
		maxR, _, _ := unstructured.NestedInt64(isvc.Object, "spec", "predictor", "maxReplicas")
		Expect([]int64{minR, maxR}).To(Equal([]int64{1, 1}))
		_, hasModel, _ := unstructured.NestedMap(isvc.Object, "spec", "predictor", "model")
		Expect(hasModel).To(BeFalse(), "a predictor.model without storageUri makes KServe inject its multi-model puller")

		By("running the same container the native backend renders, under KServe's container name")
		native := &appsv1.Deployment{}
		reconciler().mutateDeployment(owner, native, kueueQueueName(ns), engineCache{})
		want := native.Spec.Template.Spec.Containers[0]
		want.Name = kserveContainerName
		want.Ports[0].Protocol = corev1.ProtocolTCP
		cs, _, _ := unstructured.NestedSlice(isvc.Object, "spec", "predictor", "containers")
		Expect(cs).To(HaveLen(1))
		var got corev1.Container
		Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(cs[0].(map[string]any), &got)).To(Succeed())
		Expect(equality.Semantic.DeepEqual(got, want)).To(BeTrue(), "rendered %+v\nnative   %+v", got, want)

		By("keeping the same-name Service the gateway routes to, selecting by the instance label")
		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, key, svc)).To(Succeed())
		Expect(svc.Spec.Selector).To(Equal(map[string]string{instanceLabel: "stub"}))
		Expect(metav1.IsControlledBy(svc, owner)).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue(),
			"a KServe-backed deployment must not also run the native Deployment")
	})

	It("leaves the fields KServe's webhook defaults alone, so a second reconcile writes nothing", func() {
		ns := newNS()
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)

		// KServe's defaulter adds cpu and memory to the container and an empty model name; envtest runs no webhook, so the spec adds them.
		isvc := getISVC(key)
		cs, _, _ := unstructured.NestedSlice(isvc.Object, "spec", "predictor", "containers")
		c := cs[0].(map[string]any)
		Expect(unstructured.SetNestedField(c, "1", "resources", "requests", "cpu")).To(Succeed())
		Expect(unstructured.SetNestedField(c, "2Gi", "resources", "limits", "memory")).To(Succeed())
		Expect(unstructured.SetNestedSlice(isvc.Object, cs, "spec", "predictor", "containers")).To(Succeed())
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
		before := getISVC(key).GetResourceVersion()

		reconcileOnce(reconciler(), key)
		after := getISVC(key)
		Expect(after.GetResourceVersion()).To(Equal(before), "the reconcile rewrote what KServe defaulted")
		cs, _, _ = unstructured.NestedSlice(after.Object, "spec", "predictor", "containers")
		res := cs[0].(map[string]any)["resources"].(map[string]any)
		Expect(res["requests"]).To(HaveKeyWithValue("cpu", "1"))
		Expect(res["requests"]).To(HaveKeyWithValue("nvidia.com/gpu", "1"))
		Expect(res["limits"]).To(HaveKeyWithValue("memory", "2Gi"))
	})

	// Mutation that turns this red: write maxReplicas for zero replicas as well.
	It("writes nothing more at zero replicas, where KServe's webhook drops maxReplicas", func() {
		ns := newNS()
		infd := stubInfD(ns)
		infd.Spec.Replicas = 0
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)
		isvc := getISVC(key)
		minR, hasMin, _ := unstructured.NestedInt64(isvc.Object, "spec", "predictor", "minReplicas")
		Expect(hasMin).To(BeTrue())
		Expect(minR).To(BeZero())
		// KServe v0.21.0 stores a zero maxReplicas as absent; envtest runs no webhook, so the spec stores it that way.
		unstructured.RemoveNestedField(isvc.Object, "spec", "predictor", "maxReplicas")
		Expect(k8sClient.Update(ctx, isvc)).To(Succeed())
		before := getISVC(key).GetResourceVersion()
		reconcileOnce(reconciler(), key)
		Expect(getISVC(key).GetResourceVersion()).To(Equal(before), "every reconcile wrote back a maxReplicas KServe drops")
	})

	// Mutation that turns this red: drop delete(labels, kueueQueueLabel) in mutateInferenceService.
	It("takes the queue label off when the policy stops charging the namespace", func() {
		ns := newNS()
		policy := trainingPolicy("quota-"+ns, ns)
		Expect(k8sClient.Create(ctx, policy)).To(Succeed())
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)
		Expect(getISVC(key).GetLabels()).To(HaveKey(kueueQueueLabel))

		Expect(k8sClient.Delete(ctx, policy)).To(Succeed())
		reconcileOnce(reconciler(), key)
		Expect(getISVC(key).GetLabels()).NotTo(HaveKey(kueueQueueLabel),
			"KServe's Pods would keep spending a budget no policy grants any more")
	})

	It("maps KServe's status back: no predictor, previous rendering, Ready withheld, Ready, failed", func() {
		ns := newNS()
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		r := reconciler()
		reconcileOnce(r, key)
		gen := getISVC(key).GetGeneration()

		By("no predictor Deployment yet")
		Expect(getInfD(key).Status.Phase).To(Equal(infdPhasePending))

		// Mutation that turns this red: drop the predictorRendered check in reconcileKServe.
		By("a converged predictor on the previous image, while KServe reports Ready and an observedGeneration ahead of ours")
		setISVCStatus(key, gen+5, "True", nil)
		predictor(key, "benchharness:previous")
		reconcileOnce(r, key)
		got := getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseProgressing), "old Pods were certified at the new generation")
		Expect(meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable).Message).To(ContainSubstring("current rendering"))

		By("a converged predictor Deployment on the current rendering that KServe has not yet called Ready")
		setISVCStatus(key, gen, "False", nil)
		predictor(key, "")
		reconcileOnce(r, key)
		got = getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseProgressing), "the native ladder alone would say Ready here")
		Expect(meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable).Message).To(ContainSubstring("kserve says so"))

		By("KServe Ready over a converged Deployment")
		setISVCStatus(key, gen, "True", nil)
		reconcileOnce(r, key)
		got = getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseReady))
		Expect(got.Status.ReadyReplicas).To(Equal(int32(1)))
		Expect(got.Status.URL).To(Equal("http://stub-predictor." + ns + ".svc.cluster.local"))

		By("a model KServe stopped loading")
		setISVCStatus(key, gen, "False", map[string]any{
			"transitionStatus": "BlockedByFailedLoad",
			"states":           map[string]any{"activeModelState": "FailedToLoad"},
			"lastFailureInfo":  map[string]any{"reason": "ModelLoadFailed", "message": "weights missing"},
		})
		reconcileOnce(r, key)
		got = getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseDegraded))
		cond := meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable)
		Expect(cond.Reason).To(Equal("KServeModelLoadFailed"))
		Expect(cond.Message).To(Equal("weights missing"))

		By("a lastFailureInfo KServe writes while it is still waiting, which is not a failure")
		setISVCStatus(key, gen, "False", map[string]any{
			"transitionStatus": "InProgress",
			"states":           map[string]any{"activeModelState": "", "targetModelState": "Pending"},
			"lastFailureInfo":  map[string]any{"reason": "RuntimeNotRecognized", "message": "Waiting for runtime to become available"},
		})
		reconcileOnce(r, key)
		Expect(getInfD(key).Status.Phase).To(Equal(infdPhaseProgressing))
	})

	// Mutation that turns this red: return false at the top of predictorNameConflict.
	It("refuses a KServe deployment whose predictor name a native InferenceDeployment already holds", func() {
		ns := newNS()
		native := stubInfD(ns)
		native.Name, native.Spec.Backend = "stub"+kservePredictorSuffix, ""
		Expect(k8sClient.Create(ctx, native)).To(Succeed())
		reconcileOnce(reconciler(), client.ObjectKeyFromObject(native))
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(native), &appsv1.Deployment{})).To(Succeed())

		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)
		got := getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseDegraded))
		Expect(meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonPredictorConflict))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, newInferenceService()))).To(BeTrue(),
			"an InferenceService was created whose predictor KServe would write over the native deployment's children")
	})

	// Mutation that turns this red: compare only image and args in predictorRendered.
	It("does not certify a predictor whose GPU request is the previous spec's", func() {
		ns := newNS()
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		r := reconciler()
		reconcileOnce(r, key)
		setISVCStatus(key, getISVC(key).GetGeneration(), "True", nil)
		predictor(key, "")
		reconcileOnce(r, key)
		Expect(getInfD(key).Status.Phase).To(Equal(infdPhaseReady))

		cur := getInfD(key)
		cur.Spec.GPUCount = 2
		Expect(k8sClient.Update(ctx, cur)).To(Succeed())
		reconcileOnce(r, key)
		Expect(getInfD(key).Status.Phase).To(Equal(infdPhaseProgressing), "a one-GPU predictor was certified for a two-GPU spec")
	})

	It("refuses an InferenceService of the same name it does not own", func() {
		ns := newNS()
		foreign := newInferenceService()
		foreign.SetName("stub")
		foreign.SetNamespace(ns)
		Expect(unstructured.SetNestedSlice(foreign.Object, []any{map[string]any{"name": "kserve-container", "image": "someone/else"}},
			"spec", "predictor", "containers")).To(Succeed())
		Expect(k8sClient.Create(ctx, foreign)).To(Succeed())
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		// The address an earlier, owned InferenceService reported, before this foreign one took the name.
		infd.Status.URL = "http://stub-predictor." + ns + ".svc.cluster.local"
		Expect(k8sClient.Status().Update(ctx, infd)).To(Succeed())
		reconcileOnce(reconciler(), key)

		got := getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseDegraded))
		Expect(meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonInferenceServiceConflict))
		Expect(got.Status.URL).To(BeEmpty(), "a refused deployment kept advertising a predictor it no longer owns")
		cs, _, _ := unstructured.NestedSlice(getISVC(key).Object, "spec", "predictor", "containers")
		Expect(cs[0].(map[string]any)["image"]).To(Equal("someone/else"), "a foreign InferenceService was adopted")
	})

	It("renders nothing when the manager was not started for KServe", func() {
		ns := newNS()
		infd := stubInfD(ns)
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(&InferenceDeploymentReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}, key)

		got := getInfD(key)
		Expect(got.Status.Phase).To(Equal(infdPhaseDegraded))
		Expect(meta.FindStatusCondition(got.Status.Conditions, infdCondAvailable).Reason).To(Equal(infdReasonKServeDisabled))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, newInferenceService()))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, &appsv1.Deployment{}))).To(BeTrue(),
			"a disabled KServe backend fell through to the native Deployment")
	})

	It("keeps a native deployment native on a manager started for KServe", func() {
		ns := newNS()
		infd := stubInfD(ns)
		infd.Spec.Backend = ""
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)
		Expect(k8sClient.Get(ctx, key, &appsv1.Deployment{})).To(Succeed())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, newInferenceService()))).To(BeTrue())
	})

	It("renders the pinned vLLM engine into the predictor, with Recreate and the engine's placement", func() {
		ns := newNS()
		infd := engineInfD("")
		infd.Namespace = ns
		infd.Spec.Backend = platformv1.BackendKServe
		Expect(k8sClient.Create(ctx, infd)).To(Succeed())
		key := client.ObjectKeyFromObject(infd)
		reconcileOnce(reconciler(), key)

		native := &appsv1.Deployment{}
		reconciler().mutateDeployment(getInfD(key), native, "", engineCache{})
		pred, _, _ := unstructured.NestedMap(getISVC(key).Object, "spec", "predictor")
		Expect(pred["deploymentStrategy"]).To(Equal(map[string]any{"type": "Recreate"}))
		Expect(pred["annotations"]).To(HaveKeyWithValue(admissionAnnotation, platformv1.AdmissionModeOff))
		var got corev1.PodSpec
		Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(pred, &got)).To(Succeed())
		Expect(got.Containers).To(HaveLen(1))
		Expect(got.Containers[0].Args).To(Equal(native.Spec.Template.Spec.Containers[0].Args))
		Expect(got.Volumes).To(Equal(native.Spec.Template.Spec.Volumes))
		Expect(got.Tolerations).To(Equal(native.Spec.Template.Spec.Tolerations))
		Expect(got.Affinity).To(Equal(native.Spec.Template.Spec.Affinity))
	})

	It("maps a predictor Deployment event to the InferenceDeployment behind it", func() {
		dep := &appsv1.Deployment{Name: "stub-predictor", Namespace: "ns", OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "serving.kserve.io/v1beta1", Kind: "InferenceService", Name: "stub", UID: "u", Controller: new(true),
		}}}
		Expect(mapPredictorToInferenceDeployment(ctx, dep)).To(Equal([]reconcile.Request{{Namespace: "ns", Name: "stub"}}))
		dep.OwnerReferences[0].APIVersion = "other.example.com/v1"
		Expect(mapPredictorToInferenceDeployment(ctx, dep)).To(BeEmpty())
	})

	Describe("the CRD's rules for the backend", func() {
		create := func(mut func(*platformv1.InferenceDeployment)) error {
			infd := stubInfD(newNS())
			mut(infd)
			return k8sClient.Create(ctx, infd)
		}
		It("refuses HoldCap, an external replica owner and a name KServe cannot suffix", func() {
			err := create(func(d *platformv1.InferenceDeployment) {
				*d = *engineInfD(platformv1.AdmissionModeHoldCap)
				d.Namespace = newNS()
				d.Spec.Backend = platformv1.BackendKServe
				d.Spec.Admission.MaxHold = &metav1.Duration{Duration: 5e9}
			})
			Expect(err).To(MatchError(ContainSubstring("backend KServe refuses admission.mode HoldCap")))
			err = create(func(d *platformv1.InferenceDeployment) { d.Spec.ReplicasOwner = platformv1.ReplicasOwnerExternal })
			Expect(err).To(MatchError(ContainSubstring("backend KServe refuses replicasOwner External")))
			err = create(func(d *platformv1.InferenceDeployment) { d.Name = "a" + strings.Repeat("b", 48) })
			Expect(err).To(MatchError(ContainSubstring("at most 48 characters")))
			longest := "a" + strings.Repeat("b", 47)
			// The predictor's app label is the value that runs out first, so the longest accepted name must still make a valid one.
			Expect(validation.IsValidLabelValue("isvc." + longest + "-predictor")).To(BeEmpty())
			Expect(validation.IsValidLabelValue("isvc." + longest + "b-predictor")).NotTo(BeEmpty())
			Expect(create(func(d *platformv1.InferenceDeployment) { d.Name = longest })).To(Succeed())
		})
		It("refuses autoscaling, which the Native backend still accepts", func() {
			// The autoscaler scales the Deployment this controller renders, and a KServe deployment has none, so the field would be accepted and ignored.
			autoscaling := func(d *platformv1.InferenceDeployment) {
				d.Spec.Autoscaling = &platformv1.InferenceAutoscaling{MinReplicas: 1, MaxReplicas: 2}
			}
			Expect(create(autoscaling)).To(MatchError(ContainSubstring("backend KServe refuses autoscaling")))
			Expect(create(func(d *platformv1.InferenceDeployment) {
				autoscaling(d)
				d.Spec.Backend = platformv1.BackendNative
			})).To(Succeed())
		})
		It("refuses a change of backend in either direction, and accepts naming the default", func() {
			ns := newNS()
			infd := stubInfD(ns)
			infd.Spec.Backend = ""
			Expect(k8sClient.Create(ctx, infd)).To(Succeed())
			infd.Spec.Backend = platformv1.BackendKServe
			Expect(k8sClient.Update(ctx, infd)).To(MatchError(ContainSubstring("spec.backend cannot change")))

			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(infd), infd)).To(Succeed())
			infd.Spec.Backend = platformv1.BackendNative
			Expect(k8sClient.Update(ctx, infd)).To(Succeed())

			kserve := stubInfD(ns)
			kserve.Name = "other"
			Expect(k8sClient.Create(ctx, kserve)).To(Succeed())
			kserve.Spec.Backend = ""
			Expect(k8sClient.Update(ctx, kserve)).To(MatchError(ContainSubstring("spec.backend cannot change")))
		})
	})
})
