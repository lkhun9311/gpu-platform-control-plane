# KServe as a second serving backend

`InferenceDeployment` stays the tenant and policy layer.
With `spec.backend: KServe` it renders a KServe `InferenceService` instead of its own Deployment.
Absent, or `Native`, nothing changes: the native path renders the same Deployment and Service as before, and the existing
controller tests pass unchanged.

KServe is pinned to **v0.21.0** (released 2026-09-25), the newest stable release on the day this was written.
envtest installs that release's own `InferenceService` CRD from `config/kserve-crds`, and the kind run installs that
release's kserve.yaml after checking its sha256.

## Who owns what

| Concern | Owner on the KServe backend | Why |
|---|---|---|
| Tenant queue label (`kueue.x-k8s.io/queue-name`) | this controller | It comes from the namespace's `GPUQuotaPolicy`, never from the tenant's spec, so a tenant cannot name another tenant's budget. KServe copies the `InferenceService` labels onto the predictor Deployment and its Pods. |
| Refusing an ambiguous quota claim, a foreign object of the same name | this controller | Same rules and reasons as native, plus `InferenceServiceConflict`, and `PredictorNameConflict` when a Deployment or Service named `<name>-predictor` belongs to anything but this deployment's `InferenceService`, such as a native deployment called that, which KServe would otherwise write over. |
| The Service the gateway routes to | this controller | The same-name ClusterIP Service, selecting `app.kubernetes.io/instance`, which the predictor Pods carry. |
| The serving container, its args and probes, the vLLM profile | this controller | Rendered by the native renderer onto a scratch Deployment and moved into the predictor, so both backends run the same container. |
| Predictor Deployment, its Service, rollout, revision history | KServe | KServe writes `<name>-predictor`; this controller only reads it. |
| Replica count | this controller pins it, KServe applies it | `minReplicas` = `maxReplicas` = `spec.replicas` with `serving.kserve.io/autoscalerClass: none`, so KServe creates no HPA. |
| Scale to zero | off | No Knative, no autoscaler. An LLM engine takes minutes to load, so an idle scale-down turns the next request into a cold start. `spec.replicas: 0` still means zero, as on native. |
| Ingress, canary split, transformers, explainers | not used | The gateway is the way in. Every `InferenceService` carries `networking.kserve.io/visibility: cluster-local`, which v0.21.0's raw Ingress and HTTPRoute reconcilers read to create no external route, whatever the cluster's ingress configuration; such a route would reach the model around authentication, rate limits and the usage ledger. Canary traffic is not something this CRD expresses. |

## Field mapping

| `InferenceDeployment` | `InferenceService` |
|---|---|
| `metadata.name`, namespace | same name and namespace; KServe derives `<name>-predictor` |
| `spec.image`, `spec.model`, `spec.port`, `spec.gpuCount` | `spec.predictor.containers[0]`, named `kserve-container`, with the native args (`--model <name> --model-path <storageUri>`, or the vLLM profile), port, probes and `nvidia.com/gpu` request |
| `spec.replicas` | `spec.predictor.minReplicas` and `maxReplicas`; at zero only `minReplicas`, because the v0.21.0 webhook stores a zero `maxReplicas` as absent and writing it back would update the object on every reconcile |
| `spec.engine` | the vLLM profile's args, plus `deploymentStrategy: Recreate`, the volumes, tolerations and node affinity the native renderer sets |
| labels from `infdLabels` and the policy's queue | `metadata.labels` |
| the engine's template annotations | `spec.predictor.annotations`, which KServe puts on the Pod |
| (fixed) | `serving.kserve.io/deploymentMode: Standard`, `serving.kserve.io/autoscalerClass: none` |

Fields KServe's webhook defaults are left as KServe wrote them: it adds 1 cpu and 2Gi memory to a container that names no
cpu or memory, and the renderer keeps those and owns only the GPU key.
Writing them back as unset would update the object on every reconcile; a spec asserts the second reconcile writes nothing.

### Why no ServingRuntime

The shape first tried was a per-deployment `ServingRuntime` and `spec.predictor.model`, written by hand on kind before
the renderer existed.
With v0.21.0 that put a second container, KServe's model agent with its puller, into the Pod, and the Pod never became
Ready:

```
agent  kserve/agent:v0.21.0  --enable-puller --config-dir /mnt/configs --model-dir /mnt/models --component-port 8090
error constructing probe url parse "HTTP://:http/health": invalid port ":http" after host
```

KServe treats a model without a `storageUri` as a multi-model server, whatever the runtime says.
Giving it our `storageUri` instead hands KServe a URI it would validate and fetch with its own storage initializer, and the
stub's `stub://` is not a scheme it accepts.
The engine's contract here is the pinned image digest and the measured args, so the controller fetches nothing through
KServe and renders the container itself.
That is KServe's custom-predictor form, and it needs no ServingRuntime.

## Status mapping

| KServe | `InferenceDeployment` |
|---|---|
| `modelStatus.transitionStatus` `BlockedByFailedLoad` or `InvalidSpec`, or `activeModelState` `FailedToLoad` | `Degraded`, reason `KServe` + `lastFailureInfo.reason` (for example `KServeModelLoadFailed`), message from `lastFailureInfo.message` |
| no predictor Deployment controlled by the `InferenceService` | `Pending` |
| a predictor whose template is not the current rendering (replicas; the container's image, args, ports, probes, mounts and GPU request; the instance and queue labels; the engine's annotations, volumes, tolerations and affinity) | `Progressing`, `RolloutInProgress`; its Pods are the previous spec's and are not judged |
| predictor Deployment on the current rendering | judged by `computeInfDPhase`, the native ladder, so `Ready` means the same on both backends |
| Deployment converged but KServe `Ready` not `True` | `Progressing`, with KServe's reason and message |
| `status.address.url` | `status.url`, cleared whenever the deployment is refused, because the address may then name a predictor it does not own |
| predictor `readyReplicas` | `status.readyReplicas` |

`lastFailureInfo` alone is not a failure: v0.21.0 fills it with `RuntimeNotRecognized` while it waits.
`EngineInForce` and `AdmissionInForce` are computed by the native functions on the predictor Deployment, and only once its
template is the current rendering.

The `InferenceService`'s own `status.observedGeneration` is not used.
In Standard mode v0.21.0 copies the predictor Deployment's observedGeneration into it (pkg/apis/serving/v1beta1,
inference_service_status.go, line 456), so it counts another object's generations and cannot be compared with the
`InferenceService`'s.
The first version of this mapping compared them; two codex reviews of the branch flagged the stale-predictor case and a
comparison too narrow to catch a GPU or port change, and the source showed the counter was the wrong one to begin with.
Both objects are read around the informer cache, the `InferenceService` first, so a current status is never paired with a
cached Deployment from the previous spec.

## Refused combinations

The CRD refuses these at admission, so the controller never has to guess:

- `backend` changing after create, in either direction. Both backends' Pods carry the instance label, so a switch would put
  both behind the same Service. The supported path is a second `InferenceDeployment` on the other backend, which the
  gateway already orders and falls back across, then deleting the first.
- `KServe` with `admission.mode: HoldCap`. The cap is proven only on a `Recreate` rollout this controller writes and
  watches template by template; KServe owns that rollout.
- `KServe` with `replicasOwner: External`. KServe owns the predictor's autoscaler, and this controller pins it.
- `KServe` with a name over 53 characters, because `<name>-predictor` must still be a DNS label and the v0.21.0 webhook does
  not check it.

## Owner references and cleanup

The `InferenceService` and the Service carry a controller reference to the `InferenceDeployment`.
KServe's predictor Deployment and Service carry one to the `InferenceService`.
Deleting the `InferenceDeployment` lets the garbage collector delete the `InferenceService`, KServe's finalizer runs, and
the collector removes the predictor objects.
If KServe's controller is down, its finalizer holds the `InferenceService`, and with it the predictor, until it comes back.

A manager started without `--enable-kserve-backend` renders nothing for a KServe deployment and reports
`KServeBackendDisabled`; it does not fall through to the native Deployment.
With the flag, the manager refuses to start when the cluster does not serve the `InferenceService` kind, instead of
stalling on a watch that cannot start.

## How the gateway finds the predictor

It does not look it up.
The gateway still routes to `http://<name>.<namespace>.svc:<port>`, the Service this controller owns, which selects the
predictor's Pods by `app.kubernetes.io/instance`.
So `internal/gateway` is unchanged, `ServiceConflict` still drops a deployment whose Service is not ours, and the
admission, rate limit, usage ledger and tracing stay on the same path.
KServe's own `<name>-predictor` Service exists beside it and is recorded in `status.url`, but nothing routes through it.

## What this gains and loses against native

Gains: KServe's rollout, revision and status machinery, a predictor Deployment that other KServe tooling recognises, and a
path to its runtimes, LLMInferenceService and llm-d later without changing the tenant contract.

Loses: HoldCap, which needs a rollout this controller owns; an external autoscaler; and directness: every serving change
now passes two controllers, and a KServe outage blocks both rollout and deletion.
KServe also adds 1 cpu and 2Gi memory requests and limits to a container that names none, which the native backend does
not.

## The kind run

`hack/kserve-backend-kind.sh` creates its own kind cluster, installs cert-manager v1.17.0, KServe v0.21.0 (Standard mode),
Kueue v0.18.3, the operator with `--enable-kserve-backend`, the gateway and one tenant, applies
`hack/kserve-backend-kind/stub.yaml`, and records its checks.

```
hack/kserve-backend-kind.sh        # exit 0
```

The recorded run is from 2026-12-04 at commit 4fefca64, whose Go code, CRDs and RBAC are those of the branch head; the
files are in `hack/kserve-backend-kind/run-20261204T131102Z`.
That run still turned KServe's ingress creation off globally.
The script now leaves KServe's ingress settings as shipped and adds a fourth check, that no Ingress is made, so the
cluster-local label is what keeps the predictor private; that version has not run yet, because the shared machine's
heavy-work queue held it past the 30 minutes this work allows for waiting.
The label itself is asserted in envtest, and KServe's raw Ingress and HTTPRoute reconcilers are the ones that read it
(reconcilers/factory.go, lines 124 to 140, picks them for Standard mode).

| Check | Observed |
|---|---|
| ready | generation 1, observedGeneration 1, phase `Ready`, readyReplicas 1, `Available` reason `MinimumReplicasAvailable`, `status.url` `http://stub-predictor.serving.svc.cluster.local`; KServe `Ready` True |
| children | `InferenceService` stub, Deployment `stub-predictor` 1/1, Service `stub` (ours, selector `app.kubernetes.io/instance=stub`, 8090), Service `stub-predictor` (KServe's, 80); the same-name Service's one endpoint is the predictor Pod, ready |
| stream | three streamed requests as `tenant-a` through the gateway: HTTP 200 each, 4 chunks each naming `stub-kserve`, `[DONE]` each, first content at 9.0, 5.9 and 5.6 ms |
| cleanup | `kubectl delete inferencedeployment stub`, then nothing left in the namespace: no `InferenceService`, Deployment, Service or Pod |

The latencies are a CPU stub's and say nothing about an engine.

## What this does not show

- A GPU engine on KServe. The vLLM rendering is checked in envtest against the native one, not run.
- Kueue admitting a KServe predictor Pod. The label is rendered and asserted in envtest; the tenant in the kind run sets no
  `trainingQuota`, as in `hack/serving-release.sh`. `hack/kserve-queue-label-propagation.md` showed the label survives on
  the generated Deployment.
- A rollout under load, a takeover drill, or a KServe controller failure.
- A race-free predictor name. `PredictorNameConflict` is checked before the `InferenceService` is written, so a
  `<name>-predictor` Deployment or Service created between that check and KServe's own create is not caught, and what
  KServe then does with it was not tested. Closing it needs the name reserved at admission.
