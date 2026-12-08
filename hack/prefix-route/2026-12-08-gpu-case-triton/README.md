# GPU case on EKS, 2026-12-08 rerun: Triton served 200 of 200 in every cell, within about 2% of vLLM

The Triton-only rerun registered in section 9 of [`../2026-12-04-gpu-case/README.md`](../2026-12-04-gpu-case/README.md), run with `STUDY=gpucase GPUCASE_PHASES=triton` on two g5.2xlarge Spot instances, because g5.xlarge Spot had no capacity.
The session's scripts ran from `dev` at `2cdb537b` (`gpu-case/tooling-commit.txt`), from 12:29:51Z to 14:12:55Z.
This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256` (Terraform's log, which holds the operator's address, the seeded API key, the TTL watchdog's PID and the tag inventories, which hold the SSO role).
In the committed files, the AWS account ID was replaced with `<account>`, the operator's home directory with `~`, the three node names with `node-a`, `node-b` and `node-c`, and the EC2 and VPC IDs and the EKS control plane's hostname with numbered placeholders.
Private (RFC 1918) addresses are left as written, and nothing else in the logs was changed.
`SHA256SUMS` lists every committed file the session wrote, after that change.
`gpu-case/triton-score.txt` and this README were added after; `score_triton.py` from the `fix/triton-scorer-completeness` branch prints `gpu-case/triton-score.txt` byte for byte from `gpu-case/triton/`, and the same from the unredacted directory.

## Outcome

Every cell completed 200 of 200 requests with none failed, and the client reported 204,800 input tokens and 25,600 output tokens in each.
204,800 is 200 requests of the requested 1,024 input tokens, and the client could not check it against Triton's tokenizer: every Triton cell's output says `WARNING: /tokenize unavailable, skipping alignment.`, and no vLLM cell's does.
So equal input work is established for the requests as sent, not from Triton's own count.

| round | concurrency | vLLM TTFT p50 / p99 ms | Triton TTFT p50 / p99 ms | vLLM output tok/s | Triton output tok/s |
|---|---|---|---|---|---|
| 1 | 1 | 130.8 / 132.5 | 132.9 / 135.2 | 59.5 | 59.0 |
| 1 | 4 | 207.1 / 317.3 | 209.3 / 323.1 | 195.2 | 193.5 |
| 1 | 16 | 270.6 / 1872.6 | 275.7 / 1893.8 | 490.6 | 485.8 |
| 2 | 1 | 130.8 / 133.4 | 132.9 / 135.7 | 59.5 | 59.0 |
| 2 | 4 | 206.9 / 316.8 | 209.4 / 322.1 | 195.2 | 193.3 |
| 2 | 16 | 270.5 / 1874.7 | 276.1 / 1908.1 | 489.8 | 486.1 |

- Triton's median TTFT was 1.1% to 2.1% above vLLM's in every cell, and its output throughput 0.8% to 1.0% below.
- The two rounds swap the engines' nodes, and each engine's median TTFT and throughput moved by at most 0.2% between them, so the gap is not a property of one node.
- The figures hold for g5.2xlarge only; no g5.xlarge Triton number exists, and absolute values are not comparable with the routing and Open WebUI phases, which ran on g5.xlarge.

## Readiness, image and memory

| round | vLLM ready s | Triton ready s |
|---|---|---|
| 1 | 363 | 460 |
| 2 | 129 | 481 |

- Ready is the Pod's creation to its Ready condition, so it includes the image pull and the model load.
- vLLM's ready time fell from 363 s to 129 s in round 2 and Triton's did not; these records do not establish why, so the round 2 figure is not read as vLLM's start time.
- The images were 9,035,266,183 bytes (vLLM) and 11,572,845,589 bytes (Triton).
- The containers' cgroup memory after the cells, which counts host RAM and page cache and not GPU memory, was 9.50 GB and 9.82 GB for vLLM and 8.35 GB and 11.11 GB for Triton in rounds 1 and 2.

## What qualifies the comparison

- **The client was patched on the cluster.** vLLM 0.31.0's `vllm bench serve` sends `"repetition_penalty": 1.0` in every completions request, and Triton 26.10's OpenAI frontend refuses unknown fields with HTTP 422.
  It was found minutes before the first Triton cell and patched by hand in both client Pods, so a request to Triton leaves the field out and a request to vLLM keeps it.
  Round 1's vLLM cell at concurrency 1 started on the unpatched file, which sends vLLM the same request.
  The patch is now applied by `triton.sh` itself (`bench-client-patch.py`, on the same branch).
- **The two engines did not sample alike.** vLLM's log records its defaults overridden by the model's `generation_config.json` (`repetition_penalty` 1.05, `temperature` 0.7, `top_k` 20, `top_p` 0.8), and the client set `repetition_penalty` to 1.0 for vLLM only.
  Triton's log records no sampling defaults, so what Triton sampled with is not established here.
  Output length is fixed at 128 tokens by `ignore_eos`, so the token counts match, but the generated text and any sampling cost do not have to.
- **vLLM ran first in both rounds.** The rounds swap the engines' nodes but not their order (`gpu-case/run.log`), so the gap is not shown to be independent of which engine runs first.
- **One run.** Each cell ran once in each round, and nothing here is a confidence interval.
