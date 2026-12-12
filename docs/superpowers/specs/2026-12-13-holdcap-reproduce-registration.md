# Registration: do HoldCap's registered latency and completion margins on one shared A10G hold on a new instance, against lines fixed from other sessions

Written 2026-12-12, before any card was bought for it and before the 2026-12-12 capacity session's rows were read.
Amended the same day, still before any run, after a review of the finished cell: the arms are named by mode so their order is mixed, a HoldCap cell's own misses refute without its Off cell, and the runner checks more of each cell before buying the next.
Amended again on 2026-12-13, still before any run, after the 2026-12-12 capacity session: the cell is now sampled inside the cluster, every file comes off the collector by a verified copy, and the void and stop rules that follow from both are written out below.
Status: **registered, not run.**
It runs only as one phase of the combined paid session the owner approved on 2026-12-12, and adds no cell to it.
Every rule below is fixed before the run; the scorer, `hack/eks-serve/holdcap-study/score_reproduce.py`, applies them to the raw rows and nothing else.

**Study ID:** `holdcap-reproduce-2026-12-13` (`internal/bench/study.go`, `StudyHoldCapReproduce`); every raw row and sender record is stamped with it.

## Why this study

Five product sessions and the 2026-12-11 session put HoldCap's premium TTFT p99 at 410.8 to 476.2 ms on one shared A10G (17 cells, engine-token definition), and the bound Off at 1,461.7 to 1,515.9 ms (13 cells) ([results](../../../results/2026-12-09-holdcap-eks-repeat/README.md)).
Two weaknesses remain:

1. The 2026-12-11 SLO line, 600 ms, was drawn 123.8 ms above the cells it was fitted to, so meeting it tests little ([results](../../../results/2026-12-12-gpu-hours-saved/README.md#how-to-read-the-600-ms-line)).
2. Only two of five product sessions reached a verdict; the three others failed for apparatus reasons now diagnosed (a client-frame definition, a replaced GPU node, a sampler gap), not for anything HoldCap did.

This study asks, on a new instance in a new session, with the definitions and runner fixed since: does the shared card under HoldCap stay inside a line fitted to **other** data, and does it stay at most half of the same card's Off?
It replays the same three frozen traces as every earlier session, so it tests another execution of an established workload, not unseen traffic.

## Relation to the 2026-12-12 capacity study

This is a separate study with its own verdict.
It does not complete, resume or re-score the [2026-12-12 capacity study](2026-12-12-holdcap-capacity-registration.md), which stopped in block 853 and stays **inconclusive** as its registration requires: its stop rules forbid a rerun of a failed cell and a second session under its approval.
None of this study's rows are pooled with that study's, and the capacity rule is not applied to them.
That session's scored rows informed only the measurement path below, not any line, arm or prediction here; the lines were fixed on 2026-12-12 before its rows were read.

## Arms and order

| Arm (combined.py shows it as) | Engine admission | What is replayed |
|---|---|---|
| **HoldCap** (Shared) | `HoldCap` (`maxHold: 25s`, engine `long_prefill_token_threshold: 384`) | the block's full frozen trace, both tenants on one engine |
| **Off** (SharedOff) | `Off` (tier bound, as on every rendered engine since #365) | the same trace on the same card |

Three blocks (851, 852, 853), six cells, each on a fresh engine, in the order `sha256("<seed>/<arm>")` ascending (`lib.sh`, `holdcap_registered_order`).
Named by mode, as the product study's arms were, that order runs Off first in block 851 and HoldCap first in blocks 852 and 853, so position within a block cannot stand in for the arm.

## Lines, fixed now

Per block:

- **R1:** the HoldCap cell meets the 2026-12-11 SLO: premium TTFT p99 at most 600 ms with at least 99.5% served, and at least 99% of contender requests served within 25 s, by the engine-token definition (`score_saved.py`).
- **R2:** the HoldCap cell's premium TTFT p99 is at most **541.7 ms**.
  This is the highest 1x Shared p99 of the 2026-12-11 session (446.0 ms, block 852), which the 600 ms line was not fitted to, plus twice the largest per-block session-to-session range of HoldCap p99 across the five bound-Off product sessions (47.8 ms, block 852).
  `combined.py` derives it from the committed archives, and `test_score_reproduce.py` fails if that derivation and this number ever differ.
  The doubling is a chosen allowance, not a confidence bound; it lets HoldCap be about 21% slower than the 2026-12-11 maximum.
  It mixes card, day and software differences, and is a falsification line for HoldCap's margin, not a product SLO.
- **R3:** the HoldCap cell's premium p99 is at most **0.5** of the Off cell's.
  The 13 same-session pairs of the earlier sessions gave 0.280 to 0.297; 0.5 is between that and no effect.
  At the Off latency seen so far R2 already implies R3; R3 is the stricter line only if Off's p99 falls below 1,083.4 ms.
  The Off p99 must be finite and positive with at least 99.5% of its premium requests served; otherwise R3 cannot be read, because a failed Off would make any finite HoldCap p99 look like an improvement.

R1 and R2 read only the HoldCap cell, so a valid HoldCap cell that misses either refutes the block whether or not its Off cell is usable; only R3 needs the Off cell.

## How a cell is measured

On 2026-12-12 the capacity session's sampler read each tick's state from the operator's machine through the API server.
There 78 of 1,153 gateway-mode reads (each a `kubectl exec`) failed for their whole 4 s window and `get` reads took up to 21 s, which voided 7 of its 15 complete cells with no fault in what was measured, and one reset during a copy stopped the study.
So from this amendment on:

- **The sampler runs inside the collector Pod** (`benchharness holdcap-sample`), started in the same call that starts the replay, under a ServiceAccount that may only list Pods in the serving and gateway namespaces and get this study's InferenceDeployment.
  Every 5 s from the start of the previous tick (at least 1 s after its end) it reads, at once, the engine Pod, the gateway Pod, the InferenceDeployment's admission status and the gateway's mode metrics, each bounded at 4 s.
  It stamps each sample with the collector's clock, which is the clock the replay's rows carry, and stops one tick after the replay's exit file appears, or 300 s before the cell's end.
- **A read that fails is written as unreadable (`-`)**, as before, and counts against validity; a sample is never dropped for a failed read.
- **Every file comes off the collector by a verified copy:** rows, sender record, status, replay log, samples and read timings are each kept only when their sha256 equals the one the collector computes for its own file, with up to three attempts inside the cell's deadline; a copy that never matches is deleted, so no partial file is kept.
- **Calls that a reset could end are safe to repeat and are repeated:** the replay start (which makes a marker the first time, so a repeat launches nothing), the polls for the replay's end and the sampler's end, and each engine and gateway metrics page (three attempts, kept only from a read that exited 0 with content).

## Validity

Each cell must pass every check `score.py`'s `Cell` applies, with its engine mode as its arm, exactly as in the capacity study, including the capacity study's statement on HoldCap's own hold refusals of contender rows (counted as not served).
For the samples those checks are, unchanged: at least one sample inside the replay; no interval over 15 s, counting the replay's own start and end as edges; every sample inside the replay showing the arm's status mode, backend mode and process mode `off`; a status observed for the current generation; the engine and gateway Pods' UIDs and restart counts unchanged across the replay's samples; and the sampled engine being the cell's own.
So a cell is **void** if any of these fails, including through an unreadable sample, if any file it needs is missing or unreadable, or if `cell_check.py` refuses it for any other check its scorer applies.
A block is void if its HoldCap cell is missing, unscorable or invalid; if only its Off cell is, or R3's denominator is unusable, the block is void unless R1 or R2 failed.

## Verdict

- **not reproduced** if any block with a valid HoldCap cell fails R1 or R2, or any block with both cells valid fails R3, whatever else is missing;
- **reproduced** if all three blocks are valid and pass all three lines, and the cells ran in the registered order with a starting identity that names Argo revisions, node and Pods;
- **inconclusive** otherwise.

`score_reproduce.py` exits 0 only on "reproduced".

## Predictions, made now

All three lines hold in every block: the 17 earlier HoldCap cells sat at 410.8 to 476.2 ms and the 13 bound Off cells at 1,461.7 to 1,515.9 ms.
The prediction is published with the result, and a "not reproduced" is published as such, with the block and line that failed.

## Reported, not judged

Per cell: HTTP write-callback lateness beside scheduler dispatch lateness, served tokens a second and mean running and waiting from the engine's counters, preemptions and refusals, and the card's UUID, name and driver as the engine container reads them.
Per block: what HoldCap costs the contender, its served share and latency to last token under HoldCap beside the same under Off; the earlier product study judged that cost, and this study only shows it.
Per session, from `gpu_time.py`: the scale-request interval of the GPU group, replay seconds and engine-load seconds, and replay throughput per arm.
GPU utilisation is not recorded: the runner scrapes no DCGM exporter.

## Stop rules

- **Before purchase:** `TTL_MINUTES=260` exactly (six cells of 1,200 s with the session's waits: (12,000 + 3,600) / 60), card `g5.xlarge` in node group `gpu_single`, `MAX_SPOT_PRICE` at most $0.68, enforced by `hack/eks-gitops-session.sh` and tested in `hack/test/check-holdcap-session-budget.sh`.
- **During, before a cell's replay:** the runner stops the cell if the engine lands on another node than the study's, if either warm-up does not return the engine's full token count with one end of stream, or if the engine's arguments are not the measured set (HoldCap with the 384 cap, Off with none).
- **During, after a cell:** a change in the frozen identity stops the study, and so does a cell its study's own validity checks void (`cell_check.py`), since no later cell can then make the run count; a valid cell that misses a line is an outcome and stops nothing.
- Every call into the collector is bounded by what its cell has left, less 120 s for the failure export.
- A file that no attempt copies whole, a replay that cannot be started in three attempts, a metrics page no attempt reads, or a sampler that has not written its end within 15 polls of the replay's end (about 30 s) fails the cell, and a failed cell stops the study; what was measured is copied off first, by the same verified copy.
- When the study ends, by finishing or by a stop, the runner deletes the collector Pod and the sampler's Roles, and waits for the Pod to be gone, so nothing of it keeps a CPU after this phase.
- No cell is rerun, reordered or dropped after the fact.

## Cost

Unit prices as in the [capacity registration](2026-12-12-holdcap-capacity-registration.md#cost): g5.xlarge Spot at about $0.62 to $0.645 an hour, the cluster with its second t3.large at $0.364 an hour, NAT data at $0.059 a GB, 6.18 GiB of model per engine start (7 starts) and one 9.1 GiB image pull.

| Case | Card | Cluster | NAT | Total |
|---|---:|---:|---:|---:|
| Expected, alone: 6 cells of about 645 s plus 0.3 h, 1.38 h of card; 1.86 h of cluster as on 2026-12-09 | $0.89 | $0.68 | $3.32 | about $4.9 |
| Worst case, every wait at its limit: 12,000 s of card at $0.68; 300 min of cluster | $2.27 | $1.82 | $3.32 | $7.41 |
| Inside a combined session that already holds the cluster and the image, and runs 1.08 h longer for these 6 cells | $0.70 | $0.39 | $2.35 | about $3.4 |

These are estimates from list prices and earlier sessions, not a bill; the session's `instances.tsv` and Spot price history give what was paid.

## Commands

Kind rehearsal (free; one kind cluster per slot on this machine):

```
STUDY_ID=holdcap-reproduce-2026-12-13 hack/eks-serve/holdcap-study/rehearse-kind.sh
```

Paid session on its own (only after the owner approves it):

```
systemd-run --user --unit=holdcap-reproduce-1 -p KillMode=process --working-directory="$PWD" env SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=holdcap STUDY_ID=holdcap-reproduce-2026-12-13 TTL_MINUTES=260 MAX_SPOT_PRICE=0.68 hack/eks-gitops-session.sh
```

Run from a clean checkout of the commit to be recorded; the runner records the commit and the number of dirty files.

Inside a combined session, the session script above is a whole lifecycle of its own (it buys, runs one study and releases), so the combined session calls the runner directly instead, once its own lifecycle has bought one g5.xlarge in `gpu_single`, put this branch's serving bundle in force and passed serve-ready:

```
CONTEXT=<cluster context> EXDIR=<a directory of this phase's own, empty> STUDY_DEADLINE=<epoch seconds this phase must end by> TEARDOWN_RESERVE=600 STUDY_ID=holdcap-reproduce-2026-12-13 hack/eks-serve/holdcap-study/run.sh
```

The phase needs 6 × 1,200 s plus 600 s of `STUDY_DEADLINE` after its start, 130 minutes, and the combined session owns the budget, the card and the teardown.

Scoring and the combined table afterwards:

```
python3 hack/eks-serve/holdcap-study/score_reproduce.py <EXDIR>/holdcap-study
python3 hack/eks-serve/holdcap-study/combined.py <every session directory>
```

## What is not claimed

The claim after a "reproduced" is: **HoldCap's registered latency and completion margins held on three frozen traces on a new instance**, with the contender's cost reported beside it.

- **Not the gateway hold alone.** `HoldCap` here is the bundle of the gateway's serial prefill hold and the engine's 384-token prefill cap; Off has neither, so the study cannot say how much of the effect the cap alone would give.
  A cap-only arm needs an operator mode that does not exist yet and is not proposed here.
- **Not the earlier study's contender guarantees.** The product study also judged contender latency against Off, premium streaming gaps, refusals and preemptions; this study reports them and judges none.
- **Not a different physical card.** A new instance is not proof of new hardware; the card's UUID is recorded from this run on, and the earlier sessions' cards are unknown.
- **Not a rate.** One session, three traces, one card; "reproduced" adds one observation to five.
- **Not several gateway replicas**, another model or another load.
- **Not GPU utilisation or a dollar saving.**
