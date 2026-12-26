# Capacity-aware rollout of rendered engines

Date: 2026-12-26.
Issue: #968, part of #950, on the Triton contract of #967.
Scope: the native backend of `InferenceDeployment` with `spec.engine`, so vLLM and Triton alike.

## Decision

The controller renders `engine.triton` and releases a new model by a Pod rollout, as it already did for vLLM.
When a new engine has no room the controller says so in a `CapacityBlocked` condition, and `engine.capacityPolicy` says what happens next.

| `capacityPolicy` | With no room for the extra engine |
|---|---|
| `Wait`, and absent | every old engine stays and the rollout waits |
| `ReplaceOne` | one old engine at a time is stopped, so that its GPU goes to the new one |

**A prediction only reports, and only a refusal by the cluster removes an engine.**
The check for a spare GPU runs before a new Pod exists, and another scheduler decision can overtake it.
A wrong report costs a sentence, while a wrong removal costs a serving engine.
So `ReplaceOne` acts only after the scheduler, Kueue or a quota has refused the new engine for 30 s.

## What is a spare GPU

One node must take the Pod and have the GPUs it asks for.

- The node is not cordoned, matches the Pod's selector and required affinity, and has no taint the Pod does not tolerate.
- Free is allocatable minus the requests of every Pod on the node that has not finished, counted by the scheduler's own helper.
- The free GPUs of two nodes are not added together.

The Pending Pod is the proof, and its scheduler message replaces the prediction as soon as there is one.

| Reason | Read from | Kind |
|---|---|---|
| `NoSpareGPU` | the prediction, or an `Unschedulable` Pod whose message names `nvidia.com/gpu` | physical |
| `Unschedulable` | an `Unschedulable` Pod held by something else, such as memory | physical |
| `QuotaExceeded` | the `ReplicaFailure` of the current template's ReplicaSet, when a ResourceQuota refused the Pod | quota |
| `AwaitingQuotaAdmission` | a Pod at Kueue's scheduling gate for 10 s or more | quota |

The reason names the gate that holds the engine now.
A Pod at Kueue's gate has not met the scheduler yet, so a full node may be the next reason.

## The bound

The condition is True within 30 s of the new Pod's creation while the API server answers.
The prediction is written in the reconcile that writes the new template.
After that an engine that is not Ready is looked at every 10 s, and Kueue's gate counts after 10 s.

## Not a failed candidate

The Deployment controller gives up on a rollout after 600 s, whatever held it.
The controller reported that as phase `Degraded`, and `services/control-api` ends a release on it as FAILED.
Now the phase stays `Progressing`, or `Pending` with nothing serving, while the cluster refuses the engine a place.
`Available` then has the reason `CapacityBlocked`.
An engine that got its GPU late has 600 s from that moment before it counts as failed.
A new engine that has a GPU and fails still ends in `Degraded`, also while another one waits.

## Never the last engine

`ReplaceOne` keeps the surge and only raises `maxUnavailable`, so the engine already waiting takes the freed GPU.

- With fewer than two replicas nothing is stopped, and the condition says so. `rollout: Recreate` is how a spec accepts serving nothing.
- `maxUnavailable` is a percentage that is one engine at the current count and none at one replica. A hand that scales the Deployment to one between two reconciles therefore cannot expose the last engine.
- `replicasOwner: External` is refused with `ReplaceOne`. An autoscaler that raises the count between two reconciles would turn the same percentage into two engines, and a plain 1 would expose the last one.
- It goes back to 0 once a new engine has its GPU, and is raised again only after that engine is Ready and the next one is refused.
- Every old engine's node must take the new engine, because the Deployment controller chooses which old one goes. On a cordoned node the freed GPU would be lost to both.
- The quota that refused the new engine must have room for it with one old engine gone. A quota lowered below what runs would otherwise take an engine and still refuse the new one.

## What it reads, and the cost

No right is added: the operator could already list Pods and watch Nodes.
It may not watch Pods, and this change does not ask for that, because a Pod informer holds every Pod of the cluster in memory.

- A converged engine costs no extra read.
- An engine that is not Ready costs two lists in its own namespace every 10 s.
- The prediction lists the Pods of one node at a time, for the GPU nodes that take the engine, and stops at the first spare GPU. It runs only while nobody has given or refused the engine a place, normally once or twice per rollout. With every GPU taken that is one list per such node.

## Which deployments get it

- vLLM and Triton engines, with `Surge` or `Recreate`. Under `Recreate` the prediction waits until the old engines are gone, because they free their own GPUs.
- Not a deployment without `spec.engine`. It keeps the API server's default strategy, and this controller renders neither its placement nor its rollout.
- Not `backend: KServe`, where KServe owns the predictor and its rollout.

## Rejected

- **Hold the new template back until a GPU is free.** A Pending Pod is what makes a node autoscaler add a node, so the rollout could wait for good. The race would remain.
- **Act on the prediction.** See the decision.
- **Set `maxSurge` to 0 for one-at-a-time.** The Deployment controller's rounding turns 0 and a percentage that rounds to 0 into one unavailable engine, which exposes the last one.
- **Report `Degraded` with another reason.** The release API reads the phase, so a full cluster would end a good release.
- **Refuse `ReplaceOne` with one replica at admission.** The count may be `spec.autoscaling`'s, and the condition already says why nothing is stopped.
- **A ConfigMap for Triton's model settings.** It needs a new right and can change under a running rollout. The file is a Pod template annotation that the downward API mounts.

## Limits

- Another Pod can take the GPU or the quota an old engine freed. The deployment then serves with one engine fewer until there is room, and no second engine is stopped.
- `ReplaceOne` does not wait for a node autoscaler. Where one adds nodes, `Wait` is the right value.
- A candidate that fails after it took an old engine's GPU leaves one engine fewer until the spec is changed.
- After a ResourceQuota refusal the ReplicaSet controller retries with a growing delay, so the rollout can go on later than the quota was freed.
- Preemption is not predicted. The condition clears when the Pod is placed.
- Triton's frontend has no revision flag for its tokenizer, so `modelRevision` pins the weights and not the chat template.
- The rendered Triton Pod adds a weight cache, startup probe and memory limit to what the sessions ran. No rendered Triton engine has run on a GPU.

## Evidence

- `internal/controller/inference_capacity_envtest_test.go` writes what the scheduler and the Deployment controller would.
- `internal/controller/inference_capacity_test.go` checks the arithmetic and the node rules.
- `hack/triton-rollout-kind.sh` runs both real controllers over simulated GPUs and a stub server. It has not been run yet.
- A GPU claim needs an approved paid session.
