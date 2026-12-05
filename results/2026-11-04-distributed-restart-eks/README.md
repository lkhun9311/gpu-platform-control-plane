# A two-GPU training job resumed from its checkpoint after every one of 8 injected faults

![Median recovery time per fault kind, with range](charts/recovery-seconds.svg)

## What was asked

When one part of a distributed training job fails (a rank process, a GPU, or a whole machine), does the platform stop the job, wait until it is safe, and restart it from its last checkpoint so it ends exactly where an unfailed run would?

## Setup

- **Where:** EKS in ap-northeast-2a, three g5.xlarge (one A10G each), an EFS volume for checkpoints; 2026-11-04.
- **What was measured:** for each fault, whether the job resumed from a checkpoint and finished with the reference run's final parameters, and the time to recover.
- **Workload:** a 2-rank NCCL test trainer of 30 steps, revision `f8ae0f94`.
- **n:** four fault kinds, two cases each, eight in all.

## Result

| Fault injected | Recovered on | Recovery, median (range) | Final parameters vs reference |
|---|---|---|---|
| Rank process killed | same nodes | 47.2 s (46.9-47.5) | equal, 2 of 2 |
| DCGM GPU fault | spare node | 37.7 s (37.4-37.9) | equal, 2 of 2 |
| Instance terminated, spare ready | spare node | 346.3 s (341.5-351.1) | equal, 2 of 2 |
| Instance terminated, wait for replacement | replacement node | 411.2 s (410.6-411.7) | equal, 2 of 2 |

All eight cases were ACCEPTED. Each checkpoint save took a median 0.255 s. The session cost about $5.5 (an estimate, not a bill).

Most of an instance-termination recovery is waiting for EC2 to report the instance terminated: 335.7 to 345.4 s in these cases.
A follow-up run found why a rank kill took about 47 s: with core dumps off it took a median 8.7 s ([index](../INDEX.md)).

## What this does not show

- A reliability estimate: two cases per fault kind.
- Other failure modes, later revisions, or a real training workload.
- How a replacement node's 75 s after the fence divides among node, image, mount and start-up work.

## Raw record

[Session record](../../hack/distributed-restart-eks/2026-11-04-full/README.md).
