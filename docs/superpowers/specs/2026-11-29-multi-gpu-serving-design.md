# Multi-GPU serving on one 4 x A10G node: tensor parallel against several engines behind the gateway

Date: 2026-11-29. Status: **design only; nothing bought, nothing launched; revised three times after adversarial reviews ("Revisions" at the end).** Issue [#720](https://github.com/lkhun9311/gpu-platform-control-plane/issues/720).
Budget: **$20 cap for this issue** (owner approval, inside the standing $40 cap shared with #719); registered plan worst case **$15.85**, expected about $13.
This page fixes the question, arms, workload, apparatus, metrics, registered decision rules, cost and teardown before any kit code is written.
The kit is built in a follow-up pull request, from this page, and runs only through `hack/gpu-kit-session.sh`.

## Question

With the four A10G cards of one g5.12xlarge, which deployment serves a model that fits one card better: one engine with tensor parallelism over all four (TP=4), two TP=2 engines, or four TP=1 engines behind the platform gateway, measured as the highest TTFT-bounded stable rate, TTFT and TPOT p99, goodput at an SLO and cost per 1M output tokens on the A10G capacity contract's workload?
And how close do four engines behind the gateway come to four times one engine behind it?

The platform's capacity measurements so far used one A10G (`experiments/a10g-capacity/RESULTS.md`: Qwen2.5-3B, `R_sat` 8 requests/s on one card).
The llm-d #1598 pilots ran four engines on one g5.12xlarge, but behind llm-d's router and for a routing question (`2026-11-21-llmd-1598-real-gpu-ab-design.md`), not behind this platform's gateway and not comparing TP against several engines.
So there is no evidence here on scaling a model across the four cards, on its cost, or on this gateway with more than one engine.

## Facts this rests on

| fact | value | source, date read |
|---|---|---|
| g5.12xlarge shape | 48 vCPU, 192 GiB, 4 x A10G of 22,888 MiB, 40 Gigabit network | `aws ec2 describe-instance-types`, ap-northeast-2, 2026-11-29 |
| interconnect | PCIe Gen4, no NVLink; every GPU pair `PHB`; `nvidia-smi topo -p2p r` = `NS` for every pair | NVIDIA A10 page (cited in `2026-10-27-four-gpu-nccl-design.md`); `hack/four-gpu/2026-10-29-run5/c/qualification` (in a container on EKS) |
| measured all-reduce on this type | NCCL chose `SHM` for four GPUs in one process group; bus bandwidth 3.21 GB/s at 1 MiB, 3.07 GB/s at 64 MiB (torch instrument, median of five jobs) | `hack/four-gpu/2026-10-29-run5/c/verdict.txt` |
| On-Demand price | **$6.97442/h** for the instance, effective 2026-11-01; **$7.04272/h** with the runner's $0.0683/h of gp3 and IPv4 | AWS Price List API, `regionCode=ap-northeast-2`, 2026-11-29 |
| Spot price | 2a $3.3948, 2c $3.3404, 2d $3.3919 per hour | `aws ec2 describe-spot-price-history`, 2026-11-29 07:27Z |
| Spot G and VT quota | 48 vCPU: one g5.12xlarge at a time | Service Quotas `L-3819A6DF`, 2026-11-29 |
| runner's constants | Spot cap $3.48/h + $0.0683/h (120 GB gp3, public IPv4) = $3.5483/h all in; $3.9623 worst case per session; refused above $4.00 | `hack/gpu-kit-session.sh` on `dev` |
| engine | vLLM **0.34.0** (commit `62d4bc3c7e33`; the annotated tag object is `0c57b4195da4`; PyPI x86_64 wheel sha256 prefix `79ca4b3cd74aec08`); the #1598 pilot ran this wheel on this runner (`2026-11-21-llmd-1598-real-gpu-ab-design.md`) | `gh release list`, PyPI JSON, 2026-11-29 |
| model | `Qwen/Qwen2.5-7B-Instruct` at `a09a35458c702b33eeacc393d103063234e8bc28`: 28 layers, 28 attention heads, **4 KV heads**, hidden 3,584, 7.62 B parameters | the model's Hugging Face config and model API, 2026-11-29 |
| gateway overhead on kind | with `--admission-mode=off`, the deployed 500m CPU limit and a stub engine: TTFT p99 0.55 to 0.86 ms above direct at 3 to 42 requests/s | `hack/a10g-gateway-kind/20261122T164207Z/latency.txt` |

### Why Qwen2.5-7B and not the contract's 3B

- 7.62 B parameters in fp16 are 15.23 GB (14.2 GiB); at `--gpu-memory-utilization=0.90` one card gives 20.1 GiB, so about 4 to 5 GiB remain for KV after weights and activations (**estimate**; vLLM's own `num_gpu_blocks` is read back per engine).
  KV per token = 2 x 28 x 4 x 128 x 2 bytes = 57,344 bytes, so one card holds roughly 80,000 tokens, more than 64 sequences of 640 tokens.
  The model fits one card, so all three layouts are possible, and it is large enough that splitting it is a real option.
- 28 heads and 4 KV heads divide by 2 and 4, so TP=2 and TP=4 shard KV heads without replication.
  The 3B model has 2 KV heads, so TP=4 would replicate them and waste KV memory, an unfair TP arm.
- The A10G results above are not comparable to these (different model, engine version and runner); this experiment's single-engine arm (T1x1) is its own baseline.

### What TP costs on this bus, as a prediction (not registered, not used by any rule)

An example of one **full decode-only step** per node, at the registered caps, so both sides decode the same 256 tokens per step (the real workload mixes 512-token prefills into steps, and S2 may stop an arm before its batch ever reaches 256, so this is not a prediction of M1):
- T1x4: four engines, each a batch of 64; each step reads the 15.2 GB of weights, about 25 ms at the A10's published 600 GB/s (spec sheet; not re-read today), and the four run in parallel, so about 256 tokens per 25 ms plus KV reads.
- T4x1: one engine, a batch of 256; each card reads a quarter of the weights, about 6 ms, and each of the 56 all-reduces per step (two per layer) moves 256 x 3,584 x 2 bytes = 1.84 MB; at the measured 3.07 GB/s bus bandwidth at 64 MiB, an algorithm bandwidth of 3.07 / 1.5 = 2.05 GB/s for four ranks, that is about 0.9 ms each and about 50 ms per step, so about 256 tokens per 56 ms plus KV reads.
The measured bandwidth already contains NCCL's per-call cost at that size, so nothing is added for latency.
So in a full decode step T1x4 moves roughly twice T4x1's tokens per second on this bus, using a bandwidth measured at 64 MiB for a 1.84 MB message; the engines' running-batch gauge and the share of steps with prefill are reported so that M1's result can be read against this example.
At low load the message is 7,168 bytes per call at a batch of one, so the 56 calls are bound by their latency, which nothing here has measured; whether TP=4 lowers single-request TPOT on this bus is open, which is why M2 includes an idle measurement of every layout.

## Arms

All arms use the same four GPUs and the same gateway in front, so no arm is credited with more hardware.
**Each arm is a deployment configuration, the TP size with its scaled engine caps, and a difference between arms is attributed to that configuration, not to tensor parallelism alone.**

| arm | engines | GPUs per engine | caps per engine (`--max-num-seqs`, `--max-num-batched-tokens`) | behind the gateway |
|---|---|---|---|---|
| T1x4 | 4 x TP=1 | 1 | 64, 512 | four routing records, `LeastQueue` |
| T2x2 | 2 x TP=2 (GPUs 0+1, 2+3) | 2 | 128, 1,024 | two routing records, `LeastQueue` |
| T4x1 | 1 x TP=4 | 4 | 256, 2,048 | one routing record (no choice to make) |
| T1x1 | 1 x TP=1 (engine 0 of T1x4's group, engines 1 to 3 idle) | 1 | 64, 512 | one routing record; the scaling reference |

**Why the caps scale with TP.** The A10G contract's profile is per card: 64 sequences and 512 batched tokens.
Keeping 64 for a TP=4 engine would cap it at a quarter of T1x4's concurrency and decide the result by configuration.
Scaling also changes how much of one prefill a TP engine takes in one step, its batch composition and its decode interference, which is exactly why the arms are named configurations; the unscaled TP=4 cell (64, 512) is the first one to add, not in this budget.
Everything else is the contract's (`--dtype=half --max-model-len=16384 --gpu-memory-utilization=0.90 --no-enable-prefix-caching --scheduling-policy=priority --no-async-scheduling`), read back from each engine's startup log.
vLLM's custom all-reduce needs peer-to-peer access, which this type reports as `NS`; whether vLLM falls back to NCCL is **unverified** and recorded from the log, with `NCCL_DEBUG=INFO` naming the transport (expected `SHM`, as in run 5).

**Routing policy.** `LeastQueue`, one of the gateway's three (`RoutingPolicyRoundRobin`, `RoutingPolicyLeastQueue`, `RoutingPolicyPrefixAffinity` in `api/v1/inferencedeployment_types.go`).
Prefix caching is off, so `PrefixAffinity` has nothing to use; `RoundRobin` is not run (budget), and is the first arm to add.

**HoldCap is not an arm, and why.**
The gateway applies HoldCap only when the controller reports the cap in force for an engine it rendered (`Admission` on `BackendRef`, `internal/gateway/router.go`), and a HoldCap head is served only as itself (`holdCapTargets`, `internal/gateway/holdcap.go`).
The runner has no Kubernetes GPU path: the engines run on the host and reach the gateway through selectorless Services, the shape `hack/m5b-chain-live.sh` built, where the `InferenceDeployment` is "a ROUTING RECORD, nothing more" with zero replicas.
So HoldCap cannot be in force here, and the kv-aware guard admits every request to a backend with more than one engine (`reasonMultipleEngines`, `internal/gateway/kvguard.go`).
Measuring HoldCap with several engines needs controller-rendered engines on a GPU node, which means the EKS path (`hack/eks-gitops-session.sh`, the HoldCap study's) with a g5.12xlarge node group: **an owner decision with its own budget**, not part of this $20.

## Workload: the A10G capacity contract, adapted

Reused unchanged from `a10g-capacity-673-v1` (`experiments/a10g-capacity/CONTRACT.md`): 512 input tokens as 2,506 characters of the bench prompt corpus, exactly 128 output tokens (`max_tokens = min_tokens = 128`, `ignore_eos`), greedy, streaming with `include_usage`, open-loop Poisson arrivals per seeded stage, no client concurrency cap, the outcome ledger, the completion definition, the token contract, the exclusion rules X1 to X5, the stability rule S1 to S3, completed-only latency populations and nearest-rank percentiles with no p99 below 100 completed requests.
**Every request carries the same 2,506 characters**: the contract's traces have no shared-prefix rows, so `PromptForRow` returns `PromptText` at the row's length for each (`internal/bench/prefixload.go`); with prefix caching off on every engine, the repetition cannot be cached, and it is the contract's own workload.

**A new contract id, not an edit of the old one.** `capacityrun stage` checks its contract against the pins it carries and refuses any engine image other than `VLLMV0271Image` (`cmd/capacityrun/main.go`), which is right for `a10g-capacity-673-v1`.
The kit therefore registers `multigpu-720-v1` and a new entry point that reuses `bench.HTTPSender`, the ledger and the reconciliation, and leaves the old contract's check untouched.

Changed, each for a stated reason:

| item | contract | here | why |
|---|---|---|---|
| model | Qwen2.5-3B | Qwen2.5-7B (same tokenizer family) | see above; the pilot checks that 2,506 characters still render as exactly 512 prompt tokens, and if not, the length is re-resolved by the contract's method before the main run |
| engine | v0.27.1 image | vLLM 0.34.0 wheel, plain processes | the runner runs plain processes; one version for #719 and #720 |
| path | straight at the engine | through the gateway | the question is the gateway with several engines |
| request timeout | 60 s | **20 s** | the rung bound below; 128 tokens at 100 ms each still finish in 13 s, and at S2's 2 s TTFT limit only overloaded rungs reach it |
| rung window | 60 s, the first 10 s excluded | 10 s warm-up, then **max(50 s, ⌈150 / rate⌉ s)** measured | the contract sized 50 s for its lowest rate of 3/s; a lower rate needs a longer window to expect 150 arrivals, so a healthy rung is not failed by S2's 100-request minimum |
| ladder | 3 to 28 requests/s, ascending | relative to the pilot (below) | a 4-GPU arm's knee is unknown |

**Ladder.** `R` = T1x4's last passing rung in the pilot, and `R1` = T1x1's; both are rungs of finite Poisson traces, not sustainable capacities (this repository measured 8 requests/s passing a 50 s window and failing a 135 s one, `experiments/a10g-capacity/RESULTS.md`).
Main-run rungs for T1x4, T2x2 and T4x1: **0.25, 0.5, 0.75, 1.0 and 1.25 x R**, the same absolute rates for all three, so latency is compared at equal offered load.
T1x1: **0.75, 1.0 and 1.25 x R1**, its own boundary on both sides.
In the pilot each ladder stops at its first unstable rung (contract section 3); **in the main run no arm stops early**: every arm runs every rung, in ascending order, so M3 compares every arm at every common rung (an arm that fails S2 by a little can still carry the most goodput) and the schedule's bound, which already assumes every rung, is unchanged.

## Apparatus

- `hack/gpu-kit-session.sh` with `INSTANCE_TYPE=g5.12xlarge`, unchanged: one-session machine lock, Spot only, the clock (bring-up 300 s, `run.sh` 3,300 s, upload 60 s, self-shutdown 3,720 s, termination confirmed by 4,020 s), the cost guard, the sweeper tag and teardown checks (PR #701, issue #700).
- Engines: vLLM 0.34.0 in a uv venv, one process per engine, `CUDA_VISIBLE_DEVICES` per arm, ports 8001 to 8004, CPU pinned with `taskset` (8 cores per GPU), sampled at 1 Hz.
- **Source on the instance.** The runner ships only the kit directory (`git archive` of the kit's path at `HEAD`, `hack/gpu-kit-session.sh`), so the kit has no `go.mod`, `cmd/` or `internal/` of its own; it clones this public repository on the instance, checks out the commit the runner recorded for the kit, and refuses to build if `git rev-parse HEAD` differs.
  The offline rehearsal runs from the runner's own packed inputs, not from a development checkout, so the setup bound is tested on what the instance receives.
- Gateway: a one-node kind cluster on the instance, the gateway and operator images built there from that checkout, the gateway Deployment as `config/gateway` deploys it (its 500m CPU limit included) with `--admission-mode=off`, and one selectorless Service, EndpointSlice and zero-replica `InferenceDeployment` per engine, pointing at the kind network's gateway address, as `hack/m5b-chain-live.sh` does.
  The gateway container's `cpu.stat` (`nr_throttled`, `throttled_usec`) is sampled per rung and reported as throttled time over rung time; it describes the gateway's CPU, it is not a verdict.
- **Before any purchase, an offline rehearsal on kind with stub engines** must show: the gateway spreads requests over four routing records under `LeastQueue`, a ledger and a schedule hash per rung, and visible failure on injected faults (a dropped request, a wrong token count, a backend that refuses).
  Whether the gateway picks among several zero-replica routing records is **unverified** today and is what the rehearsal checks; if it cannot, the gateway arm needs a code change and this page is revised before anything is bought.
- Scrapes of every engine's `/metrics` at 1 Hz (running, waiting, `vllm:kv_cache_usage_perc`, `vllm:inter_token_latency_seconds`, `vllm:request_success`), `nvidia-smi` at 1 Hz per GPU, and the engine logs (NCCL transport, custom all-reduce, `num_gpu_blocks`).

## Metrics

From the contract: TTFT and mean TPOT per request, **p99 first** with `n`, then p90 and p50; completed requests/s and output tokens/s over the measured window; completion ratio beside every latency; the highest stable rate by S1 to S3, which is a rate that met a TTFT bound, **not a maximum throughput**.
A rung counts as stable only with `unsent = 0` (S1 divides by sent requests, so a rung that failed to send its tail could otherwise pass), and S3 is reported by its formula, the last third's median TTFT ≤ 2 x the first third's + 100 ms, which a rise from 100 to 300 ms still passes, not as "no queue growth".

Added here:

- **Goodput at the SLO:** completed requests with TTFT ≤ 2,000 ms (the contract's S2 bound) **and** mean TPOT ≤ `SLO_TPOT`, per second of the measured window; `SLO_TPOT` = 2 x the TPOT p50 of 20 isolated requests on T1x1, rounded up to 1 ms, measured in the pilot and frozen in the amendment, the same for every arm.
- **Cost per 1M output tokens**, two ways, both always printed: **node** = all-in $/h x T / 3,600 / (output tokens of the window's requests) x 1,000,000, where T runs from the window's start until the last of its requests ended, so a backlog drained after the window is paid for, and **share** = node x GPUs used / 4.
  The three 4-GPU arms use the whole node, so for them the two are equal and their cost ratio is the inverse of their throughput ratio; for T1x1 the share is a quarter of the node figure, an accounting share (g5.xlarge, the one-card size, is $1.237/h On-Demand with a different CPU and memory shape).
  At the session's own Spot price and at On-Demand all in, $7.04272/h; a figure at the highest stable rung is that rung's cost, not the arm's best.
  A third figure, **SLO cost**, divides by the output tokens of requests that met the SLO only; all three are serving-cost estimates over the measured window, apart from the experiment's own spend below.
- **Routing balance:** each engine's share of a rung's requests by the gateway's first pick from `X-Routing-Backend` (the header names the first choice, which a fallback can change, `internal/gateway/server.go`), and, labelled separately, each engine's **engine-finished** count, the `vllm:request_success` delta with `finished_reason="length"`; the engine counts when a request finishes and the contract counts by scheduled arrival, so the two are not expected to match at a window's edges; and the time-averaged coefficient of variation of outstanding requests across engines.
- **Idle TPOT and output check per layout:** 10 sequential requests on T1x1, T2x2 and T4x1 in every main session, each one of 10 fixed, distinct 512-token prompts registered with the kit; the mean TPOT p50 of each layout, so single-request latency is measured where no layout is loaded, and the output token IDs.
  The first 16 token IDs of T2x2 and T4x1 must match T1x1's for at least 9 of 10 prompts; a layout that fails is OUTPUT MISMATCH, its performance outcomes are reported but withheld from every verdict, because a layout that generates wrong tokens fast would otherwise win (the token contract alone cannot see it, with `ignore_eos` and exact lengths). A divergence after a near-tied logit is recorded with its position.
- **Scaling efficiency** = T1x4's highest stable rate / (4 x T1x1's), as an interval (below).

## Registered decision rules

"2 of 3" = at least two of the three seeds; a descriptive acceptance rule, not a statistical test; every seed's value is published beside the outcome.
**A latency comparison at a rung** is made only where both arms have completion ≥ 0.99 and at least 100 completed requests in that seed; otherwise that seed and rung is NOT COMPARABLE and counts toward neither outcome.
**A highest stable rate is a bracket** `[lo, hi)`: `lo` the last passing rung (0 if the first fails), `hi` the first failing rung (∞ if every rung passes), on finite traces of the stated window; two brackets are ordered only when they do not overlap, otherwise NOT DECIDED.
**How a ratio becomes a word, for M2 and M3:** per seed (or session, for M2's idle part), a ratio is a **win** at ≤ 0.80 for latency (≥ 1.10 for goodput), a **loss** at ≥ 1.25 (≤ 0.90), and **inside the band** between.
Two or more wins and no loss gives the rule's first word; two or more losses and no win its mirror; every comparable seed inside the band gives WITHIN THE BAND; at least one win and one loss gives DIRECTIONS DISAGREE; anything else gives INSUFFICIENT EVIDENCE; fewer than two comparable seeds gives NOT COMPARABLE.
The registered example: M2 ratios 0.60, 0.95, 1.05 give INSUFFICIENT EVIDENCE, and 0.60, 1.60, 1.00 give DIRECTIONS DISAGREE.

| # | question | rule | outcome words |
|---|---|---|---|
| M1 | configurations at saturation | T1x4's bracket lies wholly above T4x1's in 2 of 3 seeds; the same test for T1x4 against T2x2, and for T2x2 against T4x1 | per pair: FIRST CARRIES MORE / SECOND CARRIES MORE / NOT DECIDED AT THIS GRID |
| M2 | latency at low load | (a) idle: the ratio of T4x1's idle TPOT p50 to T1x1's, per session, and the same for T2x2; (b) under load: at 0.25 x R and 0.5 x R, the ratio of T4x1's TPOT p99 to T1x4's per seed, and TTFT p99 the same way; each by the ratio rule above | per part, metric and rung: TP LOWERS IT / SEVERAL ENGINES LOWER IT / WITHIN THE BAND / DIRECTIONS DISAGREE / INSUFFICIENT EVIDENCE / NOT COMPARABLE |
| M3 | goodput at the SLO | At each common rung, every arm having run it: for each pair of arms, the ratio of goodput per seed by the ratio rule above; both zero counts as inside the band | per rung and pair: FIRST HIGHER / SECOND HIGHER / WITHIN THE BAND / DIRECTIONS DISAGREE / INSUFFICIENT EVIDENCE; an arm with OUTPUT MISMATCH is listed but not ranked |
| M4 | the deployment's scaling with four engines | The efficiency interval [T1x4 lo / (4 x T1x1 hi), T1x4 hi / (4 x T1x1 lo)] lies wholly at or above **0.75**, or wholly below, in 2 of 3 seeds | SCALES AT 75% OR MORE / BELOW 75% / NOT DECIDED |
| M5 | routing balance | Under T1x4 at every passing rung, every engine's share of first picks is within **25% ± 5 points**, with the engine-finished shares printed beside it | BALANCED / UNBALANCED at the rungs named; NO PASSING RUNG if T1x4 passed none |
| M6 | cost | Cost per 1M output tokens (node and share) at each arm's highest stable rung, Spot and On-Demand | reported per arm; follows M1 for the 4-GPU arms, so it adds no separate verdict |

Each rule can come out more than one way: M1 and M3 have outcomes in both directions; M2 and M3 map every set of seeds to exactly one word, disagreement and too little evidence included; a bracket that is not monotone (a passing rung above a failing one, possible now that no arm stops early) is NON-MONOTONE and orders nothing; M4 has both directions and an honest NOT DECIDED, which the 25% rung spacing makes likely when the efficiency is near 75%; M5 fails on a skewed placement.
**M4 is the deployment's scaling, gateway and host included:** four engines on one node also share host CPU, memory bandwidth and PCIe, and no direct-to-engine control is in the budget, so a result below 75% is not attributed to the gateway or to `LeastQueue`; M5 and the throttling figure are reported beside it as descriptions.

**Instrumentation validity, per rung:** the contract's ledger identities, token contract (X3), reconciliation (X4) and dispatch lag (X5); the schedule's hash equals the other arms' at that rate and seed; each engine's flags and TP size read back; M1 and M3 are decided from the client ledger only.
The engine counters are checked against the client only in the idle measurements, where nothing fails and no window edge cuts a request: there the engines' `finished_reason="length"` deltas must equal the requests sent.
An invalid rung is reported with its cause and excluded, never rerun inside the budget.

## Cells, time and cost

| part of one main session | bound |
|---|---:|
| setup: venv and vLLM, model (15.2 GB; a 15.8 GiB download took 47 s on this runner), kind, gateway and operator images | 500 s (**unmeasured**; the pilot measures it) |
| engine starts: TP=1 x 4, TP=2 x 2, TP=4 x 1 | 3 x 150 = 450 s |
| idle TPOT, 10 sequential requests on each of T1x1, T2x2, T4x1 | 120 s |
| one rung: 10 s warm-up + window + 20 s timeout + 5 s idle + 30 s drain bound | 65 s + window |
| five rungs of one 4-GPU arm | 575 s at R = 15.2/s, 585 s at 10.1/s, 614 s at 6.75/s |
| three rungs of T1x1 | 345 s at R1 = 5.1/s, 354 s at 3.4/s, 405 s at 2.25/s |

**T2x2 is conditional, registered now.** With all four arms the session ends at 3,149 s for R = 15.2/s and R1 = 3.4/s, 3,179 s for 10.1 and 3.4, 3,230 s for 10.1 and 2.25, and 3,317 s for 6.75 and 2.25; without T2x2 every one of those combinations ends by 2,710 s.
So the amendment prints the session's schedule from the pilot's `R`, `R1`, setup and start times: if it ends by 3,200 s with T2x2, T2x2 runs; otherwise the main run is T1x4, T4x1 and T1x1, and the M1 pairs and M2 parts that name T2x2 are reported as not run.
No rung is dropped from an arm that runs, because a dropped top or bottom rung would open its bracket.
Engine groups run in an order rotated per seed (TP=1, TP=2, TP=4 / TP=2, TP=4, TP=1 / TP=4, TP=1, TP=2), T1x1 inside the TP=1 group; drift between groups is a named threat.

**Pilot (one session).**

| step | bound |
|---|---:|
| setup; host topology (`topo -m`, `topo -p2p r`); the 512-token check | 500 s |
| TP=1 group start; 20 isolated requests on T1x1 for `SLO_TPOT` | 150 + 60 s |
| T1x1 ladder 1, 1.5, 2.25, 3.4, 5.1, 7.6 /s, stopping at the first unstable rung | windows 150, 100, 67, 50, 50, 50: 467 + 6 x 65 = 857 s |
| T1x4 ladder 2, 3, 4.5, 6.75, 10.1, 15.2, 22.8 /s, the same rule | windows 75, then 50 x 6: 375 + 7 x 65 = 830 s |
| TP=2 start, the 10-prompt idle TPOT and output check, and one T2x2 rung at about half the T1x4 knee; TP=4 start, the same check and one T4x1 rung, likewise; T1x1's check in the TP=1 group; NCCL transport and custom all-reduce state per TP size | 2 x (150 + 40 + 115) + 40 = 650 s |
| **total** | **3,047 s** |

Go for the main run only if both ladders bracketed a knee, T1x4 and T4x1 served the token contract and passed the output check, the gateway spread T1x4 across four engines, and the printed main schedule ends by 3,200 s.
T2x2 is judged on its own: if its TP=2 start, token contract or output check fails, or the schedule does not fit with it, the main run is T1x4, T4x1 and T1x1, and the T2x2 parts are reported as not run with the reason.
`R`, `R1`, `SLO_TPOT`, the measured setup and engine-start times are committed as a registration amendment before the first main session.

**Sessions and cost.** Per session the worst case is $3.5483/h x 4,020 s / 3,600 = **$3.9623**.

| | sessions | worst case | expected |
|---|---:|---:|---:|
| pilot | 1 | $3.96 | about $3.4 (about 3,550 s launch to termination at $3.34 + $0.0683 = $3.41/h) |
| main, seeds 1, 2, 3 | 3 | $11.89 | about $10.2 (about 3,600 s each) |
| **total** | **4** | **$15.85** | **about $13** |

A reclaimed session is excluded under X1; one rerun is a fifth session ($19.81 worst case in all, under $20) and a separate spending decision.
With #719's plan, both issues together are at most 8 sessions, **$31.70** worst case; with one extra session each, 10 sessions, **$39.62**, inside the standing $40 cap; sessions of the two issues never overlap (one Spot quota, one lock).
If the budget must shrink: drop T2x2, then the third seed (every rule then rests on two seeds that must agree).

## What each result would mean

- **M1 favours T1x4, M2 favours T4x1:** the expected trade on PCIe without P2P; the TP=4 configuration buys latency at a throughput cost, and the post states both sizes and the cost per 1M tokens.
- **M1 favours T4x1:** unexpected on this bus; checked against the NCCL transport, `num_gpu_blocks` and the scaled caps before it is reported, and attributed to the configuration, not to TP alone.
- **M4 below 75%:** the four-engine deployment on one node lost capacity against four times one engine; M5 and the throttling figure describe placement and the gateway's CPU, without assigning the loss.
- **No difference anywhere:** reported as measured at this grid and this workload, with no cause assigned; a coarse grid and three seeds can hide a real difference.

## What this cannot show

- NVLink, NVSwitch or multi-node TP and pipeline parallelism: one PCIe node without peer-to-peer.
- HoldCap or the kv-aware guard with several engines (see "HoldCap is not an arm"), `RoundRobin` and `PrefixAffinity`, and more than one gateway replica.
- The gateway's own share of any scaling loss: there is no direct-to-engine control.
- Models that do not fit one card (where TP is required, not chosen), long prompts where KV memory binds (at 640 tokens a request, KV does not bind on one card), other output lengths, and distinct prompts (the contract repeats one).
- Any general capacity of the A10G or of g5.12xlarge: one model, one engine version, one workload, three seeds, one session at a time.

## Threats

- **Cap scaling decides part of the result:** `64 x n` sequences and `512 x n` batched tokens per TP=n engine is one reasonable rule; vLLM's defaults are another, and the result holds only for this rule.
- **Engine groups are sequential inside a session:** the rotation spreads drift, pairing does not cancel it.
- **The gateway's 500m CPU limit:** measured negligible at up to 42 requests/s against a stub (above), but a 4-GPU arm may run above that; throttled time is reported for that reason.
- **Routing records instead of controller-rendered engines:** the gateway path is the product's, the engine lifecycle is not; nothing here says how the controller would roll out four engines.

## Teardown and evidence

The runner's own: self-shutdown at 3,720 s after `LaunchTime`, termination confirmed by 4,020 s, the sweeper's tag, the tagged-resource check, and in the run record the Spot price the runner read at launch and the cost bound it computed (a bound; a billed amount is quoted only from AWS billing data); kind lives on the instance and ends with it, so no cluster outlives the session.
The run record (a directory per session under `hack/gpu-kit-runs/`, named for the date, this issue and the session) holds the raw rows, ledgers, engine and gateway logs, `/metrics` scrapes, the scorer's output, the termination proof and an attempt-ledger row for every launched or refused session.

## Revisions

**First revision, 2026-11-29, after codex `gpt-6.2-astra` (high, read-only) reviewed the first draft.** Each finding was checked against the cited file before it was accepted.

| was | why it was wrong | now |
|---|---|---|
| 60 s rungs at every rate, T1x1 from 1/s | a 50 s window at 1/s expects 50 arrivals, so S2's 100-request p99 fails on a healthy engine | measured window max(50 s, 150 / rate) |
| T1x1 at 1.0 and 1.25 x R / 4 | the 75% line sits at T1x1 = R / 3 = 0.333 R, above the top rung 0.3125 R, so M4 could not be decided | T1x1 at 0.75, 1.0, 1.25 x its own pilot knee; M4 on an interval with NOT DECIDED |
| "per-GPU-equal flags" | scaling the caps also changes per-step prefill share and batching, so a difference is not TP's alone | arms named configurations, caps in the arms table, unscaled TP=4 named as the first cell to add |
| a 12 ms TP=4 step cost used for low load | at a batch of one each call is 7,168 bytes and latency-bound | the estimate is for saturation only; low-load TPOT left open for M2 |
| "every prompt is distinct", `capacityrun` reused as is | `PromptForRow` repeats the corpus text, and `capacityrun` refuses a non-v0.27.1 contract | the repetition stated; new contract id and entry point, the old check untouched |
| M4 and GATEWAY-LIMITED attributed losses to the gateway | no direct-to-engine control; host contention is shared; a throttled second is not lost request time | M4 is the deployment's scaling; throttling descriptive; balance from engine counts, the header as first pick |
| On-Demand $6.97442/h beside the Spot all-in rate; expected "$12" | different cost scopes; the table summed to $13.2 | On-Demand all in $7.04272/h; node and share cost; header and table agree; totals with reruns stated |

**Second revision, 2026-11-29, after a second codex `gpt-6.2-astra` review of the first revision.** Again each finding was checked against the cited source.

| was | why it was wrong | now |
|---|---|---|
| validity required the engines' `vllm:request_success` deltas to equal the client's completions | the counter has `abort` and `error` reasons, the engine counts at finish and the contract by scheduled arrival | M1 and M3 from the client ledger; engine counts checked only at idle; M5 on first picks with engine-finished shares beside |
| a 3,200 s schedule assuming every window was 50 s | a bracketed T1x1 knee is at most 3.4/s on the old ladder, so its lowest rung needs at least 59 s; the reduction dropped top rungs and opened brackets | timeout 20 s; T1x1 ladder to 7.6/s; schedules computed for several knees; T2x2 conditional, registered now; no rung dropped from an arm that runs |
| M2 "no difference" for ratios 0.60, 1.60, 1.00; M5 true with no stable rung; M3 with one arm left | outcomes asserted without evidence | DIRECTIONS DISAGREE, NOT COMPARABLE, NO PASSING RUNG and ONE ARM LEFT added; "no difference anywhere" assigns no cause |
| brackets read as capacity | finite traces: 8/s passed a 50 s window and failed a 135 s one in this repository | `R`, `R1` named last passing rungs; brackets labelled as such |
| TP cost compared a TP=4 batch of 64 with four TP=1 engines of 64 each | different tokens per node step | per-node comparison at 256 tokens a step; 1.84 MB messages; no latency added on top of a measured bandwidth; idle TPOT of every layout measured for M2 |
| "every serving measurement used one A10G"; commit `0c57b4195da4`; "actual spend" | #1598 ran four engines (behind llm-d's router); that hash is the tag object; the runner records a bound | sentence narrowed; commit `62d4bc3c7e33`; bound and billed amount named apart; SLO cost added |

**Third revision, 2026-11-29, after a third codex `gpt-6.2-astra` review; the last review round before the owner reads the page.** Each finding was checked against the cited source.

| was | why it was wrong | now |
|---|---|---|
| a rung could pass without sending its whole schedule; S3 called "no queue growth" | S1 divides by sent requests; S3 passes 100 to 300 ms | `unsent = 0` required; S3 reported by its formula |
| M2 ratios 0.60, 0.95, 1.05 had no word; M3 stopped arms early | the rules had only win and no-difference branches; an arm failing S2 by a little can still carry the most goodput | one ratio rule with five words and registered examples; no early stop in the main run (the bound already assumed every rung); NON-MONOTONE brackets order nothing |
| serving cost charged only the window | tokens drained after it were counted, the drain time was not | node cost charged to the last request's end |
| "T1x4 carries about twice T4x1" as a prediction | it is a full decode-only step; the workload mixes prefills and S2 may stop an arm first | labelled an example; running-batch and prefill-step share reported |
| no output check across layouts | with `ignore_eos` and exact lengths, a layout producing wrong tokens fast would pass the token contract and win | 10 fixed distinct prompts per layout, first 16 token IDs against T1x1, OUTPUT MISMATCH withheld from verdicts |
| a T2x2 start failure stopped the whole main run; images "built from the kit's committed tree" | the go condition named all three layouts; the runner ships only the kit directory, with no `go.mod` | T2x2 judged on its own; the kit clones the public repository at the recorded commit, and the rehearsal runs from the runner's packed inputs |
