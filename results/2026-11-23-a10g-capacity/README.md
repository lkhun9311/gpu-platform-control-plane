# One A10G served 8 requests a second in a short test, but not for 150 seconds, and recovered 60 s after overload

![TTFT p99 by request rate in the pilot ladder, two sessions](charts/pilot-ttft-p99.svg)

## What was asked

How much load does one A10G running vLLM take before its time to first token (TTFT) breaks a 2,000 ms target, does that rate hold for longer, and how fast does it recover from an overload?

## Setup

- **Where:** one g5.xlarge Spot A10G in ap-northeast-2d; two included sessions on 2026-11-23 (a first launch was excluded after a Spot reclaim).
- **Engine:** vLLM v0.27.1, Qwen2.5-3B-Instruct, prefix caching off, 512 input and 128 output tokens per request, open-loop arrivals, 60 s timeout; no gateway in the path.
- **What was measured:** a 60 s pilot ladder (3, 4, 5, 6, 8, 10 req/s, stopping at the first unstable rung), then a 150 s saturation stage, a 90 s overload at 12 req/s and a recovery stage.
- **n:** two sessions, reported side by side and never pooled; 385 requests per session at the 8 req/s rung, 1,095 in each saturation stage.

## Result

| | Session 2 | Session 3 |
|---|---:|---:|
| Pilot, 8 req/s: TTFT p99 | 1,688.9 ms (stable) | 1,643.6 ms (stable) |
| Pilot, 10 req/s: TTFT p99 | 15,142.3 ms (unstable) | 15,239.9 ms (unstable) |
| Saturation, 8 req/s for 150 s: TTFT p99 | **3,698.1 ms (did not hold)** | **3,547.6 ms (did not hold)** |
| Overload, 12 req/s for 90 s: TTFT p99 | 36,833.2 ms | 36,968.1 ms |
| Recovery after the overload | 60 s | 60 s |

No request was rejected or failed in any stage of either session.
Cost at the Spot price recorded before launch ($0.5895/h), over the measured window: $0.1661 per 1M output tokens at 8 req/s over the 50 s pilot window, and $0.1577 over the 135 s window of the saturation stage, which did not hold ([cost report](../../experiments/a10g-capacity/cost/REPORT.md)).

## What this does not show

- A maximum A10G capacity: one model, one prompt shape, one engine profile.
- Latency through the gateway, or high availability.
- A bill: the cost is the recorded Spot price over the measured window.

## Raw record

[Results](../../experiments/a10g-capacity/RESULTS.md), [contract](../../experiments/a10g-capacity/CONTRACT.md) committed before the first session, [attempt ledger](../../experiments/a10g-capacity/attempts.md), [cost](../../experiments/a10g-capacity/cost/REPORT.md).
