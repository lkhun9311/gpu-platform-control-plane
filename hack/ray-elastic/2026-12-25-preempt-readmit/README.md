# An autoscaled RayJob is preempted and readmitted: real KubeRay, real Ray autoscaler, Kueue elastic slices on kind

**Registered on 2026-12-25, before any run.** Sections 1 to 6 are the registration.
Anything learned later is appended as a dated section and does not change them.

## 1. Question

kueue#19219 lets a suspended elastic job start on the admitted slice that its pending scale-up probe replaces (`admittedSliceReplacedByProbe`).
kueue#21619 tests the RayJob path in envtest, where the test itself plays KubeRay and the autoscaler.
Does the state those tests build by hand arise when the real KubeRay operator and the real Ray autoscaler run, and does the job then stay stopped without the change?

## 2. Hypotheses

- **H1.** With the change, a RayJob readmitted with fewer workers than its spec asks for starts on that slice and its driver finishes new tasks while quota is still short.
- **H2.** Without the change, the same RayJob stays suspended while its slice holds quota, and no new task finishes until the quota for all its workers is free.
- **H2 can fail.** With real controllers the RayJob might be unsuspended before the probe exists, or the autoscaler or KubeRay might change the worker count. That result is reported as it is.

## 3. Setup

One kind node, CPU only. Pins are in `run.sh`, and each run writes what it used to `versions.txt`.

- **Kueue** at one upstream commit, built twice with one Go toolchain: `fix` as it is, `revert` with only the `reconciler.go` hunk of #19219 taken back. Each binary is asked whether it contains the function.
- **Gates**: `ElasticJobsViaWorkloadSlices` and `ElasticJobsViaWorkloadSlicesWithPartialReplicaScaleUp`. Everything else is the default manifest.
- **KubeRay** v1.8.0, the version in Kueue's `go.mod`. **Ray** 2.61.0, the small CPU image Kueue's own end-to-end tests use.
- **The RayJob** asks for 3 workers (at least 1), with in-tree autoscaling, the `partial` scale-up strategy and KubeRay's default submission mode.
- **Quota** is 4100m CPU: head and autoscaler 1000m, submitter 100m, and 1000m for each worker. It is never edited during a repetition.
- **The driver** counts primes in 132 ranges. It writes each finished range to a volume that outlives the RayCluster, and on start it skips what is there. At the end it compares its total with a sieve.
  KubeRay starts the driver again from the top; resuming is the driver's own doing, not KubeRay's or Kueue's.

## 4. Sequence of one repetition

1. The RayJob starts with 3 workers and finishes a stage 3 tasks wide.
2. The next stage runs one task at a time, so the autoscaler removes two workers.
3. A higher-priority Job takes the 2 CPUs that gives back, for the rest of the shortage.
4. A second higher-priority Job asks for 1 CPU, which only a preemption can give. It runs for 30 s.
5. When it ends, there is room for the head and one worker. The spec asks for 3 again.
6. **The shortage lasts 120 s from the readmission in both arms**, whatever the RayJob does.
7. The first Job is deleted, which leaves room for all 3 workers. The last stage is 3 tasks wide.

**Steady state before the preemption:** one RayCluster of 3 workers that finished the first stage, then 1 worker, with 2100m reserved.

Arms are interleaved, and the arm that goes first alternates.

## 5. Pass, fail, invalid

A repetition is **invalid** when the state in question did not arise or was not fully seen:
a watch did not start or has a gap; the running image is not the arm's; the autoscaler did not go from 3 to 1; the RayJob was not evicted by preemption; the first RayCluster was not deleted; or the RayJob was not readmitted with 1 of 3 workers during the shortage.
Invalid repetitions are kept and listed. At most 2 more per arm replace them.

A valid repetition **passes** when the driver's second attempt finishes at least one task before the quota is freed. Otherwise it **fails**.

| verdict | rule, with at least 5 valid repetitions in each arm |
|---|---|
| MATTERS | every `fix` repetition passes and every `revert` repetition fails |
| NOT SHOWN | every `revert` repetition passes |
| MIXED | anything else; the counts are the result |
| INCOMPLETE | fewer than 5 valid repetitions in an arm |

## 6. Also recorded, and not part of the verdict

- Time from eviction to the first new task, and from readmission to it.
- Seconds a suspended RayJob holds quota during the shortage.
- After the quota is freed: the probe slice admitted with 3 workers, and 3 workers that compute.
- Work: tasks done before the restart, tasks recorded twice, and whether the total is right.
- Quota: the highest CPU held by workloads and the highest the ClusterQueue reports; either above 4100m is a breach. A slice and the admitted slice that replaces it count once.
  The CPU of bound Pods is shown beside them, and includes Pods that are terminating.
- Leaks: a RayCluster, a Ray Pod or an unfinished RayJob Workload 45 s after the job ends, or anything 15 s after the RayJob is deleted.

**What this cannot show:** GPUs, a loaded cluster, several nodes, other submission modes, or how often this happens in production. Five repetitions show whether the outcome is steady here, not a rate.

## 7. Changed after a shakedown, before any counted run (2026-12-25)

One uncounted repetition was started to see the harness work, and stopped at the scale-down.
It never reached a preemption, so nothing about H1 or H2 was seen. Its rows are not committed.

- The one-task stage now runs in one actor. As separate tasks, Ray placed them on the workers in turn and the autoscaler kept two workers.
- That stage has 35 tasks instead of 60, so the wide stage starts during the shortage. The total is 107 ranges, not 132.
- The autoscaler's idle timeout is 30 s, not 10 s. At 10 s it removed two workers before the submitter had started the driver, and added them back.
- A repetition is also invalid if the autoscaler's own writes are not on the RayCluster, or if the size is not 1 when the other Jobs come.
- The check that Kueue leads reads the Lease; it looked for a log line that is not printed.

## 8. Changed after a second shakedown, before any counted run (2026-12-25)

One uncounted repetition of each arm ran to its end, so **the outcome of one repetition per arm was known when this section was written**. Its rows are not committed.
The rules of section 5 are unchanged: the first new task finished before the quota was freed in `fix`, and did not in `revert`.
But in `fix` it finished 4 s before the 120 s shortage ended, so the verdict would have hung on a duration chosen here.

What delayed it, read from the events and from KubeRay v1.8.0:

- KubeRay submits the driver only when the RayCluster's state is `ready` (`controllers/ray/rayjob_controller.go:216`), which needs every desired worker running and ready (`raycluster_controller.go:2150-2152`). Kueue had admitted 1 of 3, so two Pods were gated.
- The autoscaler then removed the one *running* worker as idle, Kueue let the next gated Pod in, and that happened twice. The RayCluster now wanted one worker, was `ready`, and the driver started.

Changes:

- The shortage lasts **300 s**, not 120 s, in both arms.
- The idle timeout is not set, so it is KubeRay's default of 60 s. The waiting time above depends on it.
- The one-task stage has 80 tasks, so that it outlasts the longer scale-down. The total is 152 ranges.
- **H3, added here.** In every valid `fix` repetition the driver starts only after the autoscaler has removed two running workers, so at least 120 s after readmission. Refuted by any repetition that starts sooner or with fewer removals. It is not part of the verdict.
- Also recorded: when the driver starts, workers removed before that, and how long the old RayCluster's Pods outlive the quota Kueue took back from them.
- The scorer read a missing `suspend` as unknown. The API server omits a false, so it now reads it as false.

## 9. The first counted run stopped after one repetition of each arm (2026-12-25)

[`runs/20261225T072937Z`](runs/20261225T072937Z/result.md) stopped when the third repetition created its ClusterQueue before Kueue's webhook answered.
The harness's readiness check applied an object that already existed unchanged, which never reaches the webhook.
It now makes a dry-run create, three times in a row. Nothing else that affects a repetition changed.

The run is kept and is INCOMPLETE under section 5. The next run starts again from zero, needs 5 valid repetitions of each arm by itself, and alone decides the verdict.
