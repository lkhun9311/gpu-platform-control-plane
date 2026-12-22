# Registration: GPU-hours saved by sharing one A10G under HoldCap

Written 2026-12-11 for the session dated 2026-12-12, before any card was bought for it.
Status: **ran once.**
One session, `eks-session-20261211T161335Z`, ran all nine cells on 2026-12-11 (UTC), and `score_saved.py` gave **consolidation held** ([results](../../../results/2026-12-12-gpu-hours-saved/README.md), [raw record](../../../hack/eks-serve/holdcap-study/runs/eks-session-20261211T161335Z/README.md)).
A post-hoc amendment of 2026-12-12 (section "Post-hoc amendment, 2026-12-12") states a limitation of the dispatch check and adds a reported quantity; it changes no threshold, rule or verdict.
The rest of this page is the registration as written before the run.
The owner approved one paid measurement on 2026-12-11 with a cap of **$10 in total**, on Spot g5.xlarge (one A10G) on EKS.
Every rule below is fixed before the run; the scorer, `hack/eks-serve/holdcap-study/score_saved.py`, applies them to the raw rows and nothing else.

## The question

Can two tenants share one A10G behind the gateway, with `HoldCap` admission, while each still meets a stated SLO, compared with giving each tenant an A10G of its own?
If they can, consolidation serves both tenants with one GPU-hour per hour of service instead of two, at equal SLO attainment.

**Study ID:** `gpu-hours-saved-2026-12-12` (`internal/bench/study.go`, `StudyGPUHoursSaved`); every raw row and sender record is stamped with it.

## What is already known, and what it predicts

Five EKS sessions ran the hold-cap product study against the `Off` that binds priority by tier: October run 3 and December sessions 1 to 4 ([results](../../../results/2026-12-09-holdcap-eks-repeat/README.md)).
Between them they hold 14 complete `HoldCap` cells and 13 complete `Off` cells of the same three traces, each on one shared A10G; December session 2 stopped after three cells, and its three are counted.
Recomputed from their committed raw rows under the definitions in this page (section "Definitions"):

| Cells | Premium TTFT p99 | Premium served | Contender served within 25 s | Contender latency to last token, highest p95 | Slowest contender |
|---|---|---|---|---|---|
| 14 `HoldCap` | 410.8 to 476.2 ms | 1.0000 in every cell | 1.0000 in every cell | 16,781 ms | 19,760 ms |
| 13 `Off` | 1,461.7 to 1,515.9 ms | 1.0000 in every cell | 1.0000 in every cell | 13,485 ms | 16,306 ms |

The highest `HoldCap` p99, 476.2 ms, is cell 852-HoldCap of December session 2, which stopped before scoring; the scored sessions' highest is 474.2 ms under the frame rule they were scored by.

So the shared arm's outcome is largely predicted: on every card so far, `HoldCap` met the SLO registered below and `Off` missed its premium line by more than 860 ms.
What has never been measured on the product path is the reference this question needs: each tenant **alone** on an A10G, behind the same gateway, on the same traces.
Without it, "meets the SLO" has no baseline that says the SLO is attainable on a dedicated card, and the price the contender pays for sharing has no denominator.
This session measures both arms on one card, the same day.

## Arms

| Arm | Cards it stands for | Engine admission | What is replayed |
|---|---|---|---|
| **Shared** | 1 | `HoldCap` (`maxHold: 25s`, engine `long_prefill_token_threshold: 384`) | the block's full trace: both tenants on one engine |
| **DedicatedPremium** | 1 of 2 | `Off` | the block's trace cut to the premium tenant's rows |
| **DedicatedContender** | 1 of 2 | `Off` | the block's trace cut to the contender's rows |

The dedicated arm is the pair DedicatedPremium plus DedicatedContender: two cards, one tenant each, no admission between tenants.
`Off` is used for it because a tenant alone on its card has nobody to be admitted against; the gateway still binds the tenant's tier as it does on every rendered engine since #365.

**Why the two dedicated cards are measured one after the other on the one card.**
A tenant on its own card shares nothing with the other tenant, so measuring it alone on this card is what a card of its own would show, provided the card is the same type.
Measuring both on one `gpu_single` card, in sequence, costs one Spot card; two cards at once would need the `gpu` group at two Spot nodes (its default is an On-Demand g4dn.12xlarge), a second `InferenceDeployment` in a second namespace and tenant policies routed to it, and would bill the second card through every shared cell.
The sequential design also puts every cell of both arms on the same physical card, so a card-to-card difference cannot masquerade as an arm difference.
What it assumes: that the gateway, one replica serving one tenant at a time in a dedicated cell, is not what limits either tenant.
The runner checks dispatch lateness in every cell (below), which is where a saturated gateway or client would show.

## Load

The three frozen traces of the lab diagnostic, unchanged: `hack/eks-serve/holdcap-study/diagnostic/trace-off-1.jsonl`, `trace-off-2.jsonl` and `trace-off-3.jsonl` (blocks 851, 852, 853), checked against `diagnostic/SHA256SUMS` before anything runs.
Each block lasts about 420 s; the premium tenant sends 3,833, 3,911 and 3,917 requests (200-character prompts, 68 input tokens, exactly 64 output tokens) and the contender 186, 232 and 185 (40,000 characters, 7,695 input tokens, exactly 16 output tokens).

The dedicated traces are derived, not generated: `derive_traces.py` copies each line of a block's trace whose tenant is the arm's, byte for byte and in order, so every index, offset and frozen token count is the one the shared arm replays.
Their checksums are frozen here and in `hack/eks-serve/holdcap-study/saved/derived-traces.sha256`; the runner derives them again and stops if any differs, and the scorer derives them again from the frozen full traces before it reads a row.

| Derived trace | Rows | sha256 |
|---|---:|---|
| `trace-premium-1.jsonl` | 3,833 | `d4ecf17c7fd58561fb916d3e68564fb1eb4c9ca771f077c752e57bc38fb96ae2` |
| `trace-contender-1.jsonl` | 186 | `35d0ca59d2186be1bbc28e7e8a9db121a0b0bb9dffa70b37a521586c03b8fd4b` |
| `trace-premium-2.jsonl` | 3,911 | `ba30454c829b95e40a12a130a1b3135f637cf037ed7c95c62878f60a7dc47fa2` |
| `trace-contender-2.jsonl` | 232 | `98c0fd07e6450eb3af9a0306c676ec926ffaa547acd287ace57fa4b32b48308a` |
| `trace-premium-3.jsonl` | 3,917 | `6fc6254d3abef5dccce9404d117de7dcfe7a78461b48ffe0badeb0637be76d29` |
| `trace-contender-3.jsonl` | 185 | `0ca6c0af6c7c7f56c4dbc5080f7320a8c7b0fd9082d708591774aff54f9f11b7` |

## Apparatus

The hold-cap study's runner, `hack/eks-serve/holdcap-study/run.sh`, unchanged in everything this list does not name.
It runs inside `hack/eks-gitops-session.sh STUDY=holdcap` after `serve-ready`, on the cluster and serving bundle Argo CD deploys, with the same `Qwen/Qwen2.5-3B-Instruct` engine image pinned by digest.

- The study's two tenants (`tenants.yaml`), their keys, the collector Pod, the harness built at the session's commit and its sender (pooled, 600 connections, 30 s timeout, request IDs) are the hold-cap study's.
- Every cell gets a fresh engine in its arm's mode, both warm-up requests (premium and contender, as in every hold-cap cell), the idle check, 5 s samples, the before and after metrics, and the frozen identity check.
  The warm-ups are identical in every cell of both arms, so they are not a difference between arms.
- **Changed:** the per-cell budget is 1,200 s instead of 1,500 s, which leaves the engine about 400 s to become Ready.
  On 2026-12-09 every cell took 635 to 652 s, with its engine Ready 158 to 174 s after the cell began.
  The shorter budget is what lets the session's TTL, and with it the worst-case bill, fit the cap (section "Cost").
- **Changed:** a row's manifest names the dedicated trace it replays, with that file's own checksum (`derive_manifest.py --trace`); the rows' `arm` is the engine's mode (`HoldCap` or `Off`), so the trace checksum, which the scorer compares, is what tells a dedicated cell's rows from a shared cell's.

## Order

Nine cells, three per block, in the order `sha256("<seed>/<arm>")` ascending, as the hold-cap study fixed its order:

| Block | First | Second | Third |
|---|---|---|---|
| 851 | DedicatedContender | DedicatedPremium | Shared |
| 852 | DedicatedContender | DedicatedPremium | Shared |
| 853 | DedicatedPremium | Shared | DedicatedContender |

The runner refuses to start if the order it computes differs from this table (`lib.sh`, `holdcap_registered_order`), and the scorer refuses cells that ran in another order.

## The SLO, per tenant

**Premium:** TTFT p99 **at most 600 ms**, and at least **99.5%** of premium requests served.
**Contender:** at least **99%** of contender requests served **within 25 s** of their scheduled instant, to the last content event.

Why these numbers:

- **600 ms** sits 123.8 ms above the slowest `HoldCap` p99 any card has shown (476.2 ms) and 861.7 ms below the fastest `Off` p99 (1,461.7 ms).
  The 14 `HoldCap` p99 values span 65.4 ms over five cards; 600 ms leaves almost twice that span above the highest, so a card at the edge of what was seen does not decide the verdict, while sharing without admission would still miss it by more than half a second.
  It is a latency a chat product can state for a short prompt's first token, and it is not tuned to the dedicated arm, which has never been measured here.
- **99.5% served** is the premium loss limit (under 0.5%) every hold-cap run required of its cells.
  Without it a loss between 0.5% and 1% would leave the p99 finite and pass.
- **25 s** is the contender p95 bound the hold-cap registration fixed on 2026-10-15, before any EKS data existed.
  It is used here as a deadline per request rather than a p95, and tightened to **99%** of requests: a 95% bound would let 9 to 11 contender requests a block be lost or late and still "meet the SLO", which no tenant would accept as service.
  At 186, 232 and 185 requests, 99% allows at most 1, 2 and 1 requests per block to miss the deadline or fail.
- The contender's SLO is deliberately loose against what a dedicated card would give it, and this is the point of section "What is not claimed": consolidation is judged at this SLO and no other.
  A contender bound of p95 at most 9 s would have been missed by every one of the 14 earlier `HoldCap` cells, whose contender p95 was 9,276 to 16,781 ms.

## Definitions

- **Served:** HTTP 200, no transport or stream error, the stream terminated by `[DONE]`, a first content event recorded, and the engine's own `usage.completion_tokens` equal to the tenant's output limit (64 premium, 16 contender).
  The engine's count decides, not the client's content frames: in every archived row that was a frame short (63 premium rows and one contender row of December session 1's block 852 `Off`, and 14 premium rows of block 853 in both arms of every session that ran it) the engine reported the full count, and the frame shortfall is how session 1 lost a whole block.
  A row with no engine count is not served.
  The study is registered with `OutputCount: engine-tokens-v2` for the same reason.
- **Premium TTFT:** first content event less the request's scheduled instant (replay origin plus trace offset); `+inf` when not served.
- **Contender latency:** last content event (first event plus the recorded content gaps, each truncated microsecond added back, as `score.py` computes it) less the scheduled instant; `+inf` when not served or past the 30 s timeout.
  A served contender row without recorded gaps makes the cell unscorable.
- **Quantiles** are nearest rank over every request of the tenant in the cell, failures included at `+inf`.

## Completeness and validity

Each cell must pass every check `score.py`'s `Cell` applies to a hold-cap cell, with the cell's engine mode as its arm: one row per request of the cell's trace, matched by index, tenant and offset, stamped with this study, the mode and the cell's trace checksum; the files match their `SHA256SUMS`; the sender is the harness built, aimed at the manifest's gateway, pooled at 600; no client priority; 5 s samples covering the replay with no gap over 15 s; every sample in the cell's mode on status, backend and process, for the current generation, one engine and gateway Pod throughout; `HoldCap` cells with exactly the 384 cap and `Off` cells with none; every answered row carrying the tier priority and the admission reason of its mode; the engine drained when the after metrics are read; no request dispatched over 50 ms late and at most 0.1% of premium requests over 13 ms; one `InferenceDeployment` in `serve-a`; the frozen identity unchanged.
A block is valid only if all three of its cells are complete and valid.

## Outcomes and verdict

Per valid block, each arm meets the SLO only if both its tenants do (the dedicated arm: DedicatedPremium meets the premium SLO and DedicatedContender the contender SLO).

- **held:** both arms meet the SLO.
- **refuted:** the dedicated arm meets it and the shared arm misses at least one tenant's line.
- **reference missed:** the dedicated arm misses it; the SLO is then not attainable on a dedicated card as registered, and the block says nothing about consolidation.

The session's verdict, in this precedence:

1. **consolidation refuted** if any valid block is refuted, whatever else holds: a shared card that missed an SLO both dedicated cards met is not repaired by another block's evidence going missing.
2. **inconclusive** if any cell is missing, unscorable or invalid, a cell outside the registration exists, the cells ran in another order, the starting identity names no node or Pods, or any block's reference was missed.
3. **consolidation held** if all three blocks are held.

`score_saved.py` exits 0 only on "consolidation held" and 1 on the other two.
Preemptions are reported per cell and not judged; refusals count through "served".
The contender's latency in both arms is reported per block, not judged: it is the price consolidation charges inside the SLO.

## The headline quantity

**GPU-hours per hour of service, at equal SLO attainment:** shared 1, dedicated 2, so consolidation saves 1 GPU-hour per hour of serving both tenants at this load.
It is an allocation count, earned only by the verdict: the scorer prints it with "consolidation held" and never otherwise, and no saving is reported for a refuted or inconclusive session.
It is not a utilisation, a throughput or a dollar figure.

## What would refute consolidation

In any valid block, with both dedicated cells meeting their tenant's SLO:

- the shared premium TTFT p99 above 600 ms, or more than 0.5% of shared premium requests not served; or
- more than 1% of shared contender requests (2, 3 and 2 or more in blocks 851, 852, 853) not served within 25 s.

**Prediction, made now:** held, from the 14 earlier `HoldCap` cells, none of which came within 123 ms of the premium line or lost or delayed a contender past 19.8 s.
A refutation would mean this card or this day differs from all five earlier ones in a way that matters, and would be published as such.

## Sample size and repeats

One session: three blocks, nine cells, one card.
Per block the premium p99 is set by the 39 slowest of about 3,900 requests, the served line allows about 19 failures, and the contender line allows 1 or 2.
There is no repetition and no interval: the verdict is about these three traces on this card, and the earlier five cards are cited as context, never pooled with it.
The $10 cap admits one session (section "Cost").
A second session, after an inconclusive or stopped first one, is **not** covered by this approval and needs the owner again.

## Stop rules

- **Before purchase:** the session refuses unless `TTL_MINUTES=320` exactly, the card is `g5.xlarge`, and `MAX_SPOT_PRICE` is at most **$0.68** (its default for this study); at purchase it refuses if the Spot price exceeds $0.68 in **any** zone of ap-northeast-2 (`gpu_up`), and the credential must outlive the TTL plus the 40-minute destroy.
  The nightly destroy workflow must be disabled or more than two hours away from the session, as for every session.
- **During:** the first failed cell stops the study (no retry in the session); a cell is not started unless its 1,200 s and the 600 s teardown reserve fit before the card's deadline; a change in the frozen identity stops it.
  A Spot interruption ends the session; the cells already written are kept and scored, which makes the verdict inconclusive unless a valid block refuted.
- **No cell is rerun, reordered or dropped** after the fact, and no rule here is changed after any row exists.

## Cost

Method and unit prices as in the hold-cap repeat plan ([cost section](2026-12-06-holdcap-repeat-run-plan.md#cost)): the cluster with its second t3.large at $0.364 an hour, NAT data processing at $0.059 a GB, 6.18 GiB of model download per engine start and one 9.1 GiB engine image pull per session.
This session starts the engine 10 times: `serve-ready` and the nine cells.

**Expected, one session:**

| Item | Basis | Cost |
|---|---|---:|
| Card | 9 cells × about 650 s (2026-12-09's 635 to 652 s) plus about 0.3 h outside the cells and to termination, 1.93 h at $0.645 | $1.24 |
| Cluster | 2026-12-09's session ran 1.86 h for six cells; three more cells add 0.54 h; 2.40 h at $0.364 | $0.87 |
| NAT data | 10 × 6.18 GiB + 9.1 GiB = 70.9 GiB (76.1 GB) at $0.059 | $4.49 |
| **Total** | | **about $6.60** |

**Worst case, every bounded wait at its limit:** the card for the session's `SERVE_BUDGET` of 900 + 600 + 1,500 + 900 + 9 × 1,200 + 600 + 300 = 15,600 s (4.33 h) at the $0.68 gate, $2.95; the cluster to the TTL plus the destroy allowance, 320 + 40 = 360 min (6.0 h), $2.18; NAT as above, $4.49: **$9.62**.
**Backstop case**, if the card ran to its AWS-side deadline rather than its bounded waits: the deadline is the TTL less the time before purchase (16 min on 2026-12-09) less 10 min, 294 min (4.9 h) at $0.68, $3.33, which makes **$10.00**.
A faster build than 2026-12-09's would give the card a later deadline: at 10 min before purchase the backstop is $10.07.
If the price gate refuses at purchase, the session has built and destroys a cluster without a card: about 40 min of cluster, under $0.30.
These are estimates from list prices and earlier sessions, not a bill; the session's own records (card join to termination, the engine starts in `run.log`) and Cost Explorer for the day are what the result will report.

## Commands

**Kind rehearsal (free; one kind cluster at a time on this machine, and only after `free -h` shows about 12 GiB available):**

```
STUDY_ID=gpu-hours-saved-2026-12-12 hack/eks-serve/holdcap-study/rehearse-kind.sh
```

It builds the images, creates and deletes the `hcstudy` kind cluster, points the operator-rendered engine at `benchharness stub-serve`, runs all nine cells through the real gateway and runner, and passes only if the scorer prints a verdict.
Which verdict a stub earns is not the point.

**Pre-launch price check (read-only):**

```
aws ec2 describe-spot-price-history --profile gpu-lab --region ap-northeast-2 --instance-types g5.xlarge --product-descriptions Linux/UNIX --start-time "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --query 'SpotPriceHistory[].[AvailabilityZone,SpotPrice]' --output text
```

**Paid session (owner-approved, $10 cap; detached so the terminal's cgroup cannot take it down):**

```
systemd-run --user --unit=gpu-hours-saved-1 -p KillMode=process --working-directory="$PWD" env SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=holdcap STUDY_ID=gpu-hours-saved-2026-12-12 TTL_MINUTES=320 MAX_SPOT_PRICE=0.68 hack/eks-gitops-session.sh
```

Run from a clean checkout of the commit to be recorded; the runner records the commit and the number of dirty files.

## What is not claimed

- **Not equal latency.** The contender's median latency to its last token was 3.9 to 7.2 s on a shared `HoldCap` card in every earlier session; on a dedicated card it will be far lower.
  The saving holds at this SLO only; a stricter contender SLO can refute consolidation that this one admits.
- **Not a rate.** One session, one card, three traces, one model (`Qwen2.5-3B-Instruct`), one load (9.1 to 9.3 premium and 0.44 to 0.55 contender requests a second).
  A heavier contender or a third tenant is untested.
- **Not a dollar saving.** One GPU-hour per hour is an allocation; what an hour costs, and what else a freed card would do, are outside the measurement.
- **Not two dedicated cards measured at once.** The dedicated arm is two cells on one card in sequence; that one gateway serving one tenant at a time behaves as it would serving both is an assumption the dispatch checks bound but do not prove.
- **Not the shared `Off` arm.** That sharing without admission misses the premium line rests on the 13 earlier `Off` cells (1,461.7 ms at best), not on this session; this session does not re-measure it.
- **Not several gateway replicas.** `HoldCap` is supported with one gateway replica only.
- **Not a statement about any other SLO.** The verdict is for the four lines above, chosen before the run.

## Post-hoc amendment, 2026-12-12

Written after the session's rows existed.
It changes no registered threshold, no rule and no verdict: the session is valid and held as scored under the rules above.

**What the dispatch check measures.**
The check in "Completeness and validity" reads each row's `sendUnixNanos`, which the replay stamps immediately before it calls the HTTP sender (`internal/bench/replay.go`).
It is therefore scheduler dispatch lateness: how late the replay's own scheduler started the request.
Taking a pooled connection and writing the request to it happen after that stamp, and the gateway receiving the request happens later still.
So the sentence in "Arms", that dispatch lateness "is where a saturated gateway or client would show", is not supported: a gateway slow to accept, or a client slow to hand over the request, does not move this stamp.
For the same reason, the dispatch checks do not bound the assumption named in "What is not claimed" about one gateway serving one tenant at a time.
Both sentences are left as written above and are withdrawn here.

**What is now reported.**
The harness also records when net/http's `WroteRequest` callback fired for each request (`clock.transportWriteNanos`, taken in `internal/bench/httpsender.go`).
net/http's HTTP/1 transport fires that callback after the request is written into its buffered writer and before its final flush, so some bytes may already have reached the socket and others not.
It records the client's progress in handing the request over, not when the request left the host or reached the gateway.
`score.py` and `score_saved.py` now print, per cell and after the verdict under "reported, not judged", the **HTTP write-callback lateness (net/http WroteRequest, reported, not a registered validity check)**: that callback time less the request's trace offset, on the replay's own clock from the same origin.
Each line gives the maximum, the premium requests over 13 ms, all requests over 50 ms, and the registered scheduler dispatch lateness's maximum beside them.
No verdict reads it.
A row without a callback time, or with one before its send or after its terminal time (the order `validateClockOrder` in `internal/bench/disposition.go` requires), makes the cell's line refuse instead of reporting a figure.
Neither the callback nor anything else in a row records when the request left the host or when the gateway read it.

**What it shows in this session.**
Re-run on the archived rows, the scorer prints the same verdict and the same figures as the session's `verdict.txt`.
The headline, its second line, was reworded after the run from "consolidation saved 1 per hour" to a GPU allocation against the stipulated one card per tenant, so a rescore now differs from the archived `verdict.txt` on that line only.
In cell 852-Shared, two premium requests (rows 121 and 122) reached the callback 53.1 and 52.9 ms after their scheduled instants, while their scheduler dispatch lateness was 4.1 and 4.0 ms; 18 of its 3,911 premium requests reached it more than 13 ms late.
In cell 851-Shared, 6 of 3,833 premium requests did.
Read against the callback time, those two shared cells would exceed the 0.1% premium line, and 852-Shared the 50 ms line as well.
The registered rule is on scheduler dispatch, and it is not changed after the rows exist, so no cell is invalidated; the figures are published beside the verdict so a reader can weigh them.
A successor registration that wants a check on client or gateway delay must state it before its run on a stamp that measures what it means, such as a gateway-side arrival stamp.

## Where it is implemented

- `hack/eks-serve/holdcap-study/lib.sh`: the study's arms, order, modes, traces, cell budget, scorer, price and TTL ceilings.
- `hack/eks-serve/holdcap-study/run.sh` and `rehearse-kind.sh`: the nine cells, on EKS and on kind.
- `hack/eks-serve/holdcap-study/derive_traces.py` and `saved/derived-traces.sha256`: the dedicated traces and their frozen sums.
- `hack/eks-serve/holdcap-study/score_saved.py`, tested by `test_score_saved.py`: every rule of this page.
- `hack/eks-gitops-session.sh`: the session's budget and the price, type and TTL refusals, tested by `hack/test/check-holdcap-session-budget.sh`.
- `internal/bench/study.go`: the study ID the harness stamps and the sender it fixes.
