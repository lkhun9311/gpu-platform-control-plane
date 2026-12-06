# Prefill/decode disaggregation with KV transfer against aggregated engines, on one 4 x A10G node

Date: 2026-11-29. Status: **design only; nothing bought, nothing launched; revised three times after adversarial reviews ("Revisions" at the end).** Issue [#719](https://github.com/lkhun9311/gpu-platform-control-plane/issues/719).
Budget: **$20 cap for this issue** (owner approval, inside the standing $40 cap shared with #720); registered plan worst case **$15.85**, expected about $12 to $13.
This page fixes the question, arms, workloads, apparatus, metrics, registered decision rules, cost and teardown before any kit code is written.
The kit is built in a follow-up pull request, from this page, and runs only through `hack/gpu-kit-session.sh`.

KV and P/D engine internals upstream are owned by the runtime session (`storage/open-source/contributions/scoping/pd-kv-transfer-scoping.md`).
This page measures from the platform side and proposes no upstream change; anything upstream-relevant found here is handed to that session first.

## Question

On one g5.12xlarge (four A10G cards on PCIe, no NVLink, no RDMA between the cards), with vLLM's `NixlConnector`, does splitting prefill and decode onto separate GPUs change the decode stalls a user sees, the first-token latency, goodput at a joint TTFT and TPOT SLO, and cost per 1M output tokens, against aggregated engines on the **same number of GPUs**, and what does the KV transfer cost on this bus?

What the upstream documentation already says, and what this experiment is therefore testing rather than discovering:

- vLLM: disaggregated prefill exists to tune TTFT and ITL separately and to control **tail ITL**, and "Disaggregated prefill DOES NOT improve throughput" (`docs/features/disagg_prefill.md` at `v0.34.0`, commit `62d4bc3c7e33`, read 2026-11-29).
  The same page says chunked prefill with a proper chunk size "also can achieve the same goal".
- llm-d: P/D is suggested for medium-large models and long inputs ("10k ISL | 1k OSL, not 200 ISL | 200 OSL"), and "Without RDMA, NIXL falls back to TCP for transfer which is not efficient and should only be used for testing and development" (`docs/architecture/disaggregation/pd-disaggregation.md` at llm-d `v1.0.0`, read 2026-11-29).

So the expected result on this hardware is **shorter decode stalls, higher TTFT and a lower TTFT-bounded rate for P/D**, and the value is the measured size of each, with the KV transfer cost on a PCIe box without peer-to-peer measured rather than assumed.
A null or negative result is a likely and reportable outcome (see "What each result would mean").

## Facts this rests on

| fact | value | source, date read |
|---|---|---|
| g5.12xlarge shape | 48 vCPU, 192 GiB, 4 x A10G of 22,888 MiB, 40 Gigabit network, EFA supported (one interface) | `aws ec2 describe-instance-types`, ap-northeast-2, 2026-11-29 |
| A10 interconnect | "PCIe Gen4 64GB/s", no NVLink in the specification table | NVIDIA A10 product page, as cited in `2026-10-27-four-gpu-nccl-design.md` (read 2026-10-26) |
| GPU topology on this type | every pair `PHB` (through the host bridge), one NUMA node; **`nvidia-smi topo -p2p r` reports `NS` (not supported) for every pair** | `hack/four-gpu/2026-10-29-run5/c/qualification` (inside a container on EKS, 2026-10-29); re-read on the host in the pilot |
| what NCCL chose there | `SHM` for one process group over four GPUs, never `P2P`; all-reduce bus bandwidth about 3.1 GB/s at 64 MiB | `hack/four-gpu/2026-10-29-run5/c/verdict.txt` |
| On-Demand price | **$6.97442/h** for the instance, effective 2026-11-01; **$7.04272/h** with the runner's $0.0683/h of gp3 and IPv4, the figure comparable to the Spot all-in rate | AWS Price List API (`aws pricing get-products`, `regionCode=ap-northeast-2`), 2026-11-29 |
| Spot price | 2a $3.3948, 2c $3.3404, 2d $3.3919 per hour | `aws ec2 describe-spot-price-history`, 2026-11-29 07:27Z |
| Spot G and VT quota | 48 vCPU: exactly one g5.12xlarge at a time | Service Quotas `L-3819A6DF`, 2026-11-29 |
| runner's constants for this type | Spot cap $3.48/h, plus $0.0683/h for 120 GB gp3 and a public IPv4, $3.5483/h all in, worst case $3.9623 per session billed to the 4,020 s termination deadline, refused above $4.00 | `hack/gpu-kit-session.sh` on `dev` (`type_rates`) |
| engine | vLLM **0.34.0** (commit `62d4bc3c7e33`; the annotated tag object is `0c57b4195da4`; PyPI x86_64 wheel sha256 prefix `79ca4b3cd74aec08`, uploaded 2026-11-16) | `gh release list`, PyPI JSON, 2026-11-29 |
| connector and transfer library | `NixlConnector`; vLLM 0.34.0 pins `nixl == 1.5.2` (`requirements/kv_connectors.txt`); the `nixl` 1.5.2 wheel resolves to `nixl-cu12` or `nixl-cu13` | vLLM tree at `v0.34.0`; PyPI JSON for `nixl` 1.5.2 (uploaded 2026-10-29) |
| transport | NIXL's default backend is UCX; `UCX_PROTO_INFO=y` shows which transport carries the reads; within a host the fast path is `cuda_ipc` | `docs/features/nixl_connector_usage.md` at `v0.34.0` |
| transfer metrics | `vllm:nixl_xfer_time_seconds`, `vllm:nixl_post_time_seconds`, `vllm:nixl_bytes_transferred` (histograms), `vllm:nixl_num_failed_transfers`, `vllm:nixl_num_kv_expired_reqs` (counters) | `vllm/distributed/kv_transfer/kv_connector/v1/nixl/stats.py` at `v0.34.0` |
| reference proxy | `tests/v1/kv_connector/nixl_integration/toy_proxy_server.py` (blob `e2071819`): sends the prefill request with `max_tokens = 1`, `stream = false` and `kv_transfer_params.do_remote_decode = true`, then the decode request; **if the prefill response carries no `kv_transfer_params` it still sends the decode request**, which then prefills locally | vLLM tree at `v0.34.0`, lines 222 to 236 |
| model | `Qwen/Qwen2.5-3B-Instruct` at `aa8e72537993ba99e69dfaafa59ed015b17504d1`: 36 layers, 16 attention heads, **2 KV heads**, head dim 128, 3.09 B parameters | the model's Hugging Face config and model API, 2026-11-29 |

**Not measured anywhere yet, and stated as unknown** (runtime session, 2026-11-29): the single-node PCIe limits of a KV transfer on this instance.
There is no GPU vLLM P/D kit in this repository or in the runtime session's records, so nothing here reuses a proven P/D apparatus.
`topo -p2p r = NS` means `cuda_ipc` between two of these cards is probably unavailable, so UCX is expected to stage through host memory or fall back to TCP; **which one it picks is unverified** and is the pilot's first record.

### KV bytes per request

KV per token = 2 (K and V) x 36 layers x 2 KV heads x 128 x 2 bytes (fp16) = **36,864 bytes**.

| prompt | KV moved per request | at 3.1 GB/s (the NCCL SHM figure, a different path) | at 1 GB/s (an assumed TCP floor) |
|---:|---:|---:|---:|
| 512 tokens | 18.9 MB | 6 ms | 19 ms |
| 4,096 tokens | 151.0 MB | 49 ms | 151 ms |

Both bandwidth columns are **assumptions for scale, not predictions**; the pilot measures the real figure.

## Choices and the alternatives not taken

| choice | taken | not taken, and why |
|---|---|---|
| engine and connector | vLLM 0.34.0 `NixlConnector` over UCX | **SGLang P/D:** the bootstrap-room reuse bug sgl-project/sglang#51980 can mix KV between requests, and its fix #52056 is still **open, not merged** (read 2026-11-29), so no released version can be pinned with it (`storage/open-source/contributions/sglang/pd-room-reuse-51980/`). **`MooncakeConnector`:** llm-d lists it for InfiniBand; its TCP path failed under 64-thread bursts on 0.3.13.post1 from admission limits raised in 0.3.14 (Mooncake #3710), and the runtime session's CPU loopback results do not carry over to the CUDA wheel (`.../mooncake/5585-tcp-burst/README.md`); a second connector does not fit the budget. **LMCache:** adds a server process and its own buffer lifetime (`.../lmcache/gdn-retired-state-6778/`), a variable the question does not need |
| orchestration | a kit proxy on the host, one process, both arms through it | **llm-d's P/D path:** needs an `InferencePool`, LWS `DisaggregatedSet` and a Gateway API implementation (llm-d `guides/pd-disaggregation` at `v1.0.0`), validated on H200 and AMD with RDMA, not on PCIe A10G; it is the follow-up once the engine-level effect is known. **This repository's gateway:** has no two-phase prefill-then-decode routing, and on the GPU runner there is no Kubernetes (`hack/a10g-gateway-kind.sh` header); that gap is a finding, recorded below |
| nodes | one node, GPUs pinned by `CUDA_VISIBLE_DEVICES` | **two nodes:** the runner buys one instance per session (one-session lock), the Spot quota is one g5.12xlarge, and g5.xlarge has no EFA, so a two-node run would be TCP over the VPC with a new runner; out of scope |
| instance | g5.12xlarge Spot | **g6.12xlarge** (4 x L4, Spot $2.57 to $2.61/h on 2026-11-29): not in the runner's `type_rates`, and every A10G result here would stop being comparable |
| model | Qwen2.5-3B-Instruct, the A10G contract's | a 7B model would make each prefill longer and each transfer larger, and which way that moves the comparison is not known in advance; kept for #720, where TP needs it, and named here as a threat |

## Arms

Every engine runs the same flags except `--kv-transfer-config`.
**The comparison is always at equal GPU count**, so P/D is never credited with more hardware.

| block | arm | GPUs | what runs |
|---|---|---|---|
| **A** (2 GPUs) | AGG2 | 0, 1 | two aggregated engines, the proxy sends each request to the engine with fewer outstanding requests |
| A | PD11 | 0 = prefill, 1 = decode | one `kv_producer`, one `kv_consumer`, `"kv_load_failure_policy": "fail"` |
| **B** (4 GPUs) | AGG4 | 0 to 3 | four aggregated engines, least outstanding |
| B | PD31 | 0, 1, 2 = prefill, 3 = decode | three producers, one consumer; the proxy picks the prefill engine with fewer outstanding prefills |

**3P1D is a pre-chosen layout, not a balanced one.**
W2's prefill is 4,096 tokens, and the llm-d #1598 pilot measured about 8,869 prompt tokens/s for this model on one A10G, but as the median TTFT of 2,048-token requests under different engine flags (`2026-11-21-llmd-1598-real-gpu-ab-design.md`), so it is only a scale.
At that rate three producers would supply about 3 x 8,869 / 4,096 = 6.5 requests/s, and the one consumer would then need about 6.5 x 256 = 1,663 output tokens/s; whether one A10G decodes that much at 64 sequences is **unknown**.
So the pilot measures each side's service rate (below), and every block-B result is reported as "the pre-chosen 3P1D layout", never as P/D at its best ratio.
1P3D, 2P2D and heterogeneous TP are not run.

**Engine flags (every arm):** the `v0.27.1-a10g` profile's settings as the A10G contract records them, carried to 0.34.0: `--dtype=half --max-num-seqs=64 --gpu-memory-utilization=0.90 --no-enable-prefix-caching --max-num-batched-tokens=512 --scheduling-policy=priority --no-async-scheduling`, with `--max-model-len=8192` (W2 needs 4,352) and the default block size 16.
Prefix caching stays off, so no arm reuses a prompt.
Every flag is read back from each engine's startup log; a flag 0.34.0 rejects stops the pilot, and the replacement is registered in the amendment, not chosen during a main session.

**Transport (registered, with one fallback):** `kv_buffer_device` `cuda` and UCX's default transports; `UCX_PROTO_INFO=y` on both sides, and the transport UCX names for KV reads is recorded per session.
If the pilot shows KV loads failing or `vllm:nixl_num_failed_transfers` above 0 at idle, the registered fallback is `kv_buffer_device` `cpu` (the compatibility matrix marks "Host buffer" supported for dense transformers); if both fail, the main run is not bought and the page reports P/D as not runnable on this instance with this version.

## Workloads

| id | prompt | output | role |
|---|---|---|---|
| **W2** | 4,096 random token IDs, distinct per request | exactly 256 (`max_tokens = min_tokens = 256`, `ignore_eos`) | the registered comparison: 16:1, the input-heavy ratio llm-d points to, at the sizes a 3B model on a 24 GB card allows; the absolute prefill time and KV bytes differ from llm-d's examples, so no direction is predicted from the ratio alone |

The contract's own shape (512 in, 128 out, `a10g-capacity-673-v1` section 1) is **not run**: at 175 s a cell it does not fit the pilot, and it is a comparison shape, not a negative control that must show no effect; it is the first workload to add.

Prompts are sent to `/v1/completions` as token-ID arrays, so the token counts are exact and no chat template differs between arms; this deviates from the contract, which sends text through the chat template.
Greedy (`temperature 0`), streaming with `include_usage`, open-loop Poisson arrivals from a precomputed absolute schedule, seeded per cell; the sender never waits for an earlier response (contract section 1).
Request timeout **30 s** (contract: 60 s), so the cell bound fits; a request still open at 30 s is failed with kind `timeout`.

**Window length follows the rate.** Each cell's measured window is **max(120 s, ⌈150 / rate⌉ s)** after a 10 s warm-up, so the expected number of arrivals is at least 150 and a Poisson draw falls under the 100 a p99 needs with probability below 0.01% (the contract's own reasoning for its 60 s rung, section 3).

## Apparatus

- `hack/gpu-kit-session.sh` with `INSTANCE_TYPE=g5.12xlarge`, unchanged: one-session machine lock, Spot only, the clock (bring-up 300 s, `run.sh` 3,300 s, upload 60 s, self-shutdown 3,720 s, termination confirmed by 4,020 s), the $4.00 per-session cost guard, sweeper tag and teardown checks (PR #701, issue #700).
- Plain processes on the host, no Kubernetes: vLLM 0.34.0 and `nixl` 1.5.2 in a uv venv on the runner's Python 3.12.15; the `nixl-cu12` or `nixl-cu13` variant must match `torch.version.cuda`, recorded.
- `VLLM_NIXL_SIDE_CHANNEL_PORT` unique per engine; engines on ports 8100 to 8103; CPU pinned with `taskset`: 8 cores per engine, 4 for the proxy, 4 for the sender, sampled at 1 Hz.
- **The proxy** is the kit's own single process, following `toy_proxy_server.py`'s request flow for P/D with one deliberate difference: **a prefill response without `kv_transfer_params` fails the request** (recorded as a failure of kind "no KV parameters") instead of sending it to the consumer, so the consumer never silently prefills locally.
  Its aggregated mode forwards the unchanged request to the least-outstanding engine; both arms cross the same process.
  Per request it logs: prefill sent, prefill response received, decode sent, decode first content, last content; the chosen producer is recorded.
- Scrapes of every engine's `/metrics` before and after each cell, and at 1 Hz during it: `vllm:num_requests_running`, `vllm:num_requests_waiting`, `vllm:kv_cache_usage_perc`, `vllm:inter_token_latency_seconds`, `vllm:prompt_tokens` and the `vllm:nixl_*` series; `nvidia-smi` at 1 Hz (utilization, memory, PCIe throughput counters).
- The pilot records, on the host: `nvidia-smi topo -m`, `nvidia-smi topo -p2p r`, `ucx_info -d`, the UCX protocol lines, and the NIXL version actually loaded.

**Gate: the remote KV path is really used, and its output is right** (validity, in every session, each time a P/D group comes up).
- Output: 8 W2 prompts sent one at a time, idle, greedy, through each producer of the group (PD11's one, each of PD31's three); the output token IDs are stored, and the first 16 must match the reference token IDs AGG produced for the same prompts in the pilot (committed in the amendment) for at least 7 of 8 per producer, and **no prompt may mismatch through every producer**, so one prompt that is always wrong is not hidden by the other seven.
  fp16 batch shapes and NIXL's own KV layout (`NixlConnector` requests `LBHNC` for this model at `v0.34.0`, while AGG keeps the default) differ between the paths, so a later divergence is reported, not gated; the layout each engine actually used is read from its log.
- Transfer: per producer, every gate request returned `kv_transfer_params`, the consumer's `vllm:nixl_xfer_time_seconds` count rose by at least the number of gate requests routed through that producer (the histogram is updated per completed transfer handle, not per request) with no failed transfer, `vllm:nixl_bytes_transferred` rose by at least 8 x 4,096 x 36,864 bytes, and the consumer's `vllm:prompt_tokens_by_source` (sources `external_kv_transfer` and `local_compute` at `v0.34.0`, `vllm/v1/metrics/stats.py`) attributes at least 99% of the gate's prompt tokens to the external transfer.
  These identities are checked only at idle, where nothing fails; under load the counts are kept apart (below).
- The gate's result is one of four words: PASSED; OUTPUT MISMATCH (tokens fail the rule above); REMOTE TRANSFER FAILED (a missing `kv_transfer_params`, a failed transfer, or local compute above 1%); NOT CONFIRMABLE (the NIXL histogram or the by-source counter recorded nothing, which vLLM does when its transfer telemetry is empty, so the path is unproven rather than broken).
  Only PASSED lets that group's cells run; the others are reported with their logs, and only REMOTE TRANSFER FAILED on both transports supports "P/D does not run on this instance".
- Gate requests ask for 16 output tokens, so a gate is 8 requests of about 1 s per producer.
- A group that fails the gate reports P/D as not working through that producer and runs no P/D cell.

## Metrics

Reused from the A10G contract (sections 2 and 4): TTFT from dispatch to the first non-empty content frame; nearest-rank percentiles **p99 first**, with `n`; **latency populations are completed requests only, with the completion ratio beside every figure**; no p99 below 100 completed requests (`insufficient (n=...)`); the outcome ledger `planned = unsent + sent`, `sent = completed + rejected + failed`; exclusion rules X1 to X5.

- **Decode stalls (the claimed benefit).** Per completed request, its **worst gap** between consecutive content frames; the cell's figure is the p99 over completed requests, and R1 is decided on it.
  Reported beside it, never merged into it: for each timed-out request, the gap from its last frame to its timeout, which is only a **lower bound** on that stall (a request whose last frame came at 29.9 s shows 0.1 s however long it then stalled), and the share of requests that failed before their first frame.
  A long pause in one request shows here whole, where a per-request mean dilutes it (one extra second over 255 gaps moves TPOT by 3.9 ms).
  Frames can merge tokens, so a gap is a client-visible stall, not one token's latency; the decode engines' `vllm:inter_token_latency_seconds` p99 (bucket bound) is reported beside it as ITL.
- **TPOT**, the contract's per-request mean, `(last content - first content) / (completion_tokens - 1)`, reported and named "mean TPOT per request".
- **KV transfer:** per cell, the p50 and p99 bucket bounds of `vllm:nixl_xfer_time_seconds` on the consumers, bytes per transfer, **per-transfer rate** = Σ bytes / Σ transfer time (overlapping transfers each count their own time, so this is not the link's throughput), and **wall-clock volume** = Σ bytes / the cell's duration; failed transfers and expired KV counted; the proxy's decode-sent-to-first-content time beside it.
  None of these is presented as a share of TTFT: the transfer overlaps the consumer's queue, and under the host-buffer fallback some device-to-host copying can fall outside NIXL's timer.
- **Load accounting for P/D, kept apart:** requests sent to a producer, prefill responses with and without `kv_transfer_params`, decode requests sent, transfers completed (`vllm:nixl_xfer_time_seconds` count), transfers failed and KV expired, and client completions; they are not required to be equal, and every failure among them stays in goodput and in S1.
- **Per-side load in block B:** producer prefill completions per second, consumer output tokens per second, and each side's `vllm:num_requests_waiting` trend; these describe the layout at the rates run, not either side's maximum service rate.
- **Goodput at the joint SLO:** completed requests with TTFT ≤ `SLO_TTFT` **and** mean TPOT ≤ `SLO_TPOT`, per second of the measured window.
  `SLO_TTFT` = 3 x and `SLO_TPOT` = 2 x the p50 of 20 isolated W2 requests on one idle AGG engine, rounded up to 10 ms and 1 ms, measured in the pilot and frozen in the amendment.
- **TTFT-bounded rate:** the highest tested rate meeting the contract's S1 (completed / sent ≥ 0.99), S2 (TTFT p99 ≤ 2,000 ms) and S3 (the last third's median TTFT ≤ 2 x the first third's + 100 ms, a trend test that a rise from 100 to 300 ms still passes, so it is reported by its formula, not as "no queue growth"), in a cell where **every planned request was sent** (`unsent = 0`); it is a rate that met a latency bound, **not a maximum throughput**.
- **Cost per 1M output tokens**, two ways, both always printed: **node** = all-in $/h x T / 3,600 / (output tokens of the window's requests) x 1,000,000, where T runs from the window's start until the last of its requests ended, so a backlog drained after the window is paid for (what an operator who bought this instance for this arm pays), and **share** = node x GPUs used / 4 (block A uses half the instance; no g5 size has exactly two A10Gs).
  At the session's own Spot price and at On-Demand all in, $7.04272/h; a figure at the highest tested rate is that rate's cost, not the arm's best cost.
  A third figure, **SLO cost**, divides by the output tokens of requests that met the joint SLO only, and is printed "no SLO tokens" when there are none.
  All three are serving-cost estimates over the measured window; the experiment's own spend, with setup, idle and drain, is the session cost below.

## Cells, time and cost

**Rates** are fixed per block from the pilot's ladder of the aggregated arm on W2: `r` = its **last passing rung** and `r_fail` = its **first failing rung** (1.5 x `r` on the pilot's ladder), for AGG2 (`r_A`, `r_A,fail`) and AGG4 (`r_B`, `r_B,fail`).
These are rungs of finite Poisson traces, not a sustainable capacity: this repository has measured 8 requests/s passing a 50 s window and failing a 135 s one on the same engine (`experiments/a10g-capacity/RESULTS.md`, "Saturation held").
Main-run rates: **0.75 x r, r and r_fail** in each block, both arms at the same rates; `r_fail` is the rate at which the aggregated arm failed in the pilot, so the direct question "does P/D pass where AGG failed" is asked at a measured point, not an interpolated one.

Per-cell bound: 15 s (drain check, scrapes) + 10 s warm-up + the measured window + 30 s timeout as the drain bound.

| part of one main session | bound, if `r_A` and `r_B` ≥ 1.67/s (every window 120 s) |
|---|---:|
| setup (venv, vLLM, NIXL, model, proxy) | 300 s (the #1598 pilot measured 67 s for its setup on this runner) |
| engine starts: AGG (4 engines at once), PD11, PD31 | 3 x 120 = 360 s (measured there: 60 to 93 s per start) |
| gates and R2's idle probes, one request at a time with 16 output tokens: AGG 20, PD11 gate 8 and probe 20, PD31 gate 24 | 72 requests, 120 s (pilot-measured, re-bounded in the amendment) |
| block A: 2 arms x 3 rates x (15 + 10 + 120 + 30) | 1,050 s |
| block B: 2 arms x 3 rates x 175 | 1,050 s |
| **total** | **2,880 s** of the kit's 3,300 s |

A knee below 1.67/s lengthens the windows (at `r_A` = 1.0/s, block A is 1,270 s); the amendment prints the session's schedule from the pilot's knees and timings, and it must end by 3,180 s.
If it does not, the registered reduction is block B entirely, which keeps block A's three rates and every rule for block A; a rate is never dropped from one block alone, because R4 needs `r_fail`.
Engine groups run in an order rotated per seed (AGG, PD11, PD31 / PD11, PD31, AGG / PD31, AGG, PD11), each gate right after its group starts, and inside a group the rates in a registered shuffled order; drift between groups is a named threat that the rotation spreads.
If setup overruns, whole rate groups (both arms at one rate) are skipped, never one arm.

**Pilot (one session).**

| step | bound |
|---|---:|
| setup, host topology, UCX transport | 300 s |
| AGG group start; 20 isolated W2 requests (SLOs) and the 8 reference outputs | 120 + 60 s |
| AGG2 ladder on W2: 0.75, 1.125, 1.69, 2.53, 3.8 /s, stopping at the first unstable rung | 5 rungs, windows 200, 134, 120, 120, 120: 694 + 5 x 55 = 969 s |
| AGG4 ladder on W2: 1.5, 2.25, 3.4, 5.1, 7.6 /s, the same rule | 5 x 175 = 875 s |
| PD11 start, gate, transfer probe (one request at a time at 512, 1,024, 2,048, 4,096 tokens, five each; idle TTFT of 20 W2 requests) | 120 + 120 s |
| PD11 one rung at the AGG2 knee; PD31 start, gate, one rung at the AGG4 knee, with the per-side load figures | 175 + 120 + 60 + 175 s |
| **total** | **3,094 s** |

**Go for the main run, per block, independently:** block A runs if PD11's gate PASSED on the registered transport or its fallback and AGG2's knee was bracketed (failing at one rung and passing at a lower one); block B runs if PD31's gate PASSED and AGG4's knee was bracketed; and the printed main schedule of the blocks that go ends by 3,180 s.
A block that does not go is reported with its reason, and the other block is still bought.
If the registered transport fails at PD11's gate, the fallback (`kv_buffer_device` `cpu`) restarts PD11 and re-gates it in the time of PD31's steps (about 530 s), so block B then has no pilot evidence and does not go; that trade is registered now, not chosen afterwards.
If a knee is not bracketed, a second pilot is a separate spending decision ($3.96 worst case, still inside this issue's $20 with the plan below only if no rerun is needed).
The pilot's values (`SLO_TTFT`, `SLO_TPOT`, `r_A`, `r_B`, the reference outputs, transport, timings) are committed as a registration amendment to this page before the first main session; no decision rule changes after the pilot's data is seen.

**Sessions and cost.** Per session the worst case is the runner's: $3.5483/h x 4,020 s / 3,600 = **$3.9623**.

| | sessions | worst case | expected |
|---|---:|---:|---:|
| pilot | 1 | $3.96 | about $3.4 (about 3,600 s launch to termination at $3.34 + $0.0683 = $3.41/h) |
| main, seeds 1, 2, 3 (one per session) | 3 | $11.89 | about $9 to $10 (about 3,100 to 3,500 s each) |
| **total** | **4** | **$15.85** (4 x 3.9623) | **about $12 to $13** |

A Spot reclaim keeps what was checkpointed and is excluded under X1; one rerun or a second pilot is a fifth session ($19.81 worst case in all, inside the $20 cap) and is a separate spending decision; nothing reruns automatically.
With #720's plan, both issues together are at most 8 sessions, **$31.70** worst case; with one extra session each, 10 sessions, **$39.62**, inside the standing $40 cap.
If the budget must shrink: drop block B.
The worst case assumes EC2 confirms each termination by its deadline; one that does not is reported, and billing past it is not bounded here (runner header, "THE COST").

## Registered decision rules

"Paired" = both arms of a block, same session, same rate and seed; "2 of 3" = at least two of the three seeds.
The 2-of-3 rule is a descriptive acceptance rule over three runs, not a statistical test; every per-seed value is published beside the outcome.

**Comparable rate.** A latency comparison at a rate is made only where **both** arms have completion ≥ 0.99, at least 100 completed requests and `unsent = 0` in that seed; otherwise that seed and rate is NOT COMPARABLE and counts toward neither outcome.
Failed requests are never given a latency; they show in the completion ratio, in goodput and in the TTFT-bounded rate.

**How a ratio becomes a word, for every ratio rule** (PD / AGG, per seed, at one rate): for R1 (lower is better) a seed is a **win** at ≤ 0.80 and a **loss** at ≥ 1.25; for R3 (higher is better) a win at ≥ 1.10 and a loss at ≤ 0.90; between the lines it is **inside the band**.
Two or more wins and no loss gives the rule's benefit word; two or more losses and no win its opposite; every comparable seed inside the band gives WITHIN THE BAND; at least one win and one loss gives DIRECTIONS DISAGREE; anything else (one win, two seeds inside) gives INSUFFICIENT EVIDENCE.
The registered examples: R1 ratios 0.60, 0.95, 1.05 give INSUFFICIENT EVIDENCE; R3 goodput ratios 1.50, 0.65, 1.00 give DIRECTIONS DISAGREE.

| # | question | rule | outcome words |
|---|---|---|---|
| R1 | decode stalls, P/D's stated benefit | **Per block and per main rate**: the ratio PD / AGG of the completed requests' worst-gap p99, paired, per seed, by the ratio rule above (win ≤ 0.80, loss ≥ 1.25); both arms' completion ratios and the timeout lower bounds printed beside each rate | per rate: P/D SHORTENS DECODE STALLS / P/D LENGTHENS DECODE STALLS / WITHIN THE BAND / DIRECTIONS DISAGREE / INSUFFICIENT EVIDENCE / NOT COMPARABLE; TIMEOUT-SENSITIVE instead, if any timed-out request's lower bound exceeds the other arm's completed p99 at that rate; the block summary names the rates at which each word holds, and a block-level word is written only if one word holds at every comparable rate and at least two rates are comparable |
| R2 | what P/D adds at idle, through this proxy | From each of the three main sessions' idle probe: PD11's W2 TTFT p50 - AGG's W2 TTFT p50, 20 sequential requests each, no queue | P/D ADDS 50 MS OR MORE AT IDLE / LESS THAN 50 MS, in 2 of 3 sessions; the figure includes the proxy's second request and the consumer's first output step, so it is never quoted as the time to move KV over PCIe; transfer time and rates reported beside it |
| R3 | goodput at the joint SLO | **Per block and per main rate**: the ratio PD / AGG of goodput, per seed, by the ratio rule above (win ≥ 1.10, loss ≤ 0.90); goodput is defined for every cell, and both zero counts as inside the band | per rate: P/D RAISES GOODPUT AT THIS SLO / P/D LOWERS GOODPUT AT THIS SLO / WITHIN THE BAND / DIRECTIONS DISAGREE / INSUFFICIENT EVIDENCE; the block summary as for R1 |
| R4 | TTFT-bounded rate and cost | Per block: each arm's last passing and first failing main rate, in ascending rate order; PD's last passing rate at least one rate above AGG's in 2 of 3 seeds, or below | PD HIGHER / PD LOWER / NO DIFFERENCE AT THIS GRID; NOT DECIDED when both pass at `r_fail` or both fail at 0.75 x r; NON-MONOTONE for an arm and seed where a higher rate passed above a lower one that failed (the rates run in shuffled order, so this can be seen), which is reported and counts toward neither outcome; cost per 1M output tokens (node, share, SLO) printed per arm beside it |

R1 and R3 have a word for each direction, for no difference, for disagreement and for too little evidence, so an observed set of seeds always maps to exactly one; R2 is a measured difference against a fixed 50 ms line (a 151 MB host-staged or TCP transfer is in that range); R4's grid includes the rate at which AGG failed in the pilot, so P/D can be found higher.

**Instrumentation validity, per cell** (separate from outcomes: an arm that overloads or times out is a result and stays in every comparison):
the ledger identities hold with `unsent = 0` (a cell that did not send its whole schedule did not apply the registered load); prompt and completion tokens equal the registered counts for every completed row; the schedule's hash equals the other arm's at that rate and seed; dispatch lag within X5; for PD, every request has its proxy phases logged and is placed in exactly one stage of the load accounting above (sent to a producer, prefilled, sent to decode, completed); the stage counts are not required to equal the NIXL counters, and failed transfers, expired KV and requests failed for missing KV parameters are outcomes, not invalidity.
An invalid cell is reported with its cause and excluded, never rerun inside the budget.

## What each result would mean

- **R1 benefit, R3 lower or no difference, R4 PD lower:** the documented trade-off reproduced on PCIe without P2P; the post states its size and the idle cost, and makes no throughput claim.
- **R1 WITHIN THE BAND or P/D LENGTHENS DECODE STALLS:** on this model and these flags, aggregated engines did not stall decode longer than P/D did; it does not say why (the 512-token chunk is one candidate, the small model another), and it does not mean P/D cannot help with larger models, RDMA or NVLink.
- **R2 at 50 ms or more:** PD11 through this proxy adds that much idle TTFT on this instance; the figure contains the serial prefill response, the second request, the consumer's scheduling and first step and any difference from NIXL's KV layout, so it is not attributed to the KV transfer, whose own time and bytes are reported beside it.
- **Block B differs from block A:** a property of the pre-chosen 3P1D layout, which the per-side load figures describe at the rates run.
- **Gate REMOTE TRANSFER FAILED on both transports:** P/D with this version did not run on this instance; reported with the UCX and NIXL logs and handed to the runtime session. OUTPUT MISMATCH and NOT CONFIRMABLE are reported as what they are, not as "P/D does not work".

## What this cannot show

- Anything about RDMA, EFA, InfiniBand or NVLink transfers: there is no RDMA between these cards and no second node; a TCP or host-staged figure is never presented as an RDMA one.
- Two-node P/D, cross-node transfer, or more than one session's hardware: one instance per session, one session at a time.
- PCIe limits in general: one instance type, one transport UCX chose, three seeds.
- Larger or MoE models, contexts beyond 4,096 tokens, heterogeneous TP, P:D ratios other than 1:1 and 3:1, prefix caching with P/D, llm-d's router or the platform gateway in the P/D path.
- Production robustness: abort, timeout and prefill restart behaviour (the stale-agent issue llm-d documents) are not exercised, except that failed transfers and expired KV are counted.

## Threats

- **Chunk size:** 512 batched tokens per step is the platform's setting and limits prefill interference in AGG; a larger chunk would lengthen AGG's stalls. The sensitivity cell (AGG2 at 2,048) is the first one to add, not in this budget.
- **Small model:** 3B makes each prefill short and each transfer small; a larger model changes both, and the result is not extrapolated to it in either direction.
- **The proxy is ours:** a Python proxy adds latency to both arms and two hops to P/D; its per-request phase times are published so that cost is visible.
- **Engine groups are sequential inside a session:** drift between groups is not cancelled by pairing; the rotation across seeds spreads it.
- **Reference outputs from the pilot:** the gate compares a later session's P/D outputs with the pilot's AGG outputs, so a different instance's numerics can move a token; the 7-of-8, first-16-token threshold allows for that, a layout error does not pass it.

## Teardown and evidence

The runner's own: self-shutdown at 3,720 s after `LaunchTime`, termination confirmed by 4,020 s, the sweeper's deadline tag, and the tagged-resource check after the session; the run record keeps `session-provenance.txt`, the termination proof, the Spot price the runner read at launch and the cost bound it computed; those are a bound, and a billed amount is quoted only from AWS billing data.
The run record (a directory per session under `hack/gpu-kit-runs/`, named for the date, this issue and the session) holds raw request rows, proxy phase logs, engine `/metrics` scrapes, UCX and NIXL logs, the scorer's output and the attempt ledger row for every launched or refused session, as `experiments/a10g-capacity/attempts.md` does.

## Platform finding recorded now

The platform serves one engine per `InferenceDeployment`, and its gateway routes a request to one backend; there is no two-phase prefill-then-decode route and no place for `kv_transfer_params` to pass between two backends.
Serving P/D through the platform would need either llm-d's router or a gateway change; this page does not propose either, and the result decides whether it is worth an issue.

## Registration amendment, 2026-12-02

The pilot `hack/gpu-kit-runs/2026-12-02-pd-719-pilot-r2` (kit commit `17d6052a`) set these values before any main session.
`experiments/pd-719/kit/registration.json` holds them, including the reference output token IDs, as `score.py registration` wrote them (sha256 `a626aa9f…`).
No decision rule above changes.

| value | registered |
|---|---|
| `SLO_TTFT`, `SLO_TPOT` | 1.59 s, 0.032 s (AGG1 idle p50 0.528 s and 0.0158 s, n = 20) |
| transport | `cuda`; PD11 and PD31 gates PASSED |
| `r_A` (AGG2 knee) | 1.125/s, failing at 1.688/s; block A goes |
| `r_B` (AGG4 knee) | 3.375/s, failing at 5.062/s; block B goes |
| projected main schedule | 3,024 s, inside 3,180 s |

The first pilot, `2026-12-02-pd-719-pilot`, stopped at the NIXL import before any measurement and registered nothing.

## Revisions

**First revision, 2026-11-29, after codex `gpt-6.2-astra` (high, read-only) reviewed the first draft.** Each finding was checked against the cited file before it was accepted.

| was | why it was wrong | now |
|---|---|---|
| ladders and main cells at 0.5 x r with 60 s or 120 s windows | at 0.5/s a 120 s window expects 60 arrivals, so S2's 100-request p99 fails on a healthy engine and the ladder stops | measured window max(120 s, 150 / rate); pilot ladders start at 0.75 and 1.5 /s |
| pilot bound left out the ladders' worst case and the probes | 13 x 175 + 6 x 105 s of cells alone plus setup exceeded 3,300 s | itemized pilot at 3,094 s |
| main grid topped at the AGG knee `r` | P/D could never show a higher rate | 0.75, 1.0, 1.25 x r; R4 has HIGHER, LOWER and NOT DECIDED |
| R1 on per-request mean TPOT p99 | a one-second stall moves a 256-token request's mean by 3.9 ms | worst content gap per request, p99; ITL beside it; TPOT renamed "mean TPOT per request" |
| 3P1D "from arithmetic" | the arithmetic left out decode capacity, and 8,869 tok/s came from 2,048-token requests under other flags | labelled pre-chosen; pilot checks service rates |
| W1 as a negative control | 4:1 is a comparison shape, not one where P/D must have no effect | the 512/128 shape is not run (second revision) |
| gate on output equality and zero failed transfers | the reference proxy sends to decode without `kv_transfer_params`, so local prefill would pass | the proxy fails such a request; the gate requires a transfer count and byte rise per producer |
| R2 compared transfer p99 with TTFT p50 | different observations, overlapping queues, bucket bounds | R2 is the idle TTFT difference against 50 ms; transfer reported, no share claimed |
| failed requests as TTFT = ∞ in percentiles | the contract counts completed requests only, and ∞ ≤ 0.8 x ∞ is true | completed-only latency; NOT COMPARABLE below 0.99 completion or 100 requests |
| On-Demand $6.97442/h beside the Spot all-in rate; cost by GPU share only | different cost scopes; a share understates an operator's node cost | On-Demand all in $7.04272/h; node and share cost both printed |

**Second revision, 2026-11-29, after a second codex `gpt-6.2-astra` review of the first revision.** Again each finding was checked against the cited source.

| was | why it was wrong | now |
|---|---|---|
| under load, NIXL transfer count had to equal requests sent to decode | vLLM 0.34.0 times a transfer when its handle is done and counts failures apart, so one failed transfer would make a correct cell invalid | strict identities only in the idle gate; under load the stages are counted apart and failures stay as outcomes; the gate also requires `external_kv_transfer` in `vllm:prompt_tokens_by_source` |
| R2's idle probes and the gates were not in the main schedule; W1 at 2 x 105 s | each probe is time, and W1 under the window rule is 175 s a cell | gates and probes 120 s in the schedule (2,880 s); R2 voted over the three main sessions; the 512/128 shape not run |
| R1 declared a block-level benefit from one comparable rate; timed-out requests left the stall p99 | a benefit at low load only, with failures at higher rates, read as a block win | per-rate outcomes; a block word needs every comparable rate and at least two; a timed-out request contributes its last-frame-to-timeout gap |
| main top rate 1.25 x r, an untested point between the pilot's pass and fail | it is not "above the knee" | rates 0.75 x r, r and `r_fail`, the pilot's first failing rung; `r` named the last passing rung of a finite trace |
| R2 read as a KV move time; Σ bytes / Σ time read as bandwidth | the idle TTFT includes the proxy's second request and decode's first step; overlapping transfers double-count time | R2 named "through this proxy"; per-transfer rate and wall-clock volume reported apart |
| a waiting-gauge "service-rate check"; "7B favours P/D"; "recommended region" | a gauge at one rate gives no maximum rate; ratio alone predicts no direction | per-side load figures described as such; no direction predicted |
| commit `0c57b4195da4`; "actual spend" | that is the annotated tag object, the commit is `62d4bc3c7e33`; the runner records a price and a bound, not a bill | commit corrected; bound and billed amount named apart; SLO cost added |

**Third revision, 2026-11-29, after a third codex `gpt-6.2-astra` review; the last review round before the owner reads the page.** Each finding was checked against the cited source.

| was | why it was wrong | now |
|---|---|---|
| a cell could pass S1 to S3 without sending its whole schedule; S3 called "no TTFT growth" | S1 divides by sent requests, and S3 passes a rise from 100 to 300 ms | `unsent = 0` required for validity and comparability; S3 reported by its formula |
| outcome words left real seed patterns without a word (R3 1.50, 0.65, 1.00 read as no difference; R4 could see pass, fail, pass) | the rules had only win and no-difference branches | one ratio rule with win, loss, WITHIN THE BAND, DIRECTIONS DISAGREE and INSUFFICIENT EVIDENCE, with registered examples; R4 NON-MONOTONE |
| serving cost charged only the window while counting tokens drained after it | a 50 s window with a 20 s drain is charged 1.4 x too little | node cost charges from the window's start to its last request's end; "no SLO tokens" when there are none |
| R2 at 50 ms read as g5's KV transfer cost | it contains the serial proxy path, decode's first step and a KV layout difference (`LBHNC` under NIXL) | R2 stated as PD11's idle TTFT difference through this proxy; layout read from logs |
| timed-out requests' last-frame-to-timeout gap merged into the stall p99 | it is only a lower bound and favours the arm with the longer TTFT | R1 on completed requests; lower bounds beside it; TIMEOUT-SENSITIVE word |
| gate: 7 of 8 hid one always-wrong prompt; histogram count "exactly" per request; any failure read as "P/D unusable" | the histogram counts transfer handles and records nothing when telemetry is empty | token IDs stored, no prompt may fail through every producer, count at least per request; PASSED, OUTPUT MISMATCH, REMOTE TRANSFER FAILED, NOT CONFIRMABLE |
| one go condition for both blocks; no time for the transport fallback | block B's failure would cancel block A; the fallback restart was unbudgeted | blocks go independently; the fallback takes PD31's pilot time, so block B then does not go |
