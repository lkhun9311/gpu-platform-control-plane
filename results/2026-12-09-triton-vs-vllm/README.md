# Triton against vLLM on one A10G each: 1.8% less output throughput, almost all of it after the first token

## What was asked

For one model on one A10G, what does serving through NVIDIA Triton Inference Server (its vLLM backend and its OpenAI-compatible frontend) cost against serving through vLLM's own OpenAI server?
This is the decision a platform makes when it chooses which server to put behind its gateway.

## Setup

- **Where:** EKS in ap-northeast-2, two g5.2xlarge Spot instances (one A10G each), 2026-12-09, session `eks-session-20261209T033640Z` ([raw record](../../hack/prefix-route/2026-12-09-gpu-case-triton/README.md)).
- **Engines:** `Qwen/Qwen2.5-3B-Instruct` on vLLM 0.31.0 (`vllm/vllm-openai`) and on Triton 26.10 (`nvcr.io/nvidia/tritonserver`, server 2.74.0, vLLM backend), both images pinned by digest in [`triton.sh`](../../hack/eks-serve/gpu-case/triton.sh).
- **Load:** `vllm bench serve`, 200 requests per cell of 1,024 requested input and 128 output tokens (`ignore_eos`), at concurrency 1, 4 and 16.
  The stock client sends `repetition_penalty`, which Triton's frontend refuses with HTTP 422, so [`bench-client-patch.py`](../../hack/eks-serve/gpu-case/bench-client-patch.py) drops that field from requests to Triton only.
  Against Triton the client logged `/tokenize unavailable, skipping alignment` in all 18 cells, so the 1,024 input tokens are what the client asked for, not a check that Triton tokenized the same sequence as vLLM.
- **Repetition:** two rounds of three sweeps, 36 cells in all.
  The rounds swap the engines' nodes, and the engine that runs first alternates sweep by sweep, so each engine ran first in three of the six sweeps.
- **Sampling:** both servers decode greedily (temperature 0) with vLLM's own defaults (`generation_config=vllm`), not the model's `generation_config.json`.

## Result

Every cell completed 200 of 200 requests with no failure.
The figures below are re-derived from the per-cell `round*-s*-*-c*.json` files, not copied from the run's table.

| concurrency | output tok/s, vLLM | output tok/s, Triton | Triton against vLLM | per sweep | mean TTFT, Triton less vLLM (95% t interval, 6 sweeps) | mean TPOT, Triton less vLLM |
|---|---:|---:|---:|---|---|---:|
| 1 | 60.14 | 59.05 | −1.80% | −1.91% to −1.67% | +2.55 ms (+2.32 to +2.78) | +0.29 ms |
| 4 | 197.11 | 193.47 | −1.85% | −1.97% to −1.71% | +3.14 ms (+3.00 to +3.29) | +0.36 ms |
| 16 | 495.17 | 485.99 | −1.85% | −2.00% to −1.69% | +6.63 ms (+6.19 to +7.07) | +0.55 ms |

- **Most of the extra time comes after the first token.**
  vLLM's mean time per output token at concurrency 1 is 15.73 ms, so Triton's extra 0.29 ms is 1.8% of it, the same share as the throughput loss.
  Over the 127 intervals after the first token that is about 37 ms of the roughly 39 ms Triton adds to each request; the extra TTFT is the rest.
  Every response was 128 tokens long, so this run cannot tell a cost that grows with output length from a fixed cost paid while streaming.
- **The order does not explain the gap.**
  With vLLM first, the TTFT difference was +2.63, +3.17 and +6.83 ms; with Triton first, +2.47, +3.12 and +6.43 ms (3 sweeps each, intervals in [`triton-table.txt`](../../hack/prefix-route/2026-12-09-gpu-case-triton/gpu-case/triton/triton-table.txt)).
- **The tail moved with the mean:** TTFT p99, averaged over the six sweeps, was 132.5 against 134.9 ms, 315.4 against 322.8 ms and 1,871.1 against 1,893.3 ms.
- **Start and size:** Triton took 481 and 478 s from Pod creation to Ready, against vLLM's 348 and 135 s; its image was 11,572,845,589 bytes against 9,035,266,183.
  Ready time includes the image pull and the model load, and these records do not establish why vLLM's second start was faster.

## The two engines are not the same vLLM

Triton 26.10 bundles its own build of vLLM: its engine logs `v0.31.0+88641915.dev` ([`round1-triton.log:20`](../../hack/prefix-route/2026-12-09-gpu-case-triton/gpu-case/triton/round1-triton.log)), where the vLLM image logs `version 0.31.0`.
At concurrency 1, 1,158 of 1,200 generated texts were identical.
The 42 that differ are the same 7 prompts (indexes 8, 57, 82, 113, 160, 186 and 194) in every one of the six sweeps, and each engine gave the same text for every prompt in all six.
At concurrency 4 and 16, 9 and 8 prompt positions differ in every sweep, not the same set as at concurrency 1.
There the engines are not fully repeatable either: at concurrency 16 Triton gave two different texts for prompt 8 across the six sweeps, while every other prompt, and every vLLM prompt at every concurrency, gave one text.
So the mismatches recur at the same positions and are not sampling noise, but this run does not say why the set changes with concurrency.
The build difference is a possible cause; so is a different tokenization of the prompt, which the client could not check against Triton (above), and this run isolates neither.
It also means the 1.8% is the cost of the whole Triton container, frontend, backend and build together, not of the Triton frontend alone.

## What changed since 2026-12-08

A first run on 2026-12-08 ([raw record](../../hack/prefix-route/2026-12-08-gpu-case-triton/README.md)) measured Triton 0.8% to 1.0% below vLLM in throughput, under three qualifiers that this run removes:

- the engines did not sample alike (vLLM took temperature 0.7 from the model's config; Triton's sampling was not established), so now both decode greedily with the same defaults;
- vLLM ran first in both rounds, so now the order alternates;
- each cell ran once, so now six sweeps give an interval.

With those fixed, the gap is larger (1.8%), not smaller.

## A finding outside the comparison: the OpenAI frontend can serve the wrong model version

Preparing a follow-up on version rollback inside Triton, a $0 rehearsal on CPU showed that an OpenAI-frontend model stays on the version that answered its first request.
After a new version is loaded, `/v1/completions` keeps asking for the old one: it is served by the old version while both are loaded, and fails with `version 1 is not at ready state` under the default policy, while an unversioned KServe request reaches the new one.
The cause is in Triton core's Python API, which writes the served version into the caller's model handle.
It is reported upstream with a CPU reproduction as [triton-inference-server/server#9108](https://github.com/triton-inference-server/server/issues/9108), and the paid rollback study is on hold until the frontend can follow a reload.

## What this does not show

- One model (3B), one GPU type, one input and output length, and no prefix caching; nothing here generalises to TensorRT-LLM, larger models or tensor parallelism.
- It does not split the 1.8% between Triton's frontend, its vLLM backend and its vLLM build.
- Nothing ran in production or under a real traffic mix.
