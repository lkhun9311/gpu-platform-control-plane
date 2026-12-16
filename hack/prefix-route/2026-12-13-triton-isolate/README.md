# Registration: Triton against vLLM with the vLLM build held fixed

Status: registered before any run; nothing in this directory has been measured on a GPU yet.
It replaces the comparison of `results/2026-12-09-triton-vs-vllm/README.md` (raw record `../2026-12-09-gpu-case-triton/`), which found Triton 1.8% below vLLM in output throughput.
That run had four weaknesses, and each change below removes one.

## What the 2026-12-09 run could not separate, and what changes

1. **The arms ran different vLLM builds.**
   Triton 26.10 (`nvcr.io/nvidia/tritonserver@sha256:3f35350e…`) carries NVIDIA's build `vllm 0.31.0+88641915.nv26.10.75644909` (image label `com.nvidia.vllm.version=0.31.0+88641915`, and the pip metadata inside the image, which records the wheel `file:///opt/transfer/vllm-0.31.0+88641915.nv26.10.75644909-cp38-abi3-linux_x86_64.whl`), with torch `2.15.0a0+875d815502.nv26.10` and CUDA 13.4.3.
   `88641915` is not a commit of the upstream repository, so no `vllm/vllm-openai` image carries this build; the 2026-12-09 vLLM arm was upstream v0.31.0 (`db9527a4`) on CUDA 13.0.2.
   NGC `nvcr.io/nvidia/vllm:26.10-py3` is the base of the Triton image (its 45 layers are Triton's first 45), but Triton's own layers then pin `numpy<2` (2.1.0 to 1.26.4) and downgrade scipy, openai and httpx, so it is not the same environment either.
   **Change:** the vLLM arm runs `vllm serve` from the pinned Triton image itself, so both arms load the same wheel, torch, CUDA libraries and Python packages.
   The difference left is the serving path: vLLM's OpenAI server against Triton's OpenAI frontend, Triton core and the Python backend.
2. **Token counts were not verified.**
   `vllm bench serve` replaces its prompt count with the server's `usage.prompt_tokens` when a usage chunk arrives and re-tokenizes the text when none does, and records neither.
   **Change:** `hack/eks-serve/gpu-case/bench-client-patch.py` fails any request whose server-reported `prompt_tokens` differs from the client's own count, whose `completion_tokens` differs from the length asked for, or that has no usage chunk.
   The client counts with the model's tokenizer files at the pinned revision, which both engines also load, and logs each prompt's sha256 so the scorer can show both arms were sent the same prompts.
3. **One shape.**
   **Change:** a second shape, 256 input and 512 output tokens, at concurrency 1, 4 and 16, and an output-length series (1,024 input tokens, 128, 256 and 512 output tokens, concurrency 1, the same 32 prompts), whose fitted slope and intercept describe how Triton's extra time grows with output length over 128 to 512 tokens.
   The node swap and the alternating order stay, in a stronger form (below).
4. **Nothing was registered.**
   **Change:** this page, `score_triton_isolate.py`, which implements it, and `test_score_triton_isolate.py`, which fails if the two drift.

## Design

- Two g5.2xlarge nodes (one A10G each), `Qwen/Qwen2.5-3B-Instruct` at revision `aa8e7253…`, float16, `max_model_len` 16,384, `max_num_seqs` 64, `max_num_batched_tokens` 512, no async scheduling, `gpu_memory_utilization` 0.8, no prefix caching, greedy decoding with vLLM's own sampling defaults, `/v1/completions`, `--ignore-eos`.
- `TRITON_ROUNDS` (registered: 4) fresh deployments of both engines.
  Odd rounds put vLLM on the first node and Triton on the second; even rounds swap them.
  The engine measured first is vLLM in rounds 1 and 2 and Triton in rounds 3 and 4, so each node assignment runs once with each engine first.
  The rounds are the replicates, and sweeps within a round are averaged first: the intervals below have three degrees of freedom.
  They assume rounds are independent and the two machines stable across the session; the same two nodes, corpus and day are used throughout, so the interval says nothing about other machines or days.
- Each round runs one sweep: every cell of `SHAPES` in `triton.sh`, both engines, after an unscored warm-up of 16 requests against each engine.
  The primary cell has 600 requests per arm; shape 1,024/128 at concurrency 1 has 96, and the other cells 24 to 200.
  The cells run in the same order in every round, so a drift within a round is not balanced across the series' three lengths.
- The client runs in its own Pod on the node of the engine not being measured, so it never shares a node with its target.
  That idle engine is always the other arm, and the node swap does not change that, so the client's neighbour differs between the arms.
  The idle engine's CPU time during each cell is recorded (`*.idle-cpu.txt`) and published beside the result; it is not scored, and a client bottleneck is not ruled out by it.
- `engine-hook/sitecustomize.py` prints the configuration each engine ended with once its constructor returned (including the KV cache settings it fills in while profiling the card), because the engine's own start-up line omits `max_num_seqs`, `max_num_batched_tokens`, `async_scheduling` and `gpu_memory_utilization`.
  It is loaded through `PYTHONPATH` in both engines alike; in the Triton image it shadows Ubuntu's own `sitecustomize`, which only sets up apport, in both arms.

## Registered gates

Any gate failing means no difference is attributed to the serving path.

- **G1, same image:** in every round both Pods ran the same image digest, and it is the pinned one.
- **G2, same engine:** in every round both engines resolved the registered settings above and equal, recorded values for every setting in the scorer's `SAME_SETTINGS`, and their start-up lines match.
  Other settings and `VLLM_*` environment variables that differ are listed beside the table, not gated, because the two servers set some of them differently by design; a reader can see each one.
- **G3, same work:** every request passed the client's token check; per-request input lengths are equal between the arms; both arms' prompt logs hold the same sha256 multiset, one per request; output throughput equals total output tokens over duration.
- **G4, complete:** every cell is present, labelled as the cell it is, from the arm it is filed under (the client's model name), with a start time no other result has, with every request completed, and with finite figures, the mean E2E being the mean of its per-request latencies.
- **G5, same computation:** at concurrency 1 the two arms return the same text for every prompt.
  If G5 alone fails, the run may be reported only as "the two serving paths do not compute the same tokens".
- **G6 (reported, not a gate):** where a response does not stream as many chunks as output tokens, or a request has no timing record, TTFT and TPOT differences are withheld for that cell; throughput does not depend on it.
  Equal counts show only that the counts agree, not that each chunk is one token.
- When any gate fails, the scorer prints the figures with "not read, a gate failed" in place of every reading.

## Registered decision rule

- The primary comparison is shape 1,024/128 at concurrency 16: per round, Triton's output throughput relative to vLLM's, in percent; mean and 95% t interval over the four rounds.
- The margin of practical equivalence is fixed at 0.5 percentage points, and it does not widen with this run's spread.
  The 2026-12-09 run's per-sweep SD of the paired difference was 0.12 pp, and its two node assignments differed by about 0.2 pp; with four rounds and a between-round SD of about 0.15 pp (estimate), the half-width is about 0.24 pp, so a difference of 0.5 pp or more is distinguishable and an absence of one can be shown.
- Readings: the interval excludes 0 → "Triton's serving path changes output throughput by X%" (with "less than 0.5 pp" if the interval also lies inside ±0.5); the interval lies inside ±0.5 and includes 0 → "no difference of 0.5 pp or more"; otherwise "inconclusive".
- Every other cell gets the same reading as a secondary, pointwise interval, without a correction for the eight comparisons; it is labelled secondary.
- Output-length series: per round, Triton's extra mean E2E latency at 128, 256 and 512 output tokens is fitted as a + b × tokens; the fitted slope b and intercept a are each "present" only when their interval excludes 0, the residual at 256 is printed as the check on a straight line, and the intercept is an extrapolation to no output, not a measured fixed cost.
  A round whose three series cells were not sent the same prompts is left out of the fit.
- TTFT, TPOT, E2E, p99 TTFT (descriptive only at 24 to 200 requests), Pod creation to Ready and each engine's cgroup memory at the end of a round (which includes page cache, so it is not process RSS or peak) are reported without a verdict.

## What may be claimed if every gate passes

"On one A10G, with the same NVIDIA vLLM 26.10 build, CUDA stack, Python environment and resolved engine settings, Triton 26.10's OpenAI-compatible serving path (frontend, Triton core and Python backend together) changes output throughput by X% (95% interval over four deployments, with the node assignment and the order balanced) against vLLM's own OpenAI server, for Qwen2.5-3B on streamed completions at 1,024/128 and concurrency 16", plus the secondary cells and the series' fitted slope and intercept, labelled as secondary.

## What may not be claimed

- That the cost belongs to the Triton frontend alone: the frontend, Triton core and the Python backend's process boundary are not separated.
- That the 2026-12-09 −1.8% splits into "build" and "serving path": that run and this one are different sessions, nodes and days, so a comparison between them is across sessions and stated as such.
- That stock `vllm/vllm-openai` behaves like this vLLM arm: the arm is NVIDIA's build in NVIDIA's container.
- Token-level identity of the prompts: Triton's frontend does not return token IDs, so identity is shown by prompt hashes, per-request token counts on both sides, and identical greedy texts at concurrency 1.
- Anything for chat endpoints, TensorRT-LLM, other models, tensor parallelism, prefix caching, or a gateway in front.

## How it runs

From the repository root, with fresh AWS credentials, in one command:

```
STUDY=gpucase GPUCASE_PHASES=triton GPUCASE_INSTANCE_TYPE=g5.2xlarge TRITON_ROUNDS=4 TRITON_SWEEPS=1 TTL_MINUTES=490 hack/eks-gitops-session.sh
```

The session refuses a TTL shorter than the phase's budget (it prints the minimum), `TRITON_ROUNDS` other than 2, 4 or 6, and a credential that would expire first.
`triton.sh` stops on the first failed gate it can check during the phase: G1 and G2 after each round's engines are Ready, G3's counts and G4 per cell as each result and prompt log is copied, and G3's prompts and G5's texts once both arms have run a shape.
A cell is cut at 1,200 s, so a stalled request stops the phase instead of holding both cards until its deadline.
`score_triton_isolate.py` scores the whole phase at the end.
