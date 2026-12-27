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

## 10. Result: MATTERS (2026-12-25)

[`runs/20261225T075852Z`](runs/20261225T075852Z/result.md): 5 valid repetitions of each arm, none invalid. Every `fix` repetition passed and every `revert` repetition failed.
All times and counts are in that generated table, and `test_score.py` recomputes it from the committed rows.

- **H1 holds and H2 holds.** The real controllers produce the state #21619 builds by hand: 1 of 3 workers readmitted, a pending probe for 3, and a suspended RayJob.
  Without the change the RayJob stayed suspended for the whole shortage while its slice held quota for a head and a worker, and ran nothing.
  The time to new progress in `revert` is therefore set by the shortage chosen here, not by Kueue. In use it lasts as long as the shortage does.
- **H3 holds.** With the change, the RayJob is unsuspended at once, but its driver starts only after the autoscaler has removed two idle running workers.
- Both arms ended with the right total, resumed from the driver's own record, and left nothing behind.
- By Kueue's accounting, quota was never above nominal. By bound Pods, it was, in every repetition, for about the 30 s termination grace period (finding 2).
- The time from freed quota to three computing workers is not a comparison of the arms: they reach that point in different stages of the driver.

### Two findings beside the question

1. **An admitted RayJob does not start its driver until every desired worker is ready.**
   KubeRay v1.8.0 `controllers/ray/rayjob_controller.go:216` waits for the state `ready`, which `raycluster_controller.go:2150-2152` sets only when all desired workers run and are ready.
   With Kueue's partial admission the gated Pods count as desired. The autoscaler gets it out by chance: it removes only *running* idle workers, until the wish has shrunk to what was admitted.
   Smallest reproduction: a RayJob with 2 workers, one of them held by a scheduling gate. No submitter Job is created.
   Already open upstream as kuberay-project/kuberay#5605, for a job without autoscaling. Here an autoscaled one meets it.
2. **Kueue gives the quota away while the old Ray Pods still run.**
   `pkg/controller/jobs/rayjob/rayjob_controller.go:125-128` treats `Suspended` as having no running Pods, and `pkg/controller/jobframework/reconciler.go:801` then releases the quota.
   KubeRay reports `Suspended` once the RayCluster object is gone (`rayjob_controller.go:806-833`), and its Pods are garbage collected after that.
   Smallest reproduction: preempt any running RayJob whose Pods take their grace period to stop, and compare the preemptor's admission with the last old Pod's deletion.
   Upstream is discussing it for all integrations in kubernetes-sigs/kueue#16027 and #13308.

Not run: the first finding with KubeRay's other submission modes, with autoscaling off, or with `waitForPodsReady`, which reads the same state and might evict the job while it waits.

## 11. After the result: ten defects four reviews found (2026-12-25)

The scorer and the runner were changed after the counted run, and both kept runs were scored again. No verdict changed, and two times moved by 0.1 s.

- The scorer took progress of any attempt after the first, although section 5 names the second. It now takes the second only. No repetition had a third before the quota was freed.
- A worker deleted while it was still starting counted as a removed running worker. It now has to have been seen running.
- If no repetition had started, the runner would have stopped before it wrote an INCOMPLETE result.
- A relative `WORK` built the binaries in one folder and checked another.
- An autoscaler write on the second RayCluster, or a late one, counted as proof that it had scaled the first one down in time. Only an earlier write on the first one counts now.
- `WORK` could name any folder, and the runner deletes inside it. It now takes an empty folder or one it marked itself.
- A watch that started and brought no Pod made the scorer fail for the whole run. That repetition is now invalid.
- The runner counted the start lines of its watches and not the watches, so one that reconnected could stand in for one that never started.
- Quota counted as free when the runner asked for the deletion, 0.013 to 0.047 s before Kueue released it. The release itself is read now. No task finished in between.
- A RayJob watch that went quiet would have read as a job that stayed suspended. A repetition in which the suspension was not seen is now invalid.
