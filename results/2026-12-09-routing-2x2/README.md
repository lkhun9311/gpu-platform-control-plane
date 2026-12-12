# Routing 2×2 on two A10Gs, one run per cell: PendingPrefill moved the full TTFT p99 by less than the registered spread at either step budget; the full p99 was lower with a 2048-token step under both policies, a configuration that also left 4.38% less KV cache, with no estimate of run-to-run variation

## What was asked

`PendingPrefill` sends each request to the replica where the uncached input tokens already waiting, plus its own, are least.
Does it lower the full TTFT p99 against `PrefixAffinity` in the block whose tail it was built for, and does the answer survive an engine step budget (`max_num_batched_tokens`) of 2048 instead of 512?
Five hypotheses, H1 to H5, with their directions and refutations, were [registered](../../hack/prefix-route/2026-12-09-routing-2x2/README.md) before any GPU was bought.

## Setup

- **Where:** EKS in ap-northeast-2, deployed by Argo CD from `main` at `6166607a`, on two g5.xlarge Spot instances (one A10G each); 2026-12-09.
- **Engines:** vLLM 0.27.1 serving `Qwen/Qwen2.5-3B-Instruct`, prefix caching on, one replica per card, behind the Go gateway.
  The 2048 cells used the engine profile `v0.27.1-a10g-prefix-cache-mbt2048`, which differs from the 512 profile in the budget alone.
- **Load:** two frozen traces, `shared-942` (482 requests, the block of the 2026-12-08 tail) and `shared-945` (483 requests, new), each replayed once under each of the four policy and budget cells: eight cells, in a counterbalanced order.
  A request carries a 41,000-character prompt that shares its prefix with the other requests of its group, and asks for 64 output tokens.
- **Scoring:** [`score_routing.py`](../../hack/eks-serve/gpu-case/score_routing.py), whose output is [`verdict.txt`](../../hack/prefix-route/2026-12-09-routing-2x2/eks-session-20261209T165534Z/prefix-route-study/verdict.txt).
  TTFT is first content less the scheduled send time, and quantiles are nearest rank.
  A difference in full p99 of at most 240.1 ms, the widest range one cell showed over three earlier runs, is reported as within the spread of repeated runs and given no direction.
  A compulsory miss is the first request of a prefix group, which no routing policy can serve from cache.

## Result

![Full TTFT p99 per block and step budget](charts/ttft-p99.svg)

![Engine prefix-cache hit ratio per block and step budget](charts/hit-ratio.svg)

| Hypothesis | Outcome | Figures |
|---|---|---|
| H1 different requests set the two policies' full p99, `shared-942` at 512 | **as predicted** | |
| H2 `PendingPrefill`'s full p99 is lower, primary: `shared-942` at 512 | **NOT SUPPORTED**, within the 240.1 ms spread | 2,470.3 against 2,610.1 ms |
| H2, the other three pairs, reported without a verdict | within the spread in all three | 1,865.7 against 1,972.2; 2,368.1 against 2,349.2; 1,855.4 against 1,995.2 ms |
| H3 `PendingPrefill`'s hit ratio is at most 0.05 lower | **HELD** in 4 of 4 pairs | 0.0265 to 0.0369 lower |
| H4 the full p99 is lower at 2048 than at 512 | **not refuted**; lower by more than the registered 240.1 ms in all four cases, one run per cell with no estimate of its uncertainty | 2,610.1 to 1,972.2 and 2,470.3 to 1,865.7 ms in `shared-942`; 2,349.2 to 1,995.2 and 2,368.1 to 1,855.4 ms in `shared-945` |
| H5 interaction, reported and not judged | `PrefixAffinity` less `PendingPrefill`: `shared-942` +139.9 ms at 512 and +106.6 at 2048; `shared-945` −18.8 at 512 and +139.8 at 2048 | |

| Policy | Block | Budget | n | Hit ratio | TTFT p50 ms | TTFT p99 ms | p99 without compulsory misses ms | Goodput req/s |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| PrefixAffinity | `shared-942` | 512 | 482 | 0.8191 | 82.3 | 2,610.1 | 914.4 | 0.793 |
| PendingPrefill | `shared-942` | 512 | 482 | 0.7926 | 80.8 | 2,470.3 | 1,280.2 | 0.793 |
| PrefixAffinity | `shared-942` | 2048 | 482 | 0.8191 | 81.1 | 1,972.2 | 977.0 | 0.801 |
| PendingPrefill | `shared-942` | 2048 | 482 | 0.7822 | 79.9 | 1,865.7 | 1,059.1 | 0.804 |
| PrefixAffinity | `shared-945` | 512 | 483 | 0.8215 | 82.1 | 2,349.2 | 1,103.8 | 0.795 |
| PendingPrefill | `shared-945` | 512 | 483 | 0.7872 | 81.6 | 2,368.1 | 1,313.6 | 0.795 |
| PrefixAffinity | `shared-945` | 2048 | 483 | 0.8215 | 81.1 | 1,995.2 | 980.1 | 0.800 |
| PendingPrefill | `shared-945` | 2048 | 483 | 0.7924 | 80.7 | 1,855.4 | 1,063.0 | 0.802 |

All eight cells passed every registered validity check, including the KV capacity line at 2048, which no A10G had run before.
The engines logged 393,232 tokens of KV cache at 512 and 376,000 at 2048, 4.38% less, inside the registered 5% line.
Every one of the 3,860 requests returned HTTP 200 with a terminated stream and 64 output tokens.

## What this shows

- **`PendingPrefill` did not establish a shorter tail.** In the primary comparison its full p99 was 139.9 ms lower, inside the 240.1 ms spread, so the registered outcome is "not supported".
  It did change which requests set the tail, as H1 predicted, and in the other three pairs the difference also stayed inside the spread, in both directions.
  "Not supported" is not "no effect": one run per cell cannot show the two policies equal, only that this run did not separate them.
  The outcome does not rest on the 240.1 ms figure being right: the 554.9 ms gap under "What this does not show" would widen the spread, and 139.9 ms stays inside either.
  The budget result (H4) is the one that would change, because two of its four differences are smaller than 554.9 ms.
- **It cost some cache, within the registered bound.** It escaped a prefix match 10 to 16 times per cell, which `PrefixAffinity` never did, and its hit ratio was 0.0265 to 0.0369 lower.
- **Its p99 without compulsory misses was higher in all four pairs**, by 365.8, 82.2, 209.8 and 82.8 ms.
  This is a registered endpoint with no directional hypothesis, and the spread rule is not defined for it, so it is reported, not judged.
  19 of the 20 rows at or above that p99 in the `PendingPrefill` cells were prefix escapes, the boundary row in all four; how fast they would have been without the escape is not measured.
- **The full p99 was lower at a 2048-token step under both policies in both blocks**, each time by more than the spread and with different requests in the tail, from 2,349.2 to 2,610.1 ms at 512 to 1,855.4 to 1,995.2 ms at 2048.
  The median TTFT stayed between 79.9 and 82.3 ms, and goodput between 0.793 and 0.804 req/s, across all eight cells.
  The 2048 engines also had 4.38% less KV cache, which vLLM sizes after profiling a step of the configured budget, so the smaller cache comes with the larger step and this run measures the two together; it cannot say what the step does with the cache held fixed.

## What this does not show

- **One run per cell.** No interval; each p99 is one observation, set by five requests.
- **The spread rule may be too narrow.** `PrefixAffinity` at 512 on `shared-942` ran on the same trace, policy, budget and instance type on 2026-12-08, and its full p99 was 3,165.0 ms then and 2,610.1 ms here, 554.9 ms apart, against the 240.1 ms the rule allows.
  The two runs also differed in session, gateway build and arm position, so the gap is not a run-to-run variation with the setup held fixed.
  The rule was not changed after the fact.
  The four budget differences are 637.9 and 604.6 ms in `shared-942` and 354.0 and 512.6 ms in `shared-945`; two of them are smaller than that 554.9 ms gap.
  Neither 240.1 nor 554.9 ms is an estimate of run-to-run variation with the setup held fixed, so no budget difference here has a measured uncertainty.
- **`PrefixAffinity` at 2048 is not tuned for 2048.** The gateway's step budget stayed at 512 in every cell, so its load escape still assumed 512.
- **The budget comparison balances order only across the two blocks.** The 2048 cells ran last in `shared-942` and first in `shared-945`, so a linear drift cancels only between the blocks, and one that is not linear is not balanced at all.
- **Inter-token latency and decode throughput were not endpoints,** and a larger step may worsen them for requests already decoding.
- **Two replicas, two traces, one model.**

## Cost and teardown

Two g5.xlarge Spot at most $0.6379 an hour each, against an $0.80 ceiling.
The cards ran from 17:11:55 UTC until the scale-down that began at 19:16:38, and the destroy returned at 19:36:08; every residue query was answered with none of the session's resources.
Cost is an estimate, not a bill: about $2.82 or less for the cards and about $0.97 for the cluster, about $3.8, against $4.09 registered for the same two items.
NAT data processing, $7.93 of the registered expected about $12.0, was not measured, so the session's total is not known.

## Raw record

- [Registration and result](../../hack/prefix-route/2026-12-09-routing-2x2/README.md), sections 2 to 7 and section 11.
- [Session evidence, 2026-12-09](../../hack/prefix-route/2026-12-09-routing-2x2/eks-session-20261209T165534Z/README.md), with the cells under `prefix-route-study/cells/`.
