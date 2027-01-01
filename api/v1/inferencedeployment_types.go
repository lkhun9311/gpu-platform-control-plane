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
	"k8s.io/apimachinery/pkg/types"
)

// EDIT THIS FILE!
//
// THIS IS SCAFFOLDING FOR YOU TO OWN!
//
// NOTE: json tags are required.
//
// Any new fields you add must have json tags for the fields to be serialized.

// InferenceDeploymentSpec defines the desired state of InferenceDeployment.
// +kubebuilder:validation:XValidation:rule="!has(self.admission) || self.admission.mode != 'HoldCap' || has(self.engine)",message="admission.mode HoldCap requires spec.engine: the cap is guaranteed only on an engine this controller renders"
// +kubebuilder:validation:XValidation:rule="!has(self.admission) || has(self.admission.maxHold) == (self.admission.mode == 'HoldCap')",message="admission.maxHold is set exactly when admission.mode is HoldCap"
// +kubebuilder:validation:XValidation:rule="!has(self.admission) || self.admission.mode != 'HoldCap' || self.replicas <= 1",message="admission.mode HoldCap requires replicas at most 1: serial-prefill keys on the Service, so two engines behind it would be serialized as one"
// +kubebuilder:validation:XValidation:rule="!has(self.routing) || self.routing.policy != 'PrefixAffinity' || self.replicas <= 1",message="routing.policy PrefixAffinity requires replicas at most 1: the Service spreads a deployment's requests over its engines, so the prefix the gateway remembers is cached on only one of them"
// +kubebuilder:validation:XValidation:rule="!has(self.replicasOwner) || self.replicasOwner != 'External' || !has(self.admission) || self.admission.mode != 'HoldCap'",message="replicasOwner External refuses admission.mode HoldCap: HoldCap requires one engine, and an autoscaler may add a second"
// +kubebuilder:validation:XValidation:rule="!has(self.replicasOwner) || self.replicasOwner != 'External' || !has(self.routing) || self.routing.policy != 'PrefixAffinity'",message="replicasOwner External refuses routing.policy PrefixAffinity: PrefixAffinity requires one engine, and an autoscaler may add a second"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.replicasOwner) || self.replicasOwner != 'External'",message="autoscaling refuses replicasOwner External: both would write the Deployment's replicas"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.admission) || self.admission.mode != 'HoldCap'",message="autoscaling refuses admission.mode HoldCap: HoldCap requires one engine, and the autoscaler may add a second"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.routing) || self.routing.policy != 'PrefixAffinity'",message="autoscaling refuses routing.policy PrefixAffinity: PrefixAffinity requires one engine, and the autoscaler may add a second"
// +kubebuilder:validation:XValidation:rule="!has(self.routing) || self.routing.policy != 'PendingPrefill' || self.replicas <= 1",message="routing.policy PendingPrefill requires replicas at most 1: it routes by the same prefix index as PrefixAffinity, so the prefix the gateway remembers is cached on only one engine"
// +kubebuilder:validation:XValidation:rule="!has(self.replicasOwner) || self.replicasOwner != 'External' || !has(self.routing) || self.routing.policy != 'PendingPrefill'",message="replicasOwner External refuses routing.policy PendingPrefill: PendingPrefill requires one engine, and an autoscaler may add a second"
// +kubebuilder:validation:XValidation:rule="!has(self.autoscaling) || !has(self.routing) || self.routing.policy != 'PendingPrefill'",message="autoscaling refuses routing.policy PendingPrefill: PendingPrefill requires one engine, and the autoscaler may add a second"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || self.gpuCount == 1",message="spec.engine requires gpuCount 1: its only profile is one engine on one A10G"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || self.model.storageUri.matches('^hf://[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$') || (has(self.engine.vllm) && has(self.model.manifestSHA256))",message="spec.engine requires model.storageUri of the form hf://<org>/<repo>, or for engine.vllm s3://<bucket>/<path> with model.manifestSHA256"
// +kubebuilder:validation:XValidation:rule="!has(self.model.manifestSHA256) || !has(self.backend) || self.backend != 'KServe'",message="model.manifestSHA256 refuses backend KServe: the predictor is not rendered with the container that downloads the model"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.vllm) || self.engine.vllm.profile == 'experimental-a10g' || self.image.endsWith('@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967')",message="spec.engine requires spec.image pinned to the vLLM v0.27.1 digest the profile was measured on, from any registry"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.vllm) || !has(self.engine.vllm.experimental) || ((self.engine.vllm.experimental.release == 'v0.27.1' && self.image.endsWith('@sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967')) || (self.engine.vllm.experimental.release == 'v0.32.0' && self.image.endsWith('@sha256:befccf0e7e4089aa23926bb6f887a85c0d46c2a99e6de5c5ffdf5cb7957c5b34')))",message="engine.vllm.experimental requires spec.image pinned to the digest reviewed for its release, from any registry"
// +kubebuilder:validation:XValidation:rule="!has(self.admission) || self.admission.mode != 'HoldCap' || !has(self.engine) || !has(self.engine.vllm) || self.engine.vllm.profile == 'v0.27.1-a10g'",message="admission.mode HoldCap requires engine profile v0.27.1-a10g: HoldCap was measured with prefix caching off"
// +kubebuilder:validation:XValidation:rule="(has(self.backend) ? self.backend : 'Native') == (has(oldSelf.backend) ? oldSelf.backend : 'Native')",message="spec.backend cannot change: serve the model from a second InferenceDeployment on the other backend, then delete this one"
// +kubebuilder:validation:XValidation:rule="!has(self.backend) || self.backend != 'KServe' || !has(self.admission) || self.admission.mode != 'HoldCap'",message="backend KServe refuses admission.mode HoldCap: the cap is proven only on a Recreate rollout this controller writes, and KServe owns the rollout"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.rollout) || self.engine.rollout != 'Surge' || !has(self.admission) || self.admission.mode != 'HoldCap'",message="engine.rollout Surge refuses admission.mode HoldCap: a surge serves the old and the new engine together, and the cap holds only while one engine serves"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.rollout) || self.engine.rollout != 'Surge' || !has(self.backend) || self.backend != 'KServe'",message="engine.rollout Surge refuses backend KServe: KServe owns the predictor's rollout, and this controller has not reviewed how it surges"
// +kubebuilder:validation:XValidation:rule="!has(self.backend) || self.backend != 'KServe' || !has(self.replicasOwner) || self.replicasOwner != 'External'",message="backend KServe refuses replicasOwner External: KServe owns the predictor's autoscaler, and this controller pins it to spec.replicas"
// +kubebuilder:validation:XValidation:rule="!has(self.backend) || self.backend != 'KServe' || !has(self.autoscaling)",message="backend KServe refuses autoscaling: the autoscaler scales a Deployment this controller renders, and KServe owns the predictor's replicas"
// +kubebuilder:validation:XValidation:rule="!has(self.endpointSelection) || self.endpointSelection != 'Delegated' || !has(self.backend) || self.backend != 'KServe'",message="endpointSelection Delegated refuses backend KServe: KServe renders its own endpoint picker, and two would disagree about the same Pods"
// +kubebuilder:validation:XValidation:rule="!has(self.endpointSelection) || self.endpointSelection != 'Delegated' || !has(self.admission) || self.admission.mode != 'HoldCap'",message="endpointSelection Delegated refuses admission.mode HoldCap: HoldCap was measured with no endpoint picker in the path"
// +kubebuilder:validation:XValidation:rule="!has(self.endpointSelection) || self.endpointSelection != 'Delegated' || !has(oldSelf.endpointSelection) || oldSelf.endpointSelection != 'Delegated' || (has(self.port) ? self.port : 8080) == (has(oldSelf.port) ? oldSelf.port : 8080)",message="spec.port cannot change while endpointSelection is Delegated: a pool names its port by number, so every engine still on the old port would leave it at once; set endpointSelection to Service first"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.triton) || self.image.endsWith('@sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b')",message="engine.triton requires spec.image pinned to the Triton 26.10-vllm-python-py3 digest the profile was measured on, from any registry"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.triton) || (size(self.model.name) <= 255 && self.model.name.matches('^[A-Za-z0-9][A-Za-z0-9._-]*$'))",message="engine.triton requires model.name to start with a letter or digit and hold only letters, digits, '.', '_' and '-', at most 255 of them: Triton serves a model under the name of its directory in the model repository"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.triton) || !has(self.backend) || self.backend != 'KServe'",message="engine.triton refuses backend KServe: nobody has reviewed a Triton predictor there"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.triton) || !has(self.admission) || self.admission.mode != 'HoldCap'",message="engine.triton refuses admission.mode HoldCap: HoldCap sends every request an engine priority, and Triton's frontend refuses a request field it does not know"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.triton) || !has(self.autoscaling)",message="engine.triton refuses autoscaling: the autoscaler reads vllm:num_requests_waiting and vllm:kv_cache_usage_perc, and Triton's vLLM backend exports neither"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.triton) || !has(self.endpointSelection) || self.endpointSelection != 'Delegated'",message="engine.triton refuses endpointSelection Delegated: the endpoint picker scores engines by their waiting queue and KV-cache use, and Triton's vLLM backend exports neither"
// +kubebuilder:validation:XValidation:rule="!has(self.engineTransport) || self.engineTransport != 'MTLS' || !has(self.backend) || self.backend != 'KServe'",message="engineTransport MTLS refuses backend KServe: KServe owns the predictor's Pod, and this controller cannot put the proxy that terminates TLS into it"
// +kubebuilder:validation:XValidation:rule="!has(self.engineTransport) || self.engineTransport != 'MTLS' || !has(self.endpointSelection) || self.endpointSelection != 'Delegated'",message="engineTransport MTLS refuses endpointSelection Delegated: the endpoint picker reads each engine's metrics on the serving port, and it has no client certificate"
// +kubebuilder:validation:XValidation:rule="!has(self.engineTransport) || self.engineTransport != 'MTLS' || !has(self.engine) || !has(self.engine.triton)",message="engineTransport MTLS refuses engine.triton: nobody has reviewed the Triton flags that keep its server on the loopback address"
// +kubebuilder:validation:XValidation:rule="!has(self.engineTransport) || self.engineTransport != 'MTLS' || !has(self.port) || self.port != 18081",message="engineTransport MTLS refuses port 18081: the proxy beside the engine answers probes and metrics there"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.capacityPolicy) || self.engine.capacityPolicy != 'ReplaceOne' || (has(self.autoscaling) ? self.autoscaling.minReplicas >= 2 : self.replicas != 1)",message="engine.capacityPolicy ReplaceOne requires two or more replicas, or autoscaling.minReplicas of two or more: with one it would stop the only engine serving; use capacityPolicy Wait to keep it, or rollout Recreate to accept serving nothing during a rollout"
// +kubebuilder:validation:XValidation:rule="!has(self.replicasOwner) || self.replicasOwner != 'External' || !has(self.engine) || !has(self.engine.capacityPolicy) || self.engine.capacityPolicy != 'ReplaceOne'",message="replicasOwner External refuses engine.capacityPolicy ReplaceOne: ReplaceOne requires two or more replicas, and an autoscaler may leave one"
// +kubebuilder:validation:XValidation:rule="!has(self.engine) || !has(self.engine.silentNodeSeconds) || !has(self.backend) || self.backend != 'KServe'",message="engine.silentNodeSeconds refuses backend KServe: KServe owns the predictor's Pods, and this controller does not follow them to their nodes, so it could not say what an engine waits for"
type InferenceDeploymentSpec struct {
	// backend selects what renders the serving engine: Native or KServe.
	// Absent is Native, which renders a Deployment and a Service itself, exactly as before the field existed.
	// KServe renders a KServe InferenceService in Standard (raw Deployment) mode, and KServe owns the predictor Deployment, its rollout and its replicas.
	// On either backend this controller keeps the tenant contract: the GPUQuotaPolicy queue label, the same-name Service the gateway routes to, and the status the gateway reads.
	// It cannot change after create, because the two backends' children would serve behind the same Service during a switch.
	// docs/18_KSERVE_BACKEND.md maps each field and says what KServe owns.
	// +kubebuilder:validation:Enum=Native;KServe
	// +optional
	Backend string `json:"backend,omitempty"`

	// model is the model to serve.
	// +required
	Model InferenceModel `json:"model"`

	// image is the serving runtime container image (e.g. "vllm/vllm-openai:v0.27.1").
	// Pin it by digest so every replica of a rollout runs the same engine build.
	// +required
	Image string `json:"image"`

	// gpuClass is the illustrative GPU class (e.g. "l40s").
	//
	// Locally this is backed by simulated capacity (see the dev runbook).
	// +optional
	GPUClass string `json:"gpuClass,omitempty"`

	// gpuCount is the number of GPUs (nvidia.com/gpu) per replica.
	//
	// Locally this is backed by simulated capacity, not real hardware.
	// +kubebuilder:validation:Minimum=0
	// +required
	GPUCount int32 `json:"gpuCount"`

	// replicas is the fixed number of serving replicas.
	// When replicasOwner is External it is only the count the Deployment is created with.
	// +kubebuilder:validation:Minimum=0
	// +required
	Replicas int32 `json:"replicas"`

	// replicasOwner names the one writer of the rendered Deployment's spec.replicas: Controller or External.
	// Absent is Controller, which writes spec.replicas on every reconcile and so undoes any autoscaler.
	// External leaves spec.replicas to an autoscaler, which may patch the Deployment as an AIBrix PodAutoscaler does or use its scale subresource as an HPA does.
	// Turning External back to Controller sets the Deployment to spec.replicas on the next reconcile, whatever the autoscaler had chosen.
	// External refuses HoldCap, PrefixAffinity and PendingPrefill, which are correct only on one engine and so cannot let a writer outside this spec add a second.
	// +kubebuilder:validation:Enum=Controller;External
	// +optional
	ReplicasOwner string `json:"replicasOwner,omitempty"`

	// autoscaling has the controller choose the Deployment's replicas from the engines' own queue and KV-cache signals.
	// Absent keeps the fixed count in spec.replicas.
	// When set, spec.replicas is only the starting count, clamped to [minReplicas, maxReplicas].
	// +optional
	Autoscaling *InferenceAutoscaling `json:"autoscaling,omitempty"`

	// port is the serving container port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=8080
	// +optional
	Port int32 `json:"port,omitempty"`

	// engine has the controller render an engine itself instead of the generic serving container.
	// Absent keeps the generic container, unchanged.
	// +optional
	Engine *InferenceEngine `json:"engine,omitempty"`

	// engineTransport is how the gateway reaches this deployment's engines: HTTP or MTLS.
	// Absent is HTTP, which is unencrypted and proves nothing about the caller.
	// MTLS puts the platform's proxy in front of each engine: it serves the engine's certificate and accepts only the gateway's, and the engine listens on the loopback address alone.
	// The engine is started with --host=127.0.0.1, and one that listens on every address anyway does not start, because the proxy already holds the port.
	// From the moment it is set the gateway sends this deployment nothing over plain HTTP, so requests are refused until an engine with the proxy is ready.
	// The same holds for every other deployment of this model in the namespace: while one is on MTLS, the plain ones get no request for the model.
	// It needs an operator started with --engine-mtls-issuer and --engine-proxy-image, and a gateway started with --engine-tls-dir.
	// +kubebuilder:validation:Enum=HTTP;MTLS
	// +optional
	EngineTransport string `json:"engineTransport,omitempty"`

	// admission selects how the gateway admits requests to this deployment.
	// Absent leaves the gateway's own process-wide mode in charge.
	// +optional
	Admission *InferenceAdmission `json:"admission,omitempty"`

	// routing selects how the gateway spreads this model's requests across the InferenceDeployments serving it.
	// It applies only when every deployment serving the model in the namespace names the same policy and none is HoldCap.
	// Absent keeps the gateway's ordering: the oldest deployment serves and the others are fallback.
	// +optional
	Routing *InferenceRouting `json:"routing,omitempty"`

	// endpointSelection names who chooses the engine Pod inside this deployment: Service or Delegated.
	// Absent is Service, where the same-name Service spreads requests over the ready Pods.
	// Delegated also renders a Gateway API inference extension InferencePool of this name, selecting exactly this deployment's serving Pods, and one llm-d endpoint picker for it, <name>-epp.
	// Once status.endpointSelection says Delegated, the gateway sends each request to the engine that picker names and refuses the request when it gets no answer; it does not go back to the Service.
	// The DelegatedRoutingReady condition says whether the pool and its picker are in place, and Available keeps describing the engines alone.
	// It is separate from routing.policy, which chooses among deployments rather than among one deployment's Pods.
	// docs/superpowers/specs/2026-12-22-delegated-routing-design.md says what is rendered and what a tenant can change, and 2026-12-22-delegated-traffic-design.md how requests use it.
	// +kubebuilder:validation:Enum=Service;Delegated
	// +optional
	EndpointSelection string `json:"endpointSelection,omitempty"`
}

// The serving backends spec.backend can name.
const (
	BackendNative = "Native"
	BackendKServe = "KServe"
)

// The values of spec.endpointSelection.
const (
	EndpointSelectionService   = "Service"
	EndpointSelectionDelegated = "Delegated"
)

// The values of spec.engineTransport and status.engineTransport.
const (
	EngineTransportHTTP = "HTTP"
	EngineTransportMTLS = "MTLS"
)

// ConditionEngineTransportInForce is True when every serving engine is behind mutual TLS, and says why not while one is not.
// It is absent on a deployment that does not ask for MTLS.
const ConditionEngineTransportInForce = "EngineTransportInForce"

// The routing policies an InferenceDeployment can ask for.
const (
	RoutingPolicyRoundRobin     = "RoundRobin"
	RoutingPolicyLeastQueue     = "LeastQueue"
	RoutingPolicyPrefixAffinity = "PrefixAffinity"
	RoutingPolicyPendingPrefill = "PendingPrefill"
)

// InferenceRouting selects the gateway's routing across the deployments serving one model.
type InferenceRouting struct {
	// policy is RoundRobin, LeastQueue, PrefixAffinity or PendingPrefill.
	// LeastQueue picks the deployment with the fewest requests the gateway has outstanding on it.
	// PrefixAffinity picks the deployment the gateway last sent the longest run of this prompt's leading text to, an approximation of the engine's prefix cache, and falls back to LeastQueue when that deployment is busier by more than the matched prefix would save.
	// None of them was measured before docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md registered a study of all three.
	// PendingPrefill uses PrefixAffinity's index but reads load as the estimated uncached input tokens the gateway has sent each deployment and not yet seen first content for, and picks the deployment where that pending prefill plus this request's own uncached input is least, an exact tie going to the longer prefix match.
	// It is opt-in and unmeasured.
	// PrefixAffinity and PendingPrefill require replicas at most 1, because the Service behind a deployment picks among its engines and the prefix lands on only one.
	// +kubebuilder:validation:Enum=RoundRobin;LeastQueue;PrefixAffinity;PendingPrefill
	// +required
	Policy string `json:"policy"`
}

// The writers spec.replicasOwner can name.
const (
	ReplicasOwnerController = "Controller"
	ReplicasOwnerExternal   = "External"
)

// The admission modes an InferenceDeployment can ask for.
const (
	AdmissionModeOff     = "Off"
	AdmissionModeHoldCap = "HoldCap"
)

// ConditionEngineInForce is True when every Pod serving the Service runs a template rendered from spec.engine, for the
// generation in its observedGeneration.
// The gateway binds a tenant's tier only on such a backend, because every engine the controller renders schedules by
// priority and an engine it did not render may refuse a priority.
const ConditionEngineInForce = "EngineInForce"

// ConditionAvailable is the condition the controller sets from the serving Deployment and from any refusal to sync it.
const ConditionAvailable = "Available"

// ConditionDelegatedRoutingReady is True while the InferencePool is in place and its endpoint picker is available.
// It exists only while spec.endpointSelection is Delegated, or while what that rendered is still being removed.
// It says nothing about the engines: a picker with no ready engine behind it is still ready.
const ConditionDelegatedRoutingReady = "DelegatedRoutingReady"

// ReasonDelegatedRoutingConflict is the DelegatedRoutingReady=False reason for an object of the picker's or the pool's name this InferenceDeployment does not own.
// The gateway asks no picker of a deployment that reports this; before it is reported, status.endpointPickerServiceUID already keeps prompts from a Service made in the picker's place.
const ReasonDelegatedRoutingConflict = "DelegatedRoutingConflict"

// EndpointPickerSuffix names the endpoint picker's objects after the deployment, <name>-epp.
const EndpointPickerSuffix = "-epp"

// ConditionCapacityBlocked is True while an engine this controller renders cannot start because the cluster has no room for it.
// It says nothing about the model or its settings: the engine has not run, so a release blocked this way is not a failed candidate.
// It appears once an engine has been blocked, and turns False when nothing is blocked any more.
const ConditionCapacityBlocked = "CapacityBlocked"

// ConditionEngineOnSilentNode is True while an engine this controller renders is on a node that is not Ready, and says how long it stays there.
// It appears once an engine has been on one, and turns False when the engine was moved or no engine waits any more.
const ConditionEngineOnSilentNode = "EngineOnSilentNode"

// ReasonServiceConflict is the Available=False reason for a same-name Service this InferenceDeployment does not own.
// The gateway routes to the same-name Service, so it drops a deployment that reports this reason.
const ReasonServiceConflict = "ServiceConflict"

// RouteToUnownedServiceAnnotation, set to "true" on an InferenceDeployment, keeps it routable while it reports
// ServiceConflict.
// It is for a routing record: an InferenceDeployment that fronts an engine Deployment and Service made by hand.
// Its author accepts that requests go to whatever Service holds the name in that namespace.
// Nothing sets it on an existing object; each record has to opt in.
const RouteToUnownedServiceAnnotation = "platform.lkhun9311.github.io/route-to-unowned-service"

// VLLMProfileV0271A10G is the engine configuration the admission study measured.
const VLLMProfileV0271A10G = "v0.27.1-a10g"

// VLLMProfileV0271A10GPrefixCache is VLLMProfileV0271A10G with vLLM's prefix caching on and nothing else changed.
// It exists for the prefix-aware routing study, which needs the engines to keep shared prefixes; its latency has not been measured.
const VLLMProfileV0271A10GPrefixCache = "v0.27.1-a10g-prefix-cache"

// VLLMProfileV0271A10GPrefixCacheMBT2048 is VLLMProfileV0271A10GPrefixCache with max_num_batched_tokens 2048 instead of 512 and nothing else changed.
// It exists for the routing 2×2 study, hack/prefix-route/2026-12-09-routing-2x2/README.md, which asks whether a larger prefill step changes what pricing pending prefill does to the tail; it is unmeasured.
const VLLMProfileV0271A10GPrefixCacheMBT2048 = "v0.27.1-a10g-prefix-cache-mbt2048"

// VLLMProfileExperimentalA10G renders a reviewed vLLM release with the measured A10G settings and an explicit async-scheduling choice.
// It exists so an engine-version study can run engines nobody has measured, under a name that cannot be mistaken for a validated profile.
// The CRD refuses HoldCap on it, because HoldCap was measured on v0.27.1-a10g only.
const VLLMProfileExperimentalA10G = "experimental-a10g"

// VLLMReleaseV0271 is the release the validated profiles run.
const VLLMReleaseV0271 = "v0.27.1"

// VLLMReleaseV0320 is the newer release of the version study's arms B and C, reviewed against its own source but never measured here.
const VLLMReleaseV0320 = "v0.32.0"

// The async-scheduling choices of the experimental profile.
const (
	AsyncSchedulingEnabled  = "Enabled"
	AsyncSchedulingDisabled = "Disabled"
)

// VLLMV0271Digest is the image digest config/vllm/deployment.yaml pins; the CEL rule on the spec repeats it.
const VLLMV0271Digest = "sha256:0a51ea5b4ae2dc5d81890e5173f54203d2a3ae0cfffe51b8fd2afd4391bfd967"

// VLLMV0271Image is that digest on Docker Hub; a mirror of the same digest is accepted too.
const VLLMV0271Image = "vllm/vllm-openai@" + VLLMV0271Digest

// VLLMV0320Digest is the manifest list Docker Hub's vllm/vllm-openai:v0.32.0 resolved to on 2026-11-15.
// Its image records VLLM_BUILD_COMMIT 5df63a7203cdb9328d824a27b682e77c7b9928be, the commit the v0.32.0 tag names, so the reviewed source is the built one.
const VLLMV0320Digest = "sha256:befccf0e7e4089aa23926bb6f887a85c0d46c2a99e6de5c5ffdf5cb7957c5b34"

// VLLMV0320Image is that digest on Docker Hub; a mirror of the same digest is accepted too.
const VLLMV0320Image = "vllm/vllm-openai@" + VLLMV0320Digest

// TritonProfile2610VLLMA10G is the configuration the Triton comparison measured on one A10G: Triton's OpenAI-compatible frontend over its vLLM backend.
const TritonProfile2610VLLMA10G = "26.10-vllm-a10g"

// TritonV2610Digest is the amd64 manifest of tritonserver:26.10-vllm-python-py3 that every committed Triton session ran; the CEL rule on the spec repeats it.
const TritonV2610Digest = "sha256:3f35350e228d03398df05b61aa16562d50de02e8b626c7ab210663364e80ad7b"

// TritonV2610Image is that digest on NVIDIA's registry; a mirror of the same digest is accepted too.
const TritonV2610Image = "nvcr.io/nvidia/tritonserver@" + TritonV2610Digest

// InferenceAutoscaling is the controller's SLO-driven replica policy.
// The signals are each ready engine's vllm:num_requests_waiting and vllm:kv_cache_usage_perc, read from its own /metrics on the serving port.
// The replicas chosen are the larger of what each signal asks for, so the queue drives a scale-up and KV-cache usage holds the replicas that running streams still occupy.
// A failed read of any ready engine holds the current replicas: a missing signal is never read as an idle one.
// +kubebuilder:validation:XValidation:rule="self.minReplicas <= self.maxReplicas",message="autoscaling.minReplicas must not exceed autoscaling.maxReplicas"
// +kubebuilder:validation:XValidation:rule="!has(self.scaleUpCooldown) || (duration(self.scaleUpCooldown) >= duration('0s') && duration(self.scaleUpCooldown) <= duration('10m'))",message="autoscaling.scaleUpCooldown must lie between 0s and 10m"
// +kubebuilder:validation:XValidation:rule="!has(self.scaleDownCooldown) || (duration(self.scaleDownCooldown) >= duration('0s') && duration(self.scaleDownCooldown) <= duration('1h'))",message="autoscaling.scaleDownCooldown must lie between 0s and 1h"
type InferenceAutoscaling struct {
	// minReplicas is the floor.
	// It is at least 1, because with no engine running there is no queue signal to scale back up from.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	// +optional
	MinReplicas int32 `json:"minReplicas,omitempty"`

	// maxReplicas is the ceiling, and so the most GPUs this deployment can claim.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +required
	MaxReplicas int32 `json:"maxReplicas"`

	// targetWaitingPerReplica is the mean waiting-queue depth per ready engine the controller scales to.
	// A request waits there before it is scheduled, so this queue is where a first-token delay builds up.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=2
	// +optional
	TargetWaitingPerReplica int32 `json:"targetWaitingPerReplica,omitempty"`

	// targetKVCacheUsagePercent is the mean KV-cache usage per ready engine, in percent, the controller scales to.
	// The queue is empty while engines still hold running streams, so this is what keeps a scale-down from removing them.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=80
	// +optional
	TargetKVCacheUsagePercent int32 `json:"targetKVCacheUsagePercent,omitempty"`

	// scaleUpCooldown is the least time between a scale and the next scale-up.
	// +kubebuilder:default="15s"
	// +optional
	ScaleUpCooldown *metav1.Duration `json:"scaleUpCooldown,omitempty"`

	// scaleDownCooldown is how long every reading must have asked for fewer replicas, and how long since the last scale, before a scale-down.
	// The scale-down goes to the highest count asked for in that window, so one quiet reading does not remove an engine.
	// +kubebuilder:default="5m"
	// +optional
	ScaleDownCooldown *metav1.Duration `json:"scaleDownCooldown,omitempty"`

	// drainSeconds is how long a removed engine keeps serving after it leaves the Service's endpoints and before it is signalled to stop.
	// It is a preStop sleep, so it needs nothing from the engine's own shutdown, and a stream longer than it can still be cut.
	// Every removed engine holds its GPU this long, idle or not.
	// The Pod's terminationGracePeriodSeconds is this plus 30 for the engine's own shutdown, so the maximum keeps it within the GPU Pod webhook's 120-second cap.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=90
	// +kubebuilder:default=60
	// +optional
	DrainSeconds int32 `json:"drainSeconds,omitempty"`
}

// InferenceAutoscalingStatus is what the autoscaler last read and decided.
type InferenceAutoscalingStatus struct {
	// desiredReplicas is the count the last reading asked for, before cooldowns.
	// +optional
	DesiredReplicas int32 `json:"desiredReplicas,omitempty"`

	// readEngines is how many ready engines the last reading covered.
	// +optional
	ReadEngines int32 `json:"readEngines,omitempty"`

	// waitingRequests is the waiting-queue depth summed over those engines.
	// +optional
	WaitingRequests int32 `json:"waitingRequests,omitempty"`

	// kvCacheUsagePercent is the mean KV-cache usage over those engines, rounded up.
	// +optional
	KVCacheUsagePercent int32 `json:"kvCacheUsagePercent,omitempty"`

	// lastScaleTime is when the controller last changed the Deployment's replicas.
	// +optional
	LastScaleTime *metav1.Time `json:"lastScaleTime,omitempty"`

	// scaleDownSince is when the readings started asking for fewer replicas; absent when they do not.
	// +optional
	ScaleDownSince *metav1.Time `json:"scaleDownSince,omitempty"`

	// scaleDownTo is the highest count asked for since scaleDownSince, which a scale-down goes to.
	// +optional
	ScaleDownTo int32 `json:"scaleDownTo,omitempty"`
}

// ConditionScalingActive is True while the autoscaler's last reading of every ready engine succeeded.
// False means it is holding the replicas it had, because a signal it could not read is not a signal of low load.
const ConditionScalingActive = "ScalingActive"

// InferenceEngine selects an engine the controller renders.
// +kubebuilder:validation:XValidation:rule="has(self.vllm) != has(self.triton)",message="spec.engine names exactly one of vllm and triton"
// +kubebuilder:validation:XValidation:rule="!has(self.capacityPolicy) || self.capacityPolicy != 'ReplaceOne' || (has(self.rollout) && self.rollout == 'Surge')",message="engine.capacityPolicy ReplaceOne requires engine.rollout Surge: Recreate already stops every old engine before a new one starts"
type InferenceEngine struct {
	// vllm renders the pinned vLLM profile.
	// +optional
	VLLM *VLLMEngine `json:"vllm,omitempty"`

	// triton selects a pinned Triton Inference Server, serving the model through its OpenAI-compatible frontend.
	// The frontend loads the tokenizer by repository name, because it has no revision flag, so modelRevision pins the weights and not the chat template.
	// It refuses HoldCap, autoscaling, endpointSelection Delegated and backend KServe, each with the reason in its message.
	// +optional
	Triton *TritonEngine `json:"triton,omitempty"`

	// rollout is how a new rendering of the engine replaces the running one.
	// Recreate, and an absent rollout, stops every old engine before the first new one starts, so this deployment serves nothing until a new engine is Ready.
	// Surge starts one new engine beside the old ones and stops an old engine only once a new one is Ready.
	// An old engine Surge stops keeps serving for 30 s after it leaves the Service's endpoints, or for autoscaling.drainSeconds when autoscaling is set.
	// So a new engine that never becomes Ready leaves the old engines in place, and the rollout does not finish.
	// Surge needs room for one more engine of gpuCount GPUs, in the namespace's GPU quota and on a node; without it the new engine is not started, the old ones stay, and the CapacityBlocked condition says why.
	// capacityPolicy ReplaceOne gives up the extra engine, for a deployment that has no such room.
	// Surge refuses admission.mode HoldCap, whose cap holds only while one engine serves, and backend KServe, which owns its own rollout.
	// +kubebuilder:validation:Enum=Recreate;Surge
	// +optional
	Rollout string `json:"rollout,omitempty"`

	// capacityPolicy is how a Surge rollout uses GPUs: Wait or ReplaceOne.
	// It is the owner's choice in advance; the controller never stops an engine because it judges that there is no room.
	// Wait, and an absent capacityPolicy, starts the extra engine first, and with no room for it keeps every old engine and waits.
	// ReplaceOne starts no extra engine: it stops one old engine, starts a new one in its place, and goes on to the next only once that one is Ready.
	// So it serves with one engine fewer during every rollout, also where there was room for an extra one.
	// The price is that a new engine that cannot start, for want of room or for a fault of its own, leaves the deployment one engine short until the release is changed or rolled back.
	// It requires two or more replicas and refuses replicasOwner External, because with one replica the engine it stops is the only one serving.
	// Under either value the CapacityBlocked condition is True while a new engine has no room.
	// +kubebuilder:validation:Enum=Wait;ReplaceOne
	// +optional
	CapacityPolicy string `json:"capacityPolicy,omitempty"`

	// silentNodeSeconds is how long an engine stays on a node that stopped answering, counted from when Kubernetes marks the node for eviction.
	// Kubernetes marks it only after its own grace period, 50 s by default since 1.32, so a shorter silence never reaches this wait.
	// Absent leaves Kubernetes' own 300 s and changes nothing about the engine that is rendered.
	// A short wait replaces a lost engine sooner; a long one keeps the loaded weights of an engine whose node comes back.
	// Setting or changing it is a new rendering, so it rolls the engines by spec.engine.rollout.
	// The minimum of 30 s leaves a node that is back the time to say so: its kubelet reports every 10 s and Kubernetes looks every 5 s.
	// The maximum is one hour, by when the node is better replaced than waited for.
	// It refuses backend KServe, whose Pods this controller does not follow to their nodes, and it does not move the endpoint picker of endpointSelection Delegated.
	// The EngineOnSilentNode condition says what an engine waits for.
	// docs/superpowers/specs/2026-12-28-silent-node-design.md says what each choice costs.
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:validation:Maximum=3600
	// +optional
	SilentNodeSeconds int32 `json:"silentNodeSeconds,omitempty"`
}

// Values of spec.engine.capacityPolicy.
const (
	CapacityPolicyWait       = "Wait"
	CapacityPolicyReplaceOne = "ReplaceOne"
)

// Values of spec.engine.rollout.
const (
	EngineRolloutRecreate = "Recreate"
	EngineRolloutSurge    = "Surge"
)

// VLLMEngine is a pinned vLLM configuration.
// It has no free-form arguments: a list would let HoldCap run on an engine the evidence says nothing about.
// +kubebuilder:validation:XValidation:rule="has(self.experimental) == (self.profile == 'experimental-a10g')",message="experimental is set exactly when profile is experimental-a10g"
type VLLMEngine struct {
	// profile is the engine configuration measured on one A10G with Qwen2.5-3B-Instruct.
	// v0.27.1-a10g-prefix-cache is the same configuration with prefix caching on, for the prefix-aware routing study.
	// v0.27.1-a10g-prefix-cache-mbt2048 is that with max_num_batched_tokens 2048 instead of 512, for the routing 2x2 study, and is unmeasured.
	// experimental-a10g is the same settings on the release and async-scheduling choice named in experimental, and is unmeasured.
	// +kubebuilder:validation:Enum=v0.27.1-a10g;v0.27.1-a10g-prefix-cache;v0.27.1-a10g-prefix-cache-mbt2048;experimental-a10g
	// +required
	Profile string `json:"profile"`

	// modelRevision pins the model and tokenizer to a Hub commit, as the admission sessions' engine validator required.
	// With model.manifestSHA256 the engine loads a directory, which has no revision: the manifest is the pin, and this only records the commit the files were copied from.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	// +required
	ModelRevision string `json:"modelRevision"`

	// experimental names what the experimental-a10g profile varies, and is set exactly when profile is experimental-a10g.
	// +optional
	Experimental *VLLMExperimental `json:"experimental,omitempty"`
}

// VLLMExperimental is the two inputs an engine-version study varies, each stated rather than defaulted.
type VLLMExperimental struct {
	// release is a vLLM release whose flags the controller has been reviewed against, and the CRD pins spec.image to that release's digest.
	// A newer release may rename or drop flags, so it is added by reviewing its argument set in the controller, not by naming it here.
	// +kubebuilder:validation:Enum=v0.27.1;v0.32.0
	// +required
	Release string `json:"release"`

	// asyncScheduling is Enabled or Disabled, and has no default so a study row cannot inherit a release's own default unnoticed.
	// +kubebuilder:validation:Enum=Enabled;Disabled
	// +required
	AsyncScheduling string `json:"asyncScheduling"`
}

// TritonEngine is a pinned Triton configuration.
// It has no free-form arguments, for the reason VLLMEngine has none.
type TritonEngine struct {
	// profile is the configuration measured on one A10G with Qwen2.5-3B-Instruct, by hack/eks-serve/gpu-case/triton.sh.
	// It fixes the image, Triton's vLLM backend and that backend's settings, so none of them is a field here.
	// +kubebuilder:validation:Enum="26.10-vllm-a10g"
	// +required
	Profile string `json:"profile"`

	// modelRevision pins the model to a Hub commit, as engine.vllm.modelRevision does.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	// +required
	ModelRevision string `json:"modelRevision"`

	// defaultMaxTokens is how many tokens a request that names no limit may generate, the frontend's --default-max-tokens.
	// It has no default here: the frontend's own is 16, which would cut an answer short with nothing in the spec to say so.
	// The maximum is the profile's max_model_len.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=16384
	// +required
	DefaultMaxTokens int32 `json:"defaultMaxTokens"`
}

// InferenceAdmission selects the gateway's admission for this deployment.
// +kubebuilder:validation:XValidation:rule="!has(self.maxHold) || (duration(self.maxHold) >= duration('1s') && duration(self.maxHold) <= duration('25s'))",message="admission.maxHold must lie between 1s and 25s, the longest hold measured"
type InferenceAdmission struct {
	// mode is Off or HoldCap.
	// HoldCap pairs the gateway's serial-prefill admission with the engine's --long-prefill-token-threshold=384.
	// It was measured on one A10G, one engine version, one model (Qwen2.5-3B-Instruct) and one streaming load, in three registered blocks, against no admission.
	// There its premium-tier p99 time to first token was about 0.30 of no admission.
	// A fixed spacing tuned for that load tied with it within the registered 15%, so HoldCap offers protection that needs no tuning, not the lowest tail and not an SLO.
	// It raises standard-tier latency, refuses a standard request held longer than maxHold, and refuses standard requests that do not stream or ask for other than one choice.
	// +kubebuilder:validation:Enum=Off;HoldCap
	// +required
	Mode string `json:"mode"`

	// maxHold is how long a standard request may wait for its turn before it is refused with 429.
	// It has no default: zero would refuse every request that ever had to wait.
	// +optional
	MaxHold *metav1.Duration `json:"maxHold,omitempty"`
}

// InferenceAdmissionStatus is the admission in force, which is not always the admission asked for.
type InferenceAdmissionStatus struct {
	// mode is HoldCap only once a rollout of an engine rendered with the cap has completed; otherwise Off.
	// +kubebuilder:validation:Enum=Off;HoldCap
	// +required
	Mode string `json:"mode"`

	// observedGeneration is the generation this mode was decided for; the gateway trusts it only when it is current.
	// +required
	ObservedGeneration int64 `json:"observedGeneration"`
}

// InferenceModel identifies the model to serve.
// +kubebuilder:validation:XValidation:rule="!has(self.manifestSHA256) || self.storageUri.matches('^s3://[a-z0-9][a-z0-9.-]{1,61}[a-z0-9](/[A-Za-z0-9_-][A-Za-z0-9._=-]*)+$')",message="model.manifestSHA256 requires model.storageUri of the form s3://<bucket>/<path>, with no empty part and none that begins with a dot"
type InferenceModel struct {
	// name is the logical model name.
	// +required
	Name string `json:"name"`

	// storageUri is where the model weights live (e.g. "s3://bucket/model", "pvc://claim/path").
	// +required
	StorageURI string `json:"storageUri"`

	// manifestSHA256 asks the platform to download the model, and pins every file of it.
	// It is the SHA-256 of the object SHA256SUMS under storageUri, which lists the model's files in the format sha256sum writes.
	// storageUri is then s3://<bucket>/<path>, a directory in the platform's object store.
	// An init container of the platform's reads it with the namespace's model-reader credential, and the engine gets the checked files read-only and never the credential.
	// Without it an s3:// address is handed to the container as it is, with no credential from the platform.
	// docs/22_MODEL_ARTIFACT_ACCESS.md says who holds what.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	// +optional
	ManifestSHA256 string `json:"manifestSHA256,omitempty"`
}

// InferenceDeploymentStatus defines the observed state of InferenceDeployment.
type InferenceDeploymentStatus struct {
	// phase is the high-level serving state.
	// +kubebuilder:validation:Enum=Pending;Progressing;Ready;Degraded
	// +optional
	Phase string `json:"phase,omitempty"`

	// observedGeneration is the most recent generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// readyReplicas is the observed number of ready serving replicas (populated in M4).
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// lastTransitionTime is the time the phase last changed.
	// +optional
	LastTransitionTime *metav1.Time `json:"lastTransitionTime,omitempty"`

	// autoscaling is the autoscaler's last reading and decision; absent when the spec asks for none.
	// +optional
	Autoscaling *InferenceAutoscalingStatus `json:"autoscaling,omitempty"`

	// admission is the admission in force for this deployment; absent when the spec asks for none.
	// +optional
	Admission *InferenceAdmissionStatus `json:"admission,omitempty"`

	// endpointSelection is the selection in force, which is not always the one asked for.
	// It becomes Delegated when the endpoint picker is first ready, so turning the mode on refuses nobody while the picker starts.
	// It then stays Delegated until spec.endpointSelection turns the mode off, whatever becomes of the picker, so a picker that fails is never replaced by the Service.
	// Absent is Service.
	// +kubebuilder:validation:Enum=Service;Delegated
	// +optional
	EndpointSelection string `json:"endpointSelection,omitempty"`

	// endpointPickerServiceUID is the UID of the endpoint picker's Service this controller owns.
	// The gateway asks only a picker behind that very Service, so prompts do not follow the name to a Service made in its place.
	// Absent while there is none.
	// +optional
	EndpointPickerServiceUID types.UID `json:"endpointPickerServiceUID,omitempty"`

	// engineServiceUID is the UID of the serving Service this controller owns, recorded while endpointSelection is Delegated.
	// The gateway takes a picked address for an engine of this deployment only when it is behind that very Service.
	// +optional
	EngineServiceUID types.UID `json:"engineServiceUID,omitempty"`

	// engineTransport is MTLS from before the first engine is rendered with it until no engine with it serves any more, and HTTP otherwise.
	// The gateway uses TLS while either this or the spec says MTLS.
	// The condition EngineTransportInForce says whether every engine has it.
	// Absent before the first rollout and on the KServe backend, where it is HTTP.
	// +kubebuilder:validation:Enum=HTTP;MTLS
	// +optional
	EngineTransport string `json:"engineTransport,omitempty"`

	// url is the in-cluster address KServe reports for the predictor, set only on the KServe backend.
	// The gateway does not read it: it routes to the same-name Service on both backends.
	// +optional
	URL string `json:"url,omitempty"`

	// conditions represent the current state of the InferenceDeployment resource.
	//
	// The status of each condition is one of True, False, or Unknown.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Model",type=string,JSONPath=`.spec.model.name`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// The name is held to the Service's stricter rule at the CRD rather than left to the controller.
// The API accepts any DNS-1123 subdomain for a custom resource, and a name like model.v1 would otherwise be admitted and then fail its Service create on every reconcile.
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63 && self.metadata.name.matches('^[a-z]([-a-z0-9]*[a-z0-9])?$')",message="metadata.name must be a DNS-1035 label (start with a lowercase letter, only lowercase letters, digits and '-', no dots, at most 63 characters) because the controller names the Service after it"
// KServe labels and selects the predictor's Deployment with app=isvc.<name>-predictor, and its own webhook does not check that this still fits a label value.
// That value adds 15 characters to the name, so 48 is the longest name whose value stays within the 63-character limit.
// +kubebuilder:validation:XValidation:rule="!has(self.spec.backend) || self.spec.backend != 'KServe' || size(self.metadata.name) <= 48",message="backend KServe requires metadata.name of at most 48 characters, because KServe labels the predictor app=isvc.<name>-predictor"
// The endpoint picker's objects are named <name>-epp, and its Service name is held to the same 63 characters.
// +kubebuilder:validation:XValidation:rule="!has(self.spec.endpointSelection) || self.spec.endpointSelection != 'Delegated' || size(self.metadata.name) <= 59",message="endpointSelection Delegated requires metadata.name of at most 59 characters, because the endpoint picker is named <name>-epp"

// InferenceDeployment is the Schema for the inferencedeployments API
type InferenceDeployment struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of InferenceDeployment
	// +required
	Spec InferenceDeploymentSpec `json:"spec"`

	// status defines the observed state of InferenceDeployment
	// +optional
	Status InferenceDeploymentStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// InferenceDeploymentList contains a list of InferenceDeployment
type InferenceDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []InferenceDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(&InferenceDeployment{}, &InferenceDeploymentList{})
}
