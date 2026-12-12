# On one A10G engine at one load, a long-prompt tenant raised another tenant's TTFT p99 23.0x over that tenant alone on the engine

![Victim TTFT p99: 174 ms alone, 3,998 ms sharing one engine](charts/victim-ttft-p99.svg)

## What was asked

When two tenants share one GPU and one model engine, how much does a heavy tenant slow down a light one's time to first token (TTFT)?

## Setup

- **Where:** one rented NVIDIA A10G, 2026-10-01, under the frozen execution contract.
- **What was measured:** the victim (premium) tenant's TTFT p99, alone on the engine and with one contending tenant on the same engine.
- **Load:** premium prompts of 256 tokens, contender prompts of 8,192 tokens, 9.4045 requests a second, 505 s per cell, 60 s timeout.
- **n:** five repetitions per arm; each arm's figure is the median of its five p99 values.

## Result

| Arm | Victim TTFT p99 (median of 5) | vs alone | Premium requests completed |
|---|---:|---:|---:|
| Alone on the engine | 174 ms | 1.0x | 23,275 / 23,275 |
| Sharing with one tenant | 3,998 ms | **23.0x** | 23,274 / 23,275 |

Total output throughput stayed level at this offered load, 589.2 against 589.3 tokens a second: the cost lands on the victim's latency, not on the card's output at this load; the run measured no capacity.

## What this does not show

- Isolation, or what isolation would buy back.
  It measures contention on one shared engine against the victim alone; no arm gave each tenant its own card, and no arm pooled both tenants over two cards.
- Other load shapes.
  One premium length (256 tokens), one contender length (8,192 tokens) and one rate; the ratio is a property of that shape, not of sharing in general.
- A confidence interval. Five repetitions of one trace show stability at one load, not variation over loads, seeds or machines.
- Splitting the card: a separate rerun at this prompt length found time-slicing worse than sharing, and its answer is INCONCLUSIVE ([index](../INDEX.md)).

## Raw record

[docs/19, The frozen-contract run](../../docs/19_PROJECT_RECORD.md#the-frozen-contract-run), per-repetition values in [docs/13](../../docs/13_PER_REPETITION_VALUES.md).
The raw rows are attached to the [evidence release](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/evidence-m5c-2026-10-01), with digests in [docs/12](../../docs/12_EVIDENCE_CHECKSUMS.md).
