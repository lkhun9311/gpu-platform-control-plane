# Registration: do HoldCap's registered latency and completion margins on one shared A10G hold on a new instance, against lines fixed from other sessions

Written 2026-12-12, before any card was bought for it and before the 2026-12-12 capacity session's rows were read.
Amended the same day, still before any run, after a review of the finished cell: the arms are named by mode so their order is mixed, a HoldCap cell's own misses refute without its Off cell, and the runner checks more of each cell before buying the next.
Amended again on 2026-12-13, still before any run, after the 2026-12-12 capacity session: the cell is now sampled inside the cluster, every file comes off the collector by a verified copy, and the void and stop rules that follow from both are written out below.
Amended a third time on 2026-12-13, still before any run, after an independent adversarial review: latencies and dispatch are read from the replay's monotonic clock, every sampled Pod field must be readable and the gateway must be the frozen one, the sampler's reads are retried and checked before the replay, the failure export has its own budget and a salvage, a stop still scores the completed cells, more is reported beside the verdict, and the claim, the cost and the earlier attempts are stated more narrowly below.
Amended a fourth time on 2026-12-13, still before any run, on the owner's direction that the evidence must not rest on one card or one repetition: the study is now **thirty-five independent sessions**, each on its own fresh g5.xlarge Spot instance, with a registered reliability verdict across them (`reliability.py`, "Reliability across sessions" below); each session's own verdict is unchanged.
Status: **registered, not run.**
It runs as thirty-five paid sessions of its own, each a whole lifecycle of `hack/eks-gitops-session.sh`, Spot only; it is no longer a phase of the combined session.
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

Every latency in these lines, and each request's dispatch lateness, is read from the replay's monotonic clock (`clock` on each row, `internal/bench/clock.go`): premium TTFT is `firstContentNanos − intendedNanos`, a contender's latency `lastContentNanos − intendedNanos`, dispatch `sendNanos − intendedNanos`.
A wall-clock step during the replay moves the Unix stamps and not the elapsed time, so the Unix stamps decide nothing here.
A served row without that clock, or whose clock counts from another origin or places its intended instant away from the trace's offset, makes its cell unscorable rather than being read from the wall.
The last-content time also scores a contender whose whole answer arrived in one content frame, which has no gaps to add up.
The earlier studies keep the wall-clock reading they were scored with.
The change does not move R2's derivation: every December archive carries the clock, and on all 14 of their HoldCap and Shared cells the two readings give the same p99 to 0.1 ms, including the 446.0 ms base and the 428.4 and 476.2 ms ends of the 47.8 ms range; the bound-Off October session has no clock, and none of its cells is an end of that largest range.

R1 and R2 read only the HoldCap cell, so a valid HoldCap cell that misses either refutes the block whether or not its Off cell is usable; only R3 needs the Off cell.

## How a cell is measured

On 2026-12-12 the capacity session's sampler read each tick's state from the operator's machine through the API server.
There 78 of 1,153 gateway-mode reads (each a `kubectl exec`) failed for their whole 4 s window and `get` reads took up to 21 s, which voided 7 of its 15 complete cells with no fault in what was measured, and one reset during a copy stopped the study.
So from this amendment on:

- **The sampler runs inside the collector Pod** (`benchharness holdcap-sample`), started in the same call that starts the replay, under a ServiceAccount that may only list Pods in the serving and gateway namespaces and get this study's InferenceDeployment.
  Every 5 s from the start of the previous tick (at least 1 s after its end) it reads, at once, the engine Pod, the gateway Pod, the InferenceDeployment's admission status and the gateway's mode metrics, each bounded at 4 s.
  It stamps each sample with the collector's clock, which is the clock the replay's rows carry, and stops one tick after the replay's exit file appears, or 300 s before the cell's end.
- **Before the replay is started**, the sampler makes one tick's four reads from the collector (`holdcap-sample --check`); if any cannot be made in three attempts the cell fails there, before the replay is bought, instead of every sample of it being unreadable afterwards.
- **A read that fails is retried inside its 4 s bound** (every 0.5 s); only a read that has not answered by then is written as unreadable (`-`), as before, and counts against validity; a sample is never dropped for a failed read.
- **Every file comes off the collector by a verified copy:** rows, sender record, status, replay log, samples and read timings are each kept only when their sha256 equals the one the collector computes for its own file, with up to three attempts inside the cell's deadline, each cut off after 90 s so one stalled stream cannot take the others' time; a copy that never matches is deleted, so no partial file is kept.
  The rows, sender record, status and samples are copied before the logs.
  A failed cell's recovery copy runs to the cell's deadline or 120 s from the failure, whichever is later, so a normal export that ran the deadline out still leaves the recovery its time.
  If the recovery still cannot copy every file, the collector's whole study directory is streamed to `collector-salvage.tar` on the operator's disk before the collector and its `emptyDir` are deleted, within 180 s, and kept only if every file in it matches the collector's own sha256 manifest; a salvage that fails is named in `RELEASE-INCOMPLETE`.
  The salvage is evidence for a reader; the scorer does not read it, so a cell whose files came back only in it is still void.
- **Calls that a reset could end are safe to repeat and are repeated:** the replay start (which makes a marker the first time, so a repeat launches nothing), the polls for the replay's end and the sampler's end, and each engine and gateway metrics page (three attempts, kept only from a read that exited 0 with content).

## Validity

Each cell must pass every check `score.py`'s `Cell` applies, with its engine mode as its arm, exactly as in the capacity study, including the capacity study's statement on HoldCap's own hold refusals of contender rows (counted as not served).
For the samples those checks are, unchanged: at least one sample inside the replay; no interval over 15 s, counting the replay's own start and end as edges; every sample inside the replay showing the arm's status mode, backend mode and process mode `off`; a status observed for the current generation; the engine and gateway Pods' UIDs and restart counts unchanged across the replay's samples; and the sampled engine being the cell's own.
Added on 2026-12-13: every sample inside the replay must have all four Pod fields readable, since a field unreadable in every sample equals itself and would otherwise pass as unchanged, and the sampled gateway's UID and restart count must be those `identity-start.json` froze.
So a cell is **void** if any of these fails, including through an unreadable sample, if any file it needs is missing or unreadable, or if `cell_check.py` refuses it for any other check its scorer applies.
A block is void if its HoldCap cell is missing, unscorable or invalid; if only its Off cell is, or R3's denominator is unusable, the block is void unless R1 or R2 failed.

## Verdict

- **not reproduced** if any block with a valid HoldCap cell fails R1 or R2, or any block with both cells valid fails R3, whatever else is missing;
- **reproduced** if all three blocks are valid and pass all three lines, and the cells ran in the registered order with a starting identity that names Argo revisions, node and Pods;
- **inconclusive** otherwise.

`score_reproduce.py` exits 0 only on "reproduced".
This is each session's verdict; the study's headline is the reliability verdict below.

## Reliability across sessions

Requests inside one session share one card, one engine queue and one day, so their thousands are not independent replications, and the three blocks are three workloads, not three repeats.
The unit of replication is therefore the **session**: a fresh Spot instance bought, served, measured with the six cells above, and released.

- **Thirty-five sessions are registered**, run one after another by the queue runner, each from the same commit and command; every session launched under this registration is passed to `reliability.py`, a failed or stopped one included, and none is rerun or dropped.
  Each session must be its own instance: two sessions whose starting identity names one instance, or one run passed twice, make the set unreadable.
- Per session, the statistic is the **worst block**: the largest HoldCap premium p99 of its three blocks, and the largest HoldCap / Off ratio; a session is **complete** when all six cells are valid.
- **reliable** if all thirty-five sessions were passed, none is "not reproduced", at least thirty are complete, and over the complete sessions two one-sided normal tolerance bounds hold: mean + k × sd is at most **541.7 ms** for the worst-block p99 and at most **0.5** for the worst-block ratio.
  Each bound takes half of the claim's tail and half of its risk, 99.5% coverage at 97.5% confidence, with k the exact factor (3.464 at n = 35, 3.560 at n = 30); by the union bound the two together keep at least 99% of sessions under both lines with at least 95% confidence, which two bounds at 99% and 95% each would not.
  In words: with 95% confidence, at least 99% of fresh-instance sessions keep every block's HoldCap premium p99 within R2 and at most half of Off's.
- **not reliable** if any session is "not reproduced", or either bound is over its line.
- **inconclusive** otherwise (fewer than thirty complete, fewer than thirty-five sessions passed with no refutation, or two sessions on one instance).
- Reported beside it, distribution-free: the count of launched sessions that did not reproduce, an incomplete one counted as a failure, with its one-sided 95% Clopper-Pearson upper bound (0.082 after none of thirty-five), and the number of distinct card UUIDs, since Spot may hand the same physical card to two sessions.

**Why thirty-five.** The six earlier sessions with HoldCap cells under a bound Off, those of 2026-10-21, 2026-12-07 (two), 2026-12-08, 2026-12-09 and 2026-12-11 (the second of 2026-12-07 has two of its three blocks), put the worst-block p99 at a mean of 447.1 ms and a standard deviation of 15.4 ms.
A simulation of the joint rule (20,000 normal draws per case) gives its power to return "reliable" when HoldCap is as before: at 15.4 ms of spread, 1.000 from twenty sessions up; at 20 ms, 0.872 with twenty, 0.979 with thirty and 0.993 with thirty-five; at 25 ms and a mean of 455 ms, 0.533 with thirty-five.
Thirty-five is the smallest count tried that keeps the power at or above 0.99 when the spread is a third wider than the six sessions showed; the ratio's spread is so small (0.280 to 0.297 over 13 earlier pairs) that its bound costs no power.
The tolerance bounds assume a normal spread of sessions, which six earlier values cannot test, so the ordered thirty-five values are published with them.
Thirty-five sessions in sequence take about 140 to 152 hours of calendar time at 4.0 to 4.33 hours each; the session script refuses a second cluster, so they cannot run side by side without a harness change this registration does not make.

## Predictions, made now

All three lines hold in every block: the 17 earlier HoldCap cells sat at 410.8 to 476.2 ms and the 13 bound Off cells at 1,461.7 to 1,515.9 ms.
The prediction is published with the result, and a "not reproduced" is published as such, with the block and line that failed.

## Reported, not judged

Per cell: HTTP write-callback lateness beside scheduler dispatch lateness, served tokens a second and mean running and waiting from the engine's counters, preemptions and refusals, and the card's UUID, name and driver as the engine container reads them.
Per block: what HoldCap costs the contender, its served share and latency to last token under HoldCap beside the same under Off; the earlier product study judged that cost, and this study only shows it.
Per block, also: the earlier product study's bounds, premium content-event gap p99 HoldCap / Off against its 1.25 and contender p50 HoldCap / Off against its 1.5 with HoldCap's contender p95 against 25 s, and whether the Off cell itself meets the 2026-12-11 SLO, since R3 is relative and does not say Off missed it.
Per cell, whether valid or not: the premium and contender requests the service did not serve, by cause (HTTP status, error kind, unterminated stream, short output).
These sit beside validity and do not change the verdict's precedence: a HoldCap cell voided as invalid is not scored for R1, so a reproduction is conditional on the service running uninterrupted and fully identified, and the failures such a cell observed are published beside the void.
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

The worst case above prices the registered waits; the session's backstops can run longer.
The card can run to its AWS-side deadline, TTL − 5 − 10 = 245 minutes at $0.68 ($2.78); the cluster to its reaper, TTL + 55 = 315 minutes at $0.367 an hour with the NAT hour ($1.93); with the same NAT data ($3.32) that is **$8.03 a session**.
A Spot interruption can start a replacement that pulls the image and the model again, up to another $0.97 of NAT data, so a session's exposure is **about $9.00**.

| Thirty-five sessions | Total |
|---|---:|
| Expected, at about $4.9 a session | about $172 |
| Registered waits at their limits, $7.41 a session | $259.35 |
| Backstops with a replacement pull in every session, $9.00 a session | $315.00 |

These are estimates from list prices and earlier sessions, not a bill; each session's `instances.tsv`, Spot price history and the NAT data processing in the bill give what was paid, and a scale-request interval is not a measured GPU-hour.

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

The thirty-five sessions are thirty-five such lifecycles in sequence, one queue row each; a row differs from the others only in `HOLDCAP_RELIABILITY_SESSION=<k>`, which nothing reads but which keeps each approved row distinct.

Inside a combined session, the session script above is a whole lifecycle of its own (it buys, runs one study and releases), so the combined session calls the runner directly instead, once its own lifecycle has bought one g5.xlarge in `gpu_single`, put this branch's serving bundle in force and passed serve-ready:

```
CONTEXT=<cluster context> EXDIR=<a directory of this phase's own, empty> STUDY_DEADLINE=<epoch seconds this phase must end by> TEARDOWN_RESERVE=600 STUDY_ID=holdcap-reproduce-2026-12-13 hack/eks-serve/holdcap-study/run.sh
```

The phase needs 6 × 1,200 s plus 600 s of `STUDY_DEADLINE` after its start, 130 minutes, and the combined session owns the budget, the card and the teardown.

Scoring, the reliability verdict over all thirty-five sessions, and the combined table afterwards:

```
python3 hack/eks-serve/holdcap-study/score_reproduce.py <EXDIR>/holdcap-study
python3 hack/eks-serve/holdcap-study/reliability.py <every session directory launched under this registration>
python3 hack/eks-serve/holdcap-study/combined.py <every session directory>
```

## Earlier attempts, all counted

Every earlier attempt at this result is listed, including those that never reached a replay, so the sessions above are not read as the first try.

| Attempt | What ended it | Kind | What changed since, and what did not |
|---|---|---|---|
| 2026-10-15, first product run | premium request 657 got HTTP 502 after an upstream connection reset | a service failure | the gateway now expires idle connections before the engine's keep-alive; the acceptance rule now tolerates the registered share of failures instead of none, so a pass here is not the original zero-refusal guarantee |
| 2026-10-15, second product run | block 852 contender p50 7,034 ms against Off's 4,673 ms, over the registered ratio | a guardrail failure, recorded as failed | Off now binds priority by tier, which changes the comparator, and this study reports the contender ratio without judging it; the failure stands as it was |
| December, before the split repeat | a local session killed, and a collector that never became Ready | apparatus, before any replay | another CPU node and a persistent unit; the collector's readiness is still a paid-stage dependency, and these attempts' own logs were not kept |
| 2026-12-07, split session 1 | 64 engine-complete responses a content frame short read as unserved | a definition failure | served is now the engine's token count, and a single content frame is scored from the clock |
| 2026-12-07, split session 2 | the GPU node was replaced during 852-Off; three instances terminated | an aborted acquisition | the runner now stops at a node change before buying the rest; a replacement is still not survivable, and Spot interruption against rebalance was not established |
| 2026-12-08, split session 3 | samples 15.2 s apart in 851-HoldCap | a sampler scheduling failure | sampling now runs inside the cluster with retried reads and a readiness check |
| 2026-12-12, capacity session | 7 of 15 complete cells void from 78 failed gateway-mode reads, then a copy-stream reset stopped it | apparatus | in-cluster sampling, verified copies, capped attempts, a separate failure-export budget and a salvage |

## What is not claimed

The claim after "reliable" is: **with 95% confidence, at least 99% of fresh g5.xlarge Spot sessions keep HoldCap's premium p99 within 541.7 ms and at most half of Off's on all three frozen traces**, with the contender's cost, the earlier guardrails and Off's own SLO attainment reported beside it.
One session's "reproduced" says only that the registered margins held on three frozen traces on that instance.

- **Not the gateway hold alone.** `HoldCap` here is the bundle of the gateway's serial prefill hold and the engine's 384-token prefill cap; Off has neither, so the study cannot say how much of the effect the cap alone would give.
  A cap-only arm needs an operator mode that does not exist yet and is not proposed here.
- **Not the earlier study's contender guarantees.** The product study also judged contender latency against Off, premium streaming gaps, refusals and preemptions; this study reports them and judges none.
  So the claim is about the HoldCap bundle against Off, and Off's own SLO attainment is published so a reader can see whether Off missed the SLO at all.
- **Not distinct physical cards by construction.** A new instance is not proof of new hardware; each cell records its card's UUID, and the number of distinct cards is published with the verdict.
- **Not reliability beyond what the bound states.** The tolerance bound assumes sessions spread normally; thirty-five values can show a gross departure but cannot prove the shape, so they are published in order.
  The sessions run on consecutive days in one region; a slower region, another quarter's Spot fleet or another driver is outside them.
- **Not delivered-load equivalence.** The arms replay the same schedule and dispatch is checked against it, but time inside the HTTP client is not, and on 2026-12-11 requests dispatched 4 ms late had their write callback 53 ms late; the write-callback lateness is reported per cell, and the sampler shares the collector's CPU with the replay, so an admission cause is not attributed to every millisecond of difference.
- **Not capacity, a load ladder, overload or unseen traffic.** Every session replays the same three frozen traces at about 9.6 to 9.9 requests a second.
- **Not service through an interruption.** A HoldCap cell voided by a restart, a replaced node or an unidentified response is not scored for R1, so the claim is conditional on uninterrupted, fully identified operation; the service failures such a cell saw are published beside the void.
- **Not several gateway replicas**, another model or another load.
- **Not GPU utilisation or a dollar saving.**
