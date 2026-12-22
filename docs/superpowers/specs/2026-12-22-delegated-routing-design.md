# Delegated routing: the operator renders the InferencePool and the endpoint picker

Issue: #969 (resources). It prepares #970 (prove the picker chose the backend) and #971 (tenant ownership of pools).
Versions: InferencePool `inference.networking.k8s.io/v1` from GIE v1.6.2; llm-d router v1.1.0 (`16d145f3`), image by digest, both as pinned in `hack/gie-epp/versions.env`.

## The field

`spec.endpointSelection: Service | Delegated`; absent is `Service`, today's behaviour.
It names who chooses the Pod inside one deployment.
It is not a fifth `spec.routing.policy`, because a policy chooses among deployments and applies only when every deployment of the model names it.
`Delegated` refuses `backend: KServe` (KServe renders its own scheduler), `admission.mode: HoldCap` (measured without a picker), names over 59 characters (the picker is `<name>-epp`), and a change of `spec.port` while it stays on (a pool names ports by number, so engines still on the old port would leave the pool at once).
There is no image, plugin or failure-mode field: the first would let a tenant run code under the picker's identity, and the last is what #970 enforces.

## Who creates the resources

| Option | For | Against |
|---|---|---|
| **Operator renders them (chosen)** | One field; selector, port and picker cannot disagree with the deployment; removed with it; its state is on the deployment's status | The operator gains RBAC and tracks a llm-d release |
| Operator references an existing pool | Little RBAC; any picker | The selector is somebody else's, so "exactly this deployment's Pods" cannot hold, and every reference is a tenant boundary #971 must police |
| llm-d's Helm chart beside the operator | Upstream's own templates | A second lifecycle per deployment, the drift #773 had by hand; the chart also adds a cluster-wide TokenReview grant per release |

## What is rendered

In the deployment's namespace, each with a controller owner reference:

- **InferencePool `<name>`**: `selector` is the four labels the operator puts on every serving Pod, not the instance label alone, which any Helm chart may also set. `targetPorts` is the serving port. `endpointPickerRef` is Service `<name>-epp:9002`, `failureMode: FailClose`.
- **Deployment and Service `<name>-epp`**: one picker, bound to its pool by `--pool-name` and `--pool-namespace`, with the chart's default plugins in `--config-text` (so no ConfigMap), non-root with a read-only root filesystem. Its Pods carry their own labels, so neither the pool nor the serving Service selects them.
  It serves ext-proc over TLS with a self-signed certificate, upstream's default, so a client must speak TLS without verifying it. Istio needs a DestinationRule for that; the operator renders nothing specific to one gateway.
- **ServiceAccount and RoleBinding `<name>-epp`**, to one installed ClusterRole, `gpu-platform-control-plane-endpoint-picker`: read Pods, InferencePools and llm-d's two CRDs, in that namespace only. Metrics keep upstream's authentication, and without a TokenReview grant every scrape is refused.

The pool is written last and exists only while the operator owns everything it names.
Whoever holds the `<name>-epp` Service chooses addresses for the pool's traffic, so a foreign one removes the pool.

## Status and failure

`DelegatedRoutingReady` is separate from `Available`: the same-name Service keeps serving whatever happens here.

| Situation | Result |
|---|---|
| InferencePool CRD absent | `False/InferencePoolCRDMissing`, nothing else rendered, retried each minute; the manager starts and other deployments are unaffected. Installing the CRD needs no restart |
| A name is taken | `False/DelegatedRoutingConflict` naming the object; never adopted; the pool is removed |
| Picker not available | `False/PickerNotReady` |
| Picker available | `True/PickerReady`, or `True/PickerRollingOut` while a new one starts beside it. It says nothing about engines; `Available` does |
| One of our own objects is still being deleted | `False/Removing`, read again every 5 s |
| Engines still on the port of an earlier spec | `False/EnginesRollingOut`; the pool is not written, or keeps the old port, until they go |
| Any other error, a quota refusal for instance | `False/SyncFailed` with the API server's message, retried every 10 s; the engines' own schedule, autoscaling among it, is not touched |

InferencePools, ServiceAccounts and RoleBindings are not watched: that needs a cluster-wide list of each, and an informer for an absent kind stalls the manager.
A delegated deployment is read again every minute instead, which bounds drift repair.

## Turning it on and off, and upgrades

- **On**: the product path does not move, so nothing can fail; the condition says when the picker may be used.
- **Off**: pool, picker Deployment, Service, RoleBinding, ServiceAccount, in that order. The picker goes only once the pool is gone, not merely deleted. The condition is written before the first create and removed after the last delete, so an interrupted removal resumes. Removal does not wait on the serving half, so a refused serving Deployment does not keep the pool. The picker drains for 30 s after a 5 s pre-stop, and its streams have 130 s in all. A hand-made HTTPRoute to the pool fails once the pool is gone.
- **Picker upgrade**: the image is a digest in the operator, overridden by `--endpoint-picker-image` for a mirror or a rollback. A new operator re-renders every picker. The rollout surges where the chart uses `Recreate`: the chart avoids a deadlock between leader-elected replicas, and here there is one, whose absence under `FailClose` is an outage. Two pickers with separate prefix indexes overlap for seconds.
- **Deletion** is by garbage collection. `--cascade=orphan` leaves the picker and pool behind, as it leaves the serving Deployment; a new deployment of that name reports the conflict rather than adopting them. Closing this takes a finalizer, and so write access to InferenceDeployments the operator does not have.

## RBAC added to the operator

`delete` on Deployments; get, create, update and delete on InferencePools, ServiceAccounts and RoleBindings; `bind` on the one ClusterRole by name.
No `escalate`, no Roles, and no list or watch on the new kinds.
RoleBinding writes are the sensitive part: Kubernetes limits them to rules the operator already holds, plus the one role it may bind.

## What a tenant can change

The tenant Role grants InferenceDeployments, not Deployments, Services, pools or RoleBindings.
So a tenant can turn the mode on or off and nothing else: not the selector, picker, image or failure mode.
The tenant bundle's default-deny would keep the picker from the API server and the engines, and its same-namespace rule would let a training Pod query the picker. So the bundle takes the picker out of that rule and gains three: picker to engines, picker to the API server ports, gateway to picker on 9002.
The picker counts against the tenant's quota, so the bundle's Deployment count doubles to cover one picker per deployment, and ServiceAccounts and RoleBindings are counted too.
A name can still be spent: an InferenceDeployment called `foo-epp` made after `foo` was delegated is refused with today's `DeploymentConflict`.

## What follows

- **#970**: the decision has to be checked before a byte is forwarded, by whatever dials the engine. That proxy asks the picker, requires exactly one `x-gateway-destination-endpoint`, requires it to be a ready Pod of the pool, dials that address and no other, and records both the pick and the address it dialled. No answer is a refusal naming the picker, never a second choice, so a fallback has no code path to hide in. The condition at the current generation says when to start asking.
- **#971**: the pool selects within its namespace and is bound to its deployment by owner UID. The label called `tenant` holds the namespace, which the bundle allows to differ from the tenant, so #971 must take the tenant from the namespace's own label. Pods are matched by labels, not by owner: tenants cannot create Pods, so forging them takes an administrator. Admission for pools made by hand is missing.

Recorded limits after an adversarial review: orphan deletion, the spent `-epp` name, and matching Pods by label rather than owner UID, which would restart every engine when the mode is turned on.
