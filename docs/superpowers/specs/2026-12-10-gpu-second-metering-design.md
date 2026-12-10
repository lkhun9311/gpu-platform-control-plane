# GPU-second metering per tenant

Registered 2026-12-10, before any code.

## Why this exists

The platform meters inference by tokens (`internal/usage`), and nothing meters the GPU time a tenant's pods hold.
Training and batch workloads therefore leave no usage record at all, and a GPU service bills by the GPU time it hands out.
The only GPU-second computation in the repository is the offline lab ledger in `internal/queuelab`, which no tenant can read.

This is metering, not billing.
It produces GPU-seconds per tenant and period, with each figure labelled by how it was observed; pricing them is a separate decision.

## What is counted

- **The unit** is one GPU held by one pod for one second.
- **A pod holds GPUs** when its effective request of the GPU resource is above zero.
  The effective request follows the Kubernetes rule: the larger of the sum over regular containers and the largest single init container.
  *Amended 2026-12-10, before any run:* the rule above leaves out sidecars, and the Kubernetes rule does not.
  The full rule is the one `k8s.io/component-helpers/resource.PodRequests` computes for the scheduler and the kubelet, and the meter calls it.
  A sidecar init container (`restartPolicy: Always`) is added to the regular containers' sum, and every init container's term is its own request plus the sidecars declared before it; the effective request is the larger of the sum and the largest term.
  The resource name is configurable and defaults to `nvidia.com/gpu`.
- **The held interval** runs from the earliest container start (`state.running.startedAt` or `state.terminated.startedAt`, init containers included) to the latest container `finishedAt` once the pod phase is `Succeeded` or `Failed`.
  Container restarts inside the pod stay inside one interval, because the devices stay allocated to the pod across them.
  Time between scheduling and the first container start, such as an image pull, is not counted; this undercounts, and the direction is stated so that no reader takes the figure as an upper bound.
- **The tenant** is the `spec.tenant` of the GPUQuotaPolicy whose `spec.targetNamespace` is the pod's namespace.
  A namespace with no policy is metered under the empty tenant and reported as unattributed, never dropped and never assigned to a guess.
  A namespace claimed by more than one policy is unattributed too, with the reason recorded.

## How it is observed

A leader-elected runnable in the operator lists GPU pods across the cluster every interval (default 15 s) and upserts one row per pod UID.
The operator's role already lists pods cluster-wide; it cannot watch them, and listing avoids widening the role.
Listing reads timestamps the kubelet wrote, so the interval's precision does not depend on the polling period.

What listing can miss, and how each case is recorded rather than guessed:

| Case | Recorded as |
|---|---|
| Pod reaches `Succeeded`/`Failed` and is seen | `observed` interval, exact |
| Pod still running at query time | `open`, clipped at the query's end or the reader's now, whichever is earlier (amended, see below), and reported as provisional |
| Pod seen running, then gone before a terminal state was seen | `unobserved_end`: the end is unknown; `last_seen` gives a lower bound, reported separately and never added to the exact total |
| Pod created and deleted between two lists | not recorded; the design says so, and the poll interval bounds how long such a pod can have run |
| Operator restarted | pods still present are re-read and upserted by UID, so nothing is counted twice; deletions during the gap become `unobserved_end` |

The store is SQLite through the same driver as the usage store, at the path given by `--gpu-meter-ledger-path`; the feature is off when the flag is empty.
Without a persistent volume the ledger lives as long as the operator pod, which the deployment notes state.

*Amended 2026-12-10, before any run, so that this registration matches the code:* the earliest start also reads `lastState.terminated.startedAt`, because a restart replaces `state`; a policy with an empty `spec.tenant` is unattributed with reason `empty_tenant`; a terminal pod with no `finishedAt` keeps its open row until its end can be read or it is gone; an `observed` row is frozen, so a later policy change cannot move it; and `last_seen` is taken before the list is requested, so it stays a lower bound.

## What a reader gets

`platformctl gpu-usage --ledger PATH --from T --to T [--tenant X]` prints, per tenant, for the half-open period `[from, to)`:
exact GPU-seconds from observed intervals, provisional GPU-seconds from open ones, the lower bound from `unobserved_end` intervals, and the count of each.
*Amended 2026-12-10, before any run:* an open interval is clipped at `to` or now, whichever is earlier, with now read from the same injectable clock the tests fix, so a period that ends in the future never counts provisional time that has not happened.
Overlap is clipped to the period, so an interval crossing a boundary is split between periods and the periods add up.
The output is deterministic for the same rows.

## Tests that decide it

Each of these must fail when the rule it pins is removed:

1. Effective request: an init container larger than the regular containers' sum sets the count.
2. A pod with restarted containers yields one interval from the first start to the last finish.
3. Period clipping: an interval crossing `to` contributes only the part inside, and two adjacent periods sum to the whole.
4. An open interval is provisional and absent from the exact total.
5. A pod that disappears while running becomes `unobserved_end`, absent from the exact total and present in the lower bound.
6. A re-list after a restart does not double the total.
7. A namespace without a policy, and one claimed twice, are unattributed with their reasons.
8. A pod with no GPU request is not recorded.

On kind, with the GPU simulator at two devices per node, a set of MLTrainingJobs that sleep for known times across two tenants must meter, per tenant, the sum of `gpuCount × (finishedAt − startedAt)` read independently from the pods, exactly.
