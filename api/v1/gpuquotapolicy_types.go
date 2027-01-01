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

package v1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EDIT THIS FILE!
//
// THIS IS SCAFFOLDING FOR YOU TO OWN!
//
// NOTE: json tags are required.
//
// Any new fields you add must have json tags for the fields to be serialized.

// GPUQuotaPolicySpec defines the desired state of GPUQuotaPolicy.
//
// The trainingQuota rule sits here rather than on the field because the field is omitempty: false is never stored, and a rule on an absent field is not evaluated, so false-to-true would pass unchecked.
// +kubebuilder:validation:XValidation:rule="(has(self.trainingQuota) && self.trainingQuota) == (has(oldSelf.trainingQuota) && oldSelf.trainingQuota)",message="trainingQuota is immutable: delete the policy, drain the namespace's GPU workloads, and create it again in the other mode"
// +kubebuilder:validation:XValidation:rule="!has(self.limits.classes) || (has(self.trainingQuota) && self.trainingQuota)",message="limits.classes needs trainingQuota: only the Kueue queue counts GPUs by class"
// +kubebuilder:validation:XValidation:rule="has(self.limits.classes) == has(oldSelf.limits.classes)",message="the choice between one plain limit and limits.classes is fixed at creation: delete the policy, drain the namespace's GPU workloads, and create it again"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.limits.classes) || !has(self.limits.classes) || oldSelf.limits.classes.all(o, self.limits.classes.exists(n, n.class == o.class))",message="a class cannot be taken out of limits.classes: set its gpuCount to 0 instead"
type GPUQuotaPolicySpec struct {
	// tenant is the logical tenant (team/org) this policy applies to.
	//
	// It is distinct from targetNamespace, but the platform supports one policy per tenant, not a tenant across namespaces.
	// A second training policy for the same tenant is Degraded, because the cluster-scoped gpu-<tenant> ClusterQueue already belongs to the first.
	// The gateway rate-limits and routes a tenant by its oldest policy alone, so models in another policy's namespace are unreachable under that tenant.
	//
	// It is immutable, for the reason targetNamespace is: the Kueue queues are named after the tenant, so changing it created gpu-<new> queues beside the gpu-<old> ones.
	// The old queues kept their nominal quota and stayed owned by the policy, which still exists, so nothing removed them and the tenant held two reservations.
	// To rename a tenant, delete the policy and create it again.
	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="tenant is immutable"
	Tenant string `json:"tenant"`

	// targetNamespace is the namespace into which quota objects are synced.
	//
	// It is immutable: a policy enforces quota in exactly one namespace for its lifetime.
	//
	// Changing it would orphan the ResourceQuota already synced into the old namespace (the reconciler only ever reconciles the namespace named here), so migration is done by deleting and recreating the policy rather than mutating this field.
	//
	// It must name a namespace: an empty string would make the gateway's namespaced lookup list every namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="targetNamespace is immutable"
	TargetNamespace string `json:"targetNamespace"`

	// gpuClass is a note of the GPU class (e.g. "l40s") this policy was written for.
	//
	// Nothing reads it.
	// Quota by class is set in limits.classes, and a policy without that list caps cards of every class together.
	// +optional
	GPUClass string `json:"gpuClass,omitempty"`

	// limits is the quota ceiling for this tenant in the target namespace.
	// +required
	Limits GPUQuotaLimits `json:"limits"`

	// rateLimit caps the per-tenant serving request rate enforced at the gateway (admission Layer 4).
	//
	// It is optional: a policy without rateLimit means the tenant has no gateway rate limit.
	// +optional
	RateLimit *GPUQuotaRateLimit `json:"rateLimit,omitempty"`

	// maxOutputTokens is the most output tokens one request of this tenant may ask for, over all the completions it asks for.
	//
	// The gateway refuses a request that asks for more with a 400 that names the cap, and no engine sees it.
	// It reads max_tokens and max_completion_tokens, and a request that sends both is held to the larger.
	// A limit that is not a whole number of at least 1 is refused too, because an engine may read it as another number than the gateway does.
	//
	// A request that sends no limit, or null, is not refused: the gateway writes the cap into it as max_tokens.
	// Without that, leaving the field out would ask for as much as the engine allows.
	//
	// The request's n multiplies its output, so each completion may ask for the cap divided by n, rounded down.
	//
	// It is optional: without it the gateway passes a request's own limit on untouched.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxOutputTokens int32 `json:"maxOutputTokens,omitempty"`

	// maxOpenRequests is the most requests of this tenant that may be at an engine at once, over every gateway replica that shares a store.
	//
	// The gateway answers one more with a 429 and the code inflight_limited.
	// When the gateway's --tenant-max-inflight flag also caps the tenant, the smaller of the two holds.
	//
	// Lowering it ends no request: new ones are refused until fewer than the new cap are open.
	// A request that was sent while the tenant had no cap at all is not counted, so the first cap holds fully once those have ended.
	// On the shared store a tenant's first cap can also be answered 503 for one lease, as after a restart of the store that lost its data.
	//
	// While the gateway cannot count, because its store does not answer or cannot hold a cap, a tenant with this cap is refused with a 503 and never served uncounted.
	//
	// It is optional: without it only the flag applies.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxOpenRequests int32 `json:"maxOpenRequests,omitempty"`

	// tokensPerMinute is the rate at which this tenant may use tokens, prompt and output together, over every gateway replica that shares a store.
	//
	// It is a budget of one minute's tokens that refills at this rate.
	// A request is served while the budget is above zero and is charged when it ends, with the engine's own count, which is also what its usage record holds.
	// So the requests that are open when the budget runs out take it below zero, and the tenant waits until that is refilled too.
	// Set maxOpenRequests and maxOutputTokens beside it, because together with the longest prompt they bound how far below zero it goes.
	//
	// The gateway answers one more with a 429, the code token_limited and a Retry-After that says when the budget is above zero again.
	// A response for which the engine gave no count is charged nothing, as its usage record holds no tokens.
	//
	// While the shared store does not answer, the gateway's --rate-limit-redis-failure-policy decides, as it does for rateLimit.
	//
	// It is optional: without it no tokens are counted against the tenant.
	// +kubebuilder:validation:Minimum=1
	// +optional
	TokensPerMinute int32 `json:"tokensPerMinute,omitempty"`

	// trainingQuota, when true, also publishes this tenant's GPU ceiling as a Kueue ClusterQueue for training admission.
	//
	// Training GPU quota then lives in Kueue rather than the namespace ResourceQuota, so the same GPUs are not counted twice.
	//
	// It is immutable, for the reason targetNamespace is: changing it in place moved the ceiling from one ledger to the other in a single reconcile, and GPU Pods already running under the namespace ResourceQuota stayed running with Kueue never counting them.
	//
	// To change it, delete the policy, let the namespace's GPU workloads finish or be removed, and create the policy again in the other mode.
	// Creating a policy over a namespace that still runs GPU Pods is not checked, so the drain is the operator's step.
	// +optional
	TrainingQuota bool `json:"trainingQuota,omitempty"`
}

// GPUQuotaRateLimit is the per-tenant token-bucket configuration consumed by the serving gateway.
type GPUQuotaRateLimit struct {
	// requestsPerMinute is the sustained request rate allowed for the tenant.
	// +kubebuilder:validation:Minimum=1
	RequestsPerMinute int32 `json:"requestsPerMinute"`

	// burst is the maximum momentary burst the bucket allows above the sustained rate.
	// +kubebuilder:validation:Minimum=1
	Burst int32 `json:"burst"`
}

// GPUQuotaLimits is the quota ceiling for a tenant.
//
// The sum rule keeps gpuCount true for every reader that knows only the plain number.
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || self.gpuCount == self.classes.map(c, c.gpuCount).sum()",message="gpuCount must equal the sum of classes[].gpuCount"
type GPUQuotaLimits struct {
	// gpuCount is the maximum number of GPUs (nvidia.com/gpu) allowed.
	//
	// With classes set it is their sum.
	//
	// Locally this is backed by simulated capacity, not real hardware.
	// +kubebuilder:validation:Minimum=0
	// +required
	GPUCount int32 `json:"gpuCount"`

	// classes splits the ceiling by GPU class, for a policy with trainingQuota.
	//
	// Without it the tenant may hold gpuCount cards of any class, and a job's class does not decide where it runs.
	// With it each class has its own ceiling, a job is charged to the class it names and runs only on nodes of that class, and a job naming a class that is not listed waits.
	// A Pod that names no class fits none of them and waits too; serving Pods are in that position today.
	//
	// Each class must be one a ResourceFlavor defines (internal/gpuclass), or the policy is Degraded.
	//
	// Whether the list is set is fixed at creation, and a class cannot be taken out of it.
	// Kueue does not evict a running workload when its flavor leaves the queue, and stops counting it against the quotas that remain.
	// Set a class to 0 to stop admitting it.
	// +optional
	// +listType=map
	// +listMapKey=class
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Classes []GPUClassLimit `json:"classes,omitempty"`
}

// GPUClassLimit is the ceiling for one GPU class.
type GPUClassLimit struct {
	// class is the GPU class, as a job names it in spec.gpuClass.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Class string `json:"class"`

	// gpuCount is the maximum number of GPUs of this class.
	// +kubebuilder:validation:Minimum=0
	// +required
	GPUCount int32 `json:"gpuCount"`
}

// GPUQuotaPolicyStatus defines the observed state of GPUQuotaPolicy.
type GPUQuotaPolicyStatus struct {
	// phase is the high-level sync state of the policy.
	// +kubebuilder:validation:Enum=Pending;Synced;Degraded
	// +optional
	Phase string `json:"phase,omitempty"`

	// observedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// lastTransitionTime is the time the phase last changed.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`

	// maxOutputTokens is the output cap of the generation in observedGeneration, and absent when it sets none.
	//
	// The gateway applies the caps of the tenant's oldest policy, in any phase, so those of a second policy for the tenant are reported here and not applied.
	// +optional
	MaxOutputTokens int32 `json:"maxOutputTokens,omitempty"`

	// maxOpenRequests is the cap on open requests of the generation in observedGeneration, and absent when it sets none.
	//
	// A smaller --tenant-max-inflight on the gateway still holds, and the controller cannot see that flag.
	// +optional
	MaxOpenRequests int32 `json:"maxOpenRequests,omitempty"`

	// tokensPerMinute is the token rate of the generation in observedGeneration, and absent when it sets none.
	// +optional
	TokensPerMinute int32 `json:"tokensPerMinute,omitempty"`

	// conditions represent the current state of the GPUQuotaPolicy resource.
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenant`
// +kubebuilder:printcolumn:name="Namespace",type=string,JSONPath=`.spec.targetNamespace`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// GPUQuotaPolicy is the Schema for the gpuquotapolicies API
type GPUQuotaPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of GPUQuotaPolicy
	// +required
	Spec GPUQuotaPolicySpec `json:"spec"`

	// status defines the observed state of GPUQuotaPolicy
	// +optional
	Status GPUQuotaPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// GPUQuotaPolicyList contains a list of GPUQuotaPolicy
type GPUQuotaPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []GPUQuotaPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&GPUQuotaPolicy{}, &GPUQuotaPolicyList{})
}
