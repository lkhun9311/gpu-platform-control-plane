# Registration: how much load one shared A10G carries under HoldCap, against the same card without it

Written 2026-12-12, before any card was bought for it.
Status: **registered, not run.**
The owner approved one paid Spot session for this study on 2026-12-12 with a cap of **$20 in total**, on g5.xlarge (one A10G) on EKS.
Every rule below is fixed before the run; the scorer, `hack/eks-serve/holdcap-study/score_capacity.py`, applies them to the raw rows and nothing else.

**Study ID:** `holdcap-capacity-2026-12-12` (`internal/bench/study.go`, `StudyHoldCapCapacity`); every raw row and sender record is stamped with it.

## The question

The 2026-12-11 session ([registration](2026-12-12-gpu-hours-saved-registration.md), [results](../../../results/2026-12-12-gpu-hours-saved/README.md)) showed two tenants sharing one A10G under `HoldCap` inside the registered SLO, once, at one load.
It left three things open, and this study measures all three in one session on one card:

1. **Repeatability:** the shared card's 1x result was one observation per trace.
2. **Whether HoldCap is what makes sharing work:** that the same card without admission (`Off`) misses the SLO rests on earlier sessions' `Off` cells, not on a measurement beside the `HoldCap` one.
3. **The limit:** at 1x the shared premium TTFT p99 was 415 to 446 ms against a 600 ms line; what happens at more load was never measured.

The headline this design can support has the form: **one A10G sustains N req/s for two tenants inside the SLO with HoldCap, and M without, in k of 3 repetitions**, where N and M are rungs of the ladder below, each a bracket or a bound, not a point.

## Arms, rungs and repetitions

Each **block** replays one of the three frozen traces (851, 852, 853), and the three blocks are the **three repetitions** of every arm at every rung.
Each block runs seven cells:

| Arm | Engine admission | What is replayed | 1x | 1.5x |
|---|---|---|---|---|
| **Shared** | `HoldCap` (`maxHold: 25s`, engine `long_prefill_token_threshold: 384`) | the block's full trace, both tenants on one engine | yes | yes |
| **SharedOff** | `Off` | the same full trace on the same card, no admission between the tenants | yes | yes |
| **DedicatedPremium** | `Off` | the trace cut to the premium tenant's rows | yes | no |
| **DedicatedContender** | `Off` | the trace cut to the contender's rows | yes | yes |

Arms at 1.5x carry the suffix `-x150` (`Shared-x150`, `SharedOff-x150`, `DedicatedContender-x150`), 21 cells in all.
`Shared`, `DedicatedPremium` and `DedicatedContender` at 1x are the 2026-12-11 cells, unchanged.
`SharedOff` is the in-session control: the same card, trace and engine, with the gateway's admission off and the tier still bound as it is on every rendered engine since #365.
The dedicated arms are the reference: each tenant alone on a card of the same type, measured one after the other on this card, as on 2026-12-11 and under the same assumption that one gateway replica serving one tenant is not what limits it.

**Why these rungs and not more.**
The design asked for in review was four rungs (1x, 1.25x, 1.5x, 2x), each with the shared `HoldCap` arm, the shared `Off` arm and the solo pair, in three repetitions: 48 cells, a worst case of $38.86 (section "Cost").
Two full rungs, 24 cells, are $21.11 in the worst case, over the cap.
So the shared arms and the repetitions are kept whole, the solo premium is dropped at 1.5x, and the ladder has two rungs: 21 cells, $18.89 in the worst case.
What each cut costs in meaning is in "What is not claimed".

**Why 1.5x is the second rung.**
Under `HoldCap` the gateway lets one contender prefill run at a time, so the contenders form a single queue whose service time is about one prefill.
On 2026-12-11 the shortest shared contender TTFT, which bounds that prefill from above, was 1,440, 1,456 and 1,429 ms in blocks 851, 852 and 853, against 0.443, 0.553 and 0.441 contender requests a second (each block's count over its last offset, 419.9 s).
Their product, the share of time that queue is busy, is at most 0.64, 0.80 and 0.63 at 1x; it is 0.96, 1.21 and 0.94 at 1.5x and 0.80, 1.01 and 0.79 at 1.25x.
1.5x is therefore the lowest rung at which every block's contender queue is predicted near or past saturation, so a break there is likely and the limit is bracketed between the rungs; 1.25x would be a coin toss whose "held" would bound nothing above.
The same estimate puts the dedicated contender at 1.5x, from its 1,124 to 1,125 ms shortest TTFT, at 0.75, 0.93 and 0.74, so the reference is predicted to hold there, with block 852 near its edge.

**Why no rung below 1x for `Off`.**
In `Off` a premium request that arrives during a contender's unchunked prefill (about 1.12 s) waits for the rest of it, so it misses 600 ms when it arrives in the prefill's first ~0.52 s.
The share of premium requests that do is about the contender rate times 0.52 s, 0.23 to 0.29 at 1x, and the p99 stays above 600 ms until that share is under 1%, at about 0.019 contender requests a second, one twenty-third of the 1x rate.
That is a model estimate, not a measurement, and it says no rung this budget could buy would find `Off`'s limit; `SharedOff` is measured at both rungs instead, so `Off`'s outcome is in-session, and its limit is reported as a bound.

## Load scaling

A rung at k times the load replays the **same rows** with every offset divided by k.
`scale_traces.py` writes `trace-off-<i>-x150.jsonl` as every line of the frozen `trace-off-<i>.jsonl`, in order, with `offsetMs` replaced by `offsetMs * 100 // 150` and every other byte unchanged, and `trace-contender-<i>-x150.jsonl` as that scaled trace cut to the contender's rows, as `derive_traces.py` cuts the 1x one.
So every request's index, tenant, prompt length, output limit and frozen token count, and each tenant's request count, are the 1x cell's; only the instants move closer together, and rounding down keeps them in order.
Each cell therefore judges the same number of requests at both rungs, so the SLO's allowances (about 39 premium requests above the p99, about 19 premium failures, 1 or 2 contender misses per block) are the same counts at both.
A scaled block lasts 279.9 s instead of 419.9 s.

Offered rate is defined as a trace's request count over its last offset:

| Block | 1x, all requests | 1x, contender | 1.5x, all requests | 1.5x, contender |
|---|---:|---:|---:|---:|
| 851 | 9.57 req/s | 0.443 req/s | 14.36 req/s | 0.664 req/s |
| 852 | 9.87 req/s | 0.553 req/s | 14.80 req/s | 0.829 req/s |
| 853 | 9.77 req/s | 0.441 req/s | 14.65 req/s | 0.661 req/s |

The scaled traces' checksums are frozen here and in `hack/eks-serve/holdcap-study/capacity/scaled-traces.sha256`; the runner derives them again and stops if any differs, and the scorer derives them again from the frozen full traces before it reads a row.
The 1x dedicated traces are the 2026-12-11 ones, checked against `saved/derived-traces.sha256`.

| Scaled trace | Rows | sha256 |
|---|---:|---|
| `trace-off-1-x150.jsonl` | 4,019 | `fb7d851f854d62e2da972812724c97c424ab1e67a7b1532042c08234317f852f` |
| `trace-off-2-x150.jsonl` | 4,143 | `71cd370e65967b2127eff15f6b8dc4158c7d1b39707a3773567f627cab8384d0` |
| `trace-off-3-x150.jsonl` | 4,102 | `c5178d1e4ac7c8da275baf8e644359b72284bd9df0d8c56055eb142dc77cf269` |
| `trace-contender-1-x150.jsonl` | 186 | `b6410501d5c7d3a6e41183bcf15748f841df78fd97f16e8141b40d21b5b86473` |
| `trace-contender-2-x150.jsonl` | 232 | `07d4cdd43fd7bf97fe4f00451b615add2edd24e5bbc6b1f082abd1cc2e127fed` |
| `trace-contender-3-x150.jsonl` | 185 | `2f558d59c1527f5de6a1cc4d70ab34ef4ca05a80e7a726519d9bc73d2dbdca27` |

## Order

Block by block, 851 then 852 then 853; within a block the seven arms in `sha256("<seed>/<arm>")` ascending, as every hold-cap study fixed its order:

| Block | Cells in order |
|---|---|
| 851 | DedicatedContender-x150, SharedOff, DedicatedContender, DedicatedPremium, Shared-x150, SharedOff-x150, Shared |
| 852 | SharedOff-x150, DedicatedContender-x150, Shared-x150, SharedOff, DedicatedContender, DedicatedPremium, Shared |
| 853 | Shared-x150, DedicatedPremium, SharedOff, DedicatedContender-x150, Shared, DedicatedContender, SharedOff-x150 |

Within a block the order is randomised, so neither arm nor rung is tied to a position in the block; across blocks it is fixed, so a Spot reclaim loses whole later repetitions rather than a rung, and every finished block is one complete repetition of every arm.
The runner refuses to start if the order it computes differs from this table (`lib.sh`, `holdcap_registered_order`), and the scorer refuses a run whose cells started in another order.

## The SLO, per tenant, fixed before this data

Unchanged from the [2026-12-11 registration](2026-12-12-gpu-hours-saved-registration.md#the-slo-per-tenant), which fixed it before that session's rows existed, and read by `score_capacity.py` from `score_saved.py` rather than copied:

- **Premium:** TTFT p99 **at most 600 ms**, and at least **99.5%** of premium requests served.
- **Contender:** at least **99%** of contender requests served **within 25 s** of their scheduled instant, to the last content event.

"Served", "premium TTFT", "contender latency" and the nearest-rank quantiles are that registration's definitions, word for word.
A shared cell **meets** the SLO when both tenants meet their lines; a dedicated cell when its one tenant does.

## Validity

Each cell must pass every check `score.py`'s `Cell` applies, with the cell's engine mode as its arm, exactly as on 2026-12-11: the rows against the cell's trace, the stamps, the sums, the sender, the samples, the cap (384 under `HoldCap`, none under `Off`), the engine priority and admission reason on every answered row, the drain, scheduler dispatch lateness (none over 50 ms, at most 0.1% of premium requests over 13 ms), one `InferenceDeployment` in `serve-a`, and the frozen identity.

**One statement, made here before any row exists, about refusals.**
The 2026-12-11 registration counts refusals through "served".
Under `HoldCap` the gateway refuses a contender it has held for `maxHold` (`serial_prefill_hold_timeout`, HTTP 429), or one it cannot hold at all (`hold_full` or `hold_tenant_full`, HTTP 503), before any engine priority is bound (`internal/gateway/serialprefill.go`, `holdbudget.go`, `server.go`).
Such a row carries no engine priority and no admitted reason, so the priority and reason checks, read literally, would void the cell instead of counting the row as not served, and a rung that broke by refusing contenders would read as unmeasured.
No 2026-12-11 cell had a refusal, so the two readings never differed there.
In this study, and only for contender rows of `HoldCap` cells, a refusal with one of those three reasons is judged as not served and is exempt from the two checks; every admitted row is still checked, a refusal for any other reason still voids the cell, and a hold refusal in an `Off` cell or for a premium request voids it too (`score.py`, `Cell.tolerated`; tests in `test_score_capacity.py`).

A cell is **void** when any check fails or its figures cannot be read.

## The capacity rule

For each shared arm, `HoldCap` (`Shared`) and `Off` (`SharedOff`), and each rung:

- the rung is **broken** if any valid cell of the three missed the SLO;
- **held** if all three cells are valid and met it;
- **undetermined** otherwise.

A valid miss breaks a rung whatever the other blocks show, because a card that missed the SLO on one repetition does not sustain that load.

Then, per arm, in this order:

- **held at every rung through 1.5x**, so its limit is above the ladder, if both rungs held;
- **held at 1x and broke at 1.5x**, so its limit lies between them, if 1x held and 1.5x broke;
- **broke at 1x**, so its limit is below the ladder, if 1x broke;
- otherwise **undetermined**, with the reason (a broken 1.5x above an undetermined 1x, or no rung broken and not both held).

The session's verdict is **determined** when both arms' statements are determined and **inconclusive** otherwise; it is also inconclusive, whatever the cells show, if a cell outside the registration exists, the cells ran in another order, or the starting identity names no Argo revisions, node or Pods.
`score_capacity.py` exits 0 on "determined" and 1 on "inconclusive".

**The dedicated reference** at a rung holds if every dedicated cell measured there is valid and met its tenant's line; at 1.5x only the contender alone is measured, and the scorer says so.
A shared rung that broke while its reference also broke says the load is past what a dedicated card sustains, not that sharing failed; both are printed side by side and the capacity rule does not read the reference.
**GPUs allocated at equal SLO attainment: shared 1, dedicated 2** is printed for a rung only when the shared `HoldCap` rung and its full dedicated reference both held, which this design can show at 1x only; it is a count of cards, not a rate, a utilisation or a saving.

**Repetitions.** Each arm's rung line says how many of the three repetitions met the SLO ("met in k of 3").
The 2026-12-11 cells are cited beside them in the results, never pooled.

## Predictions, made now, and what would refute them

| Arm | Predicted | Basis | Refuted by |
|---|---|---|---|
| `HoldCap` at 1x | held, met in 3 of 3 | 2026-12-11 and the 14 earlier `HoldCap` cells: premium p99 410.8 to 476.2 ms, slowest contender 19.8 s | any valid 1x `Shared` cell missing the SLO |
| `HoldCap` at 1.5x | broken | contender queue at 0.94 to 1.21 of saturation, section "Arms" | all three `Shared-x150` cells valid and met |
| `Off` at 1x | broken, met in 0 of 3 | the 13 earlier `Off` cells: premium p99 1,461.7 to 1,515.9 ms | any valid 1x `SharedOff` cell meeting the SLO |
| `Off` at 1.5x | broken | more load than a rung that breaks | a valid `SharedOff-x150` cell meeting the SLO |
| Dedicated, 1x | held | 2026-12-11: premium p99 59.1 to 64.8 ms, contender max 9.5 s | any valid 1x dedicated cell missing its line |
| Dedicated contender, 1.5x | held, block 852 closest to its edge | contender alone at 0.74 to 0.93 of saturation | any valid `DedicatedContender-x150` cell missing its line |

If all hold, the headline is: **one A10G kept both tenants inside the SLO at 9.6 to 9.9 req/s with HoldCap in 3 of 3 repetitions, and not without it in any; with HoldCap its limit lies below 14.4 to 14.8 req/s.**
Any refutation is published as such, with the rung and arm that refuted it.

## Reported, not judged

Per cell, after the verdict, under "reported, not judged":

- **Served tokens a second**, generated and prompt, from the engine's `vllm:generation_tokens_total` and `vllm:prompt_tokens_total` before and after the replay, over the replay window (the first row's replay origin to the last row's return).
- **Mean running and mean waiting**, the change in `vllm:request_inference_time_seconds_sum` and `vllm:request_queue_time_seconds_sum` over the same window, which by Little's law are the time-averaged numbers of requests running and waiting.
  The engine's running and waiting gauges are read only before and after the replay, where the drain makes both zero, so they are not used.
- **GPU utilisation is not recorded**: the study's runner scrapes no DCGM exporter, and adding one would change the apparatus, so the scorer prints that it is absent.
- Preemptions, refusals and how many of them were `HoldCap`'s own hold refusals.
- The HTTP write-callback lateness line `score.py` prints for every cell since 2026-12-12, with the registered scheduler dispatch lateness beside it.
- The contender's p50 and p95 latency to its last token, in each cell's SLO line.

## Stop rules

- **Before purchase:** the session refuses unless `TTL_MINUTES=560` exactly, the card is `g5.xlarge`, and `MAX_SPOT_PRICE` is at most **$0.68** (the default for this study); at purchase it refuses if the Spot price exceeds $0.68 in **any** zone of ap-northeast-2, and the credential must outlive the TTL plus the 40-minute destroy, 600 minutes, so a sign-in just before the start is needed (role credentials last 12 hours).
  The nightly destroy workflow must be disabled or more than two hours away from the session.
- **During:** the first failed cell stops the study (no retry in the session); a cell is not started unless its 1,200 s and the 600 s teardown reserve fit before the card's deadline; a change in the frozen identity stops it.
  A missed SLO is an outcome, not a failure, and stops nothing.
  A Spot interruption ends the session; the cells already written are kept and scored, and the rungs they leave short are undetermined.
- **No cell is rerun, reordered or dropped** after the fact, and no rule here is changed after any row exists.
  A second session, after an inconclusive or stopped one, is not covered by the approval and needs the owner again.

## What would void the run

- `study-id.txt` naming another study, or a starting identity that names no Argo revisions, node or Pods: inconclusive as a whole.
- A cell outside the 21 registered, or cells started in another order: inconclusive as a whole.
- A trace that does not derive to its frozen sum: the runner stops before the first cell, and the scorer refuses to read the run.
- A cell that fails any validity check is void, and its rung is undetermined unless another valid cell of it missed.
- A run from a dirty checkout is recorded with its dirty-file count; the results must say so, and a scorer that is not any committed version is not the registered one.

## Cost

Method and unit prices as in the [2026-12-11 registration](2026-12-12-gpu-hours-saved-registration.md#cost): the card at the Spot price, the cluster with its second t3.large at $0.364 an hour, NAT data processing at $0.059 a GB, 6.18 GiB of model download per engine start and one 9.1 GiB engine image pull per session.
This session starts the engine 22 times: `serve-ready` and the 21 cells.
The Spot price across the three zones on 2026-12-11 was $0.6066 to $0.6349 an hour.

**The TTL.**
The session's `SERVE_BUDGET` for 21 cells of 1,200 s is 900 + 600 + 1,500 + 900 + 21 × 1,200 + 600 + 300 = 30,000 s, and the session requires `TTL_MINUTES × 60` to cover it plus an hour for the build and destroy: (30,000 + 3,600) / 60 = **560 minutes**, which `lib.sh`'s `holdcap_max_ttl` also fixes as the most it may be.

**Worst case, every bounded wait at its limit:**

| Item | Basis | Cost |
|---|---|---:|
| Card | `SERVE_BUDGET` 30,000 s (8.33 h) at the $0.68 gate | $5.67 |
| Cluster | to the TTL plus the destroy allowance, 560 + 40 = 600 min (10.0 h), at $0.364 | $3.64 |
| NAT data | 22 × 6.18 GiB + 9.1 GiB = 145.06 GiB (155.76 GB) at $0.059 | $9.19 |
| **Total** | | **$18.50** |

**Backstop case**, if the card ran to its AWS-side deadline rather than its bounded waits: the deadline is the TTL less the time before purchase (15.3 min on 2026-12-11) less 10 min, 535 min (8.92 h) at $0.68, $6.06, which makes **$18.89**.
A build of only 5 minutes before purchase would give the card 545 minutes, $6.18, and **$19.01**; every case is under $20.
If the price gate refuses at purchase, the session has built and destroys a cluster without a card: about 40 min of cluster, under $0.30.

**Expected:** 12 cells of 1x at about 645 s (2026-12-11's 635 to 652 s) and 9 cells of 1.5x at about 505 s (the replay 140 s shorter), 12,285 s, plus about 0.3 h outside the cells: 3.71 h of card at $0.645, $2.39; about 4.29 h of cluster, $1.56; NAT $9.19; **about $13.1**.
NAT data is 70% of it, because every fresh engine downloads the model again; caching the model would change how an engine starts and is not proposed here.

**The alternatives priced the same way** (worst case at the backstop):

| Design | Cells | Backstop |
|---|---:|---:|
| Four rungs, three arms with the solo pair, three repetitions | 48 | $38.86 |
| Two rungs, three arms with the solo pair, three repetitions | 24 | $21.11 |
| **Two rungs, the solo premium at 1x only (this registration)** | **21** | **$18.89** |
| Two rungs without the `Off` arm at 1.5x | 18 | $16.67 |

These are estimates from list prices and earlier sessions, not a bill; the session's own records and Cost Explorer for the day are what the result will report.

## Kind rehearsal, before any purchase

One kind cluster at a time on this machine, started by the owner, and only after `free -h` shows about 12 GiB available and `kind get clusters` lists nothing but the long-lived clusters.
Each takes about two and a half hours, because every cell replays its trace in real time.

**Rehearsal A, the apparatus:**

```
STUDY_ID=holdcap-capacity-2026-12-12 hack/eks-serve/holdcap-study/rehearse-kind.sh
```

It must show, from `rehearsal-*/holdcap-study/` and its `run.log`:

1. the three blocks' logged orders equal the table in "Order", and no `STOPPED` file;
2. `derive_traces.py` and `scale_traces.py` succeed on the committed traces, and all 12 derived traces reach the collector with matching sums;
3. the harness replays every scaled trace: each `-x150` cell's `manifest.json` names its `-x150` trace with that file's own checksum, the replay exits 0, and the cell has one row per trace row (4,019, 4,143 and 4,102 shared; 186, 232 and 185 contender);
4. the engine switches mode between cells as the order requires: `SharedOff` cells' samples show `Off` with backend `gateway`, `Shared` cells' show `HoldCap` with backend `hold-cap`, and only `HoldCap` cells' engine arguments carry the 384 cap;
5. the scorer prints a `verdict:` line, both arms' rung lines with offered rates 9.57 to 9.87 and 14.36 to 14.80 req/s, the reference lines, and the engine-figure lines (the stub exports no token or time counters, so those read "unreadable");
6. **no cell is void** against the fast default stub; a void cell's reason must be understood and fixed before any purchase, because on the card it would leave a rung undetermined.

**Rehearsal B, the break path:**

```
STUB_TTFT_MS=3000 STUDY_ID=holdcap-capacity-2026-12-12 hack/eks-serve/holdcap-study/rehearse-kind.sh
```

The stub's first token after 3 s makes the gateway hold each contender at least that long, so at 0.44 to 0.83 contenders a second its line grows past 25 s and the real gateway refuses some.
The refusal path is new to the scoring, and the unit tests' refusal rows were written from the gateway's source, not captured from it, so this rehearsal is what shows the rows the real gateway and harness produce.
It must show:

1. at least one `Shared` or `Shared-x150` cell whose raw rows include contender rows with HTTP 429 (or 503) and `admissionReason` `serial_prefill_hold_timeout` (or `hold_full`, `hold_tenant_full`), with no `enginePriority`;
2. those cells scored **missed**, not void, and the report counting their refusals "by HoldCap's own hold limits";
3. no hold refusal in any `Off` cell;
4. the verdict "determined", with `HoldCap` "broke at 1x" (a 3 s first token is far past 600 ms).

If either rehearsal fails a point, the defect is fixed, the fix committed, and the rehearsal run again before anything is bought.

## Commands

**Pre-launch price check (read-only):**

```
aws ec2 describe-spot-price-history --profile gpu-lab --region ap-northeast-2 --instance-types g5.xlarge --product-descriptions Linux/UNIX --start-time "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --query 'SpotPriceHistory[].[AvailabilityZone,SpotPrice]' --output text
```

**Paid session (owner-approved, $20 cap; detached so the terminal's cgroup cannot take it down):**

```
systemd-run --user --unit=holdcap-capacity-1 -p KillMode=process --working-directory="$PWD" env SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=holdcap STUDY_ID=holdcap-capacity-2026-12-12 TTL_MINUTES=560 MAX_SPOT_PRICE=0.68 hack/eks-gitops-session.sh
```

Run from a clean checkout of the commit to be recorded; the runner records the commit and the number of dirty files.

## What is not claimed

- **Not a point capacity.** Two rungs give a bracket or a bound: "held at 1x and broke at 1.5x" says the limit lies between 9.6 to 9.9 and 14.4 to 14.8 req/s for this mix, not where.
- **Not a sustained rate past the limit.** A 1.5x cell offers its load for 280 s; a queue near saturation may not reach its steady state in that time, so a 1.5x that held would be an optimistic bound for longer bursts.
- **Not `Off`'s limit.** If `Off` breaks at 1x, its limit is only known to be below 9.6 req/s; the model estimate in "Arms" is not a measurement.
- **Not the premium tenant alone at 1.5x.** The 1.5x reference is the contender alone; the premium alone at 1.5x is assumed to meet its line, from a 1x p99 nine to ten times under it, and is not measured.
- **Not two dedicated cards at once**, and **not several gateway replicas**, as on 2026-12-11.
- **Not another mix.** One model (`Qwen2.5-3B-Instruct`), these two tenants, this request mix; a heavier contender or a third tenant is untested.
- **Not GPU utilisation.** No DCGM figure is recorded; the engine-derived figures above are what the run reports.
- **Not a dollar saving.** The allocation line counts cards at equal SLO attainment; it is not a cost.

## Where it is implemented

- `hack/eks-serve/holdcap-study/scale_traces.py` and `capacity/scaled-traces.sha256`: the 1.5x traces and their frozen sums.
- `hack/eks-serve/holdcap-study/lib.sh`: the study's arms, order, modes, traces, cell budget, scorer, price and TTL ceilings.
- `hack/eks-serve/holdcap-study/run.sh`: derives and checks every trace, then runs the 21 cells; `rehearse-kind.sh`: the same on kind, with `STUB_TTFT_MS` for rehearsal B.
- `hack/eks-serve/holdcap-study/score_capacity.py`, tested by `test_score_capacity.py`: every rule of this page; `score.py`'s `Cell.tolerated`: the refusal statement in "Validity".
- `hack/eks-gitops-session.sh`: the session's budget and the price, type and TTL refusals, tested by `hack/test/check-holdcap-session-budget.sh`; `hack/test/check-holdcap-run-lib.sh` pins the study's parameters.
- `internal/bench/study.go`: the study ID the harness stamps and the sender it fixes.
