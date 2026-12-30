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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/tracing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// nvidiaGPUResource is the node extended resource a serving pod requests per GPU.
//
// This is the pod-level resource, distinct from the GPUQuotaPolicy ResourceQuota key.
const nvidiaGPUResource = corev1.ResourceName("nvidia.com/gpu")

const (
	// instanceLabel selects the pods owned by one InferenceDeployment.
	//
	// It is set once and never changed, because a Deployment's selector is immutable.
	instanceLabel = "app.kubernetes.io/instance"

	// appNameLabel says what kind of Pod it is: a serving engine or an endpoint picker.
	appNameLabel = "app.kubernetes.io/name"
)

// InferenceDeploymentReconciler reconciles an InferenceDeployment object.
type InferenceDeploymentReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader reads around the informer cache, for the re-read after a refused create or update of a child.
	// Nil falls back to the client, which only tests that drive Reconcile by hand do.
	APIReader client.Reader

	// KServeEnabled lets backend KServe render an InferenceService and watches what it renders.
	// It needs KServe's CRDs on the cluster, so it is off unless the manager is started with --enable-kserve-backend.
	KServeEnabled bool

	// EngineWeightCacheDir is the node directory under which engines keep downloaded weights across Pod replacements.
	// Empty keeps the per-Pod emptyDir, which is what every registered study measured with; --engine-weight-cache-dir sets it.
	// Even when set, a namespace gets the directory only as engineCacheFor allows.
	EngineWeightCacheDir string

	// EngineLivenessProbe adds a liveness probe to every rendered engine; --engine-liveness-probe sets it.
	// Off by default until hack/serving-failover has measured it: a restart in place costs every request the engine holds.
	EngineLivenessProbe bool

	// ModelFetchImage is the platform's model downloader; empty refuses every deployment that asks for a download.
	ModelFetchImage string

	// EngineMTLSIssuer is the cert-manager ClusterIssuer of the engines' certificates, and EngineProxyImage the proxy that serves them.
	// Either one empty refuses every deployment that asks for engineTransport MTLS.
	EngineMTLSIssuer string
	EngineProxyImage string

	// EndpointPickerImage replaces DefaultEndpointPickerImage in every picker; empty keeps the default.
	EndpointPickerImage string

	// EndpointPickerVerbosity is every picker's log level; zero keeps the picker's own.
	EndpointPickerVerbosity int

	// Signals reads an engine's autoscaling signals; nil reads its /metrics over HTTP.
	Signals EngineSignalReader

	// Now is the autoscaler's clock; nil is the wall clock.
	Now func() time.Time

	// autoscaleMu guards lastAutoscale, because the controller may run reconciles concurrently.
	// reads runs the engine readings off the reconcile workers; SetupWithManager creates it.
	reads *engineReads

	// gpuUse shares each node's count of requested GPUs among the rollouts that wait for one.
	gpuUse gpuUses

	autoscaleMu sync.Mutex
	// lastAutoscale is when each deployment's engines were last read, so a burst of reconciles reads them once.
	lastAutoscale map[types.NamespacedName]time.Time
}

// apiReader is the uncached reader for re-reads, or the client when none was given.
func (r *InferenceDeploymentReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=inferencedeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=inferencedeployments/status,verbs=update
// +kubebuilder:rbac:groups=platform.lkhun9311.github.io,resources=inferencedeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=serving.kserve.io,resources=inferenceservices,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=list
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=delete
// +kubebuilder:rbac:groups=inference.networking.k8s.io,resources=inferencepools,verbs=get;create;update;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;create;update;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;create;update;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=bind,resourceNames=gpu-platform-control-plane-endpoint-picker

// Reconcile syncs a Deployment and Service from the InferenceDeployment and reflects readiness into status.
func (r *InferenceDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var infd platformv1.InferenceDeployment
	if err := r.Get(ctx, req.NamespacedName, &infd); err != nil {
		if apierrors.IsNotFound(err) {
			// A deleted deployment's last reading time would otherwise stay in memory for the life of the process.
			r.forgetAutoscale(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Children of a deployment being deleted are the garbage collector's.
	// A foreground delete holds the object until they are gone, so a child rendered again here is one more for the
	// collector to remove, and the delete never finishes while this controller runs.
	// Nothing else is owed to the object by then: this controller puts no finalizer on it, and its status is about to go with it.
	if !infd.DeletionTimestamp.IsZero() {
		r.forgetAutoscale(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	// The two halves share nothing but the object: a refused engine must not keep a pool that was turned off, and a missing pool kind must not stop an engine.
	res, err := r.reconcileServing(ctx, &infd, req)
	again, delegatedErr := r.reconcileDelegatedRouting(ctx, &infd)
	if err != nil {
		return ctrl.Result{}, errors.Join(err, delegatedErr)
	}
	// Retried on a schedule and not returned: an error would put the engines' own next look, an autoscaling reading among them, on an exponential backoff.
	if delegatedErr != nil {
		logf.FromContext(ctx).Error(delegatedErr, "Delegated routing is not in place", "name", infd.Name)
		again = delegatedRetry
	}
	if again > 0 && (res.RequeueAfter == 0 || again < res.RequeueAfter) {
		res.RequeueAfter = again
	}
	return res, nil
}

// foreignService reports whether another owner holds the same-name Service, and records that before anything else is touched.
func (r *InferenceDeploymentReconciler) foreignService(ctx context.Context, infd *platformv1.InferenceDeployment) (bool, error) {
	// The Service is read before anything else that can refuse, because the gateway routes by this name and drops
	// only a deployment reporting ServiceConflict.
	// A Deployment conflict or an ambiguous quota policy reported alone would overwrite that reason, and the gateway
	// would start sending requests to the foreign Service again.
	// It does not stop the owned Deployment from syncing, so a scale-down still lands while the Service is foreign.
	svcConflict, err := r.ownedConflict(ctx, r.Client, infd, &corev1.Service{})
	if err == nil && !svcConflict && reportsServiceConflict(infd) {
		// A recorded conflict is cleared only by a read that can be trusted to see the foreign Service gone.
		// The cache may not have seen the Service the API server already refused a create over.
		svcConflict, err = r.ownedConflict(ctx, r.apiReader(), infd, &corev1.Service{})
	}
	if err != nil {
		return false, fmt.Errorf("check service ownership %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	// Recorded before the Deployment is touched, so a Deployment sync that fails does not leave a Ready status
	// routing to the foreign Service.
	// Skipped when ServiceConflict is already on record, so a combined refusal below does not rewrite its message
	// back and forth on every reconcile.
	if svcConflict && !reportsServiceConflict(infd) {
		if _, err := r.markDegraded(ctx, infd, infdReasonServiceConflict, serviceConflictMessage); err != nil {
			return false, err
		}
	}
	return svcConflict, nil
}

// reconcileServing syncs the engine Deployment and the same-name Service, or the KServe backend's InferenceService, and their status.
func (r *InferenceDeploymentReconciler) reconcileServing(ctx context.Context, infd *platformv1.InferenceDeployment, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	svcConflict, err := r.foreignService(ctx, infd)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Checked before either backend renders, because both would put the devices into a Pod template.
	if unmetered, err := r.unmeteredTenantGPUs(ctx, infd); err != nil {
		return ctrl.Result{}, err
	} else if unmetered {
		if err := r.shrinkRefused(ctx, infd); err != nil {
			return ctrl.Result{}, err
		}
		return r.refuse(ctx, infd, svcConflict, infdReasonQuotaPolicyMissing, fmt.Sprintf(
			"no GPUQuotaPolicy has taken charge of tenant namespace %s, so the %d GPU(s) each replica asks for would be "+
				"charged to no budget; nothing is rendered until a policy with targetNamespace %s has reconciled",
			infd.Namespace, infd.Spec.GPUCount, infd.Namespace))
	}

	// Before the backends part, so neither renders an engine without the TLS its spec asks for.
	if res, refused, err := r.prepareEngineTLS(ctx, infd, svcConflict); refused || err != nil {
		return res, err
	}

	// Everything below renders the native Deployment, which a KServe-backed deployment never has.
	if kserveBackend(infd) {
		return r.reconcileKServe(ctx, infd, req, svcConflict)
	}

	if conflict, err := r.ownedConflict(ctx, r.Client, infd, &appsv1.Deployment{}); err != nil {
		return ctrl.Result{}, fmt.Errorf("check deployment ownership %s/%s: %w", infd.Namespace, infd.Name, err)
	} else if conflict {
		log.Info("Deployment exists and is not owned by this InferenceDeployment; refusing to adopt", "name", infd.Name)
		return r.refuse(ctx, infd, svcConflict, infdReasonConflict, "a Deployment of the same name is not owned by this InferenceDeployment")
	}

	if res, refused, err := r.refuseModelFetch(ctx, infd, svcConflict); refused || err != nil {
		return res, err
	}

	// Resolved before the mutation rather than inside it, because CreateOrUpdate's callback runs more than
	// once on conflict and a List per attempt would multiply reads for an answer that cannot change mid-call.
	queue, claimants, err := r.servingQueue(ctx, infd.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Two policies claiming one namespace is a configuration conflict, and it belongs beside the other two.
	//
	// Degraded rather than a returned error, for the same reason the Deployment and Service conflicts above
	// are: an error requeues forever and says nothing an operator can read on the object, while this writes
	// the reason and the offending names into status and retries in a minute.
	if len(claimants) > 1 {
		return r.refuse(ctx, infd, svcConflict, infdReasonQuotaPolicyAmbiguous,
			fmt.Sprintf("%d GPUQuotaPolicy objects claim namespace %s with trainingQuota: %s. "+
				"Which LocalQueue this deployment's serving Pods are charged against would be decided by List order, so none is chosen",
				len(claimants), infd.Namespace, strings.Join(claimants, ", ")))
	}

	scaling, requeue, err := r.autoscale(ctx, infd)
	if err != nil {
		return ctrl.Result{}, err
	}

	cache, err := r.engineCache(ctx, infd.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	rollout, err := r.observeRollout(ctx, infd)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The check above is only an early answer: the copy synced here is checked again, because the name can change hands in between.
	dep, conflict, err := syncOwnedChild(ctx, r.Client, r.apiReader(), r.Scheme, infd, req.NamespacedName, true,
		func() *appsv1.Deployment { return &appsv1.Deployment{} },
		func(d *appsv1.Deployment, _ bool) {
			before := d.Spec.Template.DeepCopy()
			r.mutateDeployment(infd, d, queue, cache)
			writeContainerDefaults(d.Spec.Template.Spec.Containers)
			writeContainerDefaults(d.Spec.Template.Spec.InitContainers)
			if scaling != nil {
				d.Spec.Replicas = new(scaling.replicas)
			}
			// Last, because the lines above decide the template.
			rollout.startOver(d, before)
		})
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("sync deployment %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	if conflict {
		log.Info("Deployment exists and is not owned by this InferenceDeployment; refusing to adopt", "name", infd.Name)
		return r.refuse(ctx, infd, svcConflict, infdReasonConflict, "a Deployment of the same name is not owned by this InferenceDeployment")
	}
	if svcConflict {
		log.Info("Service exists and is not owned by this InferenceDeployment; refusing to adopt", "name", infd.Name)
		return r.markDegraded(ctx, infd, infdReasonServiceConflict, serviceConflictMessage)
	}

	_, conflict, err = syncOwnedChild(ctx, r.Client, r.apiReader(), r.Scheme, infd, req.NamespacedName, true,
		func() *corev1.Service { return &corev1.Service{} },
		func(svc *corev1.Service, _ bool) { r.mutateService(infd, svc) })
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("sync service %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	if conflict {
		log.Info("Service exists and is not owned by this InferenceDeployment; refusing to adopt", "name", infd.Name)
		return r.markDegraded(ctx, infd, infdReasonServiceConflict, serviceConflictMessage)
	}

	log.Info("Synced serving objects", "inferenceDeployment", req.String())

	phase, cond := computeInfDPhase(infd, dep)
	// Before the model download, whose own failure is the more specific reason of the two.
	blocked, phase, cond, requeue, err := r.reportCapacity(ctx, infd, dep, rollout, phase, cond, requeue)
	if err != nil {
		return ctrl.Result{}, err
	}
	phase, cond, requeue, err = r.reportModelFetch(ctx, infd, dep, phase, cond, requeue)
	if err != nil {
		return ctrl.Result{}, err
	}
	desired := infd.Status.DeepCopy()
	desired.Phase = phase
	desired.ReadyReplicas = dep.Status.ReadyReplicas
	desired.ObservedGeneration = infd.Generation
	meta.SetStatusCondition(&desired.Conditions, cond)
	mode, admitCond := admissionInForce(infd, dep)
	setAdmissionStatus(desired, infd, mode, admitCond)
	setEngineStatus(desired, infd, engineInForce(infd, dep))
	setAutoscalingStatus(desired, infd, scaling)
	again, err := r.reportEngineTransport(ctx, infd, dep, desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	requeue = sooner(requeue, again)
	setCapacityStatus(desired, infd, blocked)
	requeue = setSilentNodeStatus(desired, infd, rollout, requeue)

	if !equality.Semantic.DeepEqual(infd.Status, *desired) {
		infd.Status = *desired
		if err := r.Status().Update(ctx, infd); err != nil {
			return ctrl.Result{}, fmt.Errorf("update inferencedeployment status %s/%s: %w", infd.Namespace, infd.Name, err)
		}
		log.Info("Updated InferenceDeployment status", "name", infd.Name, "phase", phase)
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// autoscale reads the engines and decides the replicas when spec.autoscaling is set and a reading is due.
// A nil decision leaves the Deployment's replicas as they are.
// The requeue is when the next reading is due, and zero without autoscaling.
func (r *InferenceDeploymentReconciler) autoscale(ctx context.Context, infd *platformv1.InferenceDeployment) (*autoscaleDecision, time.Duration, error) {
	if infd.Spec.Autoscaling == nil {
		return nil, 0, nil
	}
	var dep appsv1.Deployment
	err := r.Get(ctx, types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name}, &dep)
	if apierrors.IsNotFound(err) {
		// The create starts at the clamped spec.replicas, and the reading waits until there are engines to read.
		return nil, autoscaleInterval, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("get deployment %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	if !metav1.IsControlledBy(&dep, infd) || dep.Spec.Replicas == nil {
		return nil, autoscaleInterval, nil
	}
	now := r.now()
	key := types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name}
	var rd autoscaleReading
	var readErr error
	if r.reads == nil {
		// Only a reconciler driven by hand has no background readings, and it reads in place under the same budget.
		due, wait := r.autoscaleDue(key, now)
		if !due {
			return nil, wait, nil
		}
		readCtx, cancel := context.WithTimeout(ctx, engineReadBudget)
		rd, readErr = r.readEngines(readCtx, infd, &dep)
		cancel()
	} else {
		done, ok := r.reads.take(key)
		// A reading for an earlier Deployment of this name, for an earlier spec, whose port it read, or one that waited
		// longer than an interval to be collected, no longer describes the engines.
		if !ok || done.deployment != dep.UID || done.generation != infd.Generation || now.Sub(done.at) >= autoscaleInterval {
			wait := engineReadRetry
			if due, until := r.autoscaleDue(key, now); !due {
				wait = until
			} else {
				// The reading works on copies, because this reconcile goes on to change both objects.
				infdCopy, depCopy := infd.DeepCopy(), dep.DeepCopy()
				if r.reads.start(key, dep.UID, infd.Generation, r.now, func(ctx context.Context) (autoscaleReading, error) {
					return r.readEngines(ctx, infdCopy, depCopy)
				}) {
					wait = until
				} else {
					// No slot was free, so this deployment is due again as soon as one is.
					r.forgetLastAutoscale(key)
				}
			}
			// The bounds need no reading, so a count outside them is moved now and not when a slot is free.
			if minR, maxR, _, _, _, _ := autoscaleBounds(infd.Spec.Autoscaling); *dep.Spec.Replicas < minR || *dep.Spec.Replicas > maxR {
				d := decideReplicas(infd.Spec.Autoscaling, infd.Status.Autoscaling, *dep.Spec.Replicas, autoscaleReading{}, errReadingPending, now, infd.Generation)
				return &d, wait, nil
			}
			return nil, wait, nil
		}
		rd, readErr = done.reading, done.err
	}
	wait := autoscaleInterval
	d := decideReplicas(infd.Spec.Autoscaling, infd.Status.Autoscaling, *dep.Spec.Replicas, rd, readErr, now, infd.Generation)
	if d.replicas != *dep.Spec.Replicas {
		logf.FromContext(ctx).Info("Autoscaling", "from", *dep.Spec.Replicas, "to", d.replicas,
			"waiting", d.status.WaitingRequests, "kvCacheUsagePercent", d.status.KVCacheUsagePercent, "engines", d.status.ReadEngines)
	}
	return &d, wait, nil
}

// errReadingPending stands in for a reading that has not finished, where only the bounds are applied.
var errReadingPending = errors.New("the engines' reading has not finished")

// setAutoscalingStatus records the decision, keeps the last one between readings, and clears both without autoscaling.
func setAutoscalingStatus(st *platformv1.InferenceDeploymentStatus, infd *platformv1.InferenceDeployment, d *autoscaleDecision) {
	if infd.Spec.Autoscaling == nil {
		st.Autoscaling = nil
		meta.RemoveStatusCondition(&st.Conditions, platformv1.ConditionScalingActive)
		return
	}
	if d == nil {
		return
	}
	st.Autoscaling = d.status.DeepCopy()
	meta.SetStatusCondition(&st.Conditions, d.condition)
}

// servingPort returns the configured serving port, defaulting to 8080 when unset.
func servingPort(infd *platformv1.InferenceDeployment) int32 {
	if infd.Spec.Port == 0 {
		return 8080
	}
	return infd.Spec.Port
}

// servingQueue is the LocalQueue this namespace's serving Pods are charged against, or "" when no policy
// governs it.
// The second return is the names of every training policy that claimed the namespace, so a caller can
// tell "one answer" from "more than one answer" without re-listing.
//
// A miss is not an error: a namespace with no GPUQuotaPolicy is one this platform makes no quota claim about,
// and refusing to reconcile serving there would make the policy a prerequisite for running at all.
//
// More than one IS an error, and it used to be silent.
// This returned the first match from a List, whose order the API server does not promise, and nothing forbids
// two policies naming the same targetNamespace -- the admission webhook's own quota-mode check collects them
// as a list and is written for exactly that case (internal/webhook/v1/quota_mode.go).
// The value chosen here becomes the queue label on the serving Deployment, so picking arbitrarily charges one
// tenant's serving to whichever policy the API server happened to return first, and the same cluster could
// answer differently on the next reconcile.
// A quantity this repository cannot establish is not one it should publish: the caller refuses instead.
//
// The names are sorted so a refusal message names the same policies in the same order every time.
func (r *InferenceDeploymentReconciler) servingQueue(ctx context.Context, ns string) (string, []string, error) {
	var policies platformv1.GPUQuotaPolicyList
	if err := r.List(ctx, &policies); err != nil {
		return "", nil, fmt.Errorf("list quota policies: %w", err)
	}
	var claimants []string
	queue := ""
	for i := range policies.Items {
		p := &policies.Items[i]
		if p.Spec.TargetNamespace == ns && p.Spec.TrainingQuota {
			claimants = append(claimants, p.Name)
			queue = kueueQueueName(p.Spec.Tenant)
		}
	}
	sort.Strings(claimants)
	// The refusal lives at the call site, and only there.
	//
	// This returned "" for an ambiguous namespace as well, which read as defence in depth and was not: the
	// caller refuses between calling this and using the value, so the queue returned here is unreachable
	// whenever there is more than one claimant.
	// Mutating that early return changed no test, because there was nothing for a test to observe -- and a
	// guard no test can reach is the kind this repository keeps finding after it has quietly stopped
	// guarding anything.
	// One refusal, in the place that can act on it.
	return queue, claimants, nil
}

// tenantNamespaceLabel marks a namespace as one tenant's, and the tenant bundle (config/tenant) sets it.
const tenantNamespaceLabel = "platform.lkhun9311.github.io/tenant"

// unmeteredTenantGPUs reports whether infd asks for GPUs in a tenant's namespace that no GPUQuotaPolicy has taken charge of.
//
// The admission guards on GPU Pods apply only to a namespace a policy's reconcile has labelled, and the tenant
// bundle's own quota counts no GPUs.
// So between a tenant's onboarding and its first policy nothing would charge or cap the devices this controller
// renders, and the tenant role is allowed to ask for them.
// The label is what is read, and not the list of policies: a policy can be listed before its reconcile has labelled
// the namespace, and Pods created in that gap are never admitted again.
// Once the label is there the guards refuse a Pod until the policy's quota or queue can charge it.
// A namespace without the tenant label is left alone: the platform's own namespaces and the lab's are not a tenant's
// to fill, and they have run GPU servers without a policy since before the label existed.
func (r *InferenceDeploymentReconciler) unmeteredTenantGPUs(ctx context.Context, infd *platformv1.InferenceDeployment) (bool, error) {
	if infd.Spec.GPUCount <= 0 {
		return false, nil
	}
	unmetered := func(ns *corev1.Namespace) bool {
		return ns.Labels[tenantNamespaceLabel] != "" && ns.Labels[platformv1.QuotaEnforcedLabel] != platformv1.QuotaEnforcedValue
	}
	key := types.NamespacedName{Name: infd.Namespace}
	var cached corev1.Namespace
	if err := r.Get(ctx, key, &cached); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("read namespace %s: %w", infd.Namespace, err)
	} else if err == nil && unmetered(&cached) {
		// A cache that has not yet seen the enforcement label refuses a little longer, which is the safe side.
		return true, nil
	}
	// An answer that lets the GPUs through is read around the cache, which may not have seen the namespace yet, its
	// tenant label, or the removal of the enforcement label.
	var ns corev1.Namespace
	if err := r.apiReader().Get(ctx, key, &ns); apierrors.IsNotFound(err) {
		// A namespace that is gone admits no Pod, so there is nothing left to refuse.
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("read namespace %s: %w", infd.Namespace, err)
	}
	return unmetered(&ns), nil
}

// shrinkRefused applies a lower spec.replicas, or a lower autoscaling.maxReplicas, to the child this object already owns, and changes nothing else.
//
// A refusal renders nothing, which would also hold back the one change that gives devices up: without this a tenant
// could not stop the GPU Pods of a deployment that was rendered before the refusal applied to it.
// Each patch carries the version ownership was read at, so it cannot land on another owner's object that took the name since.
func (r *InferenceDeploymentReconciler) shrinkRefused(ctx context.Context, infd *platformv1.InferenceDeployment) error {
	if infd.Spec.ReplicasOwner == platformv1.ReplicasOwnerExternal {
		return nil
	}
	if kserveBackend(infd) {
		return r.shrinkRefusedKServe(ctx, infd)
	}
	var dep appsv1.Deployment
	if err := r.Get(ctx, types.NamespacedName{Namespace: infd.Namespace, Name: infd.Name}, &dep); err != nil {
		return client.IgnoreNotFound(err)
	}
	if owned, err := controlledBy(&dep, infd, r.Scheme); err != nil || !owned {
		return err
	}
	// Under autoscaling spec.replicas is only the starting count, and the ceiling is what the spec can lower.
	most := infd.Spec.Replicas
	if infd.Spec.Autoscaling != nil {
		most = infd.Spec.Autoscaling.MaxReplicas
	}
	if dep.Spec.Replicas == nil || *dep.Spec.Replicas <= most {
		return nil
	}
	base := dep.DeepCopy()
	dep.Spec.Replicas = new(most)
	if err := r.Patch(ctx, &dep, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("scale down refused deployment %s/%s: %w", infd.Namespace, infd.Name, err)
	}
	return nil
}

// infdLabels is the recommended label set applied to the owned Deployment and Service.
func infdLabels(infd *platformv1.InferenceDeployment) map[string]string {
	return map[string]string{
		appNameLabel:                          "inferencedeployment",
		instanceLabel:                         infd.Name,
		"app.kubernetes.io/managed-by":        "gpu-platform-control-plane",
		"platform.lkhun9311.github.io/tenant": infd.Namespace,
	}
}

// mutateDeployment sets only the fields this controller manages on the Deployment.
//
// The selector is set once and never changed, because it is immutable after create.
//
// cache is the weight cache Reconcile resolved for the namespace; the KServe backend passes the zero value, the emptyDir.
func (r *InferenceDeploymentReconciler) mutateDeployment(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment, queue string, cache engineCache) {
	labels := infdLabels(infd)
	// The queue label puts this Deployment's Pods on the tenant's quota, and Kueue propagates it down to them
	// along with its own managed marker.
	//
	// It is derived from the namespace's GPUQuotaPolicy rather than taken from the InferenceDeployment spec,
	// which is the point: a tenant naming its own queue could name another tenant's and be charged against
	// somebody else's budget.
	// Serving does not get to choose which budget it spends.
	//
	// Empty when no policy governs this namespace, in which case nothing is charged and nothing claims to be.
	if queue != "" {
		labels[kueueQueueLabel] = queue
	}
	port := servingPort(infd)

	dep.Labels = labels
	// An autoscaler and this controller writing the same field would undo each other on every reconcile, so only the declared owner writes it.
	// Replicas is nil only before the create, because the apiserver defaults it, so an externally owned Deployment still starts at spec.replicas.
	// Under autoscaling the controller is still the one writer, but the count comes from the autoscaler's decision, which Reconcile writes after this.
	if (!replicasExternal(infd) && infd.Spec.Autoscaling == nil) || dep.Spec.Replicas == nil {
		dep.Spec.Replicas = new(startingReplicas(infd))
	}
	dep.Spec.ProgressDeadlineSeconds = new(int32(600))
	if dep.Spec.Selector == nil {
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{instanceLabel: infd.Name}}
	}
	dep.Spec.Template.Labels = labels

	if infd.Spec.Engine != nil {
		// The CRD admits only combinations with a rendering, so this is a code defect, and a panic is what a test sees.
		if !mutateEngineDeployment(infd, dep, cache) {
			// A struct of strings and numbers cannot fail to marshal, so the error carries nothing.
			engine, _ := json.Marshal(infd.Spec.Engine)
			panic(fmt.Sprintf("engine %s reached the renderer and has no rendering", engine))
		}
		if r.EngineLivenessProbe {
			c := &dep.Spec.Template.Spec.Containers[0]
			c.LivenessProbe = engineLiveness(c.StartupProbe, c.ReadinessProbe)
		}
		r.setModelFetch(infd, dep)
		r.setEngineTLS(infd, dep)
		applyDrain(infd, dep)
		return
	}
	clearEngineResidue(dep)

	container := corev1.Container{
		Name:  "server",
		Image: infd.Spec.Image,
		Args:  []string{"--model", infd.Spec.Model.Name, "--model-path", enginePath(infd)},
		Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: port}},
		ReadinessProbe: &corev1.Probe{
			HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString("http")}},
		LivenessProbe: &corev1.Probe{
			HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString("http")}},
	}
	if infd.Spec.GPUCount > 0 {
		q := *resource.NewQuantity(int64(infd.Spec.GPUCount), resource.DecimalSI)
		container.Resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{nvidiaGPUResource: q},
			Limits:   corev1.ResourceList{nvidiaGPUResource: q},
		}
	}
	dep.Spec.Template.Spec.Containers = []corev1.Container{container}
	r.setModelFetch(infd, dep)
	r.setEngineTLS(infd, dep)
	applyDrain(infd, dep)
}

// startingReplicas is the count a new Deployment is created with: spec.replicas, held within the autoscaling bounds.
func startingReplicas(infd *platformv1.InferenceDeployment) int32 {
	if infd.Spec.Autoscaling == nil {
		return infd.Spec.Replicas
	}
	minR, maxR, _, _, _, _ := autoscaleBounds(infd.Spec.Autoscaling)
	return min(max(infd.Spec.Replicas, minR), maxR)
}

// replicasExternal reports whether spec.replicasOwner hands the Deployment's replicas to an autoscaler.
func replicasExternal(infd *platformv1.InferenceDeployment) bool {
	return infd.Spec.ReplicasOwner == platformv1.ReplicasOwnerExternal
}

// replicaTarget is the replica count the serving status is judged against.
// Under an external owner or autoscaling it is the Deployment's own spec.replicas, because that is the autoscaler's decision and spec.replicas is only the starting count.
func replicaTarget(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) int32 {
	if (replicasExternal(infd) || infd.Spec.Autoscaling != nil) && dep.Spec.Replicas != nil {
		return *dep.Spec.Replicas
	}
	return infd.Spec.Replicas
}

// mutateService sets only the fields this controller manages on the Service.
func (r *InferenceDeploymentReconciler) mutateService(infd *platformv1.InferenceDeployment, svc *corev1.Service) {
	port := servingPort(infd)
	svc.Labels = infdLabels(infd)
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.Selector = map[string]string{instanceLabel: infd.Name}
	if infd.Spec.EndpointSelection == platformv1.EndpointSelectionDelegated {
		// The gateway takes this Service's endpoints for the pool's, so the two select by the same labels.
		// Every serving Pod carries them all, so narrowing the selector removes no engine.
		svc.Spec.Selector = infdLabels(infd)
	}
	svc.Spec.Ports = []corev1.ServicePort{{
		Name: "http",
		// The API server stores TCP for an unset protocol, and a port written without it would differ from the stored copy on every reconcile.
		Protocol:   corev1.ProtocolTCP,
		Port:       port,
		TargetPort: intstr.FromString("http"),
	}}
}

// writeContainerDefaults fills in, on freshly rendered containers, the values the API server stores for fields left unset.
//
// The rendering replaces each container whole, so without them the rendered Deployment never equals the stored one.
// syncOwnedChild then sends an update on every reconcile of an unchanged object, each one a request through admission
// that changes nothing.
// The values are the API server's own defaults and are written out rather than copied from the stored container, so a
// value an earlier rendering chose, or one somebody edited into the Deployment, never survives a rendering that does
// not name it.
// Only the native Deployment gets them: the KServe predictor is stored by another API, which adds none of these.
func writeContainerDefaults(rendered []corev1.Container) {
	for i := range rendered {
		c := &rendered[i]
		if c.TerminationMessagePath == "" {
			c.TerminationMessagePath = corev1.TerminationMessagePathDefault
		}
		if c.TerminationMessagePolicy == "" {
			c.TerminationMessagePolicy = corev1.TerminationMessageReadFile
		}
		if c.ImagePullPolicy == "" {
			c.ImagePullPolicy = defaultPullPolicy(c.Image)
		}
		for j := range c.Ports {
			if c.Ports[j].Protocol == "" {
				c.Ports[j].Protocol = corev1.ProtocolTCP
			}
		}
		for _, probe := range []*corev1.Probe{c.StartupProbe, c.ReadinessProbe, c.LivenessProbe} {
			writeProbeDefaults(probe)
		}
	}
}

// defaultPullPolicy is the pull policy the API server stores for an image whose container names none.
//
// It is Always for the tag latest, which is also what an image with neither tag nor digest means, and IfNotPresent
// for every other reference.
// Written from the image and not read back from the stored container, so the policy follows the image as it did
// while the field was left unset.
func defaultPullPolicy(image string) corev1.PullPolicy {
	name, _, digested := strings.Cut(image, "@")
	tag := ""
	// A colon before the last slash belongs to a registry's port, not to a tag.
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		tag = name[i+1:]
	}
	if tag == "latest" || (tag == "" && !digested) {
		return corev1.PullAlways
	}
	return corev1.PullIfNotPresent
}

// writeProbeDefaults fills in what the API server stores for a probe's unset fields.
func writeProbeDefaults(p *corev1.Probe) {
	if p == nil {
		return
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = 1
	}
	if p.PeriodSeconds == 0 {
		p.PeriodSeconds = 10
	}
	if p.SuccessThreshold == 0 {
		p.SuccessThreshold = 1
	}
	if p.FailureThreshold == 0 {
		p.FailureThreshold = 3
	}
	if p.HTTPGet != nil && p.HTTPGet.Scheme == "" {
		p.HTTPGet.Scheme = corev1.URISchemeHTTP
	}
}

const (
	infdPhasePending     = "Pending"
	infdPhaseProgressing = "Progressing"
	infdPhaseReady       = "Ready"
	infdPhaseDegraded    = "Degraded"

	infdCondAvailable         = platformv1.ConditionAvailable
	infdReasonScaledZero      = "ScaledToZero"
	infdReasonRollout         = "RolloutInProgress"
	infdReasonAvailable       = "MinimumReplicasAvailable"
	infdReasonConflict        = "DeploymentConflict"
	infdReasonServiceConflict = platformv1.ReasonServiceConflict
	// infdReasonQuotaPolicyAmbiguous is more than one training GPUQuotaPolicy claiming this namespace.
	//
	// Named as a conflict rather than a quota problem because that is what it is: the policies may each be
	// valid, and what is broken is that nothing decides between them.
	infdReasonQuotaPolicyAmbiguous = "QuotaPolicyAmbiguous"
	// infdReasonQuotaPolicyMissing marks a GPU deployment in a tenant namespace that no GPUQuotaPolicy has taken charge of.
	infdReasonQuotaPolicyMissing = "QuotaPolicyMissing"
)

// computeInfDPhase derives the phase and the Available condition from the Deployment status.
//
// Precedence (top to bottom):
//
// The target is replicaTarget: spec.replicas, or the Deployment's own replicas when an autoscaler owns them.
//
//  1. stale gate: when the target > 0 and ObservedGeneration < Generation → Progressing.
//     This ensures a scale-down to 0 not yet observed by the Deployment does not prematurely report Ready.
//  2. ScaledToZero: target == 0 → Ready once nothing is running.
//  3. Degraded: Deployment Progressing condition is False with ProgressDeadlineExceeded.
//  4. Pending: ReadyReplicas == 0.
//  5. Progressing: UpdatedReplicas or ReadyReplicas < target, old replicas not yet drained,
//     or the three replica counts have not yet converged on the target.
//  6. Ready: fully converged.
func computeInfDPhase(infd *platformv1.InferenceDeployment, dep *appsv1.Deployment) (string, metav1.Condition) {
	avail := func(status metav1.ConditionStatus, reason, msg string) metav1.Condition {
		return metav1.Condition{Type: infdCondAvailable, Status: status, Reason: reason, Message: msg, ObservedGeneration: infd.Generation}
	}
	want := replicaTarget(infd, dep)
	// 1. Stale gate: block phase decisions until the Deployment controller has observed the current spec.
	//
	// The gate is skipped only when the target is zero replicas and status already shows zero running replicas, because there is nothing to drain and the target is authoritative.
	staleDep := dep.Status.ObservedGeneration < dep.Generation
	zeroAndDrained := want == 0 && dep.Status.Replicas == 0
	if staleDep && !zeroAndDrained {
		return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout, "deployment not yet observed")
	}
	// 2. ScaledToZero: intentional zero-replica state is Ready once the status shows no running replicas.
	// Until then it is a drain in progress: an observed scale-down still counting replicas, ready ones included,
	// is not yet the state this phase names (codex review r8).
	if want == 0 {
		if dep.Status.Replicas > 0 || dep.Status.ReadyReplicas > 0 {
			return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout, "scaling down to zero replicas")
		}
		return infdPhaseReady, avail(metav1.ConditionTrue, infdReasonScaledZero, "scaled to zero replicas")
	}
	// 3. Degraded: a ProgressDeadlineExceeded condition means the rollout will never complete on its own.
	for i := range dep.Status.Conditions {
		c := dep.Status.Conditions[i]
		if c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded" {
			return infdPhaseDegraded, avail(metav1.ConditionFalse, infdReasonDeadlineExceeded, "deployment rollout failed")
		}
	}
	// 4. Pending: no replicas are ready yet.
	if dep.Status.ReadyReplicas == 0 {
		return infdPhasePending, avail(metav1.ConditionFalse, infdReasonRollout, "no replicas ready yet")
	}
	// 5. Progressing: replicas are not yet fully updated/ready, or old replicas have not been drained.
	if dep.Status.UpdatedReplicas < want || dep.Status.ReadyReplicas < want {
		return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout, "rollout in progress")
	}
	if dep.Status.Replicas != dep.Status.UpdatedReplicas {
		return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout, "waiting for old replicas to drain")
	}
	// Still Progressing: all three replica counts must equal the desired count to guard against a scale-down in progress where surplus replicas have not yet been removed.
	if dep.Status.Replicas != want || dep.Status.UpdatedReplicas != want || dep.Status.ReadyReplicas != want {
		return infdPhaseProgressing, avail(metav1.ConditionFalse, infdReasonRollout, "waiting for replica count to converge")
	}
	// 6. Ready: fully converged.
	return infdPhaseReady, avail(metav1.ConditionTrue, infdReasonAvailable, "all replicas ready")
}

// markDegraded reflects a deterministic failure into status as Degraded with Available=False.
//
// ReadyReplicas is zeroed so a DeploymentConflict does not leave a stale ready count.
//
// It returns a RequeueAfter so the deployment recovers automatically once the blocking condition clears, since the conflicting Deployment or Service is by definition not owned and so does not trigger the Owns watch.
func (r *InferenceDeploymentReconciler) markDegraded(ctx context.Context, infd *platformv1.InferenceDeployment, reason, msg string) (ctrl.Result, error) {
	// Entering Degraded for this reason is what the metric counts; a message added to a standing refusal is not.
	prev := meta.FindStatusCondition(infd.Status.Conditions, infdCondAvailable)
	entered := infd.Status.Phase != infdPhaseDegraded || prev == nil || prev.Reason != reason
	desired := infd.Status.DeepCopy()
	desired.Phase = infdPhaseDegraded
	desired.ReadyReplicas = 0
	// A refused KServe deployment may no longer own the predictor its last address named; native never sets one.
	desired.URL = ""
	desired.ObservedGeneration = infd.Generation
	meta.SetStatusCondition(&desired.Conditions, metav1.Condition{
		Type: infdCondAvailable, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: infd.Generation,
	})
	// A Degraded object's engine is not one this controller rendered, so no HoldCap may stand at this generation.
	setAdmissionStatus(desired, infd, platformv1.AdmissionModeOff, metav1.Condition{
		Type: infdCondAdmissionInForce, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: infd.Generation,
	})
	// Nothing was rendered, so what an earlier rendering lacked room for no longer describes this object.
	meta.RemoveStatusCondition(&desired.Conditions, platformv1.ConditionCapacityBlocked)
	meta.RemoveStatusCondition(&desired.Conditions, platformv1.ConditionEngineOnSilentNode)
	// Nor may the gateway take the serving engine for a rendered one.
	setEngineStatus(desired, infd, metav1.Condition{
		Type: platformv1.ConditionEngineInForce, Status: metav1.ConditionFalse, Reason: infdReasonEngineDegraded, Message: msg,
		ObservedGeneration: infd.Generation,
	})
	// status.engineTransport stays: an engine rendered earlier may still serve, and the gateway has to go on expecting TLS from it.
	setEngineTransportCondition(desired, infd, metav1.Condition{
		Type: platformv1.ConditionEngineTransportInForce, Status: metav1.ConditionFalse, Reason: reason, Message: msg, ObservedGeneration: infd.Generation,
	})
	if !equality.Semantic.DeepEqual(infd.Status, *desired) {
		infd.Status = *desired
		if err := r.Status().Update(ctx, infd); err != nil {
			return ctrl.Result{}, fmt.Errorf("update inferencedeployment status %s/%s to Degraded: %w", infd.Namespace, infd.Name, err)
		}

		// Count the transition only after the status write succeeds, so a reconcile that finds the object already Degraded does not inflate the metric.
		if entered {
			inferenceDeploymentDegradedTotal.WithLabelValues(reason).Inc()
		}
	}
	return ctrl.Result{RequeueAfter: time.Minute}, nil
}

// serviceConflictMessage is the status message of a ServiceConflict.
const serviceConflictMessage = "a Service of the same name is not owned by this InferenceDeployment"

// reportsServiceConflict reports whether the status already carries the ServiceConflict the gateway drops.
func reportsServiceConflict(infd *platformv1.InferenceDeployment) bool {
	c := meta.FindStatusCondition(infd.Status.Conditions, infdCondAvailable)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == infdReasonServiceConflict
}

// refuse reports reason, unless a foreign Service also holds the name.
//
// The gateway drops only a deployment reporting ServiceConflict, so that reason wins over any other refusal,
// and the other one is kept in the message.
func (r *InferenceDeploymentReconciler) refuse(ctx context.Context, infd *platformv1.InferenceDeployment, svcConflict bool, reason, msg string) (ctrl.Result, error) {
	if svcConflict {
		return r.markDegraded(ctx, infd, infdReasonServiceConflict, serviceConflictMessage+"; also "+reason+": "+msg)
	}
	return r.markDegraded(ctx, infd, reason, msg)
}

// ownedConflict reports whether an object of the given name exists but is not controlled by infd.
func (r *InferenceDeploymentReconciler) ownedConflict(ctx context.Context, reader client.Reader, infd *platformv1.InferenceDeployment, obj client.Object) (bool, error) {
	err := reader.Get(ctx, types.NamespacedName{Name: infd.Name, Namespace: infd.Namespace}, obj)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	default:
		owned, err := controlledBy(obj, infd, r.Scheme)
		return !owned, err
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *InferenceDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&platformv1.InferenceDeployment{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		// The queue label this controller writes comes from a GPUQuotaPolicy, so a policy change is a change
		// to the Deployment — and nothing here was listening for one.
		// For and the two Owns watches fire on the serving objects alone.
		Watches(&platformv1.GPUQuotaPolicy{}, handler.EnqueueRequestsFromMapFunc(r.mapPolicyToInferenceDeployments))
	// The weight cache depends on the namespace's labels, so a label an administrator adds or removes re-renders its engines.
	// Without the flag no namespace can change the answer, and the manager keeps no Namespace informer for this controller.
	if r.EngineWeightCacheDir != "" {
		b = b.Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapNamespaceToInferenceDeployments))
	}
	// Only a manager started for KServe watches its kinds, because a watch on a kind the cluster lacks keeps the manager from starting.
	if r.KServeEnabled {
		b = b.Owns(newInferenceService()).
			// KServe owns the predictor Deployment, so its replica counts reach this controller only through this watch.
			Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(mapPredictorToInferenceDeployment))
	}
	// Only a manager started for mutual TLS watches cert-manager's kind, for the same reason.
	// A certificate that becomes ready, or stops being, is news for the deployment's status.
	if r.EngineMTLSIssuer != "" {
		b = b.Owns(newCertificate())
	}
	// A reading runs in the background and wakes its deployment through this channel when it has finished.
	r.reads = newEngineReads()
	b = b.WatchesRawSource(source.Channel(r.reads.events, &handler.EnqueueRequestForObject{}))
	return b.
		Named("inferencedeployment").
		// One span per reconcile, so a slow one can be found in a trace (issue #717); off unless the environment turns tracing on.
		Complete(tracing.Reconciler("inferencedeployment", r, nil))
}

// engineCache resolves the weight cache for engines in ns.
// A namespace that cannot be read is an error rather than an emptyDir, so a passing API hiccup does not flip every engine's volume and restart it.
func (r *InferenceDeploymentReconciler) engineCache(ctx context.Context, ns string) (engineCache, error) {
	if r.EngineWeightCacheDir == "" {
		return engineCacheFor("", nil), nil
	}
	var namespace corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: ns}, &namespace); err != nil {
		return engineCache{}, fmt.Errorf("read namespace %s for the engine weight cache: %w", ns, err)
	}
	return engineCacheFor(r.EngineWeightCacheDir, &namespace), nil
}

// mapNamespaceToInferenceDeployments enqueues every InferenceDeployment in the namespace whose labels changed.
func (r *InferenceDeploymentReconciler) mapNamespaceToInferenceDeployments(ctx context.Context, obj client.Object) []reconcile.Request {
	var list platformv1.InferenceDeploymentList
	if err := r.List(ctx, &list, client.InNamespace(obj.GetName())); err != nil {
		logf.FromContext(ctx).Error(err, "list InferenceDeployments for a namespace change", "namespace", obj.GetName())
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}

// mapPolicyToInferenceDeployments enqueues every InferenceDeployment whose queue label this policy decides.
//
// servingQueue reads the namespace's policies on every reconcile, but until this watch existed nothing
// re-reconciled when one of them changed.
// Creating a policy after the serving workload, or turning trainingQuota off, left the Deployment carrying a
// queue label the policy no longer justifies — or missing one it now grants — until an unrelated event
// happened to requeue it.
// The reconciler was correct and simply never ran.
//
// The namespace is the policy's TARGET rather than the policy's own: a GPUQuotaPolicy governs
// spec.targetNamespace and may live somewhere else entirely.
func (r *InferenceDeploymentReconciler) mapPolicyToInferenceDeployments(ctx context.Context, obj client.Object) []reconcile.Request {
	policy, ok := obj.(*platformv1.GPUQuotaPolicy)
	if !ok {
		// Another type reaching this mapper means the watch was wired to the wrong object, and guessing a
		// namespace from it would enqueue work for resources this policy does not govern.
		return nil
	}
	var list platformv1.InferenceDeploymentList
	if err := r.List(ctx, &list, client.InNamespace(policy.Spec.TargetNamespace)); err != nil {
		// A map function has no error return, so the only alternative to logging is dropping the failure on
		// the floor — and the symptom of that is a queue label that stays wrong with nothing anywhere saying
		// which policy stopped being watched.
		logf.FromContext(ctx).Error(err, "Could not list InferenceDeployments for GPUQuotaPolicy event",
			"policy", policy.Name, "targetNamespace", policy.Spec.TargetNamespace)
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{
			Name:      list.Items[i].Name,
			Namespace: list.Items[i].Namespace})
	}
	return reqs
}
