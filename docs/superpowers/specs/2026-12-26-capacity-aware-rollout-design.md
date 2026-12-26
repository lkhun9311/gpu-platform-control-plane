# Capacity-aware rollout of rendered engines

Date: 2026-12-26.
Issue: #968, part of #950, on the Triton contract of #967.
Scope: the native backend of `InferenceDeployment` with `spec.engine`, so vLLM and Triton alike.

## Decision

The controller renders `engine.triton` and releases a new model by a Pod rollout, as it already did for vLLM.
The owner chooses in advance how a `Surge` rollout uses GPUs, with `engine.capacityPolicy`.

| `capacityPolicy` | Strategy | During a rollout |
|---|---|---|
| `Wait`, and absent | `maxSurge: 1`, `maxUnavailable: 0` | the new engine starts beside the old ones, and with no room for it every old engine stays and the rollout waits |
| `ReplaceOne` | `maxSurge: 0`, `maxUnavailable: 1` | one old engine stops, one new engine takes its place, and the next follows only once that one is Ready |

**The operator never stops an engine by its own judgement.**
The Deployment controller replaces engines by the strategy the spec asked for.
The operator only reports, in the `CapacityBlocked` condition, that a new engine has no room.

**The price of `ReplaceOne` is one engine.**
It serves with one engine fewer during every rollout, also where a spare GPU was free.
A new engine that cannot start, for want of room or for a fault of its own, leaves the deployment one engine short until the release is changed or rolled back.

`ReplaceOne` is refused where it could stop the only engine serving, and the message names the alternatives.
That is one replica, an `autoscaling.minReplicas` below two, and `replicasOwner: External`, whose autoscaler may leave one.
`Wait` keeps the engine, and `rollout: Recreate` is how a spec accepts serving nothing during a rollout.

**The version that was dropped.**
A first version kept the surge and let the operator stop an old engine once the cluster had refused the new one, so that an engine was given up only when it had to be.
Four reviews each found another case where it stopped one for nothing, because it had to predict what the scheduler, Kueue and every quota would decide.

## What is a spare GPU

One node must take the Pod and have the GPUs it asks for.

- The node is not cordoned, matches the Pod's selector and required affinity, and has no taint the Pod does not tolerate.
- Free is allocatable minus the requests of every Pod on the node that has not finished, counted by the scheduler's own helper.
- The free GPUs of two nodes are not added together.

This is a count and not a decision, so the condition says that the new engine may not fit.
As soon as the scheduler, Kueue or a quota has refused the engine, the condition carries their own message in its place.

| Reason | Read from | Kind |
|---|---|---|
| `NoSpareGPU` | the count, or an `Unschedulable` Pod whose message names `nvidia.com/gpu` | physical |
| `Unschedulable` | an `Unschedulable` Pod held by something else, such as memory | physical |
| `QuotaExceeded` | the `ReplicaFailure` of the current template's ReplicaSet, when a ResourceQuota refused the Pod | quota |
| `AwaitingQuotaAdmission` | a Pod at Kueue's scheduling gate for 10 s or more, with the message of its Workload | quota |

The reason names the gate that holds the engine now.
A Pod at Kueue's gate has not met the scheduler yet, so a full node may be the next reason.

## The bound

The condition is True within 30 s of the new Pod's creation while the API server answers.
The count is written in the reconcile that writes the new template.
After that an engine that is not Ready is looked at every 10 s, and Kueue's gate counts after 10 s.

## Not a failed candidate

The Deployment controller gives up on a rollout after 600 s, whatever held it.
The controller reported that as phase `Degraded`, and `services/control-api` ends a release on it as FAILED.
Now the phase stays `Progressing`, or `Pending` with nothing serving, while the cluster refuses the engine a place.
`Available` then has the reason `CapacityBlocked`.
An engine that got its GPU late has 600 s from that moment before it counts as failed.

After that deadline the rollout has failed unless one of these holds, and `candidateFailed` is the one place that says so:

- as many new engines are Ready as the target asks for, so the Deployment controller has only to catch up
- every missing engine is explained, by a refusal for room or by a new engine still within its own deadline, which starts when the engine gets its place, or when its scheduling gate goes

A refusal explains only the engine it names.
Where the Pod does not record the start, the operator takes the first time it saw it and keeps that in memory, so a restart of the operator starts the deadline again.

A new engine that had its place for the whole deadline and is not Ready is a failure whatever the others do.
So is one that admission refuses for a reason other than a quota, such as a webhook's.

## What it reads, and the cost

No right is added: the operator could already list Pods and Workloads and watch Nodes.
It may not watch Pods, and this change does not ask for that, because a Pod informer holds every Pod of the cluster in memory.

- A converged engine costs no extra read.
- An engine that is not Ready costs two lists in its own namespace every 10 s.
- The count lists the Pods of one node at a time, for the GPU nodes that take the engine, and stops at the first spare GPU. It runs only while nobody has given or refused the engine a place, normally once or twice per rollout. With every GPU taken that is one list per such node.
- An engine at Kueue's gate costs one more list, of the namespace's Workloads, at each look.

## Which deployments get it

- vLLM and Triton engines, with `Surge` or `Recreate`. Under `Recreate` and `ReplaceOne` nothing is counted while an old engine is there, because its GPU is freed for the new one.
- Not a deployment without `spec.engine`. It keeps the API server's default strategy, and this controller renders neither its placement nor its rollout.
- Not `backend: KServe`, where KServe owns the predictor and its rollout.

## Rejected

- **Hold the new template back until a GPU is free.** A Pending Pod is what makes a node autoscaler add a node, so the rollout could wait for good. The race would remain.
- **Let the operator decide when to stop an engine.** See the version that was dropped.
- **Report `Degraded` with another reason.** The release API reads the phase, so a full cluster would end a good release.
- **Render `Wait` for `ReplaceOne` with one replica.** The spec would then say one thing and the Deployment do another.
- **A ConfigMap for Triton's model settings.** It needs a new right and can change under a running rollout. The file is a Pod template annotation that the downward API mounts.

## Limits

- Another Pod can take the GPU an old engine freed. The deployment then stays one engine short, and `CapacityBlocked` says so.
- A Deployment scaled by hand to one replica in the middle of a `ReplaceOne` rollout can lose that one, until the operator puts the count back.
- After a ResourceQuota refusal the ReplicaSet controller retries with a growing delay, so the rollout can go on later than the quota was freed.
- Preemption is not counted on. The condition clears when the Pod is placed.
- Triton's frontend has no revision flag for its tokenizer, so `modelRevision` pins the weights and not the chat template.
- The rendered Triton Pod adds a weight cache, startup probe and memory limit to what the sessions ran. No rendered Triton engine has run on a GPU.

## Evidence

- `internal/controller/inference_capacity_envtest_test.go` writes what the scheduler and the Deployment controller would.
- `internal/controller/inference_capacity_test.go` checks the count and the node rules.
- `hack/triton-rollout-kind.sh` runs both real controllers over simulated GPUs and a stub server. It has not been run yet.
- A GPU claim needs an approved paid session.
