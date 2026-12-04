# A gateway admission rule cut the premium tenant's slowest responses to under a third, on EKS

![Premium TTFT p99, Off against HoldCap, three blocks](charts/premium-ttft-p99.svg)

## What was asked

On the real product path (EKS, Argo CD, the gateway and a vLLM engine on an A10G), does switching one deployment's admission from Off to HoldCap protect a premium tenant's latency tail, without starving the other tenant?

## Setup

- **Where:** EKS in ap-northeast-2, one g5.xlarge Spot A10G, deployed by Argo CD; run 3, 2026-10-21.
- **What was measured:** the premium tenant's client-observed TTFT p99 and the contender's median, HoldCap against an Off that binds priority by tier.
- **Limits, registered before the run:** premium p99 ratio at most 0.85; contender median at most 1.5x Off's.
- **n:** one run, three fixed traces (blocks 851, 852, 853), six cells on one card.

## Result

| Block | Premium TTFT p99, HoldCap / Off | Contender median, HoldCap against Off | Refusals |
|---|---|---|---:|
| 851 | 410.8 / 1,468.8 ms = **0.280** | 4,006 against 3,127 ms (1.28x) | 0 |
| 852 | 429.3 / 1,515.3 ms = **0.283** | 7,025 against 5,107 ms (1.38x) | 0 |
| 853 | 456.8 / 1,497.9 ms = **0.305** | 3,944 against 3,142 ms (1.26x) | 0 |

Registered verdict: **observed on these traces**. Every cell was valid and every contender completed.

![The three ratios, 0.280 to 0.305, against the registered limit of 0.85](charts/premium-ratio.svg)

## What this does not show

- A rate: one run of one card on three traces is one observation.
- Runs 1 and 2, against an Off that bound no priority, **missed** their registered verdict ("not met"); they are reported beside run 3, not pooled.
- Several gateway replicas: HoldCap is supported only in the one-replica profile.

## Raw record

[Run 3 record](../../hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md), with per-cell raw rows in its `holdcap-study/cells/`; [run 1](../../hack/eks-serve/holdcap-study/runs/20261015T050622Z/README.md), [run 2](../../hack/eks-serve/holdcap-study/runs/20261015T225425Z/README.md).
