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

package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// ErrNoRoute is the sentinel reported when no InferenceDeployment serves the requested model.
//
// Design rationale (design spec Error codes section): an unknown model must get a 404.
//
// This signals "no such model" rather than a read failure, so the caller translates it to 404.
var ErrNoRoute = errors.New("no inferencedeployment for model")

// BackendRef identifies the resolved serving backend, not just its URL.
//
// It is also everything the gateway reads from an InferenceDeployment for a request, taken in one look by backendRefOf.
// A grant holds it as the snapshot its request was admitted on, and compares the whole of it with a fresh one, so a field added here is covered there.
// TestADeploymentIsReadOnlyIntoTheSnapshot refuses a read that goes around it.
//
// A later scraper task needs the namespace, name, and port to build the backend's metrics URL and manage its telemetry lifecycle, which a bare *url.URL cannot provide.
type BackendRef struct {
	// Namespace and Name locate the InferenceDeployment, and its same-named Service, that serves the request.
	Namespace string
	Name      string
	// UID tells the InferenceDeployment from a later one of the same name.
	UID types.UID
	// Port is the Service port the InferenceDeployment serves on.
	Port int32
	// URL is the in-cluster address the proxy forwards the request to.
	URL *url.URL
	// Model is the requested model name, carried through for metric labels.
	Model string
	// Admission is AdmissionHoldCap when the controller reports the cap in force for this object's current generation.
	// Empty means the gateway's process-wide mode applies, as it did before backends had a mode.
	Admission AdmissionMode
	// MaxHold is a HoldCap backend's hold, from its spec, and zero for any other.
	MaxHold time.Duration
	// PriorityScheduled says the controller reports its rendered engine serving this backend, and every engine it
	// renders schedules by request priority (internal/controller/inference_engine.go, pinned by a test there).
	// False for a backend the controller does not render, whose engine may reject a priority it was not built for.
	PriorityScheduled bool
	// MayPrioritySchedule says an engine serving this backend may schedule by request priority even though
	// PriorityScheduled cannot yet vouch for it: the spec asks for a rendered engine, or the controller reported one in
	// force for some generation, so during a rollout or while the controller is away the Pods serving it may be ones
	// that do.
	// It decides only whether a caller's own priority is removed, never whether the tier's is injected.
	MayPrioritySchedule bool
	// CountsWhileRunning says the engine serving this backend is one a recorded exchange shows to send a token count on
	// every chunk when it is asked (runningcount.go).
	// False for any other, which may refuse a request that carries the field.
	CountsWhileRunning bool
	// Routing is the routing policy the InferenceDeployment's spec names, empty when it names none.
	// It is read from the spec because the gateway alone applies it: nothing is rendered or rolled out for it.
	Routing string
	// ServiceConflicted is serviceConflicted, which is false for every backend a request is routed to and may become true afterwards.
	ServiceConflicted bool
	// Traffic is the weight the deployment declares for a release in steps, and zero for one that declares none.
	Traffic trafficShare
	enginePicking
	// Engines is how many engines may answer behind this backend's Service: the larger of the replicas asked for and
	// the replicas reported ready, so a scale-down still counts the engines that have not gone yet.
	// It is at least 2 when an autoscaler owns the replicas, because then neither number bounds the engines serving.
	// A guard that reads one engine's state through the Service reads whichever engine answered, not the one the
	// request will reach, once this exceeds 1.
	Engines int32
}

// enginePicking is who chooses the engine Pod of a deployment, and among which Pods.
// It is the one part of a BackendRef that is settled when the request is placed and not when it is admitted (Server.settle), because no account in admission depends on it.
type enginePicking struct {
	// Delegation says whether the deployment's endpoint picker chooses.
	Delegation delegation
	// PickerConflicted is pickerConflicted, and like the UIDs below it is empty while the picker is not in force.
	PickerConflicted bool
	// PickerService and EngineService are the UIDs of the two Services the operator recorded as its own, whose Pods alone are asked and served by.
	PickerService, EngineService types.UID
}

// backendRefOf is everything the gateway goes by when it admits, routes and sends a request to d.
func backendRefOf(d *platformv1.InferenceDeployment) *BackendRef {
	port := servingPort(d)
	mode, maxHold := backendAdmission(d)
	return &BackendRef{
		Namespace: d.Namespace, Name: d.Name, UID: d.UID, Port: port, Model: d.Spec.Model.Name,
		// The controller names the Service after the InferenceDeployment in the same namespace, so the in-cluster address is http://<name>.<namespace>.svc:<port>.
		// Under mutual TLS the same name is what the engine's certificate has to carry.
		URL:       &url.URL{Scheme: engineScheme(d), Host: fmt.Sprintf("%s.%s.svc:%d", d.Name, d.Namespace, port)},
		Admission: mode, MaxHold: maxHold,
		PriorityScheduled: enginePriorityScheduled(d), MayPrioritySchedule: engineMayPrioritySchedule(d),
		CountsWhileRunning: engineCountsWhileRunning(d),
		Routing:            specRouting(d), Engines: servingEngines(d), ServiceConflicted: serviceConflicted(d),
		Traffic:       trafficOf(d),
		enginePicking: pickingOf(d),
	}
}

// pickingOf reads what a delegated request goes by only while the picker is in force.
// Until then the operator is still filling it in, and no request sent by the Service may be refused for that.
func pickingOf(d *platformv1.InferenceDeployment) enginePicking {
	if mode := delegationOf(d); mode != delegationInForce {
		return enginePicking{Delegation: mode}
	}
	return enginePicking{Delegation: delegationInForce, PickerConflicted: pickerConflicted(d),
		PickerService: d.Status.EndpointPickerServiceUID, EngineService: d.Status.EngineServiceUID}
}

// backendNow is what a BackendRef's deployment is by now, or an error when it is gone.
func (s *Server) backendNow(ctx context.Context, b *BackendRef) (*BackendRef, error) {
	var d platformv1.InferenceDeployment
	if err := s.Client.Get(ctx, types.NamespacedName{Namespace: b.Namespace, Name: b.Name}, &d); err != nil {
		return nil, err
	}
	return backendRefOf(&d), nil
}

// servingEngines is how many engines may be serving d right now.
func servingEngines(d *platformv1.InferenceDeployment) int32 {
	n := max(d.Spec.Replicas, d.Status.ReadyReplicas)
	// Under an external replica owner spec.replicas is only the starting count, and an autoscaler can add an engine before status reports it ready.
	// So such a backend is never taken for one engine, and the guards that need exactly one stand aside.
	if d.Spec.ReplicasOwner == platformv1.ReplicasOwnerExternal {
		n = max(n, 2)
	}
	// Under spec.autoscaling the controller may add engines up to maxReplicas before status reports them, so that is the bound.
	if d.Spec.Autoscaling != nil {
		n = max(n, d.Spec.Autoscaling.MaxReplicas)
	}
	return n
}

// specRouting is the policy an InferenceDeployment asks for, or "".
func specRouting(d *platformv1.InferenceDeployment) string {
	if d.Spec.Routing == nil {
		return ""
	}
	return d.Spec.Routing.Policy
}

// enginePriorityScheduled reports whether the controller says its rendered engine is the one serving d.
//
// Read from the EngineInForce condition, never from spec.engine alone, for the reason backendAdmission reads HoldCap
// from status: adding spec.engine to a backend says what is wanted, and until the rollout completes the Pods serving it
// are the old ones, which may not accept a priority.
// Only a vLLM engine counts, because Triton's frontend refuses a request that carries one.
// A condition from an older generation is not trusted.
func enginePriorityScheduled(d *platformv1.InferenceDeployment) bool {
	if d.Spec.Engine == nil || d.Spec.Engine.VLLM == nil {
		return false
	}
	c := meta.FindStatusCondition(d.Status.Conditions, platformv1.ConditionEngineInForce)
	return c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == d.Generation
}

// engineMayPrioritySchedule reports whether an engine serving d may schedule by request priority: the spec asks for
// a rendered engine, or the controller reported one in force at any generation.
// A Triton spec counts too: a vLLM engine rendered before the spec turned to Triton may still be the one serving, and
// Triton's own frontend refuses a request that carries a priority.
//
// enginePriorityScheduled distrusts an older generation's condition because injecting a priority into an engine that
// cannot take it fails the request; removing a caller's priority from one that does not schedule by it costs nothing,
// so the strip trusts every sign that one might.
func engineMayPrioritySchedule(d *platformv1.InferenceDeployment) bool {
	if d.Spec.Engine != nil {
		return true
	}
	c := meta.FindStatusCondition(d.Status.Conditions, platformv1.ConditionEngineInForce)
	return c != nil && c.Status == metav1.ConditionTrue
}

// backendAdmission reads the mode in force from status, never from the spec alone, because the spec says what was asked and only the controller knows when the capped engine is the one serving.
// A spec still asking for HoldCap is required as well, so turning HoldCap off takes effect here before the controller catches up.
// A status from an older generation is not trusted, so a maxHold edit leaves the backend on the process-wide mode until the controller reports HoldCap again; that loses protection for a moment and never holds requests for an engine without the cap.
func backendAdmission(d *platformv1.InferenceDeployment) (AdmissionMode, time.Duration) {
	a, st := d.Spec.Admission, d.Status.Admission
	if a == nil || a.Mode != platformv1.AdmissionModeHoldCap || a.MaxHold == nil {
		return "", 0
	}
	if st == nil || st.Mode != platformv1.AdmissionModeHoldCap || st.ObservedGeneration != d.Generation {
		return "", 0
	}
	return AdmissionHoldCap, a.MaxHold.Duration
}

// servingPort returns the port the InferenceDeployment serves on.
//
// spec.port carries +kubebuilder:default=8080, so anything that went through the API server already has it set and zero cannot occur in production.
//
// The fake client used in tests applies no defaulting, though, and a URL built on port 0 is unroutable, hence the same fallback here.
func servingPort(infd *platformv1.InferenceDeployment) int32 {
	if infd.Spec.Port == 0 {
		return 8080
	}
	return infd.Spec.Port
}

// olderInfD reports whether a takes precedence over b.
//
// The earlier creationTimestamp wins, and on an exact tie the lexicographically smaller name wins.
//
// The name tie-break is what makes the order total: creationTimestamp has second granularity, so two objects created in the same second compare equal and a timestamp-only rule leaves them unordered.
//
// Names are unique within a namespace, so comparing them always decides.
//
// olderPolicy in ratelimit.go applies the same rule to GPUQuotaPolicy.
func olderInfD(a, b *platformv1.InferenceDeployment) bool {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		// Same timestamp, so tie-break on ascending name.
		return a.Name < b.Name
	}
	return a.CreationTimestamp.Before(&b.CreationTimestamp)
}

// serviceConflicted reports whether the controller last found the same-name Service owned by someone else.
//
// The condition's observedGeneration is deliberately not compared.
// A spec edit bumps the generation without changing who owns the Service, so only the controller's next look may clear it.
// Every other Available=False reason, a rollout among them, still routes: the Service is the platform's and old Pods serve.
//
// This blocks only a conflict the controller has observed.
// Before the first reconcile, or right after the Service is replaced, nothing has been observed and the deployment still routes.
//
// A routing record that opted in with RouteToUnownedServiceAnnotation keeps routing, because its author chose that Service.
func serviceConflicted(d *platformv1.InferenceDeployment) bool {
	if d.Annotations[platformv1.RouteToUnownedServiceAnnotation] == "true" {
		return false
	}
	c := meta.FindStatusCondition(d.Status.Conditions, platformv1.ConditionAvailable)
	return c != nil && c.Status == metav1.ConditionFalse && c.Reason == platformv1.ReasonServiceConflict
}

// backendsFor resolves the requested model to every InferenceDeployment serving it, ordered head first, or ErrNoRoute if none does.
//
// Design rationale (design spec Components section): the lookup goes through the ModelNameIndex field index on the cache, so it needs no CR field selector and no per-request apiserver call.
//
// Scoping the lookup to the policy's TargetNamespace is what isolates tenants: distinct tenants commonly serve the same model name, so dropping the namespace would leak requests across them.
//
// Design rationale (design spec Identity model section): nothing stops two InferenceDeployments from serving the same model.
//
// Requests must not bounce between backends in that case, so exactly one is chosen by a deterministic rule (oldest wins, ties break on ascending name) and the duplicate is logged.
// backendsFor returns every backend serving the model, ordered, head first.
func (s *Server) backendsFor(ctx context.Context, policy *platformv1.GPUQuotaPolicy, model string) ([]*BackendRef, error) {
	// An empty namespace makes client.InNamespace list every namespace, which would route this tenant to another
	// tenant's deployment of the same model.
	// The CRD refuses one, and this refuses it again for objects admitted before that rule.
	if policy.Spec.TargetNamespace == "" {
		return nil, ErrNoRoute
	}
	var list platformv1.InferenceDeploymentList
	if err := s.Client.List(ctx, &list,
		client.InNamespace(policy.Spec.TargetNamespace),
		client.MatchingFields{ModelNameIndex: model}); err != nil {
		return nil, fmt.Errorf("list inferencedeployments: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, ErrNoRoute
	}

	// Sorted oldest-first, and the ORDER is the routing policy rather than a tidiness detail.
	//
	// A second deployment serving the same model used to be logged as an operator problem and then discarded.
	// It is the ordinary shape of a served model — a rollout, a second replica set, a spare — and discarding it
	// meant a request failed whenever the one chosen backend was down, while a healthy alternative sat one list
	// entry away.
	// The head stays exactly what it was, so a single-backend model routes identically and no existing
	// behaviour moves; the tail is what fallback walks.
	//
	// Oldest-first rather than newest, because a request must resolve deterministically across gateway
	// replicas: two gateways picking different heads for the same model would make latency depend on which
	// one a client happened to reach.
	//
	// A routing policy that every candidate names reorders this list per request (routing.go); without one this
	// order is the routing.
	encrypted, withheld := wantsTLS(list.Items), false
	sorted := make([]*platformv1.InferenceDeployment, 0, len(list.Items))
	for i := range list.Items {
		// The same-name Service of a ServiceConflict deployment is not the platform's, so no request may reach it, as head or as fallback.
		if serviceConflicted(&list.Items[i]) {
			continue
		}
		if encrypted && engineScheme(&list.Items[i]) != schemeTLS {
			withheld = true
			continue
		}
		sorted = append(sorted, &list.Items[i])
	}
	if len(sorted) == 0 && withheld {
		return nil, errTLSRequired
	}
	if len(sorted) == 0 {
		return nil, ErrNoRoute
	}
	slices.SortFunc(sorted, func(a, b *platformv1.InferenceDeployment) int {
		switch {
		case olderInfD(a, b):
			return -1
		case olderInfD(b, a):
			return 1
		default:
			return 0
		}
	})
	refs := make([]*BackendRef, 0, len(sorted))
	for _, d := range sorted {
		refs = append(refs, backendRefOf(d))
	}
	return refs, nil
}
