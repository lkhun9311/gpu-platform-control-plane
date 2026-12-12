# Routing 2×2, PendingPrefill against PrefixAffinity at two engine step budgets: plan, registration and cost

**Status, 2026-12-10: registered on 2026-12-09 before any purchase, and run once the same day; the result is section 11.**
Written on `feat/routing-2x2-study`, branched from `feat/pending-prefill-routing` at `2007acba` (which contains `dev` at `0fdd9cb3`).
The registration in force is sections 2 to 7.
Anything added after a run is appended as a dated section and does not change them.
Scored by `hack/eks-serve/gpu-case/score_routing.py`, which recognises this study by `study-id.txt` (`routing-2x2-2026-12-09`).

## 1. Why this study

The 2026-12-08 run ([`../2026-12-08-gpu-case/`](../2026-12-08-gpu-case/README.md), [results page](../../../results/2026-12-08-prefix-routing-gpu/README.md)) compared `LeastQueue` with `PrefixAffinity` on `shared-941` and `shared-942`.
In `shared-942` the full TTFT p99 did not fall: the same five requests (indexes 13, 17, 12, 16 and 6), all compulsory misses in the first 12.1 s, set it in both arms.
The tail was set by cold prefills queued behind each other.
Request 13 went to a backend with three cold prefills waiting, on a tie of outstanding requests (5/5), and request 18 stayed on a prefix match (156 of 160 chunks) behind two.

`PendingPrefill` (opt-in, on `feat/pending-prefill-routing`) prices that.
It charges each request its estimated uncached input tokens, holds the charge until first content, and sends the request to the backend where pending plus its own uncached tokens is least.
Every response under it carries `X-Routing-Pending: <pending on the chosen>/<least pending>/<this request's charge>`.

**What is known before any GPU.** `TestPendingPrefillCounterfactual` (`internal/gateway/pending_replay_test.go`) re-decides every request of the 2026-12-08 cells on the state that request actually saw.
Measured on this branch on 2026-12-09:

| cell of 2026-12-08 | decisions | PendingPrefill would choose differently | of them, by its reason |
|---|---:|---:|---|
| `shared-942-PrefixAffinity` | 482 | 19 | `prefix_escape` 15, `prefix_none` 4 |
| `shared-941-PrefixAffinity` | 485 | 18 | `prefix_escape` 16, `prefix_none` 2 |

It moves request 13 to `qwen-a` (pending 10,250 against 30,750) and request 18 to `qwen-b` (pending 0 against 20,500).
**It is a one-step counterfactual.** It does not follow a changed decision's consequences: every later request saw the run's own state, not the one the change would have made.
So it predicts nothing about latency, and this registration states the latency outcomes as hypotheses with a direction and a refutation, not as expectations.
15 of the 19 changes are escapes off a prefix match, each a cold prefill on the other backend, so a cost in hit ratio is as plausible as a gain in the tail.

**Why the batch budget is the second factor.** A cold prompt of this load is about 7,900 engine tokens (`engineInputTokens` 7,897 for index 0 on 2026-12-08), about sixteen steps at `max_num_batched_tokens` 512 and about four at 2048.
The cost `PendingPrefill` prices is waiting behind other prefills, so if a larger step shortens that wait, the room for any routing policy to help may shrink.
The 2×2 asks whether the policy's effect on the tail, whatever it is, survives a budget that changes what queueing behind a cold prefill costs.

## 2. Design

### 2.1 Factors and cells

- **Routing policy:** `PrefixAffinity` (the 2026-12-08 treatment, as control) and `PendingPrefill`.
  `LeastQueue` is not run; its comparison with `PrefixAffinity` is already on record.
- **Engine `max_num_batched_tokens`:** 512 and 2048.
  **512 is verified, not assumed:** every one of the eight engine starts archived from 2026-12-08 logged `'max_num_batched_tokens': 512` in its `non-default args` line (`../2026-12-08-gpu-case/prefix-route-study/cells/*/engine-{a,b}-args.txt`, 8 of 8).
  2048 is the value of the base manifest `config/vllm/deployment.yaml` that the pilot's 512 replaced (`internal/controller/inference_engine.go`).
- **Blocks:** two traces, each replayed once under each of the four cells: eight cells.

| arm (the cell's name and its rows' `arm`) | gateway policy | engine profile |
|---|---|---|
| `PrefixAffinity-mbt512` | `PrefixAffinity` | `v0.27.1-a10g-prefix-cache` |
| `PrefixAffinity-mbt2048` | `PrefixAffinity` | `v0.27.1-a10g-prefix-cache-mbt2048` |
| `PendingPrefill-mbt512` | `PendingPrefill` | `v0.27.1-a10g-prefix-cache` |
| `PendingPrefill-mbt2048` | `PendingPrefill` | `v0.27.1-a10g-prefix-cache-mbt2048` |

### 2.2 Traces, and how seed 945 was chosen

- **`shared-942`**: the block whose tail motivated the study, byte for byte the 2026-10-27 frozen trace (`2b42ce96…92e1`); `TestRouting2x2TracesMatchTheFrozenChecksums` fails if the 2×2's copy ever differs from the prefix study's.
- **`shared-945`**: new.
  **Chosen by rule, before its trace was looked at:** the next integer after the prefix study's registered seeds 941 to 944.
  A search of the repository's code, scripts and documents found no earlier use of 945 as a seed (only request IDs and line numbers in unrelated logs).
  Its checksum `f033ecfd1e9dd3c6b45f5b0bb854c7bfe565807f31d1232e816e75d12877a21e` is frozen in `hack/eks-serve/prefix-route-study/frozen-traces-routing-2x2.sha256` on this date, before any run.
  Described after choosing, and not a reason for the choice: 483 requests over 599.5 s, 76 of the 77 prompt groups drawn, 16 requests in the first 15 s of which 15 are the first of their group.
  `shared-942` has 482 requests, 77 groups, and 20 in the first 15 s, 19 of them first of their group.
- The load is the prefix study's, unchanged: 0.8 requests a second for 600 s, a 41,000-character prompt with a 40,000-character shared prefix drawn from 77 groups, 64 output tokens, a 30 s timeout and the pooled sender of 600 connections.
  `TestRouting2x2ReplaysThePrefixStudysLoad` pins this against `StudyPrefixRoute`.

### 2.3 Arm order, counterbalanced

The 2026-12-08 limits section says `LeastQueue` ran first in both blocks.
Here, within each block each policy runs once before the other at each budget, `PrefixAffinity` takes the first and last places in both blocks, and the budget that runs first alternates between the blocks:

| block (run in this order) | 1st | 2nd | 3rd | 4th |
|---|---|---|---|---|
| `shared-942` | `PrefixAffinity-mbt512` | `PendingPrefill-mbt512` | `PendingPrefill-mbt2048` | `PrefixAffinity-mbt2048` |
| `shared-945` | `PrefixAffinity-mbt2048` | `PendingPrefill-mbt2048` | `PendingPrefill-mbt512` | `PrefixAffinity-mbt512` |

Each policy's mean position is 2.5 in each block, so a drift linear in time cancels from each block's policy contrast averaged over the budgets.
Each budget's mean position is 1.5 in one block and 3.5 in the other, so a linear drift cancels from the budget contrast only across the two blocks.
Each policy pair at one budget runs in one order in one block and the other order in the other.
No order can balance both factors within a block of four (each cell runs once), and nothing balances a drift that is not linear.
Each cell still replaces both engines and the gateway, as on 2026-12-08.

### 2.4 Apparatus

- **Same as 2026-12-08:** two g5.xlarge Spot (one A10G each) in ap-northeast-2, EKS through `hack/eks-gitops-session.sh` (`STUDY=gpucase`), vLLM `v0.27.1` at `sha256:0a51ea5b…d967`, `Qwen/Qwen2.5-3B-Instruct` at `aa8e7253…04d1`, prefix caching on, one replica per card, one gateway with its default routing sizes (`[["/gateway"]]`), the collector Pod, the frozen-trace and identity checks of `prefix-route-study/run.sh`.
- **Changed, because nothing else could render the factor:** the 2048 cells need an engine profile the product did not have.
  `spec.engine.vllm` takes no free-form arguments by design, and the controller renders each profile from a fixed table.
  So this branch adds `v0.27.1-a10g-prefix-cache-mbt2048`: the prefix-cache profile with `--max-num-batched-tokens=2048` and nothing else moved (`TestPrefixCacheMBT2048ProfileDiffersOnlyInTheBudget`), refused with HoldCap by the existing CEL rule (envtest case added).
  The CRD's enum and description were edited by hand and are byte-identical to what `controller-gen` v0.20.1 generates from the markers (checked by generating into a scratch directory; `make manifests` was not run).
- **Held constant on purpose: the gateway's step budget.** The gateway's `--routing-step-budget-tokens` stays at its default 512 in all eight cells, because the gateway is one process for both engines and the registered gateway arguments are `[["/gateway"]]`.
  `PrefixAffinity`'s load escape divides a match by that budget, so at 2048 its escape still assumes 512.
  On 2026-12-08 `PrefixAffinity` escaped 0 times in either block (405 and 408 `prefix_match`, 77 `prefix_none` each), and with 512 an escape needs about 19 more outstanding requests on the matched backend; set to 2048 it would need about 5.
  So `PrefixAffinity` at 2048 is "the 2026-12-08 policy on a 2048 engine", not "a policy tuned for 2048", and the report says so.
  `PendingPrefill` does not read the step budget.
- **Instance type if g5.xlarge Spot cannot be bought.** At 2026-12-09T08:01Z the Spot placement score for two g5.xlarge was 1 in all three Seoul zones, and for two g5.2xlarge 9 in two of them (`price-records.txt`).
  A session that cannot buy g5.xlarge stops, as the 2026-12-08 morning attempt did.
  Switching to `GPUCASE_INSTANCE_TYPE=g5.2xlarge` is the owner's decision before a second purchase, not an automatic fallback.
  If it is taken, the 2×2 stays internally comparable (all eight cells on one type in one session), and the `PrefixAffinity-mbt512` cells are no longer a repeat of 2026-12-08 in absolute terms.

## 3. Endpoints, pre-registered

All are computed by `score_routing.py` with the prefix study's own definitions (`score.py`): a request succeeds on HTTP 200, a terminated stream and the engine's own 64 output tokens; TTFT is first content less the scheduled send time; a failed request is infinitely slow; quantiles are nearest rank.

Per cell:
- **Full TTFT p99** over every row.
- **The rows that set it** (the nearest-rank tail: five rows at 482 or 483 requests), each with TTFT, backend, offset and whether it is a compulsory miss (the first request of its group).
- TTFT p50; TTFT p99 without compulsory misses; engine prefix-cache hit ratio H (hit over query tokens, both engines, deltas over the cell); goodput (requests with TTFT at most 2,000 ms per second of trace).
- Rows carrying `X-Routing-Pending`, and the count of each routing reason.

Per block and budget, `PendingPrefill` against `PrefixAffinity`:
- **The tail-identity check:** whether the same requests set both cells' full p99 (the same boundary request and the same rows above it), the rule `score_routing.py` applies since 2026-12-08.
- The difference in full p99, H, p50, p99 without compulsory misses and goodput.

**The spread rule.** One run per cell gives no interval.
The widest range of one cell's full p99 over the three archived runs of the prefix cells (2026-10-28, 2026-12-06, 2026-12-08), recomputed on 2026-12-09 from their `raw.jsonl`, is 240.1 ms (`LeastQueue` on `shared-941`: 2,279.5, 2,039.4 and 2,058.5 ms).
The others: `PrefixAffinity` `shared-941` 70.0 ms, `LeastQueue` `shared-942` 24.4 ms, `PrefixAffinity` `shared-942` 26.0 ms.
A full-p99 difference of at most 240.1 ms is reported as "within the spread of repeated runs" and given no direction.
A difference between cells whose tails are the same requests is reported as "not comparable" and given no direction either.

## 4. Hypotheses

Each states its direction and what refutes it.
"Supported" means the evidence went the stated way beyond the spread rule, in one run; it is not a proof.

- **H1, tail identity (mechanism), `shared-942` at 512.** The rows that set `PendingPrefill`'s full p99 are not the same requests as those that set `PrefixAffinity`'s.
  Basis: the counterfactual changes the two decisions that sat in the 2026-12-08 tail.
  **Refuted** if the scorer finds the same requests in both.
- **H2, full TTFT p99, primary at `shared-942` and 512** (the 2026-12-08 condition): `PendingPrefill`'s is lower than `PrefixAffinity`'s.
  **Supported** if lower by more than 240.1 ms with different tail requests; **refuted** if higher by more than 240.1 ms; **not supported** otherwise (within the spread, or the same requests).
  The other three block-and-budget pairs are secondary and reported in the same words, without a verdict of their own.
- **H3, the cache it costs.** In each of the four pairs, `PendingPrefill`'s hit ratio is at least `PrefixAffinity`'s less 0.05 (a sixth of `PrefixAffinity`'s 0.29 gain over `LeastQueue` on 2026-12-08).
  **Refuted** in a pair where it is lower by more than 0.05.
- **H4, the budget.** Under each policy in each block, the full p99 at 2048 is lower than at 512.
  Basis: a cold prompt takes about four steps instead of sixteen.
  It could also go the other way, because each step at 2048 is longer and every request waiting behind it waits for the whole step.
  Reported per policy and block with the spread rule; **refuted** in a case where 2048 is higher by more than 240.1 ms.
- **H5, the interaction, reported and not judged.** `PrefixAffinity`'s full p99 less `PendingPrefill`'s is smaller at 2048 than at 512, in each block.
  A difference of two single-run differences has no interval here, so it is printed as numbers only.

## 5. Validity and stopping rules

**A cell is invalid, and the study is incomplete, when** any line `score.py` applies to a prefix cell fails, with the arm's own policy and engine pin: the trace checksum, one row per trace request stamped with this study and arm, the registered sender, samples covering the replay with no gap over 15 s, every row dispatched within 50 ms, no gateway fallback, the engine and gateway Pods unchanged through the replay, each engine's finished requests equal to the 200s routed to it, vLLM 0.27.1, prefix caching on, a KV capacity within 5% of 393,232 tokens, and every answered row routed under the arm's policy.
The 2×2 adds three:
- each engine's whole `non-default args` line equals the 2026-12-08 line with `max_num_batched_tokens` set to the arm's budget (the runner also stops the cell before its replay if the budget is not in the line);
- under `PendingPrefill` every answered row carries a well-formed `X-Routing-Pending` whose chosen load is not below the least, and under `PrefixAffinity` none does;
- the Argo revisions, gateway and operator images, gateway arguments and GPU nodes are those of the first cell (`identity-start.json`).

**Unverified before purchase: the KV capacity at 2048.** vLLM sizes its KV cache after profiling a step of `max_num_batched_tokens` tokens, so the 2048 engines may report fewer than 393,232 tokens.
No A10G has run this profile, so whether it stays within the 5% line is not known.
If it does not, the 2048 cells are invalid under the rule above, the 512 cells keep their result, and the budget factor is reported as not measured; the rule is not loosened after the fact.

**Stopping.**
- One attempt.
  The runner stops at the first failed cell, keeps the cells already written and scores them; nothing is retried.
- A Spot card reclaimed during the run makes the session incomplete (`gpu-case/spot-interruptions.txt`); it is not replaced and never moved to On-Demand.
- No g5.xlarge Spot capacity at purchase stops the session before any card bills (section 2.4).
- The session's own deadlines stand: the GPU deadline at the budget plus five minutes, the TTL kill switch, and the teardown reserve.
- A second run would be a new registration, not a continuation of this one.

## 6. Cost estimate

Read-only calls with `--profile gpu-lab` in ap-northeast-2 on 2026-12-09, recorded in `price-records.txt` beside this page:
- Spot price, `describe-spot-price-history` at 08:01Z: g5.xlarge $0.6079 (2a), $0.6390 (2c), $0.6235 (2d); g5.2xlarge $0.6867 (2a), $0.7114 (2c), $0.7407 (2d).
- Spot placement score for two instances: g5.xlarge 1 in apne2-az1, az3 and az4; g5.2xlarge 9 in az1 and az3, 2 in az4.
- No instance was pending or running in the account's region at the time.

Not re-read today: the cluster's $0.26 an hour (`hack/eks-gitops-session.sh` header: EKS $0.10, one t3.large $0.1043, one NAT gateway $0.059), and NAT data processing at $0.059 per GB; section 11 of the 2026-12-04 page used $0.364 an hour for the cluster, and the higher figure is used here.

Durations come from the 2026-12-08 session (`../2026-12-08-gpu-case/session.log` and `prefix-route-study/run.log`): the cards billed from 02:02:08 to 03:51:43, the engines' first start took 10 min, each routing cell took 14.4 to 14.5 min, and the cluster billed from 01:45:25 to about 04:11.
The weights are re-downloaded at every engine start (no weight cache on 2026-12-08; 5.79 GiB, about 6.2 GB, per start).

| item | quantity | rate | expected |
|---|---|---:|---:|
| two g5.xlarge, purchase to scale-down: setup 5 min, first start 10 min, eight cells of 14.5 min, scale-down 6 min, so 2.35 h each | 4.7 card-hours | $0.639 (dearest zone) | $3.00 |
| cluster, apply to destroy: 0.3 h before the cards, 2.35 h with them, 0.35 h after | 3.0 h | $0.364 | $1.09 |
| NAT: the 9.1 GiB vLLM image on two nodes | 19.5 GB | $0.059 | $1.15 |
| NAT: the model at 18 engine starts (2 first starts and 8 cells × 2) | 111.9 GB | $0.059 | $6.60 |
| NAT: collector, harness copies, small images | 3 GB | $0.059 | $0.18 |
| **expected** | | | **about $12.0** |

**Worst case**, as the session's clocks bound it with `GPUCASE_PHASES=routing2x2` and `TTL_MINUTES=345`:
the GPU budget is 16,800 s (node join and plugin 1,500 s, setup 900 s, scale-down 900 s, first start 1,500 s, eight cells of 1,500 s), so the GPU deadline is 285 minutes, and two cards at the $0.80 Spot gate are $7.60;
the cluster to the 345-minute TTL at $0.364 is $2.09;
NAT data as above, $7.93.
**About $17.6** ($7.60 + $2.09 + $7.93), inside the $6 to $18 the owner set.
A session that finds no Spot capacity costs the cluster's time only, about $0.35 on 2026-12-08.
These are estimates, not a bill.

## 7. What the result can and cannot claim

It can say, for two traces of one shared-prefix load, two A10Gs, one model and one engine version, with one run per cell:
- whether `PendingPrefill` changed which requests set the full TTFT p99 in `shared-942` at the 2026-12-08 budget, and by how much the full p99 moved relative to the spread three earlier runs showed;
- what it cost in engine prefix-cache hit ratio;
- whether a 2048-token step moved the full p99 under each policy, and how the policy difference looked at each budget.

It cannot say:
- that `PendingPrefill` lowers tail latency in general, or by an amount with an interval; one run per cell and five rows per tail make each p99 one observation;
- anything about more than two replicas, other models, other prompt mixes, or saturation throughput;
- anything about inter-token latency or decode throughput, which a larger step may worsen for requests already decoding; they are not endpoints (the rows record content gaps, which may be described, not judged);
- that a budget effect belongs to the budget alone if the 2048 engines' KV capacity moved, which the 5% line only bounds;
- that `PrefixAffinity` at 2048 is `PrefixAffinity` at its best on that engine, because its escape still assumes 512 (section 2.4);
- that the one-step counterfactual of section 1 predicted the outcome; it is the reason for the hypotheses, not evidence for them.

## 8. Apparatus changes on this branch

| change | where | test |
|---|---|---|
| bench rows record `X-Routing-Pending` as `routingPending` | `internal/bench/replay.go`, `httpsender.go` | `httpsender_test.go` "carries PendingPrefill's pending header into the raw row and its JSON" |
| the study, its four arms and its load | `internal/bench/study.go`, `routing2x2.go` | `routing2x2_test.go` (three tests) |
| frozen traces of `shared-942` and `shared-945` | `hack/eks-serve/prefix-route-study/frozen-traces-routing-2x2.sha256` | `TestRouting2x2TracesMatchTheFrozenChecksums` |
| engine profile `v0.27.1-a10g-prefix-cache-mbt2048` | `api/v1`, the CRD, `internal/controller/inference_engine.go` | controller unit tests and one envtest case |
| runner: `ROUTING_STUDY=2x2` sets each cell's policy and profile, puts every arm to the registry before any engine starts, and stops a cell whose engines do not report its budget | `hack/eks-serve/prefix-route-study/run.sh` | the kind rehearsal (section 10); its arm and budget helpers were broken once each against a scratch check, which is not a committed test |
| GPU case phase `routing2x2` and its GPU budget | `hack/eks-serve/gpu-case/run.sh`, `hack/eks-gitops-session.sh` | `hack/test/check-train-session-refusals.sh` (the 340-minute case) |
| scorer: H1 to H5, per-cell and per-block tables, the pending-header and budget validity lines | `hack/eks-serve/gpu-case/score_routing.py`, `prefix-route-study/score.py` (parameters only) | `test_score_routing.py` |
| rehearsal: stubs follow each cell's profile and report its budget | `hack/eks-serve/prefix-route-study/rehearse-kind.sh` | the rehearsal |

`score_routing.py` prints `../2026-12-08-gpu-case/gpu-case/`'s verdict for that archive byte for byte as before the change, and `score.py` prints the 2026-10-28 run 2 verdict unchanged (both compared against `HEAD`'s copies on 2026-12-09).

## 9. Gates before purchase

1. The owner approves this registration and the spend.
2. `feat/pending-prefill-routing` and this branch are merged to `dev` and promoted to `main` (the owner's step): Argo CD deploys the gateway, operator and CRD from `main`, and without the promotion the cluster has neither `PendingPrefill` nor the 2048 profile.
   The runner refuses neither by itself until a cell's engines fail to report the budget, or a `PendingPrefill` row lacks its header; both would stop the study after cards were bought.
3. The kind rehearsal (section 10) passes again from the committed tree; the run recorded here was from the uncommitted one.
4. `go test` of the changed packages, `bash hack/python-ci.sh` and `hack/test/check-train-session-refusals.sh` pass.
5. The Spot gate reads at most $0.80 in every zone at purchase, and g5.xlarge capacity is there.

Launch, once every gate holds:
`SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=gpucase GPUCASE_PHASES=routing2x2 TTL_MINUTES=345 hack/eks-gitops-session.sh`

## 10. Kind rehearsal, 2026-12-09

`ROUTING_STUDY=2x2 KIND_CLUSTER=routing2x2 KEEP=1 CPUSET=16-31 hack/eks-serve/prefix-route-study/rehearse-kind.sh`, $0, from the uncommitted working tree of this branch at `2007acba`.
It ran on a throwaway kind cluster, `kind-routing2x2`, made and deleted by this run, with the context named on every call.
The long-lived `kind-platform` cluster was not used: the rehearsal replaces the CRDs, operator and gateway of the cluster it runs on and stops its operator, and the earlier routing rehearsals used a throwaway cluster for the same reason.
The engines are `benchharness stub-serve` with a modelled prefix cache (the 2026-12-04 rehearsal's stub); the driver re-renders each stub when the runner moves a profile, as the stopped operator would, and waits for the rollout before reporting the engine in force.

What it shows ([`rehearsal-20261209/`](rehearsal-20261209/)):
- All eight cells ran end to end in the registered order, 08:11:23 to 09:40:40 UTC, 11.1 minutes each, and the runner's own frozen-trace, identity and sample checks passed in each (`rehearsal-log-tail.txt`).
- Every row of each `PendingPrefill` cell carries `X-Routing-Pending` (482 of 482 and 483 of 483), and no `PrefixAffinity` row does (`cells-summary.txt`).
- Each cell's engines report the budget of its arm, 512 or 2048, in their args line (`cells-summary.txt`), so the profile change reaches the engine and the runner's budget check reads it.
- `score_routing.py` recognised the study, applied every validity line except the engine pin, and printed the verdict, H1 to H5, the per-cell, per-block and tail tables (`score-routing.txt`).

What it does not show:
- **Any effect of the budget.** The stub has no scheduler, so a budget changes only the line it prints; the 512 and 2048 cells of one policy are the same within 2 ms, and the scorer calls each H4 pair "not comparable, the same requests set both".
- **Anything about the policies on a GPU.** The rehearsal's latencies and hit ratios are the stub's, and its verdict line begins "rehearsal only, not a result".
- The vLLM 0.27.1 args line at 2048, the KV capacity at 2048, Argo, or the operator rendering the new profile on EKS; the operator's rendering is covered by the unit and envtest cases, the rest only by the paid run.
- The identity read of Argo applications fails on kind (`the server doesn't have a resource type "applications"`), as in earlier rehearsals.

The full evidence (76 MB, 208 files: rows, samples, engine logs and the harness binary) is kept outside the repository, as for the earlier routing rehearsals; the three files beside this page are what the claims above rest on.

## 11. Result, 2026-12-09

Run once, in `eks-session-20261209T165534Z`, from `main` at `6166607a`, which carries sections 2 to 7 as committed in `43e6ac40` at 09:43 UTC, before the session began at 16:55 UTC.
The evidence is [`eks-session-20261209T165534Z/`](eks-session-20261209T165534Z/README.md), and the [results page](../../../results/2026-12-09-routing-2x2/README.md) summarises this section.
Every figure below is printed by `score_routing.py` in `eks-session-20261209T165534Z/prefix-route-study/verdict.txt` (cited as `verdict.txt` with its line), unless another file is named.

### What ran

- Two g5.xlarge Spot instances, the registered type, at most $0.6379 an hour over every zone at purchase (`session.log` line 34); no Spot interruption (`gpu-case/spot-interruptions.txt`).
- All eight cells, in the order of section 2.3, from 17:21:04 to 19:16:37 UTC (`prefix-route-study/run.log` lines 32 to 127).
- Every validity line of section 5 passed in every cell, so the verdict is not "incomplete" (`verdict.txt` line 1).
  That includes the KV capacity at 2048, which section 5 left unverified: "capacity bar: 393232 tokens within 5%" (line 17).
  That line is the acceptance threshold, not the capacity observed.
  Each engine logged its own: "GPU KV cache size: 393,232 tokens" in all eight 512 engine logs and "376,000 tokens" in all eight 2048 engine logs (`prefix-route-study/cells/*/engine-{a,b}.log`, line 41 in the 512 cells and line 39 or 40 in the 2048 cells).
  So the 2048 engines held 17,232 fewer tokens, 4.38% less, inside the 5% line.
- 482 rows in each `shared-942` cell and 483 in each `shared-945` cell (lines 19 to 26).
  Every row succeeded by section 3's definition, which was re-derived from `raw.jsonl` apart from the scorer.
- Every `PendingPrefill` row carried `X-Routing-Pending` and no `PrefixAffinity` row did (lines 19 to 26).

### The hypotheses

| hypothesis | outcome | figures |
|---|---|---|
| H1, tail identity, `shared-942` at 512 | different requests, **as predicted** (line 2) | `PendingPrefill` tail indexes 12, 6, 16, 7, 4; `PrefixAffinity` 15, 6, 12, 13, 7 (lines 33, 35) |
| H2, primary, `shared-942` at 512 | **NOT SUPPORTED**, within the 240.1 ms spread (line 3) | 2,470.3 against 2,610.1 ms, `PendingPrefill` lower by 139.9 ms (line 28) |
| H2, secondary, the other three pairs | within the 240.1 ms spread in all three, no verdict of their own (lines 4 to 6) | 1,865.7 against 1,972.2; 2,368.1 against 2,349.2; 1,855.4 against 1,995.2 ms |
| H3, hit ratio | **HELD** in 4 of 4 pairs (lines 7 to 10) | `PendingPrefill` lower by 0.0265 to 0.0369 (lines 28 to 31) |
| H4, budget | **not refuted** in any of the four cases; 2048 lower than 512 in all four (lines 11 to 14) | 1,972.2 against 2,610.1; 1,865.7 against 2,470.3; 1,995.2 against 2,349.2; 1,855.4 against 2,368.1 ms |
| H5, interaction, reported and not judged | `shared-942`: +139.9 ms at 512, +106.6 at 2048, difference +33.3; `shared-945`: −18.8 at 512, +139.8 at 2048, difference −158.6 (lines 15, 16) | |

**H4 as registered.** Section 4 gives H4 a direction, the spread rule and a refutation ("refuted in a case where 2048 is higher by more than 240.1 ms"), and no outcome word of its own.
No case is refuted.
The scorer prints "lower" only when the two cells' tails are different requests and the 2048 cell is lower by more than 240.1 ms (`compare_p99` in `score_routing.py`), so in each of the four cases the evidence went the stated way beyond the spread rule, which is what section 4 calls "supported", in one run.
The limits of section 7 apply: `PrefixAffinity` at 2048 still escapes on a 512 budget (section 2.4), and the budget contrast cancels a linear drift only across the two blocks (section 2.3).
The KV capacity did move with the budget, from 393,232 to 376,000 tokens (above), so H4 passed the registered comparison but this run does not separate the effect of the larger step from that of the 4.38% smaller cache, as section 7 says it cannot.

**A registered endpoint with no directional hypothesis: the p99 without compulsory misses.** `PendingPrefill`'s was higher than `PrefixAffinity`'s in all four pairs: +365.8, +82.2, +209.8 and +82.8 ms (lines 28 to 31).
Section 3 registers it per cell and its difference per pair, and no hypothesis of section 4 predicts the direction of that difference; the spread rule of section 3 is defined for the full p99 only.
So it is reported, not judged.
`PendingPrefill` escaped a prefix match 10 to 16 times per cell (lines 19, 20, 23, 24), and `PrefixAffinity` never did.
The rows tie those escapes to its slowest repeat requests: of the five rows at or above the p99 without compulsory misses in each `PendingPrefill` cell, 19 of the 20 carry `routingReason` `prefix_escape`, the boundary row included in all four (for example index 119 in `shared-942-PendingPrefill-mbt512`, 1,280.2 ms), and the other is index 58 in the same cell, a `prefix_match`.
This was read from each cell's `raw.jsonl` with the trace's first request of each prefix group left out, as `score_routing.py` computes the endpoint.
What the rows cannot show is how fast those requests would have been had they not escaped.

**The same condition as 2026-12-08 moved more than the spread.** `PrefixAffinity-mbt512` on `shared-942` is the 2026-12-08 condition: the same trace, policy, budget and instance type, in a different session, gateway build and arm position.
Its full p99 was 3,165.0 ms on 2026-12-08 (`../2026-12-08-gpu-case/gpu-case/routing-verdict.txt` line 15) and 2,610.1 ms here (line 21), 554.9 ms apart, against a spread of 26.0 ms for that cell over the three earlier runs (section 3) and the 240.1 ms the rule uses.
The hit ratio repeated, 0.8191 in both.
The rule is not changed after the fact, but a single cell's full p99 here can move by more than 240.1 ms between sessions, which weighs on every comparison above that rests on that rule, the four H4 cases included.

### Cost and teardown

The cards were scaled up at 17:11:55 UTC (`session.log` line 40) and both were terminated by the scale-down from 19:16:38 UTC, before the destroy began at 19:24:23 UTC (lines 110, 111 and 113).
The cluster billed from `terraform apply` at 16:56:12 UTC (line 9) until the destroy returned at 19:36:08 UTC (line 116).
At most 2 × 2.21 h × $0.6379, the session's dearest zone price (`prefix-route-study/price.txt`), is about $2.82 for the cards, and 2.67 h × $0.364 is about $0.97 for the cluster.
So about $3.8 for the cards and the cluster, against $4.09 expected for the same two items in section 6 ($3.00 and $1.09).
NAT data processing, $7.93 of the expected about $12.0 and of the worst case about $17.6, was not measured, so the session's total is not known.
These are estimates, not a bill.
The residue check found "nothing of this session's that charges remains" (line 114), and the destroy returned zero (line 116); at 22:01 UTC the same day an AWS API read found no instance and no EKS cluster left.
