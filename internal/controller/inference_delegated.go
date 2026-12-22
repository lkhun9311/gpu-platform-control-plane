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
	"fmt"
	"maps"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// InferencePoolGVK is the Gateway API inference extension kind delegated routing renders, at the version hack/gie-epp/versions.env pins.
var InferencePoolGVK = schema.GroupVersionKind{Group: "inference.networking.k8s.io", Version: "v1", Kind: "InferencePool"}

// DefaultEndpointPickerImage is the llm-d router v1.1.0 endpoint picker, the release whose flags and plugin configuration pickerDeployment renders.
// hack/gie-epp/versions.env pins the same digest, and a test keeps the two equal.
const DefaultEndpointPickerImage = "ghcr.io/llm-d/llm-d-router-endpoint-picker@sha256:66cac0fba6de24a582e3cc8b1bd5d4b803da8dbfcb78aec08fb1192faff60940"

const (
	// endpointPickerClusterRole is config/rbac/endpoint_picker_role.yaml under the prefix every overlay gives it.
	// The manager may bind this one role by name, so a picker's grant is fixed at install time and not written by the controller.
	endpointPickerClusterRole = "gpu-platform-control-plane-endpoint-picker"

	// endpointPickerAppName is the picker Pods' app.kubernetes.io/name, which the tenant bundle's NetworkPolicies select.
	endpointPickerAppName = "endpoint-picker"

	// endpointPickerForLabel names the deployment a picker serves.
	// It is not the instance label: the serving Service selects on that alone, so a picker carrying one could be sent inference requests.
	endpointPickerForLabel = "platform.lkhun9311.github.io/endpoint-picker-for"

	pickerExtProcPort = int32(9002)
	pickerHealthPort  = int32(9003)
	pickerMetricsPort = int32(9090)

	// delegatedResync is how often a delegated deployment is read again.
	// Nothing watches InferencePools, ServiceAccounts or RoleBindings, because a watch needs a cluster-wide list of each and stalls the manager where the InferencePool kind is absent.
	// So this bounds how long an edit to one of them, or a newly installed InferencePool CRD, goes unnoticed.
	delegatedResync = time.Minute
	// delegatedRetry is how soon a failed write is tried again.
	delegatedRetry = 10 * time.Second
	// delegatedRemovalPoll is how soon a pool that is still terminating is read again.
	delegatedRemovalPoll = 5 * time.Second

	reasonPickerReady        = "PickerReady"
	reasonPickerRollingOut   = "PickerRollingOut"
	reasonPickerNotReady     = "PickerNotReady"
	reasonPoolCRDMissing     = "InferencePoolCRDMissing"
	reasonDelegatedConflict  = platformv1.ReasonDelegatedRoutingConflict
	reasonDelegatedSyncError = "SyncFailed"
	reasonDelegatedRemoving  = "Removing"
	reasonEnginesRollingOut  = "EnginesRollingOut"
)

// pickerConfig is the plugin set llm-d's v1.1.0 charts install by default: queue depth, KV-cache use and prefix-cache affinity.
// It is passed as text, so a picker needs no ConfigMap and the manager no right to write one.
const pickerConfig = `apiVersion: llm-d.ai/v1
kind: EndpointPickerConfig
plugins:
- type: queue-scorer
- type: kv-cache-utilization-scorer
- type: prefix-cache-scorer
- type: metrics-data-source
  parameters:
    scheme: "http"
    path: "/metrics"
- type: core-metrics-extractor
schedulingProfiles:
- name: default
  plugins:
  - pluginRef: queue-scorer
    weight: 2
  - pluginRef: kv-cache-utilization-scorer
    weight: 2
  - pluginRef: prefix-cache-scorer
    weight: 3
`

// liveClient reads around the informer cache and writes through the client.
// A cached read of a ServiceAccount or a RoleBinding would start an informer, which needs a list and watch the manager is not granted.
type liveClient struct {
	client.Client
	reader client.Reader
}

// Get reads from the API server.
func (c liveClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

// delegatedConflictError is a name delegated routing needs and something else holds.
type delegatedConflictError struct {
	kind, name string
	// cleanup is why the pool that names it could not be deleted, when it could not.
	cleanup error
}

func (e *delegatedConflictError) Error() string {
	msg := fmt.Sprintf("%s %s exists and is not owned by this InferenceDeployment", e.kind, e.name)
	if e.cleanup != nil {
		msg += "; its InferencePool could not be deleted: " + e.cleanup.Error()
	}
	return msg
}

// errPoolCRDMissing is a cluster that does not serve InferencePools.
var errPoolCRDMissing = errors.New("the cluster does not serve InferencePool " + InferencePoolGVK.GroupVersion().String() +
	"; install the Gateway API inference extension's CRD, and this is retried every minute")

// delegatedTerminatingError is one of our own objects that is still being deleted, as when the mode comes back on before a finalizer let the old pool go.
// Updating it would not keep it, so it is neither ready nor replaceable until it is gone.
type delegatedTerminatingError struct{ kind, name string }

func (e *delegatedTerminatingError) Error() string {
	return fmt.Sprintf("%s %s is still being deleted, and is made again once it is gone", e.kind, e.name)
}

// errEnginesOnOldPort is a deployment turned to Delegated while some of its engines still serve another port than spec.port.
// The Service finds each engine's port by name, but a pool names one number, and the picker would send requests to engines that do not serve it.
var errEnginesOnOldPort = errors.New("some engines still serve the port of an earlier spec; the InferencePool names the new port once they are gone")

// newInferencePool is an empty InferencePool the client can read into.
// It is unstructured so the controller does not import the extension's Go module, whose Kubernetes pins would then decide ours.
func newInferencePool() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(InferencePoolGVK)
	return u
}

// noSuchKind reports a kind the API server does not serve.
func noSuchKind(err error) bool {
	var kind *meta.NoKindMatchError
	var res *meta.NoResourceMatchError
	return errors.As(err, &kind) || errors.As(err, &res)
}

// reconcileDelegatedRouting renders the InferencePool and its endpoint picker while the spec asks for them, and removes them once it does not.
//
// It writes only its own condition, so nothing that goes wrong here changes what the status says of the engines.
// The duration is when to look again, and zero is no need to.
func (r *InferenceDeploymentReconciler) reconcileDelegatedRouting(ctx context.Context, infd *platformv1.InferenceDeployment) (time.Duration, error) {
	// Children of a deployment being deleted are the garbage collector's, and creating one now would race it.
	if !infd.DeletionTimestamp.IsZero() {
		return 0, nil
	}
	recorded := meta.FindStatusCondition(infd.Status.Conditions, platformv1.ConditionDelegatedRoutingReady) != nil
	c := liveClient{Client: r.Client, reader: r.apiReader()}
	if infd.Spec.EndpointSelection != platformv1.EndpointSelectionDelegated {
		// The condition is written before the first create and removed after the last delete, so its absence means there is nothing to remove.
		if !recorded {
			return 0, nil
		}
		// Recorded before the first delete, so a mode turned on again waits for a new picker instead of asking one that is being removed.
		if err := r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) {
			st.EndpointSelection, st.EndpointPickerServiceUID, st.EngineServiceUID = "", "", ""
		}); err != nil {
			return 0, err
		}
		gone, err := r.removeDelegatedRouting(ctx, c, infd)
		switch {
		case err != nil:
			return 0, errors.Join(err, r.delegatedNotReady(ctx, infd, reasonDelegatedSyncError, err.Error()))
		case !gone:
			return delegatedRemovalPoll, r.delegatedNotReady(ctx, infd, reasonDelegatedRemoving,
				"waiting for the InferencePool to go before its endpoint picker does")
		}
		return 0, r.clearDelegatedCondition(ctx, infd)
	}

	if !recorded {
		if err := r.delegatedNotReady(ctx, infd, reasonPickerNotReady, "rendering the InferencePool and its endpoint picker"); err != nil {
			return 0, err
		}
	}
	// First, because the gateway refuses every pick while this is behind, and nothing below has to succeed for it to be right.
	if err := r.recordEngineService(ctx, c, infd); err != nil {
		return 0, err
	}
	picker, err := r.syncDelegatedRouting(ctx, c, infd)
	var conflict *delegatedConflictError
	var terminating *delegatedTerminatingError
	switch {
	case errors.As(err, &conflict):
		// The reason stays the conflict whatever else went wrong, because on this reason and no other the gateway sends the picker no prompts.
		if err := r.delegatedNotReady(ctx, infd, reasonDelegatedConflict, err.Error()); err != nil || conflict.cleanup == nil {
			return delegatedResync, err
		}
		return 0, conflict.cleanup
	case errors.Is(err, errPoolCRDMissing):
		return delegatedResync, r.delegatedNotReady(ctx, infd, reasonPoolCRDMissing, errPoolCRDMissing.Error())
	case errors.Is(err, errEnginesOnOldPort):
		return delegatedRemovalPoll, r.delegatedNotReady(ctx, infd, reasonEnginesRollingOut, errEnginesOnOldPort.Error())
	case errors.As(err, &terminating):
		return delegatedRemovalPoll, r.delegatedNotReady(ctx, infd, reasonDelegatedRemoving, terminating.Error())
	case err != nil:
		return 0, errors.Join(err, r.delegatedNotReady(ctx, infd, reasonDelegatedSyncError, err.Error()))
	}
	status, reason, msg := pickerState(picker)
	return delegatedResync, r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) {
		// Set once and not taken back here: a picker that fails later leaves requests refused, never handed to the Service.
		if status == metav1.ConditionTrue {
			st.EndpointSelection = platformv1.EndpointSelectionDelegated
		}
		meta.SetStatusCondition(&st.Conditions, delegatedConditionFor(infd, status, reason, msg))
	})
}

// recordEngineService records which serving Service is this deployment's own, or none while something else holds the name.
func (r *InferenceDeploymentReconciler) recordEngineService(ctx context.Context, c client.Client, infd *platformv1.InferenceDeployment) error {
	var svc corev1.Service
	var uid types.UID
	switch err := c.Get(ctx, client.ObjectKeyFromObject(infd), &svc); {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("get the serving service %s/%s: %w", infd.Namespace, infd.Name, err)
	default:
		owned, err := controlledBy(&svc, infd, r.Scheme)
		if err != nil {
			return err
		}
		if owned {
			uid = svc.UID
		}
	}
	return r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) { st.EngineServiceUID = uid })
}

// syncDelegatedRouting writes the picker's objects and then the pool that names them, and returns the picker Deployment.
//
// The pool comes last and does not outlive a conflict.
// Whoever holds the <name>-epp Service chooses the address each of the pool's requests goes to, so a pool may only name one this deployment owns.
func (r *InferenceDeploymentReconciler) syncDelegatedRouting(ctx context.Context, c client.Client, infd *platformv1.InferenceDeployment) (*appsv1.Deployment, error) {
	poolKey := client.ObjectKeyFromObject(infd)
	// Read first, so a cluster without the kind is left with no picker, which could only restart there.
	// moves is a pool that does not name the port of the current spec yet.
	pool, moves := newInferencePool(), false
	switch err := c.Get(ctx, poolKey, pool); {
	case noSuchKind(err):
		return nil, errPoolCRDMissing
	case apierrors.IsNotFound(err):
		moves = true
	case err != nil:
		return nil, fmt.Errorf("get inferencepool %s: %w", poolKey, err)
	default:
		if owned, err := controlledBy(pool, infd, r.Scheme); err != nil {
			return nil, err
		} else if !owned {
			return nil, &delegatedConflictError{kind: InferencePoolGVK.Kind, name: infd.Name}
		}
		if !pool.GetDeletionTimestamp().IsZero() {
			return nil, &delegatedTerminatingError{InferencePoolGVK.Kind, infd.Name}
		}
		moves = !poolNamesPort(pool, servingPort(infd))
	}

	dep, err := r.syncPicker(ctx, c, infd)
	if conflict, ok := errors.AsType[*delegatedConflictError](err); ok {
		if _, delErr := deleteOwnedChild(ctx, c, r.Scheme, infd, poolKey, newInferencePool()); delErr != nil {
			conflict.cleanup = delErr
		}
	}
	if err != nil {
		return nil, err
	}

	// spec.port cannot change while the mode stays on, but the mode can go off and on again before this controller looks.
	if moves {
		if err := r.enginesOnPort(ctx, infd); err != nil {
			return nil, err
		}
	}
	_, foreign, err := syncOwnedChild(ctx, c, c, r.Scheme, infd, poolKey, true, newInferencePool,
		func(u *unstructured.Unstructured, _ bool) { mutateInferencePool(infd, u) })
	switch {
	// A kind removed since the client last learnt the API answers a create with a bare 404.
	case noSuchKind(err), apierrors.IsNotFound(err):
		return nil, errPoolCRDMissing
	case err != nil:
		return nil, fmt.Errorf("sync inferencepool %s: %w", poolKey, err)
	case foreign:
		return nil, &delegatedConflictError{kind: InferencePoolGVK.Kind, name: infd.Name}
	}
	return dep, nil
}

// poolNamesPort reports whether port is the one the stored pool sends requests to.
func poolNamesPort(pool *unstructured.Unstructured, port int32) bool {
	ports, _, _ := unstructured.NestedSlice(pool.Object, "spec", "targetPorts")
	return equality.Semantic.DeepEqual(ports, []any{map[string]any{"number": int64(port)}})
}

// enginesOnPort returns errEnginesOnOldPort while a Pod the pool would select declares another port than the pool's.
func (r *InferenceDeploymentReconciler) enginesOnPort(ctx context.Context, infd *platformv1.InferenceDeployment) error {
	var pods corev1.PodList
	if err := r.apiReader().List(ctx, &pods, client.InNamespace(infd.Namespace), client.MatchingLabels(infdLabels(infd))); err != nil {
		return fmt.Errorf("list the engines of %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	port := servingPort(infd)
	for i := range pods.Items {
		// An evicted or finished Pod keeps its labels until something deletes it, and serves nothing.
		if phase := pods.Items[i].Status.Phase; phase == corev1.PodFailed || phase == corev1.PodSucceeded {
			continue
		}
		serves := func(c corev1.Container) bool {
			return slices.ContainsFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.ContainerPort == port })
		}
		if !slices.ContainsFunc(pods.Items[i].Spec.Containers, serves) {
			return errEnginesOnOldPort
		}
	}
	return nil
}

// syncPicker writes the picker's Service, its identity and its Deployment.
//
// The Service is first because the pool must go when someone else holds it, and an error on any object before it would hide that.
func (r *InferenceDeploymentReconciler) syncPicker(ctx context.Context, c client.Client, infd *platformv1.InferenceDeployment) (*appsv1.Deployment, error) {
	svc, err := syncPickerObject(ctx, r, c, infd, "Service", func() *corev1.Service { return &corev1.Service{} },
		func(svc *corev1.Service) { mutatePickerService(infd, svc) })
	if err != nil {
		return nil, err
	}
	// Recorded at once and not with the rest of the status, because a Service made again would otherwise be refused for as long as any later step fails.
	if err := r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) { st.EndpointPickerServiceUID = svc.UID }); err != nil {
		return nil, err
	}
	if _, err := syncPickerObject(ctx, r, c, infd, "ServiceAccount", func() *corev1.ServiceAccount { return &corev1.ServiceAccount{} },
		func(sa *corev1.ServiceAccount) { sa.Labels = pickerLabels(infd) }); err != nil {
		return nil, err
	}
	if _, err := syncPickerObject(ctx, r, c, infd, "RoleBinding", func() *rbacv1.RoleBinding { return &rbacv1.RoleBinding{} },
		func(rb *rbacv1.RoleBinding) { mutatePickerRoleBinding(infd, rb) }); err != nil {
		return nil, err
	}
	image := r.EndpointPickerImage
	if image == "" {
		image = DefaultEndpointPickerImage
	}
	return syncPickerObject(ctx, r, c, infd, "Deployment", func() *appsv1.Deployment { return &appsv1.Deployment{} },
		func(d *appsv1.Deployment) {
			mutatePickerDeployment(infd, d, image)
			if r.EndpointPickerVerbosity > 0 {
				c := &d.Spec.Template.Spec.Containers[0]
				c.Args = append(c.Args, fmt.Sprintf("--v=%d", r.EndpointPickerVerbosity))
			}
		})
}

// syncPickerObject syncs one <name>-epp object and names it when something else holds the name.
func syncPickerObject[T client.Object](ctx context.Context, r *InferenceDeploymentReconciler, c client.Client,
	infd *platformv1.InferenceDeployment, kind string, newObj func() T, mutate func(T)) (T, error) {
	key := pickerKeyFor(infd)
	obj, foreign, err := syncOwnedChild(ctx, c, c, r.Scheme, infd, key, true, newObj, func(o T, _ bool) { mutate(o) })
	if err != nil {
		return obj, fmt.Errorf("sync endpoint picker %s %s: %w", kind, key, err)
	}
	if foreign {
		return obj, &delegatedConflictError{kind: kind, name: key.Name}
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return obj, &delegatedTerminatingError{kind, key.Name}
	}
	return obj, nil
}

// removeDelegatedRouting deletes what syncDelegatedRouting wrote and reports whether all of it is gone.
//
// The picker outlives the pool: a gateway still holding a pool whose picker is gone refuses every request.
func (r *InferenceDeploymentReconciler) removeDelegatedRouting(ctx context.Context, c client.Client, infd *platformv1.InferenceDeployment) (bool, error) {
	poolKey := client.ObjectKeyFromObject(infd)
	deleted, err := deleteOwnedChild(ctx, c, r.Scheme, infd, poolKey, newInferencePool())
	if err != nil && !noSuchKind(err) {
		return false, fmt.Errorf("remove inferencepool: %w", err)
	}
	if deleted {
		// An accepted delete is not a finished one while a finalizer holds the object.
		switch err := c.Get(ctx, poolKey, newInferencePool()); {
		case err == nil:
			return false, nil
		case !apierrors.IsNotFound(err) && !noSuchKind(err):
			return false, fmt.Errorf("re-read inferencepool %s: %w", poolKey, err)
		}
	}
	// The identity goes after the Pods that use it.
	for _, obj := range []client.Object{&appsv1.Deployment{}, &corev1.Service{}, &rbacv1.RoleBinding{}, &corev1.ServiceAccount{}} {
		if _, err := deleteOwnedChild(ctx, c, r.Scheme, infd, pickerKeyFor(infd), obj); err != nil {
			return false, fmt.Errorf("remove endpoint picker %T: %w", obj, err)
		}
	}
	return true, nil
}

// delegatedNotReady records why the pool or its picker is not in place, and writes the status only when that changed.
func (r *InferenceDeploymentReconciler) delegatedNotReady(ctx context.Context, infd *platformv1.InferenceDeployment, reason, msg string) error {
	return r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) {
		meta.SetStatusCondition(&st.Conditions, delegatedConditionFor(infd, metav1.ConditionFalse, reason, msg))
	})
}

func delegatedConditionFor(infd *platformv1.InferenceDeployment, status metav1.ConditionStatus, reason, msg string) metav1.Condition {
	return metav1.Condition{Type: platformv1.ConditionDelegatedRoutingReady,
		Status: status, Reason: reason, Message: msg, ObservedGeneration: infd.Generation}
}

// clearDelegatedCondition drops the condition once nothing it described is left.
func (r *InferenceDeploymentReconciler) clearDelegatedCondition(ctx context.Context, infd *platformv1.InferenceDeployment) error {
	return r.updateStatus(ctx, infd, func(st *platformv1.InferenceDeploymentStatus) {
		meta.RemoveStatusCondition(&st.Conditions, platformv1.ConditionDelegatedRoutingReady)
	})
}

func (r *InferenceDeploymentReconciler) updateStatus(ctx context.Context, infd *platformv1.InferenceDeployment, edit func(*platformv1.InferenceDeploymentStatus)) error {
	desired := infd.Status.DeepCopy()
	edit(desired)
	if equality.Semantic.DeepEqual(infd.Status, *desired) {
		return nil
	}
	infd.Status = *desired
	if err := r.Status().Update(ctx, infd); err != nil {
		return fmt.Errorf("update inferencedeployment status %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	return nil
}

// pickerState reads the picker Deployment into the condition.
// A picker that is being replaced still answers, so it is ready with a reason that says what is happening.
func pickerState(dep *appsv1.Deployment) (metav1.ConditionStatus, string, string) {
	st := dep.Status
	if st.AvailableReplicas < 1 {
		return metav1.ConditionFalse, reasonPickerNotReady, "the endpoint picker " + dep.Name + " has no available Pod"
	}
	if st.ObservedGeneration < dep.Generation || st.UpdatedReplicas < 1 || st.Replicas > st.UpdatedReplicas || st.UnavailableReplicas > 0 {
		return metav1.ConditionTrue, reasonPickerRollingOut, "the endpoint picker " + dep.Name + " is available and a new one is starting beside it"
	}
	return metav1.ConditionTrue, reasonPickerReady, "the InferencePool is in place and its endpoint picker " + dep.Name + " is available"
}

// pickerKeyFor is the name every one of the picker's objects has.
func pickerKeyFor(infd *platformv1.InferenceDeployment) types.NamespacedName {
	return types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name + platformv1.EndpointPickerSuffix}
}

// pickerSelector is the picker Deployment's immutable selector, and the picker Service's.
func pickerSelector(infd *platformv1.InferenceDeployment) map[string]string {
	return map[string]string{appNameLabel: endpointPickerAppName, endpointPickerForLabel: infd.Name}
}

// pickerLabels are the picker's own, so neither the serving Service nor the pool selects its Pods.
func pickerLabels(infd *platformv1.InferenceDeployment) map[string]string {
	l := infdLabels(infd)
	delete(l, instanceLabel)
	maps.Copy(l, pickerSelector(infd))
	return l
}

// mutateInferencePool sets the pool's whole routing meaning: which Pods, which port, which picker, and that no picker means no answer.
//
// The selector is every label the controller puts on a serving Pod, because the instance label alone is also what a Helm release of the same name sets.
// Defaults the CRD would fill in are written out, so a stored pool compares equal and is not updated on every look.
func mutateInferencePool(infd *platformv1.InferenceDeployment, u *unstructured.Unstructured) {
	u.SetLabels(infdLabels(infd))
	selector := map[string]any{}
	for k, v := range infdLabels(infd) {
		selector[k] = v
	}
	spec := map[string]any{
		"selector":    map[string]any{"matchLabels": selector},
		"targetPorts": []any{map[string]any{"number": int64(servingPort(infd))}},
		"endpointPickerRef": map[string]any{
			"group": "", "kind": "Service", "name": pickerKeyFor(infd).Name,
			"port":        map[string]any{"number": int64(pickerExtProcPort)},
			"failureMode": "FailClose",
		},
	}
	// Releases before v1.6 have no appProtocol and prune it, so it is held to its default only where the server stores one.
	if _, ok, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "appProtocol"); ok {
		spec["appProtocol"] = "http"
	}
	u.Object["spec"] = spec
}

// mutatePickerRoleBinding lets the picker read Pods and its pool in this namespace and nowhere else.
func mutatePickerRoleBinding(infd *platformv1.InferenceDeployment, rb *rbacv1.RoleBinding) {
	rb.Labels = pickerLabels(infd)
	rb.RoleRef = rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: endpointPickerClusterRole}
	rb.Subjects = []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: pickerKeyFor(infd).Name, Namespace: infd.Namespace}}
}

// mutatePickerService exposes ext-proc alone; metrics stay on the Pod, where upstream's authentication refuses every scrape.
func mutatePickerService(infd *platformv1.InferenceDeployment, svc *corev1.Service) {
	svc.Labels = pickerLabels(infd)
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.Selector = pickerSelector(infd)
	// The protocol is gRPC over HTTP/2; the chart sets the same appProtocol although the picker serves TLS, so a client has to be told about TLS separately.
	svc.Spec.Ports = []corev1.ServicePort{{Name: "grpc-ext-proc", Protocol: corev1.ProtocolTCP, Port: pickerExtProcPort,
		TargetPort: intstr.FromInt32(pickerExtProcPort), AppProtocol: new("kubernetes.io/h2c")}}
}

// mutatePickerDeployment renders one llm-d v1.1.0 endpoint picker bound to this deployment's pool.
//
// The Pod is written whole, so an edit to any field is undone, and with the values Kubernetes would default, so a settled picker compares equal and is not updated every minute.
func mutatePickerDeployment(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, image string) {
	dep.Labels = pickerLabels(infd)
	dep.Spec.Replicas = new(int32(1))
	dep.Spec.RevisionHistoryLimit = new(int32(2))
	// The chart recreates its picker so a leader-elected standby can take over.
	// One picker elects nobody, and with FailClose the gap between two would refuse every request, so the new one starts first.
	dep.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: new(intstr.FromInt32(1)), MaxUnavailable: new(intstr.FromInt32(0))}}
	if dep.Spec.Selector == nil {
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: pickerSelector(infd)}
	}
	dep.Spec.Template.Labels = pickerLabels(infd)
	probe := func(service string, period, failures int32) *corev1.Probe {
		return &corev1.Probe{GRPC: &corev1.GRPCAction{Port: pickerHealthPort, Service: new(service)},
			PeriodSeconds: period, FailureThreshold: failures, SuccessThreshold: 1, TimeoutSeconds: 5}
	}
	dep.Spec.Template.Spec = corev1.PodSpec{
		ServiceAccountName:       pickerKeyFor(infd).Name,
		DeprecatedServiceAccount: pickerKeyFor(infd).Name,
		RestartPolicy:            corev1.RestartPolicyAlways,
		DNSPolicy:                corev1.DNSClusterFirst,
		SchedulerName:            corev1.DefaultSchedulerName,
		// A streamed response passes through the picker, so it may outlive the 30 s drain by as long as an engine's own shutdown allows a stream.
		TerminationGracePeriodSeconds: new(int64(130)),
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: new(true),
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{
			Name:                     "epp",
			Image:                    image,
			ImagePullPolicy:          corev1.PullIfNotPresent,
			TerminationMessagePath:   corev1.TerminationMessagePathDefault,
			TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			Args: []string{
				"--pool-name=" + infd.Name,
				"--pool-namespace=" + infd.Namespace,
				"--pool-group=" + InferencePoolGVK.Group,
				"--config-text=" + pickerConfig,
				fmt.Sprintf("--grpc-health-port=%d", pickerHealthPort),
				"--zap-encoder=json",
				"--tracing=false",
				"--enable-pprof=false",
			},
			Ports: []corev1.ContainerPort{{Name: "grpc", ContainerPort: pickerExtProcPort, Protocol: corev1.ProtocolTCP},
				{Name: "grpc-health", ContainerPort: pickerHealthPort, Protocol: corev1.ProtocolTCP},
				{Name: "metrics", ContainerPort: pickerMetricsPort, Protocol: corev1.ProtocolTCP}},
			StartupProbe:   probe("liveness", 5, 60),
			LivenessProbe:  probe("liveness", 10, 3),
			ReadinessProbe: probe("readiness", 2, 3),
			// Endpoint removal reaches the gateways before the picker starts to drain.
			Lifecycle: &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 5}}},
			// Without a soft limit the Go heap can grow past the container's limit and be killed.
			Env: []corev1.EnvVar{{Name: "GOMEMLIMIT", ValueFrom: &corev1.EnvVarSource{
				ResourceFieldRef: &corev1.ResourceFieldSelector{ContainerName: "epp", Resource: "limits.memory", Divisor: resource.MustParse("1")}}}},
			// The requests of the 2026-12-05 kind runs, where one picker peaked at 44 MiB over 485 requests; the chart asks for 8 CPUs and 8 GiB.
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("256Mi"),
					// Its logs are all it writes; without a figure of its own it would take the tenant default, which is an engine's.
					corev1.ResourceEphemeralStorage: resource.MustParse("128Mi")},
				Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi"), corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
			},
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: new(false), ReadOnlyRootFilesystem: new(true),
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
		}},
	}
}
