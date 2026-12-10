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
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// containerGPUs is one container's request of the resource.
//
// The API server copies a limit into an absent request for extended resources, so a pod read from the cluster has
// the request; the limit is read only for objects built without that defaulting.
func containerGPUs(c *corev1.Container, res corev1.ResourceName) int64 {
	if q, ok := c.Resources.Requests[res]; ok {
		return q.Value()
	}
	if q, ok := c.Resources.Limits[res]; ok {
		return q.Value()
	}
	return 0
}

// EffectiveGPURequest is the number of GPUs the scheduler reserves for the pod.
//
// Init containers run one at a time before the regular ones, so the pod needs the larger of the regular containers'
// sum and the largest single init container, and the device plugin allocates that many.
func EffectiveGPURequest(pod *corev1.Pod, res corev1.ResourceName) int64 {
	var regular int64
	for i := range pod.Spec.Containers {
		regular += containerGPUs(&pod.Spec.Containers[i], res)
	}
	var init int64
	for i := range pod.Spec.InitContainers {
		init = max(init, containerGPUs(&pod.Spec.InitContainers[i], res))
	}
	return max(regular, init)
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
	SkipNotStarted Skip = "not_started"
	// SkipNoFinish is a terminal pod with no container finish time, so its end cannot be read.
	SkipNoFinish Skip = "terminal_without_finish"
	// SkipEndBeforeStart is a pod whose latest finish precedes its earliest start, which is impossible evidence.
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
	Start time.Time
	// End is the latest container finish, set only when Terminal.
	End      time.Time
	Terminal bool
}

// statusTimes widens [start, end] by one container status.
func statusTimes(cs *corev1.ContainerStatus, start, end *time.Time) {
	// LastTerminationState is read beside State because a restart replaces State, and the previous run's start is
	// then the only record left of when the container first held the devices.
	for _, st := range []corev1.ContainerState{cs.LastTerminationState, cs.State} {
		var s, f metav1.Time
		switch {
		case st.Running != nil:
			s = st.Running.StartedAt
		case st.Terminated != nil:
			s, f = st.Terminated.StartedAt, st.Terminated.FinishedAt
		}
		if !s.IsZero() && (start.IsZero() || s.Time.Before(*start)) {
			*start = s.Time
		}
		if !f.IsZero() && f.Time.After(*end) {
			*end = f.Time
		}
	}
}

// Observe reads one pod's held interval from the timestamps the kubelet wrote.
func Observe(pod *corev1.Pod, res corev1.ResourceName, attr Attributor) (Observation, Skip) {
	gpus := EffectiveGPURequest(pod, res)
	if gpus <= 0 {
		return Observation{}, SkipNoGPU
	}
	var start, end time.Time
	for i := range pod.Status.InitContainerStatuses {
		statusTimes(&pod.Status.InitContainerStatuses[i], &start, &end)
	}
	for i := range pod.Status.ContainerStatuses {
		statusTimes(&pod.Status.ContainerStatuses[i], &start, &end)
	}
	if start.IsZero() {
		return Observation{}, SkipNotStarted
	}
	o := Observation{
		UID:         string(pod.UID),
		Namespace:   pod.Namespace,
		Name:        pod.Name,
		Attribution: attr.For(pod.Namespace),
		GPUs:        gpus,
		Start:       start,
	}
	if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		return o, SkipNone
	}
	if end.IsZero() {
		return Observation{}, SkipNoFinish
	}
	if end.Before(start) {
		return Observation{}, SkipEndBeforeStart
	}
	o.End, o.Terminal = end, true
	return o, SkipNone
}
