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
| Pod seen running, then gone before a terminal state was seen | `unobserved_end`: the end is unknown; time to the last list that saw it running is a list-time estimate (amended after review), reported separately and never added to the exact total |
| Pod created and deleted between two lists | not recorded; the design says so, and the poll interval bounds how long such a pod can have run |
| Operator restarted | pods still present are re-read and upserted by UID, so nothing is counted twice; deletions during the gap become `unobserved_end` |

The store is SQLite through the same driver as the usage store, at the path given by `--gpu-meter-ledger-path`; the feature is off when the flag is empty.
Without a persistent volume the ledger lives as long as the operator pod, which the deployment notes state.

*Amended 2026-12-10, before any run, so that this registration matches the code:* the earliest start also reads `lastState.terminated.startedAt`, because a restart replaces `state`; a policy with an empty `spec.tenant` is unattributed with reason `empty_tenant`; a terminal pod with no `finishedAt` keeps its open row until its end can be read or it is gone; an `observed` row is frozen, so a later policy change cannot move it; and `last_seen` is taken before the list is requested, so it is no later than the apiserver's answer.
The terminal-without-`finishedAt` and `last_seen` refinements are superseded by the review amendments below.

## What a reader gets

`platformctl gpu-usage --ledger PATH --from T --to T [--tenant X]` prints, per tenant, for the half-open period `[from, to)`:
exact GPU-seconds from observed intervals, provisional GPU-seconds from open ones, a list-time estimate from `unobserved_end` intervals (amended after review), and the count of each.
*Amended 2026-12-10, before any run:* an open interval is clipped at `to` or now, whichever is earlier, with now read from the same injectable clock the tests fix, so a period that ends in the future never counts provisional time that has not happened.
Overlap is clipped to the period, so an interval crossing a boundary is split between periods and the periods add up.
The output is deterministic for the same rows.

## Tests that decide it

Each of these must fail when the rule it pins is removed:

1. Effective request: an init container larger than the regular containers' sum sets the count.
2. A pod with restarted containers yields one interval from the first start to the last finish.
3. Period clipping: an interval crossing `to` contributes only the part inside, and two adjacent periods sum to the whole.
4. An open interval is provisional and absent from the exact total.
5. A pod that disappears while running becomes `unobserved_end`, absent from the exact total and present in the list-time estimate (amended after review).
6. A re-list after a restart does not double the total.
7. A namespace without a policy, and one claimed twice, are unattributed with their reasons.
8. A pod with no GPU request is not recorded.

On kind, with the GPU simulator at two devices per node, a set of MLTrainingJobs that sleep for known times across two tenants must meter, per tenant, the sum of `gpuCount × (finishedAt − startedAt)` read independently from the pods, exactly.

## Amended 2026-12-10 after review, before any run

An independent review found that some figures labelled exact or bounded were not, and that policy and resource changes could rewrite history.
These rules replace the ones above where they differ.

- **End evidence.** A row is `observed` only when every regular container's final run (`state.terminated` of its current run) carries a `finishedAt`, and the end is the latest of those.
  An init container's finish or a previous run's finish never stands in for the pod's end.
  A terminal pod without that evidence becomes `end_unknown`: it stops accruing at the last list that saw it running, is kept out of EXACT, and is counted in its own column.
  A finish written later still closes it as `observed`.
  A GPU sidecar that outlives the regular containers is not part of the end, so such a pod undercounts by the sidecar's tail.
- **First start.** When the meter first sees a pod and any container, init containers included, has a `restartCount` above the runs its status still shows (`restartCount > 1`, or `restartCount ≥ 1` with no `lastState.terminated`), the first start is unknown.
  The row is marked `start_incomplete` and, once observed, reported in its own column instead of EXACT.
  The flag is fixed by the first sighting; a later list cannot recover a lost start, and the MIN over later polls keeps any start an earlier list did see.
- **List time is an estimate.** List time is not kubelet evidence: a pod on a node that has lost power can stay `Running` in the API until it is deleted.
  The column for `unobserved_end` and `end_unknown` time is ESTIMATE_LIST_TIME, and it can overstate as well as understate.
- **Tenant history.** Attribution is fixed when a row is first inserted and never rewritten.
  A later list that resolves another tenant, or none, sets `policy_changed` on the row, and the report counts such rows; no time moves between tenants.
  Splitting an interval at the policy transition is out of scope.
- **Resource binding.** The ledger stores the resource it meters, and a kind marker, at creation; opening it with another `--gpu-meter-resource`, or opening another kind of ledger, is refused.
  `--gpu-meter-resource` must be an extended resource name, so `cpu`, `memory` and `hugepages-*` are refused.
- **Overhead.** Pod overhead is included in the effective request, because a RuntimeClass may reserve the resource as overhead and the scheduler then counts it against the node.
- **Operational.** The pod list is paged and applied only after a complete snapshot; the schema is created inside one write transaction taken before the existence check, so replicas opening a fresh file serialise; open rows have a partial index for the sweep; the ledger path is escaped in the SQLite URI; the report selects tenant and period in the query; a period bound outside the years 1677 to 2262 is refused; and an unwritable report fails on every path.

Tests added for these: end without final-run evidence, first sighting with lost runs, policy change, resource binding, resource validation, paging, ledger kind, query selection, literal path, partial index, concurrent opens and overhead.

## Amended 2026-12-10 after the second review, before any run

- **Terminal status without any start.** A terminal pod whose status has lost every start, as `ContainerStatusUnknown` can, still closes a row the meter already holds as `end_unknown`, so it stops accruing at the last list that saw it running; a pod never seen with a start stays unrecorded.
- **Counting shown runs.** A container has run `restartCount + 1` times, because the kubelet increments the count when it creates the next instance; only runs whose state carries a `startedAt` (the current state and `lastState.terminated`) are shown.
  The first start is lost unless the shown runs reach that number; a container waiting with `restartCount` 0 and no last termination has never run.
  If the kubelet counted at each death instead, this marks a waiting container lost when it is not, which keeps a complete interval out of EXACT rather than an incomplete one in.
- **Policy flag.** `policy_changed` is set by a separate update for every observation, whatever state the row is in, and changes no tenant, state or time.
- **Foreign databases.** Inside the same write transaction, a file with no `schema_migrations` but any other schema object is refused rather than given the meter's tables.
- **Schema version 2.** The layout is version 2; the two earlier unreleased layouts were version 1, no version-1 ledger exists outside tests, and none is migrated, so such a file is refused by its version.
- **Quota form.** `--gpu-meter-resource` must also be a qualified name in its quota form, `requests.<name>`.

## Known undercounts left after the third review, 2026-12-10, before any run

Each case below moves measured time out of EXACT into a labelled column, so the error is toward undercounting EXACT and never toward overstating it.
They are kept as limits rather than fixed before the first kind run.

- **A terminal status with finishes but no starts.** When every regular container's final run carries `finishedAt` and none carries `startedAt`, the finish is not used to close a row whose start the ledger already holds; the row is reported up to the last list that saw it running.
- **A later run's missing start.** `start_incomplete` is set when fewer runs carry a start than `restartCount + 1`, even when only a later run lacks it and the first start is shown.
- **An empty container state.** Kubernetes reads an empty `ContainerState` as waiting, while the never-run exception requires an explicit `waiting`, so such a pod on first sighting is marked `start_incomplete`.
- **The foreign-database check** counts every row of `sqlite_master`, since a `LIKE 'sqlite_%'` filter also passed a foreign table such as `sqlitecache`.
