package controller

import (
	"context"
	"fmt"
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

// InferenceServiceGVK is the KServe kind the KServe backend renders, at the version docs/20_KSERVE_BACKEND.md pins.
var InferenceServiceGVK = schema.GroupVersionKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}

const (
	// kserveDeploymentModeAnnotation set to Standard is KServe's raw Deployment mode, which needs no Knative.
	kserveDeploymentModeAnnotation = "serving.kserve.io/deploymentMode"
	kserveDeploymentModeStandard   = "Standard"

	// kserveAutoscalerClassAnnotation set to none makes KServe create no HPA and run exactly minReplicas.
	// An LLM engine takes minutes to load, so an autoscaler that scales it to zero on idle turns the next request into a cold start.
	kserveAutoscalerClassAnnotation = "serving.kserve.io/autoscalerClass"
	kserveAutoscalerNone            = "none"

	// kserveContainerName is the name KServe requires of the predictor's serving container.
	kserveContainerName = "kserve-container"

	// kservePredictorSuffix is what KServe appends to the InferenceService name for the predictor Deployment and Service.
	kservePredictorSuffix = "-predictor"

	infdReasonKServeDisabled           = "KServeBackendDisabled"
	infdReasonInferenceServiceConflict = "InferenceServiceConflict"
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

	dep, err := r.predictorDeployment(ctx, isvc)
	if err != nil {
		return reconcile.Result{}, err
	}
	desired := infd.Status.DeepCopy()
	phase, cond := kservePhase(infd, isvc, dep)
	desired.Phase = phase
	desired.ObservedGeneration = infd.Generation
	desired.ReadyReplicas = 0
	desired.URL, _, _ = unstructured.NestedString(isvc.Object, "status", "address", "url")
	meta.SetStatusCondition(&desired.Conditions, cond)
	if dep != nil && kserveObserved(isvc) {
		desired.ReadyReplicas = dep.Status.ReadyReplicas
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

// mutateInferenceService sets only the fields this controller manages on the InferenceService.
//
// The Pod is rendered by mutateDeployment onto a scratch Deployment and moved into the predictor, so both backends run the same container, arguments, probes and GPU request.
// Fields KServe's webhook defaults, such as the cpu and memory it adds to the container's resources, keep the value that was read.
// Writing them back as unset would differ from the stored copy on every reconcile and update it forever.
func mutateInferenceService(r *InferenceDeploymentReconciler, infd *platformv1.InferenceDeployment, u *unstructured.Unstructured, queue string) {
	scratch := &appsv1.Deployment{}
	r.mutateDeployment(infd, scratch, queue)
	tpl := scratch.Spec.Template

	// KServe copies the InferenceService's labels onto the predictor Deployment and its Pods.
	// That carries the instance label the Service selects and the queue label Kueue charges.
	labels := u.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	delete(labels, kueueQueueLabel)
	for k, v := range tpl.Labels {
		labels[k] = v
	}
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
	// min equal to max with no autoscaler is a fixed count, so KServe never scales the engine to zero on its own.
	pred["minReplicas"] = int64(infd.Spec.Replicas)
	pred["maxReplicas"] = int64(infd.Spec.Replicas)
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

	c := tpl.Spec.Containers[0]
	c.Name = kserveContainerName
	// The CRD defaults a port's protocol to TCP, so it is written as stored rather than read back as a change.
	for i := range c.Ports {
		if c.Ports[i].Protocol == "" {
			c.Ports[i].Protocol = corev1.ProtocolTCP
		}
	}
	container := toUnstructured(&c)
	container["resources"] = mergeGPUResources(pred, c.Resources)
	pred["containers"] = []any{container}
	// A spec.predictor.model is never rendered: KServe treats a model without storageUri as multi-model and injects its puller.
	delete(pred, "model")
	_ = unstructured.SetNestedMap(u.Object, pred, "spec", "predictor")
}

// mergeGPUResources keeps every resource the stored container has except the GPU, which comes from the rendering.
func mergeGPUResources(pred map[string]any, want corev1.ResourceRequirements) map[string]any {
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
			for k, v := range s {
				m[k] = v
			}
		}
		delete(m, string(nvidiaGPUResource))
		var list corev1.ResourceList
		if side == "requests" {
			list = want.Requests
		} else {
			list = want.Limits
		}
		if q, ok := list[nvidiaGPUResource]; ok {
			m[string(nvidiaGPUResource)] = q.String()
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
	switch err := r.Get(ctx, key, &dep); {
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

// kserveObserved reports whether KServe has reconciled the InferenceService's current generation.
func kserveObserved(isvc *unstructured.Unstructured) bool {
	obs, _, _ := unstructured.NestedInt64(isvc.Object, "status", "observedGeneration")
	return obs >= isvc.GetGeneration()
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
// A Deployment KServe has not yet rewritten for the current generation is never judged, because its replicas belong to the previous spec.
func kservePhase(infd *platformv1.InferenceDeployment, isvc *unstructured.Unstructured, dep *appsv1.Deployment) (string, metav1.Condition) {
	avail := func(status metav1.ConditionStatus, reason, msg string) metav1.Condition {
		return metav1.Condition{Type: infdCondAvailable, Status: status, Reason: reason, Message: msg, ObservedGeneration: infd.Generation}
	}
	if !kserveObserved(isvc) {
		return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout, "KServe has not observed the current InferenceService")
	}
	if reason, msg, failed := kserveFailure(isvc); failed {
		return infdPhaseDegraded, avail(metav1.ConditionFalse, reason, msg)
	}
	if dep == nil {
		return infdPhasePending, avail(metav1.ConditionFalse, infdReasonRollout, "KServe has not created the predictor Deployment")
	}
	phase, cond := computeInfDPhase(infd, dep)
	if phase == infdPhaseReady {
		if status, reason, msg := kserveCondition(isvc, "Ready"); status != string(metav1.ConditionTrue) {
			return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout,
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
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: ref.Name}}}
}
