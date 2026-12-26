# HoldCap on EKS, October and December: two of five sessions qualified, and both cut the premium tail to under a third

## What was asked

On the real product path (EKS, Argo CD, the gateway and a vLLM engine on one A10G), does switching one `InferenceDeployment` from `Off` to `HoldCap` protect a premium tenant's latency tail without starving the other tenant?
October's run 3 answered yes once, on one card ([its page](../2026-10-21-holdcap-eks/README.md)).
December asked whether that answer repeats: four more sessions of the same registration, each on a Spot card bought for it.
This page puts all five side by side.
They are not pooled.

## Setup

- **Where:** EKS in ap-northeast-2, one g5.xlarge Spot instance (one A10G) per session, deployed by Argo CD; every session builds and destroys its own cluster.
- **Engine:** `Qwen/Qwen2.5-3B-Instruct` on the same `vllm/vllm-openai` image digest in all five sessions; under HoldCap the engine carries `long_prefill_token_threshold: 384`, read from its arguments in every session.
  The gateway and operator images are the code of the day, so December's differ from October's.
- **Load:** the three frozen traces of the lab diagnostic (blocks 851, 852 and 853: 4,019, 4,143 and 4,102 requests over about 420 s each), replayed by the same sender.
  Per block, 3,833 to 3,917 requests are premium (64 output tokens) and 185 to 232 are the contender's (16 output tokens after a long prompt).
- **Arms:** `Off`, which binds engine priority by tier, and `HoldCap`, which binds the same priorities, holds the contender's prefills in the gateway to one at a time, and adds the engine's 384-token prefill cap.
  Each session runs six cells (three blocks, two arms) in a registered order, with a fresh engine per cell.
- **Registration:** the [design page](../../docs/superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md), whose "Run 3, the bound Off" section October ran under, and the [repeat plan](../../docs/superpowers/specs/2026-12-06-holdcap-repeat-run-plan.md) with its two amendments.
  The 2026-12-07 amendment split the repeat into three sessions of one repetition each; the 2026-12-09 amendment let one more session replace session 3, whose only refusal was a named apparatus defect, and keeps session 3 on the record beside it.

## The registered criteria

Per block, HoldCap must meet all six lines; a session is "observed on these traces" only if all three blocks do, and "inconclusive" if any block is unscorable or invalid.

1. Premium TTFT p99 at most 0.85 of Off's (time to first token from the scheduled instant, nearest-rank p99 over every premium request; a request that does not succeed counts as infinite).
2. Contender completion at least 95%.
3. **Contender median latency at most 1.5 times Off's**, and its p95 at most 25 s.
   Latency here is the [registered definition](../../docs/superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md#registration): from the scheduled instant to the **last** content event, the time to the whole answer.
4. No refusal.
5. Premium content-event gap p99 at most 1.25 times Off's.
6. No preemption.

Before any comparison, each Off cell must itself be valid: premium loss under 0.5% and every denominator finite.
Every cell must have every 5 s sample, with no gap over 15 s during the replay.

**The contender's time to first token has no registered limit.**
It is reported below beside the registered median, because it moved more than the median did, and one block reads 1.513 times Off's.
That figure is not a breach of the 1.5 line: the line bounds the median time to the whole answer, which in that block was 1.376 times Off's.

## Result: five sessions side by side

| Session | Card | Outcome | Why it did not qualify | Premium TTFT p99, HoldCap / Off (851, 852, 853; limit 0.85) | Contender median latency to last token, HoldCap / Off (limit 1.5) | Contender median TTFT, HoldCap / Off (no limit) |
|---|---|---|---|---|---|---|
| October run 3, 2026-10-21 | g5.xlarge Spot, ap-northeast-2c | **observed on these traces** | | **0.280, 0.283, 0.305** | 1.281, 1.376, 1.255 | 1.415, 1.513, 1.385 |
| December 1, 2026-12-07 | g5.xlarge Spot, ap-northeast-2d | inconclusive | Block 852's Off cell lost 1.61% of premium requests against the 0.5% validity limit, so Off's p99 has no finite denominator | no verdict | no verdict | no verdict |
| December 2, 2026-12-07 | g5.xlarge Spot, ap-northeast-2a | stopped before scoring, 3 of 6 cells | `cell 852-Off: no fresh engine in mode Off within 1200s` | no verdict | no verdict | no verdict |
| December 3, 2026-12-08 | g5.xlarge Spot, ap-northeast-2d | inconclusive | Cell 851-HoldCap had a 15.2 s gap between samples, over the 15 s rule; a sampler defect since fixed | no verdict | no verdict | no verdict |
| December 4, 2026-12-09 | g5.xlarge Spot, ap-northeast-2c | **observed on these traces** | | **0.287, 0.296, 0.313** | 1.262, 1.313, 1.237 | 1.406, 1.426, 1.361 |

In both qualifying sessions every line held in every block: every contender completed, no request was refused, no request was preempted, and the premium content-event gap p99 was 0.965 to 0.974 (October) and 0.960 to 0.975 (December 4) of Off's.

Every figure was recomputed from the committed raw rows with [`score.py`](../../hack/eks-serve/holdcap-study/score.py) and [`report.py`](../../hack/eks-serve/holdcap-study/report.py) at this commit.
The rescored verdict is byte-identical to the archived `verdict.txt` in sessions 1, 3 and 4 and in October.
Since 2026-12-12 `score.py` also prints a `reported, not judged:` section after the verdict, so a rescore today matches the archive only up to that header.
The rescored report differs from the archived `report.txt` of sessions 1, 3 and 4 only in its first line, which names the directory it was run from; October's archive has no `report.txt`.
Session 2 has no archived verdict; scoring it now gives "inconclusive", naming the missing 852-Off rows and the two 853 cells that never ran.
The ratios to three decimals in the contender columns are computed from the same rows through `report.py`'s own functions, because its table rounds to two.

**What did not qualify, and why:**

- **Session 1, block 852:** the 63 premium requests the Off cell "lost" were all HTTP 200 with `[DONE]`; the engine reported 64 output tokens for each, and the client counted 63 content events.
  The registration counts a response short of its token limit as a failure, so these 63 count, and Off's premium p99 is infinite.
  The same pattern, one or two content events short with the engine reporting all 64 tokens, hits 14 premium rows of block 853 in both arms of every session that ran it, which stays under the 0.5% limit.
  The plan registered before session 4 named this risk and changed nothing about it.
- **Session 2:** the study stopped while waiting for the Off engine of the fourth cell; the three written cells are kept.
  The stop message names 1,200 s, but the log shows the stop 702 s after the cell began.
  The runner at that session's commit gave the engine what the cell's 1,500 s budget left after 800 s reserved for the replay and export, about 700 s, and capped that at 1,200 s; the message printed the cap, not the wait.
  The runner's message now prints both.
  The wait budget was not the cause: the session's GPU node was replaced during the cell (section "Why three sessions gave no verdict").
- **Session 3:** the runner's sampler read four things one after another and then slept 5 s, so one slow tick put 15.2 s between two samples.
  The sampler was fixed and tested, and session 4 ran under the replacement rule registered on 2026-12-09.
  Session 3 is not withdrawn; it stands beside session 4.

### Blocks that were valid in sessions without a verdict

Five blocks in sessions 1 to 3 passed every completeness and validity check, and the scorer's own acceptance lines can be read for them.
They are **not** verdicts: the registration judges a session on all three blocks, and none of these sessions has three.
They are listed so a reader can see that they agree with the qualifying sessions, not to add to them.

| Session, block | Premium TTFT p99, HoldCap / Off | Contender median latency to last token, HoldCap / Off | Contender median TTFT, HoldCap / Off |
|---|---|---|---|
| 1, 851 | 425.1 / 1,465.9 ms = 0.290 | 1.287 | 1.411 |
| 1, 853 | 460.0 / 1,490.2 ms = 0.309 | 1.259 | 1.376 |
| 2, 851 | 427.3 / 1,474.0 ms = 0.290 | 1.263 | 1.415 |
| 3, 852 | 428.4 / 1,504.4 ms = 0.285 | 1.376 | 1.508 |
| 3, 853 | 465.9 / 1,483.7 ms = 0.314 | 1.242 | 1.385 |

In each of the five, every one of the six acceptance lines would have held.

## Who paid for the premium tail

The contender did, and it paid in time, not in lost work.

| Session, block | Premium TTFT p99, Off → HoldCap | Contender median latency to last token, Off → HoldCap | Contender median TTFT, Off → HoldCap | Contender completed per minute, Off / HoldCap |
|---|---|---|---|---|
| October, 851 | 1,468.8 → 410.8 ms (−1,058.0) | 3,127.3 → 4,006.0 ms (+878.7) | 2,155.4 → 3,049.4 ms (+894.0) | 26.51 / 26.51 |
| October, 852 | 1,515.3 → 429.3 ms (−1,086.0) | 5,106.7 → 7,025.4 ms (+1,918.6) | 3,869.3 → 5,853.7 ms (+1,984.4) | 32.50 / 32.08 |
| October, 853 | 1,497.9 → 456.8 ms (−1,041.0) | 3,141.9 → 3,944.1 ms (+802.2) | 2,140.0 → 2,964.1 ms (+824.1) | 26.30 / 26.29 |
| December 4, 851 | 1,461.7 → 418.9 ms (−1,042.9) | 3,159.6 → 3,986.4 ms (+826.8) | 2,187.6 → 3,075.5 ms (+887.9) | 26.51 / 26.51 |
| December 4, 852 | 1,515.9 → 449.3 ms (−1,066.6) | 5,383.1 → 7,065.5 ms (+1,682.4) | 4,178.2 → 5,959.6 ms (+1,781.4) | 32.45 / 32.09 |
| December 4, 853 | 1,513.3 → 474.2 ms (−1,039.0) | 3,228.4 → 3,992.9 ms (+764.5) | 2,201.7 → 2,996.0 ms (+794.3) | 26.30 / 26.29 |

- The premium tenant's slowest 1% got about one second faster in every block of both qualifying sessions.
- The contender, about 5% of the requests, finished 0.76 to 1.92 s later at the median, and its median first token came 0.79 to 1.98 s later.
  In every block the median first token moved at least as far as the median last token, so the delay is in waiting to start, where HoldCap holds the long prefill, not in streaming.
- No contender was dropped: completion was 1.0000 in every cell, and completed requests per minute moved by at most 1.3% (block 852).
- The contender's p95 latency to the last token stayed under the 25 s limit in every block: at most 16,781 ms (December 4, block 851).

## Is session 4 a different card from October's?

Every session launches its own g5.xlarge Spot instance in a newly built cluster.
October and session 4 both landed in ap-northeast-2c, on different EKS node images (`ami-00501fd44dd107e66` and `ami-0ff531f8ff3d1f864`), kernels and Kubernetes patch releases.
The archives record no GPU serial or UUID, and the December instance IDs are redacted, so they show a different instance and node image but cannot prove a different physical card.

## Why three sessions gave no verdict

Diagnosed on 2026-12-12 from the committed archives alone, with [`diagnose.py`](../../hack/eks-serve/holdcap-study/diagnose.py):

```
python3 hack/eks-serve/holdcap-study/diagnose.py hack/eks-serve/holdcap-study/runs/20261021T021149Z hack/eks-serve/holdcap-study/runs/eks-session-2026120*
```

Every session ran the same engine image (`vllm/vllm-openai@sha256:0a51ea5b4ae2…`) with the same arguments, so the engine version is not what differs.
The gateway image, the harness binary and the tooling commit differ between sessions, and the zone differs too; none of these lines up with the outcomes, because sessions 3 and 4 ran the same gateway image and only session 4 qualified.

| Session | What the archive shows | Cause | Says something about HoldCap? |
|---|---|---|---|
| 1 | All 64 frame-short rows of 852-Off (63 premium, one contender) have their merged content event within one 3 ms window, 41.389 to 41.392 s after the replay origin; each shows a gap of about 104 ms followed by one of about 7 ms where the same row in session 4 shows two ordinary steps. | One pause on the serving path, at one instant, made every in-flight stream send two tokens in one event; the client-frame definition counted those answers as failed though the engine counted all 64 tokens. | No. Under the engine-token definition every block of session 1 meets all three latency and completion lines (post hoc, not a verdict). |
| 2 | `cells/852-Off/failure-state.txt` shows the engine Pod on the study's node killed about three minutes into the cell and replacements assigned to two other nodes, the first of which pulled the 9.1 GB engine image for 4 min 33 s; `gpu-down.txt` lists three GPU instances terminated against one bought. | The session's GPU card was replaced mid-cell. The archive does not say why: a Spot reclaim and a health replacement both fit. Its engines had also taken 596 s and 711 s to load in cells 1 and 3, against 173 to 294 s in every cell of the other sessions. | No. |
| 3 | A 15.2 s gap between samples in 851-HoldCap. | The sampler's serial reads, fixed before session 4. | No. |

The 14 frame-short rows of every block-853 cell come from the same mechanism: 9 to 13 of them in each cell merge within one 10 ms window 2.33 to 2.69 s into the replay, in every session and both arms, so they are a property of that trace's opening seconds and not of any card.

**Card and day against policy.**
Across the five sessions, under the engine-token definition, the same block's premium TTFT p99 moved by at most 47.8 ms between sessions under HoldCap and 31.1 ms under Off, while Off less HoldCap was 1,031.6 to 1,086.0 ms in each of the 13 blocks where both cells completed.
So the session-to-session variation is about one twentieth of the policy's effect, and none of the three failures came from a cell whose latency fell outside the qualifying sessions' range.

**What changed in the runner.**
Since this diagnosis the runner stops a cell as soon as the engine Pod is scheduled on a node other than the study's, naming both nodes, instead of waiting out the engine budget on a replacement card the frozen identity would void anyway (`engine_node_moved` in `lib.sh`, tested in `hack/test/check-holdcap-run-lib.sh`).

**Still unknown.** Which component paused for about 100 ms in session 1, and why session 2's node was replaced: neither the rows nor the archived events record it.

## What this does not show

- **One replica only.**
  HoldCap is supported only when one gateway replica serves; under the shared Redis rate-limit store the gateway answers 503 `single_gateway_required` for a HoldCap backend ([docs/05](../../docs/05_LLM_SERVING_GATEWAY.md)).
- **One card type, one model, one load:** a g5.xlarge A10G, a 3B model, three fixed traces.
- **Two qualifying sessions are two observations, not a rate.**
  The spread across them (0.280 to 0.313) is a range, not a confidence interval, and it includes card-to-card and day-to-day variation, because the amendment of 2026-12-07 moved each repetition onto its own card.
  Three of the four December sessions gave no verdict, two of them for apparatus or startup reasons that say nothing about HoldCap; a reader judging how often the full apparatus completes should count those too.
- **A limit on the contender's time to first token was never registered**, so its 1.36 to 1.51 times Off's is reported, not judged.

## Cost

The archives do not record what the December sessions cost in dollars; no Cost Explorer reading or invoice is committed for them.
What they do record, from each `session.log`:

| Session | Card, from the scale-up request to the scale-down request | Session, start to teardown confirmed | Spot price range across zones at start |
|---|---|---|---|
| December 1 | 05:55:43 to 07:18:26 UTC, 1 h 22 min | 1 h 59 min | $0.6164 to $0.6352 an hour |
| December 2 | 07:56:24 to 09:12:17 UTC, 1 h 16 min | 1 h 52 min | $0.6129 to $0.6352 an hour |
| December 3 | 14:40:09 to 15:56:15 UTC, 1 h 16 min | 1 h 52 min | $0.6056 to $0.6397 an hour |
| December 4 | 01:59:33 to 03:15:22 UTC, 1 h 16 min | 1 h 52 min | $0.6030 to $0.6370 an hour |

The plan estimated about $5.1 per session, most of it NAT data for the model downloads; that is an estimate made before the runs, not a measured cost.

## Raw record

October: [run 3 record](../../hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md).
December: [session 1](../../hack/eks-serve/holdcap-study/runs/eks-session-20261207T053855Z/README.md), [session 2](../../hack/eks-serve/holdcap-study/runs/eks-session-20261207T073854Z/README.md), [session 3](../../hack/eks-serve/holdcap-study/runs/eks-session-20261208T142318Z/README.md), [session 4](../../hack/eks-serve/holdcap-study/runs/eks-session-20261209T014315Z/README.md).
Each has its per-cell raw rows in `holdcap-study/cells/`, its `verdict.txt` where it was scored, and, in sessions 1, 3 and 4, its `report.txt`.
