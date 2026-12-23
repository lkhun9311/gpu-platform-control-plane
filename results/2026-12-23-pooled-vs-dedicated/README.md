# Two tenants pooled over two A10Gs broke the premium SLO that one card per tenant met, and the long-prompt tenant finished sooner: one run per cell in one session

## What was asked

An operator has two tenants and two cards.
Should each tenant get its own card, or should both tenants use both cards behind the gateway?
The question, the arms, the endpoints and two expectations were fixed in the [registration](../../docs/superpowers/specs/2026-12-12-pooled-vs-dedicated-registration.md) before any card for it was bought.

## Setup

- **Where:** EKS in ap-northeast-2, two g5.xlarge Spot instances (one A10G each), 2026-12-23.
  The session built and destroyed its own cluster, and Argo CD deployed the gateway and the operator from images built from `main` at `7454c0be2`.
- **Engine:** vLLM 0.27.1 serving `Qwen/Qwen2.5-3B-Instruct`, one replica per card, prefix caching off, admission `Off`, fresh engines and a fresh gateway for every cell.
- **Arms, both with two cards:**
  - **`Dedicated2`:** the premium tenant reaches one engine and the contender the other.
  - **`Pooled2`:** both tenants reach both engines, and the gateway's `LeastQueue` policy picks one per request.
  The only thing that differs is the namespace each tenant's `GPUQuotaPolicy` names.
- **Load:** three frozen two-tenant traces (blocks 851, 852 and 853) of about 420s, each replayed once per arm.
  Per block, 3,833 to 3,917 premium requests (200-character prompt, 64 output tokens) and 185 to 232 contender requests (40,000-character prompt, 16 output tokens).
- **Order, fixed before the run and not random:** 851 `Dedicated2` then `Pooled2`, 852 `Pooled2` then `Dedicated2`, 853 `Dedicated2` then `Pooled2`.
- **SLO, taken from the [GPU-hours-saved study](../2026-12-12-gpu-hours-saved/README.md):** premium time to first token p99 at most 600 ms with at least 99.5% served; at least 99% of contender requests complete within 25s.
- **Scorer:** [`score_pool.py`](../../hack/eks-serve/pool-study/score_pool.py), whose output is [`verdict.txt`](../../hack/eks-serve/pool-study/runs/eks-session-20261223T1327Z/pool-study/verdict.txt).
  Latencies count from the scheduled send time, and quantiles are nearest rank.

## Result

![Premium TTFT p99 per block](charts/premium-ttft-p99.svg)

![Contender p95 to the last token per block](charts/contender-p95.svg)

| Block | Arm | Premium TTFT p99 ms | Premium SLO | Contender p50 ms | Contender p95 ms | Contender SLO |
|---|---|---:|---|---:|---:|---|
| 851 | `Dedicated2` | 59.2 | met | 2,308.6 | 6,332.9 | met |
| 851 | `Pooled2` | 1,149.3 | **missed** | 1,536.2 | 3,286.5 | met |
| 852 | `Dedicated2` | 58.5 | met | 2,424.0 | 4,689.6 | met |
| 852 | `Pooled2` | 1,143.0 | **missed** | 1,533.5 | 2,784.7 | met |
| 853 | `Dedicated2` | 60.0 | met | 2,341.7 | 5,104.1 | met |
| 853 | `Pooled2` | 1,125.5 | **missed** | 1,532.3 | 2,999.6 | met |

| Registered expectation | Outcome |
|---|---|
| E1, primary: premium TTFT p99 is higher under `Pooled2` in 3 of 3 blocks | **held**, by 1,065.5 to 1,090.1 ms |
| E2: contender p95 to the last token is lower under `Pooled2` in 3 of 3 blocks | **held**, by 1,904.8 to 3,046.4 ms |
| E3, reported: whether each arm meets the SLO | `Dedicated2` met both tenants' SLO in every block; `Pooled2` missed the premium one in every block |

Every one of the 24,528 requests was served.

## What this shows

- **Pooling moved the cost to the premium tenant's tail.**
  The premium median stayed between 41.0 and 42.4 ms in all six cells, so a dashboard of medians would show no difference.
  Under `Pooled2`, 421 of 3,833, 498 of 3,911 and 417 of 3,917 premium requests (11.0%, 12.7% and 10.6%) waited longer than 600 ms for their first token; under `Dedicated2` none did.
- **The contender gained.**
  Its p95 to the last token was 48%, 41% and 41% lower in the three blocks, and it met its SLO in both arms, so the time it saved was not time its SLO needed.
- **`LeastQueue` spread both tenants evenly and that did not protect either card.**
  In every `Pooled2` cell each engine answered about half of each tenant's requests (for example 1,914 and 1,919 premium, 95 and 91 contender, in block 851), so both cards had contender prefills on them.
  The registration predicted the premium delay from that; the run shows the delay and the spread, and did not measure the engines' step times.

The premium share over 600 ms and the medians are computed from the committed rows with the scorer's definition of the latency; they were not registered endpoints.

## What this does not show

- **No interval.** Three traces, one run per cell in a fixed order; the comparison counts blocks and claims no significance.
- **One session.** The spread between sessions was not measured, and `Dedicated2` ran first in two of the three blocks.
- **Only admission `Off`.** A pool with `HoldCap` was not an arm.
  In another session one card shared under `HoldCap` [met the same 600 ms](../2026-12-12-gpu-hours-saved/README.md) on these traces, which makes a pool with admission control the next question and not an answer.
- **Two cards, one model, one load, `LeastQueue` only.** Nothing here covers saturation throughput, larger pools, MIG, MPS or time-slicing.
- **Routing, not security.** The arms separate tenants by the gateway's namespace scoping; this measures where requests go, not whether a hostile client is contained.

## Cost and teardown

The cards ran from 13:43:31 to 15:05:30 UTC and the cluster from 13:28:27 to 15:22:38 UTC, when every residue query was answered with none of the session's resources.
These are estimates, not a bill:

| Item | Estimate | Basis |
|---|---:|---|
| Two g5.xlarge Spot | at most $1.71 | 1.37 h each at the session's highest quote, $0.6246 an hour |
| Cluster | $0.59 | 1.90 h at the registration's $0.31 an hour |
| NAT data | $5.85 | 99.2 GB read from CloudWatch at the registration's $0.059 a GB |
| **Total** | **about $8.2** | registered: about $9.2 expected, about $14.3 at most |

NAT is most of it: every cell starts fresh engines, and each one downloads the model again.

## Raw record

[Session evidence](../../hack/eks-serve/pool-study/runs/eks-session-20261223T1327Z/README.md), with each cell's rows under `pool-study/cells/`.
To score it again from the repository root:

```
python3 -I hack/eks-serve/pool-study/score_pool.py hack/eks-serve/pool-study/runs/eks-session-20261223T1327Z/pool-study
```
