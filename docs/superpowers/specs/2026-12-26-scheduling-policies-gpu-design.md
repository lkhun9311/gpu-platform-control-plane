# What it costs to take a lent GPU back: registration of the GPU study

Issue #1011.
Status: **registered, not run.** No cell has run on a real GPU, and the kind rehearsal has not run either.
Any change to a prediction, a bound or the order after the first paid cell is an amendment and is written as one.

## Question

One tenant borrows idle GPUs and their owner asks for them back.

1. How long does the owner wait until a job of theirs makes real progress?
2. How much training do the reclaimed jobs lose, with and without checkpoints?
3. How much of the allocated GPU time did useful work under each policy?

The [kind study](2026-12-24-scheduling-policies-design.md) used simulated cards and jobs that slept.
Its [results](../../../results/2026-12-24-scheduling-policies/README.md) say which jobs Kueue ends, and nothing about what a real job loses or when a real device is free.

## Three quantities that stay apart

| Quantity | What it is | Who says it |
|---|---|---|
| Allocated | the time a Pod held a GPU, from its placement to the end of its container | the API server |
| Used | the share of that time in which a kernel ran on the device | `DCGM_FI_DEV_GPU_UTIL`, read each second |
| Useful | the seconds of the training steps that survived to the end of the job | the job's own step reports |

A step that was done again counts as useful once, by its last execution.
Used time that no reading covers is a gap: it is reported, it is never a zero, and above 10% of the allocated time the use is "not measured".

## Which nodes answer which claim

The G family sells one GPU or four GPUs on a node (`g4dn.metal` has eight), so two nodes of two GPUs cannot be bought.
Leaving two of four GPUs unused would cost as much as using them.

| Claim | 2 x 1 GPU (`g4dn.xlarge`) | 2 x 4 GPUs (`g4dn.12xlarge`) |
|---|---|---|
| The owner's admission wait and execution wait | yes | yes |
| Reclaim latency until a device is really free | yes | yes |
| Steps lost with and without checkpoints, and what saving costs | yes, one reclaimed job a cell | yes, four a cell |
| Allocated, used and useful time with and without reclaim | yes | yes |
| Reclaimed GPUs that lie on two nodes and serve nobody | **no** | yes |
| Rack placement (`topology`, `both`) | **no**, a node is one GPU | only on a Kueue build without the defect below |
| How a share is divided among many jobs (`fair`) | **no**, one job borrows | not asked here |

**The registered shape is 2 x 1.**
It answers the three questions, and the GPUs cost less than a tenth as much an hour.
It gives up the claim that reclaimed GPUs can lie on the wrong nodes, which stays a claim about simulated cards.
2 x 4 is registered as a second shape of the same apparatus with one arm more, and running it is a separate decision.

`fair` is left out of both.
In the kind study's give-back segments it did what `quota` did, because the owner asks inside its own quota.
`topology` is left out because Kueue v0.18.3 meets a known defect there, which has its own comparison below.

## Setting

- Two nodes of one shape in one EKS cluster, Kueue v0.18.3 as the repository deploys it, the real NVIDIA device plugin.
- Tenants x and y, each with a quota of one node's GPUs, in one cohort. Queues are `BestEffortFIFO`.
- Each job is a small language model on one GPU: 4 layers of width 256, a context of 256, batches of 32, AdamW, made-up text from a seeded generator (`hack/sched-policy/gpu/train.py`).
- Checkpoints go to a store in the cluster over HTTP, so a job can carry on on another node.
- The step time is measured once on both nodes before the first cell. All step counts of the session follow from it.

| Length | In steps of that time |
|---|---|
| A borrower's work | 240 s |
| Checkpoint interval | 30 s |
| The owner asks when every borrower has done | 97.5 s, which is 3.25 intervals |
| The owner's work | 60 s |

The borrowers start together, so their progress is comparable when the owner asks.

## Arms

| Arm | Reclaim within the cohort | Checkpoint |
|---|---|---|
| `never-off` | no: the baseline | none |
| `never-interval` | no | every interval |
| `any-off` | yes | none |
| `any-interval` | yes | every interval, and nothing more when told to stop |
| `any-term` | yes | every interval, and once more when told to stop |
| `any-interval-whole`, 2 x 4 only | yes | every interval; the owner's job needs all four GPUs of one node |

Each arm runs three times, 15 cells for 2 x 1 and 18 for 2 x 4.
The policies alternate, and the second repetition runs the first one backwards.
`hack/sched-policy/gpu/cells.py list 2x1` prints the order.

## Measures

- **Admission wait**: from the owner's request to `Admitted=True` of its Workload.
- **Execution wait**: from the request to the end of the owner's first step. It includes the container, the import of torch and the start of CUDA, and each part is printed.
- **Reclaim latency**: from the request to the first reading in which the device no longer belongs to the reclaimed Pod and holds under 64 MiB, or already belongs to the next Pod. It is given with the reading before it, so its resolution is about a second.
- **Lost work**: steps that had to be done again.
- **Checkpoint overhead**: the seconds of each save and restore, and the borrowers' steps a second with checkpoints against without, both in the baseline.
- **Useful share**: useful seconds over allocated seconds. The rest is steps done again, saving, restoring, starting and stopping.

The request is the moment before the create call, so each wait includes that call.
Every time is on one clock, that of the store.
The other clocks' distances from it are measured with their uncertainty.

## Predictions for 2 x 1

| # | Prediction | Where it comes from |
|---|---|---|
| 1 | With reclaim every owner is admitted within 5 s. Without it every owner waits 100 to 200 s | kind: 0.1 s; without reclaim, the 142.5 s of work a borrower has left |
| 2 | With reclaim the first step ends within 60 s of the request, and the median is at least 60 s earlier than without | kind: a Pod ran after 2.8 to 3.6 s; starting torch on a T4 is a guess |
| 3 | The device is free within 15 s, and within 30 s when the job saves once more | the job stops after its current step |
| 4 | One job is reclaimed in each cell. It repeats at least the 3.25 intervals it had done without checkpoints, at most one interval with them, and no step with a last save | arithmetic, if the trainer and Kueue do what they should |
| 5 | Checkpoints cost at most 10% of the borrowers' throughput | a guess |
| 6 | `any-off` has the lowest useful share of the five arms, at least 0.04 below `any-interval` | arithmetic gives about 0.09 |
| 7 | The used share of `any-off` and of `any-interval` differ by at most 0.05 | repeated steps keep a GPU as busy as new ones |

Predictions 6 and 7 together are the point: device use would not show the work that was lost.

For 2 x 4 the same seven hold with four reclaimed jobs a cell, and:

| # | Prediction | Where it comes from |
|---|---|---|
| 8 | In `any-interval-whole` four jobs are reclaimed and repeat steps, and the owner's first step still comes more than 60 s after the request | kind: 62.8 to 63.2 s, because the GPUs given back lay on both nodes |

## Decision

- A prediction holds only when it holds with the numbers above, in all three repetitions where it says "every", and by the median of three where it says so. `hack/sched-policy/gpu/score_gpu.py` is the rule.
- A refuted prediction is published as refuted.
- A missing repetition, a gap that leaves the use of any cell unmeasured, or a job that ran twice for a cause other than reclaim is no result, and it is not a smaller study.
- A cell is **disturbed** when a clock is known to worse than 0.5 s, the owner's create took over 5 s, a container's end was heard more than 3 s late, or a borrower was outside 3.25 to 3.75 intervals at the request. It is kept, named and repeated, at most twice in a session.
- The session stops at the first cell that is no result for another cause.
- It also stops at the first cell whose GPU use is "not measured", because the scorer refuses a study with one.

## The Kueue defect has its own comparison

With rack placement, v0.18.3 did not give back a loan of single-card jobs although ending four of them would have served its owner.
A policy that meets a defect did not lose a comparison, so none of this enters the arms above.

`hack/sched-policy/defect.sh` replays the same segment under the same policy on the release and on a patched build of that release, three times each in alternating order.
It holds when every release run shows the defect (nobody ended, and the owner waits over 30 s) and every patched run ends jobs and serves the owner within 8 s.
It needs no GPU: which jobs to end is decided from quotas and node labels.

## What may be claimed, and what may not

May be claimed, if the cells say so:

- how long this owner waited and how much these jobs lost, on these nodes, with this trainer and this Kueue release;
- that device use did or did not show the lost work here.

May not be claimed:

- anything about 2 x 4 from cells of 2 x 1, or about rack placement and fair sharing from either;
- a rate or a percentile: three repetitions show that something happens and roughly how large it is;
- a cost of checkpoints for large models: this one's checkpoint is tens of megabytes, sent to a store in the same cluster;
- that a GPU was idle where its readings are missing;
- that lost work was "saved" by a policy: `any-interval` still loses the steps since its last save.

## Limits

- One GPU type, one model, one priority and two tenants.
- The 3.25 intervals are chosen. A stop just before a save would lose almost a whole interval, and one just after it almost nothing.
- Images are on the nodes before the first cell, so an owner's wait has no image pull in it.
- `DCGM_FI_DEV_GPU_UTIL` says that some kernel ran, not how much of the GPU it used.

## Bounds and cost

The numbers come from `hack/sched-policy/gpu/cells.py plan` and `hack/lib/sched-session.sh`, with the prices of 2026-12-26 for the expected case and the registered ceilings for the worst one.

| | 2 x 1, Spot | 2 x 4, On-Demand |
|---|---|---|
| Price of a node's hour now | $0.33 to $0.35 | $4.812 |
| Ceiling, above which nothing is bought | $0.45 | $4.82 |
| GPU minutes expected | 121 | 144 |
| GPU minutes at every bound | 371 | 422 |
| Smallest `TTL_MINUTES` | 441 | 492 |
| Cost expected | $3.00 | $24.83 |
| Cost with every bound reached at the ceiling | $9.08 | $71.63 |
| Cap | $10 | $75 |

The expected minutes assume 20 s from a Pod's start to its first step and 20 minutes around the cells, which nothing has measured yet.
The bounds let each cell take 900 s and its clearing 120 s, with two repeats.

## How to run it

The rehearsal, on a machine with the CPU training image (`experiments/distributed-restart/Dockerfile` makes one):

```sh
OUT=ex/sched-gpu-rehearsal TRAIN_CPU_IMAGE=<image> hack/sched-policy/gpu/rehearse-kind.sh
```

It has to show, before a GPU is bought:

- 15 cells, none of them "no result", and the scorer's last line `REHEARSAL: none of this is a result`;
- under `any`, one reclaimed job a cell that Kueue started again and that ended well, and under `never` none;
- no repeated step in `any-term`, and fewer in `any-interval` than in `any-off`;
- a first step of the owner, a time at which the made-up device was free, and a used share, in each `any` cell;
- the owner admitted within 5 s under `any`, since Kueue is the real one.

Times, predictions 2, 5, 6 and 7 and the exit status say nothing there, because the jobs are shorter and the workers share one machine.

The paid run, after the owner's approval of that run:

```sh
AWS_PROFILE=<the lab profile> SESSION_CONFIRM=yes STUDY=sched SCHED_CONFIRM=2x1 TTL_MINUTES=441 hack/eks-gitops-session.sh
```

It checks price and quota before the cluster is built and again before the nodes are bought.
It buys nothing until the store, the exporter and the cells' objects were accepted, and it releases the nodes at once when they do not report their GPUs.
