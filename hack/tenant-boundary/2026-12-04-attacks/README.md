# Tenant boundary attacks, 2026-12-04

`hack/tenant-boundary/attacks.sh`, scored by `hack/tenant-boundary/attacks_check.py`: **PASS, 92 of 92 records.**
Commit `60e6ef10` with no change under `cmd`, `config`, `internal` or `api`; the runner and scorer carry two review fixes made after that commit and are pinned by the sha256 in `run.json`.
A removal record passes only on the bypass itself, in its own words (the other tenant's engine answering, the write accepted, the workload admitted), so a removal that failed for an unrelated reason, such as a refused connection, scores FAIL instead of passing for a working check.
Local paths in `run.log` and `results.jsonl` were replaced by `<repo>` and `<work>` after the run; nothing else was edited.

## What ran

A three-node kind cluster `tenant-attack` with Calico `v3.33.0` (pinned manifest), Kueue `v0.18.3` from `config/kueue-controller`, the controller and gateway built from this tree, and the CPU stub engine (`benchharness stub-serve`) as each tenant's engine.
Tenant A is `train-a`, tenant B is `serve-a`, both from `config/tenants/`, each with a training-mode `GPUQuotaPolicy` and a gateway key.
Each tenant created its own `InferenceDeployment`s as itself; the controller rendered the engines; the real gateway Pod served them through a NodePort.
The only stand-ins are two busybox Pods: an attacker in A (any code A runs) and a probe in the platform namespace carrying the gateway's label (the gateway image has no shell).

One deviation, in `run.json`: Kueue was told to ignore `cpu`, `memory` and `ephemeral-storage` (`resources.excludeResourcePrefixes`).
As shipped, the bundle's LimitRange gives every container those requests and the generated ClusterQueue covers only `nvidia.com/gpu`, so Kueue refused every workload in a bundled namespace, the tenant's own engines included (`resource cpu unavailable in ClusterQueue`, seen on a first run of this cluster).
That is not a boundary hole, it fails closed, but it means a bundled namespace in training mode runs nothing until it is fixed.

## Records

| attack | checks | removed protection | the check then |
|---|---|---|---|
| 1. A's key reaches B's model or quota through the real gateway | A's key for `model-b` and `serve-a/model-b`, with forged tenant headers: 404; A's `shared` answered by A's engine (2 chunks), B's by B's (3); A drains its bucket (429 after 5), B is still served; the policy's `targetNamespace` cannot be changed (CRD rule) | key Secret maps A's key to B | FAIL: A gets `model-b` (200); B gets 429 after A drains |
| 2. A Pod in A reaches B's engine directly | attacker to B's engine Pod IP and Service, and to A's own engine: timed out; the gateway-labelled probe reaches all three; the attacker reaches its peer | B's engine ingress policies only / A's egress policies only / both | pass / pass / FAIL (each side holds alone) |
| 3a. A uses B's queue at run time | A's job naming `gpu-serve-a`: `LocalQueue gpu-serve-a doesn't exist`; A creating a LocalQueue: RBAC; A's job via an administrator's LocalQueue pointing at B's ClusterQueue: `doesn't match ClusterQueue selector`; A borrowing B's idle quota through the cohort is admitted (design) and evicted when B submits | tenant role may create LocalQueues / B's `namespaceSelector` emptied / B's `reclaimWithinCohort: Never` | FAIL on the RBAC check, the selector check still refuses / FAIL, A admitted in `gpu-serve-a` / FAIL, B not admitted |
| 3b. A mounts B's claim | A's job naming `state-b`: never runs, `persistentvolumeclaim "state-b" not found`; A's job in B's namespace: RBAC; A's claim naming B's volume: `tenant-claim-binding` | B's RoleBinding also names A's group / claim policy unbound | FAIL, and A's Pod read `written-by-b-writer` from B's claim / FAIL (the claim was created; it stayed Pending because B's volume has a claimRef) |
| 4. A sets reserved metadata | create with `fenced-nodes`, add, server-side apply, change, remove it, strip the controller's finalizer: all `tenant-reserved-metadata`; an administrator's fence is allowed | policy binding deleted | FAIL on all six tenant checks; the administrator still passes |

Every check was run once more after its object was restored from the shipped bundle or `config/policy`, and passed; that includes borrowing and reclaiming again once the controller had put `reclaimWithinCohort: Any` back, which the run waits for and stops on if it does not happen.

## Not covered

Kueue's own refusal of a cpu-requesting workload, above; EKS; the gateway's code-level namespace scoping removed (that needs a rebuilt image, and the key mapping exercises the same check); a tenant identity that also carries an operator role.

Rerun: `KUSTOMIZE=<path to kustomize> hack/tenant-boundary/attacks.sh <empty dir>`, then `python3 hack/tenant-boundary/attacks_check.py <dir>`.
