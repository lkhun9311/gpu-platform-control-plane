# What quota, weighted sharing and rack placement each give up: registration

Issue #1011.
Status: **run twice on 2026-12-24**; predictions 3, 4 and 8 were refuted, see [the results](../../../results/2026-12-24-scheduling-policies/README.md).
Two pilots ran before this text was frozen, and what they showed is listed under "What the pilots showed", so no prediction below may be read as blind to them.

## Question

Entitlement, use of the cards and undisturbed work can ask for different decisions at the same moment.
Which of them does each policy give up, and what does it cost in waiting, idle cards and lost work?

That an impossible placement is refused is known and is not a result here.

## Setting

- One throwaway kind cluster, the real kube-scheduler, Kueue v0.18.3 and a device plugin that advertises four simulated cards per worker.
- Four workers: card type `a` in two racks and card type `b` in two racks, so a rack of one type is one node of four cards.
- Plain batch Jobs that sleep. Nothing about interconnects, real cards or training speed can come out of it.

| Quota (cards) | Type a | Type b | Weight |
|---|---|---|---|
| Tenant x | 4 | 2 | 1 |
| Tenant y | 4 | 2 | 3 |
| Shared pool of the cohort | 0 | 4 | |

The shared pool is there on purpose.
In Kueue v0.18.3 a queue's share counts only what it borrows beyond its own quota, so with every card owned by a tenant the weights would seldom decide anything.

## Policies

| Policy | Fair sharing | Rack topology on the flavors |
|---|---|---|
| `quota` | off | off |
| `fair` | on, default strategies | off |
| `topology` | off | on |
| `both` | on | on |

All four borrow, reclaim within the cohort with `Any` and preempt lower priority in their own queue, as the operator writes today, and queue with `BestEffortFIFO`, Kueue's default.
`quota-strict` and `topology-strict` change only the order to `StrictFIFO` and replay only the two overtaking segments.

## Segments

Each is replayed on an idle cluster (`hack/sched-policy/arrivals.py` is the exact list).

| Segment | Arrivals |
|---|---|
| `fragmented` | x: 2 pods of 3 cards for 60 s; at 10 s 2 pods of 1 card that ask for one rack; at 20 s 1 card for 20 s |
| `share` | both tenants bring 36 one-card jobs of 20 s on type b at once |
| `share-with-idle-loan` | the same 10 s after x started 8 cards of type a, four of them y's and unused |
| `overtake-four` | x: one card for 24 s every 6 s, 20 times; at 30 s one pod of 4 cards |
| `overtake-five` | x: one card for 26 s every 5 s, 24 times; at 30 s one pod of 4 cards |
| `give-back` | x runs one job of 2 pods of 4 cards of type a for 90 s; at 30 s y asks for 4 cards on one node |
| `give-back-singles` | the same loan in eight jobs of one card |

## Measures

Times are when this host heard an event on a watch; the objects keep whole seconds, which check them to within 3 s.

- **Wait** of a job: from its Workload's creation to its last `Admitted=True` before it finished, and to its first pod running.
- **Card time** of a tenant in a window: cards times seconds of its running containers inside the window.
- **Charged without a place**: seconds from the job's admission until its pod had a node, and whether the scheduler said that no node had the cards.
- **Could have run after**: seconds until one node would have been empty, had nothing been admitted once the job was there. It is read from the pods that ran, and it is what "could have been served" means below.
- **Weighted share**: the time average of the share Kueue itself reports for each queue, printed beside the card time.
- **Lost work**: cards times seconds of containers that ended without success.
- **Reason shown**: the Workload's `QuotaReserved` message, by how long each one stood while the job waited.

Windows of the two `share` segments are fixed in `arrivals.py`, inside the time both tenants have work waiting; the scorer refuses the segment when one did not.

## Predictions

| # | Prediction | Refuted when |
|---|---|---|
| 1 | `fragmented`: under `topology` and `both` the pair waits 50 to 60 s for one rack while the one-card job starts at once; under `quota` and `fair` the pair starts at once on two racks and the one-card job waits 20 to 30 s | any of the four times lies outside, or the racks did not have one free card each when the pair came |
| 2 | `fragmented`: under `topology` and `both` the first message that names the racks is replaced within 1 s by one about the other card type, which the job cannot use, and that one then stands for more than 10 s | the first rack message stands for 1 s or more, or the other for 10 s or less |
| 3 | `share`: x gets 0.50 of the card time under `quota` and `topology`, and 0.375 under `fair` and `both`, each within 0.05 | any value outside |
| 4 | `share-with-idle-loan`: x still gets 0.50 without fair sharing, and 0.25 with it, within 0.05, although the borrowed type a cards are wanted by nobody | any value outside |
| 5 | `overtake-five`: under all four policies the four-card job, which is inside x's own quota, waits more than 80 s behind jobs that came later, although one node would have been empty within 40 s had they been held back; under both strict policies nothing overtakes it and it waits less than 40 s | any policy outside |
| 6 | `overtake-four`: under `quota` the job is charged for its four cards while no node can hold it, for more than 10 s in at least one of the two runs; under `topology` it is never charged without a place for more than 3 s | either half fails |
| 7 | `give-back`: under all four policies y runs within 5 s, and x loses both pods, about 230 card-seconds, although only four cards were borrowed, because the loan was one job | y takes longer, or a pod of x survives |
| 8 | `give-back-singles`: without topology y is admitted within 5 s and its pod still waits more than 30 s, because the four cards given back lie on both nodes; with topology it runs within 8 s | either half fails |

## Decision

Two runs of everything.
A prediction holds only when it holds in both.
For the fifth question of the issue, the order of admissions of each segment is compared between the runs, and every difference is listed whether or not it changes a result.
The order is the one the watch delivered. Jobs of one moment are separate creates and Kueue breaks their ties by a random identifier, so a difference among them is expected and says nothing about the policy.

A segment is no result when a watch broke or heard nothing, or when a job did not end within 420 s.
The runner stops there; the run is started again whole in a new directory, and the broken one is kept and named.

A segment is disturbed when the host was late: an arrival was begun more than 1 s after its time, its create took more than 5 s, or a container's time was heard outside the 3 s above.
It is replayed at once, at most three times, and each disturbed recording is kept beside the good one.

### Amendment after the first start

The first start, on 2026-12-24 at 13:59 KST, stopped in `quota` after two segments, and its recordings are named `sp-run1-disturbed`.
As first registered, an arrival was late when its create had not ended after 1 s.
`share` creates 72 jobs in one list, which took 2.0 s, and no pilot had replayed it, so that rule could never have been met.
In `fragmented`, both nodes reported the end of a container 4.8 s late at the same moment, on a host that also ran builds.
The two rules above replace it, and no prediction or bound was changed.
Neither segment had been scored: only the times of arrivals and containers were read.

The first run then completed, and the second stopped before its first segment, because a webhook of the controller that had just started did not answer when the queues were created.
The replay now makes the queues again in that case, and the second run was started again whole; the broken one is named `sp-run2-broken`.

## Controls

- The weights are written under every policy, so `quota` against `fair` differs in the controller's configuration alone.
- The strict policies serve the job that is overtaken, so its wait is the order's doing and not a job that can never run.
- The one-card job in `fragmented` must start under `topology`, or the racks were not free as the text says.

## What the pilots showed

On 2026-12-24, on this setting, `topology` only, with an earlier recorder that heard nothing in the first of them.

- `fragmented`: the pair waited 55 s, and the first message that named the racks was replaced after 9 ms by "flavor b doesn't match node affinity", which stood for 35 s; the rack message then came back for the last 20 s.
- `overtake-four`: the job waited 23 s. `overtake-five`: 111 s.
- `give-back`: y ran 3 s after it asked, and both pods of x were ended.

Predictions 1, 2, 5, 6 and 7 under `topology` are therefore not blind.
Those for the other policies, 3, 4 and 8 come from reading Kueue's source at the tag v0.18.3 and from arithmetic.

## What it cannot say

- Nothing about real cards, bandwidth between racks, or how much a job gains from one rack.
- That fair sharing promises a share over time: Kueue compares what each queue would hold after the next admission.
- Nothing about a fleet: two tenants, sixteen cards, one priority and jobs of seconds.
- A share over a window is what these arrivals gave, not a guarantee of Kueue's; it decides on the usage of the moment.

## Cost

Free, on this machine.
