# Registration: does HoldCap's margin on one shared A10G reproduce on a fresh card, against lines fixed from other sessions

Written 2026-12-12, before any card was bought for it and before the 2026-12-12 capacity session's rows were read.
Status: **registered, not run, not approved.**
No paid session is approved for it; it is written so it can run unattended inside one combined paid session if the owner approves one.
Every rule below is fixed before the run; the scorer, `hack/eks-serve/holdcap-study/score_reproduce.py`, applies them to the raw rows and nothing else.

**Study ID:** `holdcap-reproduce-2026-12-13` (`internal/bench/study.go`, `StudyHoldCapReproduce`); every raw row and sender record is stamped with it.

## Why this study

Five product sessions and the 2026-12-11 session put HoldCap's premium TTFT p99 at 410.8 to 476.2 ms on one shared A10G (17 cells, engine-token definition), and the bound Off at 1,461.7 to 1,515.9 ms (13 cells) ([results](../../../results/2026-12-09-holdcap-eks-repeat/README.md)).
Two weaknesses remain:

1. The 2026-12-11 SLO line, 600 ms, was drawn 123.8 ms above the cells it was fitted to, so meeting it tests little ([results](../../../results/2026-12-12-gpu-hours-saved/README.md#how-to-read-the-600-ms-line)).
2. Only two of five product sessions reached a verdict; the three others failed for apparatus reasons now diagnosed (a client-frame definition, a replaced GPU node, a sampler gap), not for anything HoldCap did.

This study asks, on a fresh card, with the definitions and runner fixed since: does the shared card under HoldCap stay inside a line fitted to **other** data, and does it stay at most half of the same card's Off?

## Arms and order

| Arm | Engine admission | What is replayed |
|---|---|---|
| **Shared** | `HoldCap` (`maxHold: 25s`, engine `long_prefill_token_threshold: 384`) | the block's full frozen trace, both tenants on one engine |
| **SharedOff** | `Off` (tier bound, as on every rendered engine since #365) | the same trace on the same card |

Three blocks (851, 852, 853), six cells, each on a fresh engine, in the order `sha256("<seed>/<arm>")` ascending, which puts `SharedOff` first in every block (`lib.sh`, `holdcap_registered_order`).
That fixed order ties arm to position within a block; every earlier session showed no drift of either arm with position (the per-block ranges below), and the order rule is kept so that this study's runner is the one every earlier study used.

## Lines, fixed now

Per block, with both cells valid:

- **R1:** the Shared cell meets the 2026-12-11 SLO: premium TTFT p99 at most 600 ms with at least 99.5% served, and at least 99% of contender requests served within 25 s, by the engine-token definition (`score_saved.py`).
- **R2:** the Shared cell's premium TTFT p99 is at most **541.7 ms**.
  This is the highest 1x Shared p99 of the 2026-12-11 session (446.0 ms, block 852), which the 600 ms line was not fitted to, plus twice the largest per-block session-to-session range of HoldCap p99 across the five bound-Off product sessions (47.8 ms, block 852).
  `combined.py` derives it from the committed archives, and `test_score_reproduce.py` fails if that derivation and this number ever differ.
  It mixes card, day and software differences, and is a falsification line for HoldCap's margin, not a product SLO.
- **R3:** the Shared cell's premium p99 is at most **0.5** of the SharedOff cell's.
  The 13 same-session pairs of the earlier sessions gave 0.280 to 0.297; 0.5 is between that and no effect.
  The SharedOff p99 must be finite and positive with at least 99.5% of its premium requests served; otherwise the block is void, because a failed Off would make any finite Shared p99 look like an improvement.

## Validity

Each cell must pass every check `score.py`'s `Cell` applies, with its engine mode as its arm, exactly as in the capacity study, including the capacity study's statement on HoldCap's own hold refusals of contender rows (counted as not served).
A block is void if either cell is missing, unscorable or invalid, or R3's denominator is unusable.
Since 2026-12-12 the runner stops a cell as soon as the engine Pod lands on another node than the study's, so a replaced card voids one cell instead of a whole wait.

## Verdict

- **not reproduced** if any valid block fails R1, R2 or R3, whatever else is missing;
- **reproduced** if all three blocks are valid and pass all three lines, and the cells ran in the registered order with a starting identity that names Argo revisions, node and Pods;
- **inconclusive** otherwise.

`score_reproduce.py` exits 0 only on "reproduced".

## Predictions, made now

All three lines hold in every block: the 17 earlier HoldCap cells sat at 410.8 to 476.2 ms and the 13 bound Off cells at 1,461.7 to 1,515.9 ms.
The prediction is published with the result, and a "not reproduced" is published as such, with the block and line that failed.

## Reported, not judged

Per cell: HTTP write-callback lateness beside scheduler dispatch lateness, served tokens a second and mean running and waiting from the engine's counters, preemptions and refusals.
Per session, from `gpu_time.py`: the scale-request interval of the GPU group, replay seconds and engine-load seconds, and replay throughput per arm.
GPU utilisation is not recorded: the runner scrapes no DCGM exporter.

## Stop rules

- **Before purchase:** `TTL_MINUTES=260` exactly (six cells of 1,200 s with the session's waits: (12,000 + 3,600) / 60), card `g5.xlarge`, `MAX_SPOT_PRICE` at most $0.68, enforced by `hack/eks-gitops-session.sh` and tested in `hack/test/check-holdcap-session-budget.sh`.
- **During:** the first failed cell stops the study; a change in the frozen identity stops it; a missed line is an outcome and stops nothing.
- No cell is rerun, reordered or dropped after the fact.

## Cost

Unit prices as in the [capacity registration](2026-12-12-holdcap-capacity-registration.md#cost): g5.xlarge Spot at about $0.62 to $0.645 an hour, the cluster with its second t3.large at $0.364 an hour, NAT data at $0.059 a GB, 6.18 GiB of model per engine start (7 starts) and one 9.1 GiB image pull.

| Case | Card | Cluster | NAT | Total |
|---|---:|---:|---:|---:|
| Expected, alone: 6 cells of about 645 s plus 0.3 h, 1.38 h of card; 1.86 h of cluster as on 2026-12-09 | $0.89 | $0.68 | $3.32 | about $4.9 |
| Worst case, every wait at its limit: 12,000 s of card at $0.68; 300 min of cluster | $2.27 | $1.82 | $3.32 | $7.41 |
| Inside a combined session that already pays for the cluster and the image: 6 cells, 1.08 h of card, 6 model downloads | $0.70 | 0 | $2.19 | about $2.9 |

These are estimates from list prices and earlier sessions, not a bill.

## Commands

Kind rehearsal (free; one kind cluster at a time on this machine):

```
STUDY_ID=holdcap-reproduce-2026-12-13 hack/eks-serve/holdcap-study/rehearse-kind.sh
```

Paid session (only after the owner approves it):

```
systemd-run --user --unit=holdcap-reproduce-1 -p KillMode=process --working-directory="$PWD" env SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=holdcap STUDY_ID=holdcap-reproduce-2026-12-13 TTL_MINUTES=260 MAX_SPOT_PRICE=0.68 hack/eks-gitops-session.sh
```

Run from a clean checkout of the commit to be recorded; the runner records the commit and the number of dirty files.

Scoring and the combined table afterwards:

```
python3 hack/eks-serve/holdcap-study/score_reproduce.py <session>/holdcap-study
python3 hack/eks-serve/holdcap-study/combined.py <every session directory>
```

## What is not claimed

- **Not the gateway hold alone.** `HoldCap` here is the bundle of the gateway's serial prefill hold and the engine's 384-token prefill cap; SharedOff has neither, so the study cannot say how much of the effect the cap alone would give.
  A cap-only arm needs an operator mode that does not exist yet and is not proposed here.
- **Not a rate.** One session, three traces, one card; "reproduced" adds one observation to five.
- **Not several gateway replicas**, another model or another load.
- **Not GPU utilisation or a dollar saving.**
