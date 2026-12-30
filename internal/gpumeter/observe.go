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

// Package gpumeter meters the GPU-seconds each tenant's pods hold.
//
// Design of record: docs/superpowers/specs/2026-12-10-gpu-second-metering-design.md.
// It produces GPU-seconds labelled by how they were observed, and prices nothing.
package gpumeter

import (
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	resourcehelper "k8s.io/component-helpers/resource"

	platformv1 "github.com/lkhun9311/gpu-mlops-platform-control-plane/api/v1"
)

// DefaultResource is the GPU resource metered when no other is configured.
const DefaultResource corev1.ResourceName = "nvidia.com/gpu"

// States an interval can be in.
const (
	// StateOpen is a pod seen holding GPUs and not yet seen ending.
	StateOpen = "open"
	// StateObserved is a pod seen in a terminal phase, whose end the kubelet wrote.
	StateObserved = "observed"
	// StateUnobservedEnd is a pod seen holding GPUs that was gone before a terminal phase was seen.
	StateUnobservedEnd = "unobserved_end"
	// StateEndUnknown is a pod seen in a terminal phase whose regular containers do not all carry a finish time for
	// their final run, so nothing the kubelet wrote says when it stopped holding its devices.
	StateEndUnknown = "end_unknown"
)

// Reasons a pod's GPU time is not attributed to a tenant.
const (
	// ReasonNoPolicy is a namespace no GPUQuotaPolicy targets.
	ReasonNoPolicy = "no_policy"
	// ReasonMultiplePolicies is a namespace more than one GPUQuotaPolicy targets, so picking one would be a guess.
	ReasonMultiplePolicies = "multiple_policies"
	// ReasonEmptyTenant is a namespace whose one policy has an empty spec.tenant.
	// The API accepts an empty tenant, and the empty tenant is where unattributed time is kept, so the two must not
	// share a name.
	ReasonEmptyTenant = "empty_tenant"
)

// Attribution is the tenant a pod's GPU time is metered under.
type Attribution struct {
	// Tenant is empty exactly when Unattributed is not.
	Tenant string
	// Unattributed is the reason no tenant was assigned, empty when one was.
	Unattributed string
}

// Attributor maps a namespace to the tenants of the policies that target it.
type Attributor map[string][]string

// NewAttributor indexes policies by their target namespace.
func NewAttributor(policies []platformv1.GPUQuotaPolicy) Attributor {
	a := Attributor{}
	for _, p := range policies {
		a[p.Spec.TargetNamespace] = append(a[p.Spec.TargetNamespace], p.Spec.Tenant)
	}
	return a
}

// For returns the attribution of a pod in namespace ns.
func (a Attributor) For(ns string) Attribution {
	tenants := a[ns]
	switch {
	case len(tenants) == 0:
		return Attribution{Unattributed: ReasonNoPolicy}
	case len(tenants) > 1:
		// Two policies claiming one namespace is a misconfiguration, and either answer would bill one tenant for the
		// other's pods.
		return Attribution{Unattributed: ReasonMultiplePolicies}
	case tenants[0] == "":
		return Attribution{Unattributed: ReasonEmptyTenant}
	default:
		return Attribution{Tenant: tenants[0]}
	}
}

// EffectiveGPURequest is the number of GPUs the scheduler reserves for the pod, and so the number the device plugin
// allocates to it.
//
// It is the upstream helper the scheduler and the kubelet use, so the rule cannot drift from theirs.
// That rule adds sidecar init containers (restartPolicy Always) to the regular containers' sum, because they keep
// running beside them, and to the init term of every init container after them, because they are already running
// while it initialises.
// Pod overhead is kept, because a RuntimeClass may reserve the resource as overhead and the scheduler then counts it
// against the node, so no other pod can have it while this one runs.
// Pod-level resources are left out because they cannot carry an extended resource.
func EffectiveGPURequest(pod *corev1.Pod, res corev1.ResourceName) int64 {
	reqs := resourcehelper.PodRequests(pod, resourcehelper.PodResourcesOptions{
		SkipPodLevelResources: true,
	})
	q := reqs[res]
	return q.Value()
}

// ValidateResource refuses a resource name that is not an extended resource.
//
// A native resource such as cpu or memory would be read as a device count, and Quantity.Value rounds a fractional
// CPU request up to a whole one, so a misconfiguration would print plausible GPU-seconds instead of failing.
// The test is the one Kubernetes applies to extended resources: a qualified name outside the kubernetes.io domain,
// not under the requests. prefix and not a hugepages size.
func ValidateResource(res corev1.ResourceName) error {
	name := string(res)
	switch {
	case !strings.Contains(name, "/") || strings.Contains(name, "kubernetes.io/"):
		return fmt.Errorf("%q is a native resource, not an extended one such as %s", name, DefaultResource)
	case strings.HasPrefix(name, "requests.") || strings.HasPrefix(name, corev1.ResourceHugePagesPrefix):
		return fmt.Errorf("%q is not an extended resource name", name)
	}
	if errs := validation.IsQualifiedName(name); len(errs) > 0 {
		return fmt.Errorf("%q is not a qualified resource name: %s", name, strings.Join(errs, "; "))
	}
	// Quota names the resource as requests.<name>, and Kubernetes refuses an extended resource whose quota form is
	// not a qualified name either, so pods could never request one that passed only the bare check.
	if errs := validation.IsQualifiedName("requests." + name); len(errs) > 0 {
		return fmt.Errorf("%q is too long for its quota form requests.%s: %s", name, name, strings.Join(errs, "; "))
	}
	return nil
}

// Skip says why a listed pod produced no observation.
type Skip string

// Reasons a listed pod produces no observation.
const (
	// SkipNone means the pod was observed.
	SkipNone Skip = ""
	// SkipNoGPU is a pod that requests none of the resource.
	SkipNoGPU Skip = "no_gpu_request"
	// SkipNotStarted is a pod none of whose containers has started, so it holds no time the design counts yet.
	// A container whose every attempt failed to start is one of these.
	SkipNotStarted Skip = "not_started"
	// SkipStartLost is a pod that is still there, whose status carries no start and does not account for every attempt.
	SkipStartLost Skip = "start_lost"
	// SkipEndBeforeStart is a pod whose final finish precedes its earliest start, which is impossible evidence.
	SkipEndBeforeStart Skip = "end_before_start"
)

// Observation is what one list said about one GPU pod.
type Observation struct {
	UID       string
	Namespace string
	Name      string
	Attribution
	GPUs int64
	// Start is the earliest container start the pod's status still carries.
	// It is zero only on a terminal observation whose status lost every start.
	Start time.Time
	// StartIncomplete is true when some container has restarted more often than the runs its status still shows, so
	// a run before Start is known to have existed and its start is lost.
	StartIncomplete bool
	// Terminal is true when the pod phase is Succeeded or Failed.
	Terminal bool
	// End is the latest finish of the regular containers' final runs, set only when every one of them carries it.
	// A zero End on a terminal observation means the end is unknown.
	End time.Time
	// Created is when the pod object was created, the earliest moment it can have held anything.
	Created time.Time
	// AnsweredBy is a moment no earlier than the API server's answer that showed the pod.
	// What the pod did by then can be later than the start of the list, so an unknown end is bounded by this.
	// Zero means the start of the list.
	AnsweredBy time.Time
	// Unplaceable is set when the pod was seen and nothing it shows can be turned into an interval.
	// Such an observation changes no interval and is recorded as an unplaced pod.
	Unplaceable string
}

// Reasons a pod is recorded as unplaced.
const (
	// UnplacedStartLost is a pod with an attempt its status does not account for and no start, whether it ended or waits for its next run.
	UnplacedStartLost = "start_lost"
	// UnplacedEndBeforeStart is a terminal pod whose latest finish is before its earliest start.
	UnplacedEndBeforeStart = "end_before_start"
	// UnplacedRefused is a pod with no row whose observation the ledger's constraints refused.
	UnplacedRefused = "refused"
)

// earliestStart lowers start to the earliest start one container status carries.
func earliestStart(cs *corev1.ContainerStatus, start *time.Time) {
	// LastTerminationState is read beside State because a restart replaces State, and the previous run's start is
	// then the only record left of when the container first held the devices.
	for _, st := range []corev1.ContainerState{cs.LastTerminationState, cs.State} {
		var s metav1.Time
		switch {
		case st.Running != nil:
			s = st.Running.StartedAt
		case st.Terminated != nil:
			s = st.Terminated.StartedAt
		}
		if held(s) && (start.IsZero() || s.Time.Before(*start)) {
			*start = s.Time
		}
	}
}

// held reports whether a start time says the container held its devices from that moment.
//
// A container the runtime could not start is reported terminated with a start at the Unix epoch, not with none.
// That is a time before any pod existed, and read as a start it would date the pod's interval from 1970, which the
// ledger refuses for the whole list.
func held(t metav1.Time) bool { return t.UnixNano() > 0 }

// unstartedRuns counts the runs a pod's status reports as terminated without ever having started.
// They hold no time, and the count is reported so that a pod left out for this reason is not left out silently.
func unstartedRuns(pod *corev1.Pod) int {
	n := 0
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range list {
			for _, st := range []corev1.ContainerState{list[i].LastTerminationState, list[i].State} {
				if st.Terminated != nil && !st.Terminated.StartedAt.IsZero() && !held(st.Terminated.StartedAt) {
					n++
				}
			}
		}
	}
	return n
}

// runsLost reports whether a container has had more runs than its status still shows with a start time.
//
// The kubelet increments restartCount when it creates the next instance of a container, so a container whose
// instances have numbered n reports n-1, whether the latest instance is running, terminated or dead and waiting out
// a back-off.
// Every container that has run at all has therefore run restartCount+1 times, and only those runs whose status
// carries a startedAt are visible: the current state and the last termination, at most two.
// An attempt the runtime could not start carries the Unix epoch and is accounted for too: it is known to have held
// nothing.
// A running container with that start is not, because it holds its devices since a moment nobody wrote.
// A container that shows no run has lost none, and the API reads a status with no state as waiting.
// If the kubelet instead counted at each death, a waiting container would have run restartCount times and this test
// would mark it lost when it is not, which keeps a complete interval out of EXACT rather than an incomplete one in.
func runsLost(cs *corev1.ContainerStatus) bool {
	if !hasRun(cs) {
		return false
	}
	shown := 0
	if cs.State.Running != nil && held(cs.State.Running.StartedAt) {
		shown++
	}
	if cs.State.Terminated != nil && !cs.State.Terminated.StartedAt.IsZero() {
		shown++
	}
	if t := cs.LastTerminationState.Terminated; t != nil && !t.StartedAt.IsZero() {
		shown++
	}
	return shown < int(cs.RestartCount)+1
}

// hasRun reports whether a container's status shows any run at all, with its times or without them.
func hasRun(cs *corev1.ContainerStatus) bool {
	return cs.RestartCount > 0 || cs.State.Running != nil || cs.State.Terminated != nil || cs.LastTerminationState.Terminated != nil
}

// finalEnd is the latest finish of the regular containers' current runs, and false unless every regular container
// has one.
// An init container's finish and a previous run's finish are never read, because the pod can run long after either.
func finalEnd(pod *corev1.Pod) (time.Time, bool) {
	statuses := make(map[string]*corev1.ContainerStatus, len(pod.Status.ContainerStatuses))
	for i := range pod.Status.ContainerStatuses {
		statuses[pod.Status.ContainerStatuses[i].Name] = &pod.Status.ContainerStatuses[i]
	}
	var end time.Time
	for _, c := range pod.Spec.Containers {
		cs := statuses[c.Name]
		if cs == nil || cs.State.Terminated == nil || cs.State.Terminated.FinishedAt.IsZero() {
			return time.Time{}, false
		}
		if f := cs.State.Terminated.FinishedAt.Time; f.After(end) {
			end = f
		}
	}
	return end, len(pod.Spec.Containers) > 0
}

// Observe reads one pod's held interval from the timestamps the kubelet wrote.
func Observe(pod *corev1.Pod, res corev1.ResourceName, attr Attributor) (Observation, Skip) {
	gpus := EffectiveGPURequest(pod, res)
	if gpus <= 0 {
		return Observation{}, SkipNoGPU
	}
	var start time.Time
	lost := false
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for i := range list {
			earliestStart(&list[i], &start)
			lost = lost || runsLost(&list[i])
		}
	}
	terminal := pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
	// With no start and nothing lost, every attempt so far is known never to have started.
	// Recording such a pod as unplaced would refuse its windows for good although it used no GPU.
	if start.IsZero() && !terminal && !lost {
		return Observation{}, SkipNotStarted
	}
	o := Observation{
		UID:             string(pod.UID),
		Namespace:       pod.Namespace,
		Name:            pod.Name,
		Attribution:     attr.For(pod.Namespace),
		GPUs:            gpus,
		Start:           start,
		StartIncomplete: lost,
		Created:         pod.CreationTimestamp.Time,
	}
	if !terminal && start.IsZero() {
		// A pod in a back-off may be gone before it shows a start again, and nothing else would say that it held its devices.
		o.Unplaceable = UnplacedStartLost
		return o, SkipStartLost
	}
	if !terminal {
		return o, SkipNone
	}
	o.Terminal = true
	// A terminal status that has lost every start, as ContainerStatusUnknown can, still says the pod stopped.
	// It is passed on with a zero Start, so the store can close a row it already holds and create none.
	if start.IsZero() {
		return o, SkipNone
	}
	end, ok := finalEnd(pod)
	if !ok {
		return o, SkipNone
	}
	if end.Before(start) {
		// Still skipped as an interval, and handed on so the ledger can say that a pod it has no time for was seen.
		return Observation{UID: o.UID, Namespace: o.Namespace, Name: o.Name, Attribution: o.Attribution, GPUs: gpus,
			Terminal: true, Created: o.Created, Unplaceable: UnplacedEndBeforeStart}, SkipEndBeforeStart
	}
	o.End = end
	return o, SkipNone
}
