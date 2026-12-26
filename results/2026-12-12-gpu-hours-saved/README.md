# Two tenants on one A10G met their preregistered SLO, at a latency cost: a conditional case for one card instead of two

## What was asked

Can two tenants share one A10G behind the gateway, with `HoldCap` admission, while each still meets an SLO stated before the run, compared with each tenant served alone?
If they can, the workload needs one card where a dedicated card per tenant would allocate two.
The question, the SLO and every rule were fixed in the [registration](../../docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md) before the card was bought.

## Setup

- **Where:** EKS in ap-northeast-2, one g5.xlarge Spot instance (one A10G), deployed by Argo CD; the session built and destroyed its own cluster.
- **Engine:** `Qwen/Qwen2.5-3B-Instruct`, a fresh engine for every cell.
- **Load:** the three frozen traces of the lab diagnostic (blocks 851, 852 and 853), about 420 s each.
  Per block, 3,833 to 3,917 premium requests (64 output tokens) and 185 to 232 contender requests (16 output tokens after a 40,000-character prompt).
- **Arms, three cells per block, nine in all, on the one card in the registered order:**
  - **Shared:** both tenants' rows on one engine under `HoldCap`.
  - **Solo references:** the premium tenant's rows alone, and the contender's rows alone, each in a cell of its own on an engine in `Off`, on the same card, one after the other.
    The two solo cells stand in for one dedicated card per tenant; they were not run at the same time.
- **Each cell** sent a premium and a contender warm-up request to its fresh engine before the replay began.
- **Scorer:** [`score_saved.py`](../../hack/eks-serve/holdcap-study/score_saved.py), which applies the registration's rules to the raw rows and nothing else.

## The registered SLO

- **Premium:** time to first token p99 at most 600 ms, and at least 99.5% of premium requests served.
- **Contender:** at least 99% of contender requests served within 25 s of their scheduled instant, to the last content event.
- **Served** means HTTP 200, no error, `[DONE]`, a first content event, and the engine's own completion-token count equal to the tenant's limit.

A block **held** if both the shared cell and the two solo cells met the SLO; the session's verdict is "consolidation held" only if all three blocks did and every cell passed every validity check.

## Result

The scorer, re-run on the committed rows at this commit, gives the same verdict as the session's archived [`verdict.txt`](../../hack/eks-serve/holdcap-study/runs/eks-session-20261211T161335Z/holdcap-study/verdict.txt): **consolidation held**.
The second line, the headline, was reworded after the run to say that the dedicated count is stipulated, so a rescore now differs from the archived `verdict.txt` on that line only, with every number in it unchanged.
Its full output is [`score_saved-output.txt`](score_saved-output.txt); every figure in the tables below is copied from it.

On one A10G, all three shared-trace replays and their sequential solo references met the preregistered SLO thresholds and passed every validity check.
Every measured request, premium and contender, in every cell, was served under the registered engine-token definition, and every contender request finished within 25 s of its scheduled instant.
No request was refused and no preemption was counted in any cell.

### Shared latency was higher

| Block | Premium TTFT p99, shared / solo (limit 600 ms) | Premium served, shared and solo | Contender latency to last token p95, shared / solo | Contender p50, shared / solo | Contender within 25 s, shared and solo |
|---|---|---|---|---|---|
| 851 | 415.2 / 59.1 ms | 1.0000 of 3,833 | 16,523 / 6,316 ms | 3,955 / 2,309 ms | 1.0000 of 186 |
| 852 | 446.0 / 64.8 ms | 1.0000 of 3,911 | 15,599 / 4,706 ms | 7,024 / 2,428 ms | 1.0000 of 232 |
| 853 | 434.7 / 60.6 ms | 1.0000 of 3,917 | 9,305 / 5,113 ms | 3,960 / 2,343 ms | 1.0000 of 185 |

Sharing the card cost both tenants latency.
The premium tenant's TTFT p99 was about seven times its solo figure and still under the 600 ms line.
The contender's p95 to its last token was 1.8 to 3.3 times its solo figure and still inside the 25 s deadline.
The SLO admits this cost by design; a stricter contender SLO could refute what this one admits.

### What the GPU-hour figure is

The scorer prints "GPU allocation at equal SLO attainment: shared 1, dedicated 2 (stipulated one card per tenant)" only with "consolidation held".
That line is allocation arithmetic: it compares one shared card with a stipulated one dedicated card per tenant.
The run measured whether the shared card met the SLO, and whether each tenant alone met it on the same card type; it did not measure GPU-hours, a utilisation, a throughput or a dollar figure.
So the result supports a conditional reduction in allocation from two GPUs to one, for this workload, at this SLO, against that stipulated baseline.
It does not show that two GPUs would have been needed without sharing, and two GPUs were never run at once.

## What the dispatch check measured

The registered validity check "no request dispatched over 50 ms late, and at most 0.1% of premium requests over 13 ms" reads each row's `sendUnixNanos`.
The replay stamps it just before it calls the HTTP sender, so the check measured the replay scheduler's dispatch, not when the gateway received the request.
Every cell passed it as registered, and no cell is invalidated after the fact.

The harness also records when net/http's `WroteRequest` callback fired for each request.
net/http's HTTP/1 transport fires that callback after the request is written into its buffered writer and before its final flush, so some bytes may already have reached the socket and others not.
It records the client's progress in handing the request over, not when the request left the host or reached the gateway.
The scorer now reports that as **HTTP write-callback lateness (net/http WroteRequest, reported, not a registered validity check)**, per cell and beside the verdict, without judging it:

| Cell | HTTP write-callback lateness, max | Premium over 13 ms | All requests over 50 ms | Registered scheduler dispatch lateness, max |
|---|---|---|---|---|
| 851-DedicatedContender | 6.9 ms | (no premium rows) | 0 of 186 | 5.4 ms |
| 851-DedicatedPremium | 9.1 ms | 0 of 3,833 | 0 of 3,833 | 9.0 ms |
| 851-Shared | 23.5 ms | 6 of 3,833 | 0 of 4,019 | 14.2 ms |
| 852-DedicatedContender | 15.6 ms | (no premium rows) | 0 of 232 | 6.8 ms |
| 852-DedicatedPremium | 23.1 ms | 2 of 3,911 | 0 of 3,911 | 9.8 ms |
| 852-Shared | 53.1 ms | 18 of 3,911 | 2 of 4,143 | 17.9 ms |
| 853-DedicatedPremium | 9.0 ms | 0 of 3,917 | 0 of 3,917 | 6.6 ms |
| 853-Shared | 36.9 ms | 1 of 3,917 | 0 of 4,102 | 6.2 ms |
| 853-DedicatedContender | 13.7 ms | (no premium rows) | 0 of 185 | 13.3 ms |

The two requests over 50 ms in 852-Shared are premium rows 121 and 122 of [its raw rows](../../hack/eks-serve/holdcap-study/runs/eks-session-20261211T161335Z/holdcap-study/cells/852-Shared/raw.jsonl.gz): their callbacks fired 53.1 and 52.9 ms after their scheduled instants, while the scheduler dispatched them 4.1 and 4.0 ms late.
Read against the callback time, 851-Shared and 852-Shared would exceed the 0.1% premium line, and 852-Shared the 50 ms line too; the registered rule is on scheduler dispatch, so these figures are reported and not applied.
No row records when a request left the host or when the gateway read it.
The registration's [post-hoc amendment](../../docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md#post-hoc-amendment-2026-12-12) withdraws its sentence that gateway saturation would show in dispatch lateness.

## How to read the 600 ms line

The line was drawn from the 14 earlier `HoldCap` cells, 123.8 ms above the highest of them (476.2 ms), and the registration predicted "held".
So the shared arm meeting it is a check that nothing regressed by more than about a quarter since those cells, not a test HoldCap could have failed on its own merits.
What the session measured that was not known before is the dedicated reference: each tenant alone met the SLO with a wide margin (premium p99 59.1 to 64.8 ms), so the line is attainable on a card of one's own and the shared card's cost has a denominator.
Whether sharing without admission would miss the same line is the 2026-12-12 capacity session's in-session `SharedOff` arm; this session does not measure it.

For the sessions after that one, an exploratory tolerance was fixed on 2026-12-12 from data the 600 ms line was not fitted to: the highest shared p99 of this session (446.0 ms, block 852) plus twice the largest per-block range of `HoldCap` p99 across the five earlier product sessions (47.8 ms, block 852), **541.7 ms**.
The capacity session is its first validation, not its calibration, so a poor night cannot loosen it.
Beside it, a relative line reads Shared over the same session's SharedOff premium p99 at most 0.5 per block, and only when both cells are complete, finite and served at least 99.5%.
Neither line changes any registered verdict; [`combined.py`](../../hack/eks-serve/holdcap-study/combined.py) prints both.

## GPU time, from the archive

No GPU-hour was measured by the registration, so [`gpu_time.py`](../../hack/eks-serve/holdcap-study/gpu_time.py) reads what the archive holds, reported and not judged:

| Quantity | Value | Source |
|---|---:|---|
| Scale-request interval, GPU group scaled up to scaled down | 6,427 s (1.79 h) | `session.log`, 16:28:54 to 18:16:01 UTC |
| Replays, first origin to last return, nine cells | 3,797 s, 59.1% of that interval | raw rows |
| Engine loads and warm-ups, nine cells | 1,635 s, 25.4% | `run.log` and each `cell.json` |
| Shared replays, three cells | 1,277 s; 755,952 generated and 5,433,033 prompt tokens | engine counters before and after each replay |
| Dedicated pair replays, six cells | 2,520 s for the same tokens | the same |

The scale-request interval is not an instance lifetime: the card starts after the first request and terminates after the second, and the archive records neither.
The two arms processed the same tokens, the shared card in about half the replay time, which is the allocation arithmetic measured as replay throughput and nothing more: the loads, warm-ups and the time a dedicated card would sit idle are outside it, and no GPU utilisation is recorded.

## What is not claimed

- **One card.** One g5.xlarge Spot instance, one session; another card or another day may differ.
- **Three traces.** The three frozen traces of one model at one load; a heavier contender or a third tenant is untested.
- **One sequence, no repeats.** Nine cells run once each in the registered order; there is no repetition and no interval, and the figures are observations, not rates.
- **Sequential solo references.** Each tenant's solo cell ran on the same card at another time, not on a second card beside the first; that this stands for a dedicated card is the registration's assumption, and the dispatch check does not bound it.
- **Warmed replays.** Every cell warmed its fresh engine with one request per tenant before the replay, so cold-start latency is outside these figures.
- **No measured saving.** No GPU-hour saving, cost reduction or repeatable percentage was measured; the one-GPU-hour-per-hour figure is the allocation arithmetic above, conditional on the SLO.
- **No gateway arrival time.** No figure here says when the gateway received any request.

## Session time

The archive records times, not a bill; no Cost Explorer reading or invoice is committed for this session.
From [`session.log`](../../hack/eks-serve/holdcap-study/runs/eks-session-20261211T161335Z/session.log): the card was requested at 16:28:54 UTC and its release at 18:16:01 UTC on 2026-12-11, 1 h 47 min apart; the session ran from 16:13:35 to the confirmed teardown at 18:35:42 UTC, 2 h 22 min.
The Spot price across the three zones at the start was $0.6066 to $0.6349 an hour.

## Raw record

[Session record](../../hack/eks-serve/holdcap-study/runs/eks-session-20261211T161335Z/README.md), with each cell's raw rows in `holdcap-study/cells/`.
To re-run the scorer from the repository root:

```
python3 hack/eks-serve/holdcap-study/score_saved.py hack/eks-serve/holdcap-study/runs/eks-session-20261211T161335Z/holdcap-study
```
