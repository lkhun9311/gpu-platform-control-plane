package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// InferenceServiceGVK is the KServe kind the KServe backend renders, at the version docs/18_KSERVE_BACKEND.md pins.
var InferenceServiceGVK = schema.GroupVersionKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}

const (
	// kserveDeploymentModeAnnotation set to Standard is KServe's raw Deployment mode, which needs no Knative.
	kserveDeploymentModeAnnotation = "serving.kserve.io/deploymentMode"
	kserveDeploymentModeStandard   = "Standard"

	// kserveAutoscalerClassAnnotation set to none makes KServe create no HPA and run exactly minReplicas.
	// An LLM engine takes minutes to load, so an autoscaler that scales it to zero on idle turns the next request into a cold start.
	kserveAutoscalerClassAnnotation = "serving.kserve.io/autoscalerClass"
	kserveAutoscalerNone            = "none"

	// kserveVisibilityLabel set to cluster-local is what KServe v0.21.0's raw Ingress and HTTPRoute reconcilers read to create no external route.
	kserveVisibilityLabel        = "networking.kserve.io/visibility"
	kserveVisibilityClusterLocal = "cluster-local"

	// kserveContainerName is the name KServe requires of the predictor's serving container.
	kserveContainerName = "kserve-container"

	// kservePredictorSuffix is what KServe appends to the InferenceService name for the predictor Deployment and Service.
	kservePredictorSuffix = "-predictor"

	infdReasonKServeDisabled           = "KServeBackendDisabled"
	infdReasonInferenceServiceConflict = "InferenceServiceConflict"
	// infdReasonPredictorConflict is a Deployment or Service already holding the <name>-predictor name KServe derives, such as a native InferenceDeployment called that.
	infdReasonPredictorConflict = "PredictorNameConflict"
	// infdReasonKServeFailed prefixes the reason KServe gives in modelStatus.lastFailureInfo, so the cause stays readable on our object.
	infdReasonKServeFailed = "KServe"
)

// kserveBackend reports whether the spec asks for the KServe backend.
func kserveBackend(infd *platformv1.InferenceDeployment) bool {
	return infd.Spec.Backend == platformv1.BackendKServe
}

// newInferenceService is an empty InferenceService the client can read into.
// It is unstructured so the controller does not import KServe's Go module, whose Knative and Kubernetes pins would then decide ours.
func newInferenceService() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(InferenceServiceGVK)
	return u
}

// reconcileKServe renders the KServe backend and maps its status back.
// svcConflict is the native path's answer for the same-name Service, which both backends route through.
func (r *InferenceDeploymentReconciler) reconcileKServe(ctx context.Context, infd *platformv1.InferenceDeployment, req reconcile.Request, svcConflict bool) (reconcile.Result, error) {
	log := logf.FromContext(ctx)
	if !r.KServeEnabled {
		// Nothing renders a KServe object on a manager started without the flag, because it would not watch what it made.
		return r.refuse(ctx, infd, svcConflict, infdReasonKServeDisabled,
			"the controller was started without --enable-kserve-backend, so it renders nothing for backend KServe")
	}
	if conflict, err := r.ownedConflict(ctx, r.Client, infd, newInferenceService()); err != nil {
		return reconcile.Result{}, fmt.Errorf("check inferenceservice ownership %s/%s: %w", infd.Namespace, infd.Name, err)
	} else if conflict {
		return r.refuse(ctx, infd, svcConflict, infdReasonInferenceServiceConflict,
			"an InferenceService of the same name is not owned by this InferenceDeployment")
	}
	if conflict, err := r.predictorNameConflict(ctx, infd); err != nil {
		return reconcile.Result{}, err
	} else if conflict {
		return r.refuse(ctx, infd, svcConflict, infdReasonPredictorConflict,
			"a Deployment or Service named "+infd.Name+kservePredictorSuffix+" belongs to something other than this deployment's InferenceService, and KServe would write over it")
	}
	queue, claimants, err := r.servingQueue(ctx, infd.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	// The same refusal as the native path, because the queue label decides whose budget KServe's Pods spend.
	if len(claimants) > 1 {
		return r.refuse(ctx, infd, svcConflict, infdReasonQuotaPolicyAmbiguous,
			fmt.Sprintf("%d GPUQuotaPolicy objects claim namespace %s with trainingQuota: %s. "+
				"Which LocalQueue this deployment's serving Pods are charged against would be decided by List order, so none is chosen",
				len(claimants), infd.Namespace, strings.Join(claimants, ", ")))
	}
	isvc, conflict, err := syncOwnedChild(ctx, r.Client, r.apiReader(), r.Scheme, infd, req.NamespacedName, true,
		newInferenceService,
		func(u *unstructured.Unstructured, _ bool) { mutateInferenceService(r, infd, u, queue) })
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("sync inferenceservice %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	if conflict {
		return r.refuse(ctx, infd, svcConflict, infdReasonInferenceServiceConflict,
			"an InferenceService of the same name is not owned by this InferenceDeployment")
	}
	if svcConflict {
		log.Info("Service exists and is not owned by this InferenceDeployment; refusing to adopt", "name", infd.Name)
		return r.markDegraded(ctx, infd, infdReasonServiceConflict, serviceConflictMessage)
	}
	// The gateway routes to <name>.<namespace>.svc on both backends, so the same Service selects KServe's Pods by the instance label the InferenceService carries to them.
	_, conflict, err = syncOwnedChild(ctx, r.Client, r.apiReader(), r.Scheme, infd, req.NamespacedName, true,
		func() *corev1.Service { return &corev1.Service{} },
		func(svc *corev1.Service, _ bool) { r.mutateService(infd, svc) })
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("sync service %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	if conflict {
		log.Info("Service exists and is not owned by this InferenceDeployment; refusing to adopt", "name", infd.Name)
		return r.markDegraded(ctx, infd, infdReasonServiceConflict, serviceConflictMessage)
	}

	// Both are read around the cache, the InferenceService first.
	// KServe writes the predictor Deployment before it records the generation it observed, so a Deployment read after that status is at least as new as what the status describes.
	// Through two informers the cache could pair a current status with the previous spec's converged Deployment, and certify old Pods at the new generation.
	fresh := newInferenceService()
	if err := r.apiReader().Get(ctx, req.NamespacedName, fresh); err != nil {
		return reconcile.Result{}, fmt.Errorf("re-read inferenceservice %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	if fresh.GetUID() != isvc.GetUID() {
		return reconcile.Result{}, fmt.Errorf("inferenceservice %s/%s was replaced during the reconcile", infd.Namespace, infd.Name)
	}
	isvc = fresh
	dep, err := r.predictorDeployment(ctx, isvc)
	if err != nil {
		return reconcile.Result{}, err
	}
	// KServe's own observedGeneration cannot say whether the predictor runs the current spec, so the predictor's template is compared with the rendering itself.
	rendered := dep != nil && predictorRendered(r, infd, dep, queue)
	desired := infd.Status.DeepCopy()
	phase, cond := kservePhase(infd, isvc, dep, rendered)
	desired.Phase = phase
	desired.ObservedGeneration = infd.Generation
	desired.ReadyReplicas = 0
	if dep != nil {
		// Old Pods still serve during a rollout, so their count is reported as on native.
		desired.ReadyReplicas = dep.Status.ReadyReplicas
	}
	desired.URL, _, _ = unstructured.NestedString(isvc.Object, "status", "address", "url")
	meta.SetStatusCondition(&desired.Conditions, cond)
	if rendered {
		mode, admitCond := admissionInForce(infd, dep)
		setAdmissionStatus(desired, infd, mode, admitCond)
		setEngineStatus(desired, infd, engineInForce(infd, dep))
	} else {
		pending := "KServe has not rolled out the current InferenceService"
		setAdmissionStatus(desired, infd, platformv1.AdmissionModeOff, metav1.Condition{Type: infdCondAdmissionInForce,
			Status: metav1.ConditionFalse, Reason: infdReasonRollout, Message: pending, ObservedGeneration: infd.Generation})
		setEngineStatus(desired, infd, metav1.Condition{Type: platformv1.ConditionEngineInForce, Status: metav1.ConditionFalse,
			Reason: infdReasonEngineRollout, Message: pending, ObservedGeneration: infd.Generation})
	}
	if !equality.Semantic.DeepEqual(infd.Status, *desired) {
		infd.Status = *desired
		if err := r.Status().Update(ctx, infd); err != nil {
			return reconcile.Result{}, fmt.Errorf("update inferencedeployment status %s/%s: %w", infd.Namespace, infd.Name, err)
		}
		log.Info("Updated InferenceDeployment status", "name", infd.Name, "phase", phase, "backend", platformv1.BackendKServe)
	}
	return reconcile.Result{}, nil
}

// setPredictorReplicas writes a fixed replica count into a predictor.
func setPredictorReplicas(pred map[string]any, n int32) {
	// min equal to max with no autoscaler is a fixed count, so KServe never scales the engine to zero on its own.
	pred["minReplicas"] = int64(n)
	// KServe's webhook decodes maxReplicas into an int with omitempty, so a zero is stored as absent.
	// Written back as zero it would differ from the stored copy on every reconcile, and with no autoscaler minReplicas alone sets the count.
	if n > 0 {
		pred["maxReplicas"] = int64(n)
	} else {
		delete(pred, "maxReplicas")
	}
}

// shrinkRefusedKServe is shrinkRefused for the InferenceService of the KServe backend.
func (r *InferenceDeploymentReconciler) shrinkRefusedKServe(ctx context.Context, infd *platformv1.InferenceDeployment) error {
	// Without the flag the manager does not watch InferenceServices, and the cluster may not have the type.
	if !r.KServeEnabled {
		return nil
	}
	isvc := newInferenceService()
	if err := r.Get(ctx, client.ObjectKeyFromObject(infd), isvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	if owned, err := controlledBy(isvc, infd, r.Scheme); err != nil || !owned {
		return err
	}
	pred, ok, err := unstructured.NestedMap(isvc.Object, "spec", "predictor")
	if err != nil || !ok {
		return err
	}
	if have, ok, err := unstructured.NestedInt64(pred, "minReplicas"); err != nil || !ok || have <= int64(infd.Spec.Replicas) {
		return err
	}
	base := isvc.DeepCopy()
	setPredictorReplicas(pred, infd.Spec.Replicas)
	if err := unstructured.SetNestedMap(isvc.Object, pred, "spec", "predictor"); err != nil {
		return err
	}
	if err := r.Patch(ctx, isvc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("scale down refused inferenceservice %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	return nil
}

// mutateInferenceService sets only the fields this controller manages on the InferenceService.
//
// The Pod is rendered by mutateDeployment onto a scratch Deployment and moved into the predictor, so both backends run the same container, arguments, probes and GPU request.
// Fields KServe's webhook defaults, such as the cpu and memory it adds to the container's resources, keep the value that was read.
// Writing them back as unset would differ from the stored copy on every reconcile and update it forever.
func mutateInferenceService(r *InferenceDeploymentReconciler, infd *platformv1.InferenceDeployment, u *unstructured.Unstructured, queue string) {
	scratch := &appsv1.Deployment{}
	r.mutateDeployment(infd, scratch, queue, engineCache{})
	tpl := scratch.Spec.Template

	// KServe copies the InferenceService's labels onto the predictor Deployment and its Pods.
	// That carries the instance label the Service selects and the queue label Kueue charges.
	labels := u.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	delete(labels, kueueQueueLabel)
	maps.Copy(labels, tpl.Labels)
	// cluster-local keeps KServe from creating an Ingress or HTTPRoute for the predictor whatever the cluster's ingress configuration says.
	// An external route would reach the model around the gateway, and with it around authentication, rate limits and the usage ledger.
	labels[kserveVisibilityLabel] = kserveVisibilityClusterLocal
	u.SetLabels(labels)
	annotations := u.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[kserveDeploymentModeAnnotation] = kserveDeploymentModeStandard
	annotations[kserveAutoscalerClassAnnotation] = kserveAutoscalerNone
	u.SetAnnotations(annotations)

	pred := map[string]any{}
	if p, ok, _ := unstructured.NestedMap(u.Object, "spec", "predictor"); ok {
		pred = p
	}
	storedAnnotations, _ := pred["annotations"].(map[string]any)
	_, hasRenderedEngine := storedAnnotations[renderedEngineAnnotation]
	_, hasRenderedAdmission := storedAnnotations[admissionAnnotation]
	// Engine-sized memory is residue only while stored engine markers prove this reconcile is removing an engine rendering.
	engineResidue := infd.Spec.Engine == nil && (hasRenderedEngine || hasRenderedAdmission)
	setPredictorReplicas(pred, infd.Spec.Replicas)
	// The engine's template annotations reach the Pod, where engineInForce reads the admission it was rendered for.
	if len(tpl.Annotations) > 0 {
		ann := map[string]any{}
		for k, v := range tpl.Annotations {
			ann[k] = v
		}
		pred["annotations"] = ann
	} else {
		delete(pred, "annotations")
	}
	// The engine renders Recreate, so a capped and an uncapped engine never serve at once; KServe honours the same strategy.
	if scratch.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		pred["deploymentStrategy"] = map[string]any{"type": string(appsv1.RecreateDeploymentStrategyType)}
	} else {
		delete(pred, "deploymentStrategy")
	}
	setOrDelete(pred, "volumes", toUnstructuredList(tpl.Spec.Volumes))
	setOrDelete(pred, "tolerations", toUnstructuredList(tpl.Spec.Tolerations))
	if tpl.Spec.Affinity != nil {
		pred["affinity"] = toUnstructured(tpl.Spec.Affinity)
	} else {
		delete(pred, "affinity")
	}
	// The container below carries the drain's preStop sleep, and the sleep runs inside the Pod's grace period.
	// Without the longer grace the template sets beside it, the default 30s ends with the sleep and the server is
	// killed with no time to finish its requests.
	if g := tpl.Spec.TerminationGracePeriodSeconds; g != nil {
		pred["terminationGracePeriodSeconds"] = *g
	} else {
		delete(pred, "terminationGracePeriodSeconds")
	}

	c := tpl.Spec.Containers[0]
	c.Name = kserveContainerName
	// The CRD defaults a port's protocol to TCP, so it is written as stored rather than read back as a change.
	for i := range c.Ports {
		if c.Ports[i].Protocol == "" {
			c.Ports[i].Protocol = corev1.ProtocolTCP
		}
	}
	container := toUnstructured(&c)
	container["resources"] = mergeGPUResources(pred, c.Resources, engineResidue)
	pred["containers"] = []any{container}
	// A spec.predictor.model is never rendered: KServe treats a model without storageUri as multi-model and injects its puller.
	delete(pred, "model")
	_ = unstructured.SetNestedMap(u.Object, pred, "spec", "predictor")
}

// mergeGPUResources takes every resource the rendering sets, the GPU and the engine's memory among them.
// It keeps a stored resource only where the rendering names none, so what KServe's webhook defaulted is not written back
// on every reconcile, and a webhook default never stands in for a resource the rendering chose.
func mergeGPUResources(pred map[string]any, want corev1.ResourceRequirements, engineResidue bool) map[string]any {
	stored := map[string]any{}
	if cs, ok := pred["containers"].([]any); ok && len(cs) > 0 {
		if c, ok := cs[0].(map[string]any); ok {
			if r, ok := c["resources"].(map[string]any); ok {
				stored = r
			}
		}
	}
	out := map[string]any{}
	for _, side := range []string{"requests", "limits"} {
		m := map[string]any{}
		if s, ok := stored[side].(map[string]any); ok {
			maps.Copy(m, s)
		}
		// The GPU is always the rendering's, even when a rendering sets none, so a stored GPU never survives it.
		delete(m, string(nvidiaGPUResource))
		// An engine-sized value is controller residue only on the marked transition, while the same value without a marker may be a webhook default that must remain stable.
		if engineResidue {
			engineMemory := engineMemoryRequest
			if side == "limits" {
				engineMemory = engineMemoryLimit
			}
			if m["memory"] == engineMemory.String() {
				delete(m, "memory")
			}
		}
		var list corev1.ResourceList
		if side == "requests" {
			list = want.Requests
		} else {
			list = want.Limits
		}
		for name, q := range list {
			m[string(name)] = q.String()
		}
		if len(m) > 0 {
			out[side] = m
		}
	}
	return out
}

// setOrDelete sets key to v, or removes it when v is empty, so an unset field is absent rather than an empty list the API server would store.
func setOrDelete(m map[string]any, key string, v []any) {
	if len(v) == 0 {
		delete(m, key)
		return
	}
	m[key] = v
}

// toUnstructured converts a typed API value to the map the unstructured client writes.
// The converter yields int64 for integer fields, which is what a read returns, so a stored copy compares equal.
func toUnstructured(v any) map[string]any {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(v)
	if err != nil {
		// Every value passed here is a core API type, which always converts.
		panic(fmt.Sprintf("convert %T to unstructured: %v", v, err))
	}
	return m
}

// toUnstructuredList converts a list of typed API values.
func toUnstructuredList[T any](in []T) []any {
	out := make([]any, 0, len(in))
	for i := range in {
		out = append(out, toUnstructured(&in[i]))
	}
	return out
}

// predictorDeployment is the Deployment KServe made for the InferenceService, or nil when there is none it controls.
// A Deployment of that name controlled by anything else is not KServe's rollout of ours and is not read as one.
func (r *InferenceDeploymentReconciler) predictorDeployment(ctx context.Context, isvc *unstructured.Unstructured) (*appsv1.Deployment, error) {
	var dep appsv1.Deployment
	key := types.NamespacedName{Namespace: isvc.GetNamespace(), Name: isvc.GetName() + kservePredictorSuffix}
	switch err := r.apiReader().Get(ctx, key, &dep); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("get predictor deployment %s: %w", key, err)
	}
	ref := metav1.GetControllerOf(&dep)
	if ref == nil || ref.UID != isvc.GetUID() || ref.Kind != InferenceServiceGVK.Kind {
		return nil, nil
	}
	return &dep, nil
}

// predictorRendered reports whether the predictor Deployment's template is the current rendering: its replicas, the container's image and arguments, and the template annotations the engine sets.
//
// The InferenceService's status.observedGeneration cannot answer this.
// In Standard mode KServe v0.21.0 copies the predictor Deployment's observedGeneration into it, a counter of another object that drifts from the InferenceService's own generation.
// Compared with the InferenceService's generation it could stay behind forever, or run ahead and certify a Deployment still on the previous spec.
//
// Every field the rendering sets on the Pod is compared, except what KServe adds around it: its own labels and annotations, and the cpu and memory its webhook defaults.
func predictorRendered(r *InferenceDeploymentReconciler, infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, queue string) bool {
	scratch := &appsv1.Deployment{}
	r.mutateDeployment(infd, scratch, queue, engineCache{})
	want := scratch.Spec.Template
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas != infd.Spec.Replicas {
		return false
	}
	var got *corev1.Container
	for i := range dep.Spec.Template.Spec.Containers {
		if dep.Spec.Template.Spec.Containers[i].Name == kserveContainerName {
			got = &dep.Spec.Template.Spec.Containers[i]
		}
	}
	wc := want.Spec.Containers[0]
	if got == nil || got.Image != wc.Image || !slices.Equal(got.Args, wc.Args) ||
		!equality.Semantic.DeepEqual(got.VolumeMounts, wc.VolumeMounts) ||
		!probeRendered(got.ReadinessProbe, wc.ReadinessProbe) ||
		!probeRendered(got.LivenessProbe, wc.LivenessProbe) ||
		!probeRendered(got.StartupProbe, wc.StartupProbe) {
		return false
	}
	if len(got.Ports) != len(wc.Ports) {
		return false
	}
	for i := range wc.Ports {
		if got.Ports[i].Name != wc.Ports[i].Name || got.Ports[i].ContainerPort != wc.Ports[i].ContainerPort {
			return false
		}
	}
	for _, side := range []corev1.ResourceList{got.Resources.Requests, got.Resources.Limits} {
		w := wc.Resources.Limits[nvidiaGPUResource]
		if g := side[nvidiaGPUResource]; g.Cmp(w) != 0 {
			return false
		}
	}
	for _, k := range []string{instanceLabel, kueueQueueLabel} {
		if want.Labels[k] != dep.Spec.Template.Labels[k] {
			return false
		}
	}
	gs := dep.Spec.Template.Spec
	// A predictor still on the default grace would be killed at the end of its drain, so it is not the rendering.
	if w := want.Spec.TerminationGracePeriodSeconds; w != nil &&
		(gs.TerminationGracePeriodSeconds == nil || *gs.TerminationGracePeriodSeconds != *w) {
		return false
	}
	if !equality.Semantic.DeepEqual(gs.Tolerations, want.Spec.Tolerations) || !equality.Semantic.DeepEqual(gs.Affinity, want.Spec.Affinity) {
		return false
	}
	// KServe adds volumes of its own, so each rendered volume must be present rather than the lists equal.
	for _, v := range want.Spec.Volumes {
		if !slices.ContainsFunc(gs.Volumes, func(g corev1.Volume) bool { return equality.Semantic.DeepEqual(g, v) }) {
			return false
		}
	}
	for _, k := range []string{admissionAnnotation, renderedEngineAnnotation} {
		w, wok := want.Annotations[k]
		g, gok := dep.Spec.Template.Annotations[k]
		if wok != gok || w != g {
			return false
		}
	}
	return true
}

// probeRendered reports whether a stored probe is the rendered one.
// The API server fills in a probe's unset timings and scheme, so only what the rendering sets is compared.
func probeRendered(got, want *corev1.Probe) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	if (got.HTTPGet == nil) != (want.HTTPGet == nil) {
		return false
	}
	if want.HTTPGet != nil && (got.HTTPGet.Path != want.HTTPGet.Path || got.HTTPGet.Port != want.HTTPGet.Port) {
		return false
	}
	return (want.PeriodSeconds == 0 || got.PeriodSeconds == want.PeriodSeconds) &&
		(want.FailureThreshold == 0 || got.FailureThreshold == want.FailureThreshold)
}

// predictorNameConflict reports a Deployment or Service named <name>-predictor that is not controlled by this deployment's InferenceService.
// KServe derives those names and writes to whatever holds them, so a native InferenceDeployment called <name>-predictor would be taken over.
// Before the InferenceService exists any holder is foreign, including one left by a deleted InferenceService the collector has not reached yet; the refusal is retried.
func (r *InferenceDeploymentReconciler) predictorNameConflict(ctx context.Context, infd *platformv1.InferenceDeployment) (bool, error) {
	isvc := newInferenceService()
	key := types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name}
	if err := r.apiReader().Get(ctx, key, isvc); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("get inferenceservice %s: %w", key, err)
	}
	pkey := types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name + kservePredictorSuffix}
	for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}} {
		switch err := r.apiReader().Get(ctx, pkey, obj); {
		case apierrors.IsNotFound(err):
			continue
		case err != nil:
			return false, fmt.Errorf("get %s %T: %w", pkey, obj, err)
		}
		ref := metav1.GetControllerOf(obj)
		if ref == nil || ref.Kind != InferenceServiceGVK.Kind || ref.Name != infd.Name || isvc.GetUID() == "" || ref.UID != isvc.GetUID() {
			return true, nil
		}
	}
	return false, nil
}

// kserveCondition returns the status, reason and message of one InferenceService condition, or empty strings when absent.
func kserveCondition(isvc *unstructured.Unstructured, condType string) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(isvc.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || m["type"] != condType {
			continue
		}
		status, _ = m["status"].(string)
		reason, _ = m["reason"].(string)
		message, _ = m["message"].(string)
		return status, reason, message
	}
	return "", "", ""
}

// kserveFailure returns the reason and message KServe gives for a model it has stopped trying to load, or false.
// lastFailureInfo alone is not a failure: KServe also fills it while it waits, and clears the transition once the wait ends.
func kserveFailure(isvc *unstructured.Unstructured) (string, string, bool) {
	transition, _, _ := unstructured.NestedString(isvc.Object, "status", "modelStatus", "transitionStatus")
	active, _, _ := unstructured.NestedString(isvc.Object, "status", "modelStatus", "states", "activeModelState")
	if transition != "BlockedByFailedLoad" && transition != "InvalidSpec" && active != "FailedToLoad" {
		return "", "", false
	}
	reason, _, _ := unstructured.NestedString(isvc.Object, "status", "modelStatus", "lastFailureInfo", "reason")
	msg, _, _ := unstructured.NestedString(isvc.Object, "status", "modelStatus", "lastFailureInfo", "message")
	if reason == "" {
		reason = transition
	}
	return infdReasonKServeFailed + reason, msg, true
}

// kservePhase maps KServe's status back onto the phase and Available condition the native backend reports.
//
// The predictor Deployment is judged by computeInfDPhase, the native ladder, so Ready means the same on both backends: every replica updated and ready, none left over.
// KServe's own Ready is required on top, because it also covers what KServe adds around the Deployment.
// A Deployment whose template is not the current rendering is never judged, because its replicas belong to the previous spec.
func kservePhase(infd *platformv1.InferenceDeployment, isvc *unstructured.Unstructured, dep *appsv1.Deployment, rendered bool) (string, metav1.Condition) {
	unavailable := func(reason, msg string) metav1.Condition {
		return metav1.Condition{Type: infdCondAvailable, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: infd.Generation}
	}
	if reason, msg, failed := kserveFailure(isvc); failed {
		return infdPhaseDegraded, unavailable(reason, msg)
	}
	if dep == nil {
		return infdPhasePending, unavailable(infdReasonRollout, "KServe has not created the predictor Deployment")
	}
	if !rendered {
		return infdPhaseProgressing, unavailable(infdReasonRollout, "KServe has not yet written the current rendering into the predictor Deployment")
	}
	phase, cond := computeInfDPhase(infd, dep)
	if phase == infdPhaseReady {
		if status, reason, msg := kserveCondition(isvc, "Ready"); status != string(metav1.ConditionTrue) {
			return infdPhaseProgressing, unavailable(infdReasonRollout,
				fmt.Sprintf("the predictor Deployment converged and KServe reports Ready=%q: %s %s", status, reason, msg))
		}
	}
	return phase, cond
}

// mapPredictorToInferenceDeployment enqueues the InferenceDeployment behind a Deployment KServe controls.
// KServe updates the InferenceService's conditions on availability, not on every replica count, so a scale that keeps the Deployment available would otherwise never reach status.
// The InferenceService carries the InferenceDeployment's name, so the request is that name.
func mapPredictorToInferenceDeployment(_ context.Context, obj client.Object) []reconcile.Request {
	ref := metav1.GetControllerOf(obj)
	if ref == nil || ref.Kind != InferenceServiceGVK.Kind {
		return nil
	}
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil || gv.Group != InferenceServiceGVK.Group {
		return nil
	}
	return []reconcile.Request{{Namespace: obj.GetNamespace(), Name: ref.Name}}
}
