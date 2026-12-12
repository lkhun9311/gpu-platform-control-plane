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
  Two later sessions, at another load, are tabled below; they are not a re-run of this one.
- Other load shapes.
  One premium length (256 tokens), one contender length (8,192 tokens) and one rate; the ratio is a property of that shape, not of sharing in general.
- A confidence interval.
  Five repetitions of one trace show stability at one load, not variation over loads, seeds or machines.
- Splitting the card: a separate rerun at this prompt length found time-slicing worse than sharing, and its answer is INCONCLUSIVE ([index](../INDEX.md)).

## Later sessions at another load: sharing, sharing under HoldCap, and the tenant alone

Two EKS sessions in December, each on one A10G, replayed the same three two-tenant traces (blocks 851 to 853 of the lab diagnostic, about 420 s each) in three conditions.
**Exploratory:** one run per block and condition, two sessions on different clusters and days, no interval.

| Block | Shared, `Off` (12-09) | Shared, `HoldCap` (12-09) | Shared, `HoldCap` (12-11) | Premium alone (12-11) |
|---|---:|---:|---:|---:|
| 851 | 386.9 / 1,461.7 | 128.9 / 418.9 | 130.1 / 415.2 | 40.7 / 59.1 |
| 852 | 608.7 / 1,515.9 | 156.6 / 449.3 | 158.3 / 446.0 | 42.5 / 64.8 |
| 853 | 372.8 / 1,498.5 | 134.3 / 443.4 | 129.1 / 434.7 | 40.9 / 60.6 |

Each cell is the premium tenant's TTFT p50 / p99 in ms, from the scheduled instant, with every premium request served in every cell (3,833, 3,911 and 3,917 per block).
On these traces, sharing without admission control put the premium p99 at 1,461.7 to 1,515.9 ms, `HoldCap` at 415.2 to 449.3 ms in both sessions, and the tenant alone at 59.1 to 64.8 ms.
The premium rows and offsets are the same in every condition of a block, which the table's script checks; the contender's rows are absent from the alone cell by design.

Why this is not this page's 23.0x measured again:
- another load: 200-character premium prompts with 64 output tokens against 40,000-character contender prompts with 16, at the traces' own arrival times, not 256 against 8,192 tokens at 9.4045 requests a second;
- the same model, `Qwen/Qwen2.5-3B-Instruct`, but an engine image and platform build two months later, not checked against October's;
- TTFT measured from each request's scheduled instant through the gateway, with a fresh engine per cell;
- the alone cell ran the premium rows on a fresh engine in its own cell, one after the other on the same card, not at the same time as a contender on another card.

The table is printed by [`isolation_table.py`](../../hack/eks-serve/holdcap-study/isolation_table.py) from the archived rows of the [GPU-hours-saved session](../2026-12-12-gpu-hours-saved/README.md) and the 2026-12-09 hold-cap session, each checked against its archive's checksums, and [`test_isolation_table.py`](../../hack/eks-serve/holdcap-study/test_isolation_table.py) pins it.

## Raw record

[docs/19, The frozen-contract run](../../docs/19_PROJECT_RECORD.md#the-frozen-contract-run), per-repetition values in [docs/13](../../docs/13_PER_REPETITION_VALUES.md).
The raw rows are attached to the [evidence release](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/evidence-m5c-2026-10-01), with digests in [docs/12](../../docs/12_EVIDENCE_CHECKSUMS.md).
