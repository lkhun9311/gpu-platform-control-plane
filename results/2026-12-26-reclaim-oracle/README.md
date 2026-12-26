# Where Kueue's reclaim ends jobs it should not, or none when it could

**Answer: on 30,000 small clusters Kueue main broke a documented rule 19 times, and ended nobody 153 times although a legal set of jobs would have served the waiting one.**
The broken rule is one defect: a tenant loses a job that runs on its own GPU quota because another of its jobs borrows CPUs.
v0.21.2, the newest release, gave the same answer as main on every cluster.

- Program: `internal/reclaimoracle` and `cmd/reclaimoracle`; the rules and fixtures were committed before Kueue was asked.
- Kueue: v0.18.3, which this platform deploys; v0.21.2; main at `48134195f` of 2026-12-25.
Only merged code was run.
- Kueue's own `getAssignments` decides, compiled from its scheduler package with one test file laid over it.
There was no cluster, no GPU and no timing.

## Counts

Seeds 1, 2 and 3 with 10,000 clusters each.

| Class | v0.18.3 | v0.21.2 | main |
|---|---|---|---|
| A documented rule was broken | 33 | 19 | 19 |
| Nobody was ended although a legal set exists | 1,453 | 153 | 153 |
| A legal set was ended and a cheaper one exists | 2,200 | 2,237 | 2,237 |
| Quota was freed and no node, while another legal set frees both | 458 | 478 | 478 |
| Same answer, or no better one | 25,856 | 27,113 | 27,113 |
| The oracle was wrong | 0 | 0 | 0 |

- **Only the first row is a defect.**
The documentation calls the search greedy and does not promise to find a set, so the second row is a limit that the documents allow.
The third is the price of taking the newest job first, and the fourth is what quota without a Topology means.
- **1,247 of v0.18.3's 1,453 misses** are jobs that ask for more than their queue's nominal quota without `borrowWithinCohort`.
Its own page did not let such a job end anybody, and [kubernetes-sigs/kueue#16060](https://github.com/kubernetes-sigs/kueue/pull/16060) allowed it within the job's own queue from v0.21.0.
- **On main 116 of the 153 misses** disappear when Kueue is not told about the nodes, so they are missed for want of a node.
The other 37 stay and are missed on quota alone.
- **The shares describe the generator's mix and no fleet.**
Three quarters of the clusters are drawn to have a solution, a mix set after a first look at 300 clusters; the rules did not change after it.

## The defect, reduced

| Queue | GPU quota | CPU quota | Running |
|---|---|---|---|
| a, `reclaimWithinCohort: Any` | 1 | 1 | nothing; the waiting job asks for 1 GPU and 1 CPU |
| b | 1 | 0 | `b4` on its own GPU, and `b0` on a borrowed CPU |
| c | 0 | 0 | `c1` on a borrowed GPU |

Kueue ends `b0` and `b4`, and `c1` keeps the GPU it borrowed.
It should end `b0` and `c1`.
When `b4` was admitted before the other two, Kueue does end `b0` and `c1`, so the order of admission decides whether b keeps its quota.

The documentation allows a victim only if its ClusterQueue is above nominal quota "for at least one resource that the preemptee and preemptor require".
`b4` uses GPUs only, and b is not above its GPU quota.
Kueue checks the queue in every resource that is short and not in the ones the victim uses.

[kueue-test.patch](kueue-test.patch) is a table test for `pkg/scheduler/preemption/preemption_test.go`.
On `48134195f` its row with the newest `b-gpu` fails and the row with the oldest passes.

I found no report of this on 2026-12-26.
The nearest is [kubernetes-sigs/kueue#16665](https://github.com/kubernetes-sigs/kueue/issues/16665), the same complaint for fair sharing and a flavor that is not short, fixed by its pull request 16738.
With fair sharing v0.21.2 and main give the right answer to the case above, and v0.18.3 does not.

## The two misses that remain

- **A node is needed.**
Of the [study of 2026-12-24](../2026-12-24-scheduling-policies/README.md) all three versions still end nobody.
[kubernetes-sigs/kueue#17834](https://github.com/kubernetes-sigs/kueue/pull/17834) is open and was read, not run.
It retries only without fair sharing and only for flavors with a Topology, so by its code it can reach at most 99 of the 153 misses.
It does not change which jobs may be ended, so it does not touch the defect.
- **The order decides, on quota alone.**
b has two cards and uses three, with a two-card job and a newer one-card job.
A job of a needs two cards, one of them borrowed.
Kueue takes the one-card job first, b is then back at its quota, and the search ends; the two-card job alone would have been enough.
One cluster in the 30,000 shows it without borrowing, for a job inside its own quota under `reclaimWithinCohort: LowerPriority` (seed 1, cluster 2006).

## The rules

File and line are of Kueue at `48134195f`; `preemption` is `site/content/en/docs/concepts/preemption/_index.md`.

| # | Rule | Source |
|---|---|---|
| Q1 | A job fits if it is within the cohort's unused quota and its queue's nominal quota plus borrowing limit | `site/content/en/docs/concepts/cluster_queue.md` 233-239 |
| Q2 | Jobs of other queues are ended only for a job that then stays within nominal quota, unless V4 holds | preemption 57-60 |
| T1 | With a Topology the pods must find nodes, all on one if the job requires a hostname | `site/content/en/docs/concepts/topology_aware_scheduling.md` 119 and 169 |
| V1 | A job of the same queue has to satisfy `withinClusterQueue` | preemption 89, `apis/kueue/v1beta2/clusterqueue_types.go` 643-657 |
| V2 | A job of another queue has to satisfy `reclaimWithinCohort` | preemption 90, the same types file 615-634 |
| V3 | Its queue must be above nominal quota in a resource both jobs require, at the moment it is ended | preemption 21-22 and 62-63 |
| V4 | A job that borrows may end jobs of other queues only with `borrowWithinCohort`, of lower priority and not above the threshold | the same types file 671-690 |
| S1 | The waiting job fits once the victims have left | preemption 112-118 |
| S2 | No victim could have stayed | preemption 120-123 |
| F1 | With fair sharing, a job within its queue's quota is not compared by share value, so V1 to V3 apply unchanged | preemption 306-309 |

- The oracle reads V3 in the wide sense when it accuses Kueue: any resource both jobs require will do.
It reads V3 in the narrow sense when it claims a miss: the resource must also be short.
- It reads S2 with the order of the documented search (preemption 103-123).
Where that search may borrow, a smaller set that serves the job by borrowing breaks S2.
Where it starts without borrowing, such a set only makes the answer costlier.
The judge first counted every such set as costlier; the correction of 2026-12-27 left all nine runs as they were.
- After each miss Kueue is asked again without the jobs the oracle names, and has to find that the waiting job fits; it did every time.
The reducer asks the same about every smaller cluster on its way.
- A set is cheaper if it ends no more jobs, GPUs or CPUs and no higher priority, and less of one of them.
- With fair sharing a job above its queue's nominal quota is refused, in the generator, the reducer and the replay alike, because share values then decide and the oracle does not compute them.
- The page of v0.18.3 has V1 to V4 and S2 in the same words.
F1 is not on that page; there it is the comment on the `FairSharingPreemptWithinNominal` gate, which is on by default.

## What would make this wrong

- "At the moment it is ended" in V3 is my reading of a page that does not speak of order.
The defect does not depend on it, because b is never above its GPU quota.
- The maintainers may say that a queue counts as borrowing as a whole.
The page says otherwise, and so did the fix of 16665.
- A cluster has one flavor, one flat cohort, at most seven running jobs, and no lending limit, quota cut or job already being ended.
A defect that needs one of those is not looked for.
- A reduced cluster is smallest in the sense that no step of the reducer makes it smaller, and not that no smaller one exists.

## Reproduce

```sh
make reclaim-oracle   # the deployed release, 500 clusters and the saved cases; CI runs this
hack/reclaim-oracle/build.sh 48134195f871750f3274c47794605e682c3b5000 /tmp/kueue-main
go run ./cmd/reclaimoracle compare -kueue /tmp/kueue-main -seed 1 -clusters 10000 -out /tmp/main
go run ./cmd/reclaimoracle replay -kueue /tmp/kueue-main hack/reclaim-oracle/cases/own-gpu-lost.json
```

The summaries of all nine runs are beside this page, with every disagreement of seed 1.
