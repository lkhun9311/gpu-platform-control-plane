# Prefix-aware routing on two A10Gs: higher cache hit ratio and a shorter tail for repeat requests; the full p99 fell in one block, and in the other the same request set it in both arms

## What was asked

With two vLLM replicas behind the gateway, does routing a request to the replica that already holds its prompt prefix (`PrefixAffinity`) beat routing it to the replica with the shorter queue (`LeastQueue`)?
Five predictions, P1 to P5, were registered before any GPU was bought, in the [plan](../../hack/prefix-route/2026-12-04-gpu-case/README.md) for issue #776.
The same session also checked an unmodified Open WebUI through the gateway.

## Setup

- **Where:** EKS in ap-northeast-2, deployed by Argo CD, on two g5.xlarge Spot instances (one A10G each); 2026-12-08.
- **Engines:** vLLM 0.27.1 serving `Qwen/Qwen2.5-3B-Instruct`, prefix caching on, one replica per card, behind the Go gateway.
- **Load:** two frozen traces, `shared-941` (485 requests) and `shared-942` (482 requests), each replayed once under `LeastQueue` and once under `PrefixAffinity`: four cells.
  A request carries a 41,000-character prompt that shares its prefix with the other requests of its group, and asks for 64 output tokens.
- **Scoring:** [`score_routing.py`](../../hack/eks-serve/gpu-case/score_routing.py), whose output is [`routing-verdict.txt`](../../hack/prefix-route/2026-12-08-gpu-case/gpu-case/routing-verdict.txt).
  That file is the scorer as it ran: its first line, "P1 to P4 held in both blocks", claims a P3 that is registered and judged for `shared-942` only, and its P5 line for `shared-942` prints a direction that the current scorer withholds (see below).
  Every number in it is unchanged when the archive is scored again.
  The hit ratio is the engines' own prefix-cache counters, hit tokens over prompt tokens, summed over both engines.
  A compulsory miss is the first request of a prefix group, which no routing policy can serve from cache.

## Result

![Engine prefix-cache hit ratio per block](charts/hit-ratio.svg)

![TTFT p99 without compulsory misses per block](charts/ttft-p99-warm.svg)

| Prediction | `shared-941` | `shared-942` |
|---|---|---|
| P1 hit ratio gains at least 0.2 | **PASS** 0.8201 against 0.5589 | **PASS** 0.8191 against 0.5310 |
| P2 TTFT p99 without compulsory misses is lower | **PASS** 749.7 against 2,012.6 ms | **PASS** 1,114.3 against 1,996.2 ms |
| P3 the tail is set by cold misses (registered for `shared-942` only) | | **PASS** 5 of 5 in both arms |
| P4 goodput (TTFT at most 2,000 ms) is not lower | **PASS** 0.809 against 0.796 req/s | **PASS** 0.789 against 0.779 req/s |
| P5 full TTFT p99, reported and not judged | lower: 1,384.4 against 2,058.5 ms | not comparable, the same five requests in both arms: 3,165.0 against 3,142.6 ms |

| Arm | Block | n | Hit ratio | TTFT p50 ms | TTFT p99 ms | p99 without compulsory misses ms | Goodput req/s |
|---|---|---:|---:|---:|---:|---:|---:|
| LeastQueue | `shared-941` | 485 | 0.5589 | 137.9 | 2,058.5 | 2,012.6 | 0.796 |
| PrefixAffinity | `shared-941` | 485 | 0.8201 | 80.5 | 1,384.4 | 749.7 | 0.809 |
| LeastQueue | `shared-942` | 482 | 0.5310 | 201.9 | 3,142.6 | 1,996.2 | 0.779 |
| PrefixAffinity | `shared-942` | 482 | 0.8191 | 81.2 | 3,165.0 | 1,114.3 | 0.789 |

All 1,934 requests returned HTTP 200.
Open WebUI, unmodified, passed 23 of 23 checks through the gateway against these engines: a streamed answer for one tenant, the second tenant refused with HTTP 429 past its limit while the first kept streaming, a revoked key refused with HTTP 401, and a reply cut short by its upstream recorded as such.

## What this shows

- **The gain is in the cache, the median and the tail of repeat requests.** Under `PrefixAffinity` the engines served about 82% of prompt tokens from cache against 53% to 56%.
  The median TTFT fell from 138 to 202 ms to about 81 ms.
  The p99 of requests that were not the first of their prefix group fell by 44% to 63%.
- **In `shared-942` the full p99 does not establish a difference between the policies.** With 482 requests the nearest-rank p99 is the 478th, so five requests sit at or above it.
  They are the same five in both arms, indexes 13, 17, 12, 16 and 6: compulsory misses scheduled 3.9s to 12.1s into the trace, each sent to the same replica by both policies.
  The p99 is index 6 in both arms, so 3,165.0 against 3,142.6 ms is one request measured twice.
  The trace sends 20 requests in its first 15s, 19 of them the first of their group, and all 19 went to the same replica under both policies, because a request with no cached prefix falls back to the shorter queue.
  Across the three runs of this block the gap has changed sign: +9.8 ms on 2026-10-28, −3.0 ms on 2026-12-06 and +22.4 ms here.
  These rows neither show nor refute a shorter full p99, which is why P5 was registered as unreliable for this block.
  Leaving out the first 15s gives 1,490.5 against 2,132.1 ms; that cut was chosen after seeing these rows, so it is exploratory and not a result.
- **In `shared-941` the full p99 fell, from 2,058.5 to 1,384.4 ms**, and the slowest requests differ between the arms, so the comparison is a real one; it is one run.
- **Goodput did not pay for it.** Requests with a TTFT of at most 2,000 ms per second of trace were 1% to 2% more, not fewer.
  This is goodput at a fixed offered load; no saturation throughput was measured.

## What this does not show

- **One run per cell.** No interval; the 2026-12-08 run is also a rerun the plan did not preregister.
  The run before it, on 2026-12-06, met P1 to P4 with a hit ratio of 0.8201 against 0.5576 and 0.8191 against 0.5310, but its verdict stayed incomplete because a sampler defect left gaps in one cell.
- **The arm order was not balanced.** `LeastQueue` ran first in both blocks.
  Each cell started with fresh engines and a fresh gateway, which reduces an order effect but does not rule it out.
- **Two replicas, two traces, one model.** More replicas spread a prefix group's alternatives further, and nothing here measures that.
- **The study's own full scorer says "inconclusive"** on this directory, because it expects cells this case does not run; the verdict above is the case's registered scorer.
- **The session's one failed check is the Triton phase,** which stopped in its second round and is reported separately; routing and Open WebUI were unaffected.

## Cost and teardown

Two g5.xlarge Spot at most $0.6402 an hour each, against an $0.80 ceiling.
The destroy started at 03:59:11 UTC; at 04:11:04 every residue query was answered with none of the session's resources.
Cost is an estimate, not a bill: about $2.4 or less for the cards and $0.6 to $0.8 for the cluster.

## Raw record

- [Session evidence, 2026-12-08](../../hack/prefix-route/2026-12-08-gpu-case/README.md), with the routing cells under `prefix-route-study/cells/` and the Open WebUI checks under `gpu-case/owui/`.
- [Plan and registration](../../hack/prefix-route/2026-12-04-gpu-case/README.md), sections 2 and 8.
