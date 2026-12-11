# Inference lab roadmap, 2027 H1

Decided on 2026-12-11 after three independent reviews of a proposed 2027 H1 plan.
This repository becomes the lab where upstream inference defects are reproduced and measured before and after a fix.
It does not grow new platform features in H1.
It supersedes the ordering in `2026-10-31-inference-portfolio-roadmap.md`; the items that roadmap measured stay valid.

## What changes

The proposal listed eight platform themes.
Four are kept, in this order, because each turns an upstream finding into a measured, reproducible record.
The rest are deferred: SLO autoscaling, cost optimisation, engine-level admission control, new tenant-isolation features, billing expansion and GPU fragmentation reruns.
Existing tenant admission, boundary tests and metering are maintained, not extended.

## The four items

| # | Item | What it proves | Starts from |
|---|---|---|---|
| 1 | llm-d gateway failure harness | How ext_proc and backend failures treat request bodies and streams, against a written retry contract | The body-loss reproduction of the 2026-10-31 roadmap (B0), measured on kind |
| 2 | KV-aware against load-only routing, with worker restarts | Prefix hit rate and TTFT for each policy, and whether a restarted worker's cache identity goes stale in the router | `14_LLMD_KV_ROUTING_LAB.md` (decisions on the simulator); restart cases follow dynamo issue 20589 |
| 3 | P/D failure recovery harness | What a request loses and what recovers when prefill or decode dies mid-transfer | New; CPU and simulator first, then one two-node A10G confirmation |
| 4 | KV-pressure regression gate on one A10G | That the defect class of vllm #69271 and #72220 stays fixed across engine versions | The existing GPU kits under `docs/oss/` and `experiments/` |

## Evidence rules

- Correctness is shown on CPU first (llm-d-inference-sim, kind, envtest); a paid run only confirms it.
- A simulator result says nothing about latency or throughput, and the records say so.
- Distributed evidence is named by its topology: two single-A10G nodes over TCP, or one g5.12xlarge (four A10Gs over PCIe).
  Neither is evidence about RDMA, NVLink or large-scale serving, and no record claims it.
- Every paid run is registered, rehearsed on kind, Spot first, and needs the owner's approval; On-Demand only after a decision with the owner.

## GPU budget per month

| Line | Use |
|---|---|
| Single-GPU validation | Item 4 and engine-PR confirmation on g5.2xlarge |
| Distributed fund, accrued | One two-node P/D run in Q1 (item 3), one g5.12xlarge run in Q2 |
| Lab sessions | EKS sessions and their non-GPU overhead |
| Reserve | On-Demand when Spot has no capacity, decided with the owner |

## Order and exit for each item

1. Item 1 rerun on a clean kind cluster, then written up with its raw rows; exit when the record reproduces from a clean checkout.
2. Item 2 on the simulator, with a restart scenario per policy; exit when both policies have hit-rate rows under the same trace.
3. Item 3 on the simulator, then one two-node GPU run; exit when every failure point has a request outcome and a recovery time.
4. Item 4 as a pinned before/after gate; exit when reverting the upstream fix turns the gate red.
