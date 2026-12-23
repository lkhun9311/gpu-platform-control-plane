# Prefill/decode disaggregation on one 4 x A10G node, one model and one prompt shape: a shorter p99 of each request's worst decode gap, lower goodput at the registered SLO throughout block A and mixed in block B, KV moved over TCP loopback

## What was asked

On one g5.12xlarge (four A10G cards on PCIe, no NVLink, no RDMA, no peer-to-peer between the cards), does splitting prefill and decode onto separate GPUs with vLLM's `NixlConnector` change the decode stalls a user sees, the first-token latency, goodput at a joint TTFT and TPOT SLO, and the TTFT-bounded rate, against aggregated engines on the same number of GPUs?
Issue [#719](https://github.com/lkhun9311/gpu-platform-control-plane/issues/719); the question, the rules and the budget were registered before any paid session in the [design page](../../docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md), and the pilot's values in its [registration amendment](../../docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md#registration-amendment-2026-12-02).

## Setup

- **Where:** one g5.12xlarge Spot instance per session (4 x A10G 24 GB, every GPU pair `PHB`, `nvidia-smi topo -p2p r` reports `NS` for every pair), ap-northeast-2d, launched by `hack/gpu-kit-session.sh` with its one-session lock.
- **Engine:** vLLM 0.34.0 with `NixlConnector` (`nixl` 1.5.2, `kv_buffer_device` `cuda`), `Qwen/Qwen2.5-3B-Instruct`, fp16, `--max-num-batched-tokens=512`, `--max-num-seqs=64`, prefix caching off; plain processes on the host, one kit proxy in front of both arms.
- **Arms, at equal GPU count:** block A is AGG2 (two aggregated engines) against PD11 (one prefill, one decode GPU); block B is AGG4 against PD31 (three prefill GPUs, one decode GPU, a pre-chosen layout and not a tuned one).
- **Load (W2):** 4,096 random prompt tokens and exactly 256 output tokens per request, open-loop Poisson arrivals, 30 s request timeout, window max(120 s, 150 / rate) after 10 s of warm-up.
- **Rates:** 0.75 x r, r and r_fail of the pilot's aggregated knee: block A 0.844, 1.125 and 1.688 req/s; block B 2.531, 3.375 and 5.062 req/s.
- **SLO (from the pilot, frozen):** TTFT at most 1.59 s and mean TPOT per request at most 0.032 s.
- **n:** three main sessions (seeds 1, 2, 3), both arms of a block in the same session at the same rate and schedule hash; 130 to 620 requests per cell.

## Registered rules

Per seed, PD / AGG at one rate.
R1 and R3 words: two or more wins and no loss give the benefit word, two or more losses and no win the opposite, all inside the band WITHIN THE BAND, a win and a loss DIRECTIONS DISAGREE, anything else INSUFFICIENT EVIDENCE.
A rate is comparable for R1 in a seed only if both arms completed at least 99% of what they sent, with at least 100 completed requests and nothing unsent.

| rule | what | win / loss line |
|---|---|---|
| R1 | p99 over completed requests of each request's worst gap between content frames (decode stalls) | win at ratio at most 0.80, loss at 1.25 or more |
| R2 | PD11's idle TTFT p50 minus one idle aggregated engine's (AGG1), 20 sequential requests each, through this proxy | 50 ms line, 2 of 3 sessions |
| R3 | goodput: completed requests meeting both SLOs, per second of the window | win at ratio 1.10 or more, loss at 0.90 or less |
| R4 | each arm's last passing rate (completion at least 0.99, TTFT p99 at most 2 s, no TTFT trend), per seed | PD HIGHER / PD LOWER in 2 of 3 seeds |

## Result

| | Block A (2 GPUs) | Block B (4 GPUs) |
|---|---|---|
| R1, decode stalls | **P/D SHORTENS DECODE STALLS** at all three rates; ratios 0.25 to 0.71 | **P/D SHORTENS DECODE STALLS** at 2.531 and 3.375 (ratios 0.36 to 0.48); 5.062 NOT COMPARABLE |
| R3, goodput at the SLO | **P/D LOWERS GOODPUT AT THIS SLO** at all three rates; ratios 0.03 to 0.55 | **P/D LOWERS GOODPUT AT THIS SLO** at 2.531 (0.80 to 0.89); INSUFFICIENT EVIDENCE at 3.375; P/D RAISES GOODPUT AT THIS SLO at 5.062, where AGG4 had 0 requests inside the SLO; no block word |
| R4, TTFT-bounded rate | **PD LOWER** in 3 of 3 seeds: PD11 passed no rate, AGG2 passed up to 1.125 (seed 1) or 1.688 (seeds 2, 3) | **PD LOWER** in 3 of 3 seeds: PD31 passed no rate, AGG4 passed 2.531 and 3.375 |
| R2, idle TTFT added by P/D | **P/D ADDS 50 MS OR MORE AT IDLE**: +472, +466 and +473 ms (AGG1, one engine, p50 0.527 to 0.530 s; PD11 p50 0.994 to 1.002 s) | |

This is the documented trade-off, reproduced on PCIe without peer-to-peer: P/D cut the p99 of each request's worst decode gap to 0.25 to 0.71 of the aggregated engines' in every comparable cell, and paid for it in first-token latency.
Goodput at the SLO was lower in block A at all three rates and in block B at its lowest; at 3.375 req/s in block B the seeds disagreed (ratios 0.98 to 1.57), and at 5.062 the aggregated engines met the SLO with no request at all.
No P/D cell met the 2 s TTFT p99 bound at any rate.
It makes no throughput claim.

### Block A, per seed

| rate /s | seed | completed, AGG / PD | TTFT p99 s, AGG / PD | worst-gap p99 s, AGG / PD | R1 ratio | goodput /s, AGG / PD | R3 ratio | stable, AGG / PD |
|---:|---:|---|---|---|---:|---|---:|---|
| 0.844 | 1 | 153/153 / 153/153 | 1.11 / 3.95 | 0.216 / 0.058 | 0.27 | 0.86 / 0.38 | 0.44 | yes / no |
| 0.844 | 2 | 130/130 / 130/130 | 0.98 / 4.32 | 0.079 / 0.056 | 0.71 | 0.73 / 0.40 | 0.55 | yes / no |
| 0.844 | 3 | 153/153 / 153/153 | 1.11 / 6.52 | 0.145 / 0.061 | 0.42 | 0.86 / 0.30 | 0.35 | yes / no |
| 1.125 | 1 | 154/155 / 155/155 | 1.19 / 6.70 | 0.182 / 0.062 | 0.34 | 1.06 / 0.27 | 0.25 | yes / no |
| 1.125 | 2 | 136/136 / 136/136 | 1.14 / 4.60 | 0.153 / 0.058 | 0.38 | 1.01 / 0.31 | 0.30 | yes / no |
| 1.125 | 3 | 157/157 / 157/157 | 1.41 / 5.31 | 0.229 / 0.058 | 0.25 | 1.13 / 0.30 | 0.26 | yes / no |
| 1.688 | 1 | 196/196 / 196/196 | 2.85 / 16.39 | 0.221 / 0.064 | 0.29 | 0.94 / 0.03 | 0.03 | no / no |
| 1.688 | 2 | 172/173 / 173/173 | 1.40 / 10.13 | 0.152 / 0.058 | 0.38 | 1.20 / 0.13 | 0.11 | yes / no |
| 1.688 | 3 | 192/192 / 188/192 | 1.88 / 24.57 | 0.234 / 0.073 | not comparable | 0.84 / 0.04 | 0.05 | yes / no |

### Block B, per seed

| rate /s | seed | completed, AGG / PD | TTFT p99 s, AGG / PD | worst-gap p99 s, AGG / PD | R1 ratio | goodput /s, AGG / PD | R3 ratio | stable, AGG / PD |
|---:|---:|---|---|---|---:|---|---:|---|
| 2.531 | 1 | 288/288 / 287/288 | 0.93 / 2.32 | 0.216 / 0.077 | 0.36 | 2.33 / 2.08 | 0.89 | yes / no |
| 2.531 | 2 | 292/292 / 292/292 | 0.85 / 2.60 | 0.151 / 0.067 | 0.44 | 2.43 / 2.13 | 0.88 | yes / no |
| 2.531 | 3 | 304/304 / 304/304 | 1.22 / 2.53 | 0.155 / 0.074 | 0.48 | 2.53 / 2.03 | 0.80 | yes / no |
| 3.375 | 1 | 409/409 / 409/409 | 1.80 / 6.05 | 0.226 / 0.089 | 0.39 | 1.80 / 1.80 | 1.00 | yes / no |
| 3.375 | 2 | 397/397 / 397/397 | 1.37 / 4.45 | 0.171 / 0.081 | 0.47 | 1.74 / 1.71 | 0.98 | yes / no |
| 3.375 | 3 | 423/423 / 423/423 | 1.34 / 4.09 | 0.237 / 0.087 | 0.37 | 1.40 / 2.19 | 1.57 | yes / no |
| 5.062 | 1 | 63/620 / 475/620 | - / 22.95 | - / 0.390 | not comparable | 0.00 / 0.01 | inf | no / no |
| 5.062 | 2 | 128/600 / 591/600 | 19.03 / 19.04 | 0.300 / 0.221 | not comparable | 0.00 / 0.04 | inf | no / no |
| 5.062 | 3 | 218/594 / 469/594 | 17.22 / 22.76 | 0.222 / 1.226 | not comparable | 0.00 / 0.28 | inf | no / no |

"-" is a p99 withheld below 100 completed requests.
The two empty R1 cells are explained by the rows: PD11 at 1.688 in seed 3 had 4 requests time out (188 of 192, completion 0.979), and at 5.062 both arms timed out between 9 and 557 requests per seed.
The single lost request in each of AGG2 at 1.125 (seed 1), AGG2 at 1.688 (seed 2) and PD31 at 2.531 (seed 1) is an HTTP 502 `ServerDisconnectedError` from the proxy, counted as rejected.
At 3.375 in block B, AGG4's mean TPOT p50 was already 0.031 to 0.035 s against the 0.032 s SLO, which is why goodput there is close between the arms.

### The KV transfer

Each W2 request moved 150,994,944 bytes (4,096 tokens x 36,864 bytes).
Every consumer's UCX protocol table, in all three sessions, shows the GPU-to-GPU KV read as `software emulation | tcp/lo`: the reads went over TCP on the loopback interface, not `cuda_ipc`.
The per-transfer rate (bytes over each transfer's own time) was 103 to 152 MB/s for PD11 at 0.844 req/s and 192 to 223 MB/s for PD31 at 2.531 req/s, falling to 15 to 49 MB/s once the decode GPU's queue grew.
The transfer-time p50 bucket bound was 0.75 to 5 s at the two lower rates of each block and above the largest bucket (5 s) in most cells at the highest rate.
The idle TTFT difference in R2 contains the proxy's second request and the consumer's first step as well, so it is not the transfer time.

## Independent check

The score in [`2026-12-03-pd-719-main-score.json`](../../hack/gpu-kit-runs/2026-12-03-pd-719-main-score.json) was recomputed from the raw request rows of the three seeds by [`experiments/pd-719/check/recompute.py`](../../experiments/pd-719/check/recompute.py), which shares no code with the kit's scorer.
It recomputes the ledger, TTFT and worst-gap percentiles, mean TPOT, goodput, S1 to S3 and stability of all 36 cells, every R1 and R3 ratio and word, and R4 per seed; every compared value matched.
R2 was recomputed from the six idle probe files and matched too.
Run it with `python3 -I experiments/pd-719/check/recompute.py .` from the repository root.

Two readings the scorer had to choose, and the check followed:

- **S3's thirds** are the first and last thirds of the measured window by scheduled time, each taking its completed requests, as the A10G contract words it; thirds of the completed requests by count would pass S3 in PD31 at 5.062 in seed 1, a cell that fails S1 and S2 either way.
- **TIMEOUT-SENSITIVE** was not applied at 5.062 in block B: one PD31 request in seed 3 timed out 0.272 s after its last frame, more than AGG4's 0.222 s completed p99, but no seed at that rate is comparable, so the word there stays NOT COMPARABLE and no block word moves.

## Sessions and cost

| session | record | outcome |
|---|---|---|
| pilot | [`2026-12-02-pd-719-pilot`](../../hack/gpu-kit-runs/2026-12-02-pd-719-pilot) | stopped at the NIXL import; nothing registered |
| pilot rerun | [`2026-12-02-pd-719-pilot-r2`](../../hack/gpu-kit-runs/2026-12-02-pd-719-pilot-r2) | gates PASSED; SLOs, knees and reference outputs registered |
| seed 1 | [`2026-12-02-pd-719-main-s1`](../../hack/gpu-kit-runs/2026-12-02-pd-719-main-s1) | 12 of 12 cells |
| seed 2 | [`2026-12-02-pd-719-main-s2`](../../hack/gpu-kit-runs/2026-12-02-pd-719-main-s2) | **excluded (X1)**: Spot reclaimed the instance 17 min after launch (`Server.SpotInstanceTermination` at 23:40:22); 4 PD cells returned and no AGG cell, so no pair |
| seed 2 rerun | [`2026-12-03-pd-719-main-s2-r2`](../../hack/gpu-kit-runs/2026-12-03-pd-719-main-s2-r2) | 12 of 12 cells, the same schedule hashes as the reclaimed session |
| seed 3 | [`2026-12-03-pd-719-main-s3`](../../hack/gpu-kit-runs/2026-12-03-pd-719-main-s3) | 12 of 12 cells |

Cost is an estimate from the run records, not a bill: each session's time from `LaunchTime` to the termination EC2 recorded (`termination-describe.txt`), at the Spot price the runner read for its zone plus $0.0683/h of gp3 and IPv4.
That is **about $9.98 for all six sessions** (pilots $2.32, main $7.67, of which the reclaimed session is $1.00); counted to each termination the runner confirmed instead, the bound is $14.92.
The registered cap for #719 was $20.

The serving cost per 1M output tokens at each cell's own Spot price is in the score JSON (`cost_node_per_1m`, `cost_share_per_1m`, `cost_slo_per_1m`); for example at 1.125 req/s in block A, AGG2 $3.29 to $3.81 node and $3.47 to $3.83 counting only SLO-meeting tokens, PD11 $3.31 to $3.83 node and $12.71 to $14.26 counting only SLO-meeting tokens.
These use the Spot price alone and On-Demand at $6.97442/h, while the design registered both all in ($0.0683/h more for gp3 and IPv4, $7.04272/h On-Demand), so every serving-cost figure in the score is about 1% to 2% low; no rule uses them.

## What this does not show

- **RDMA, NVLink or a two-node transfer:** the KV reads went over TCP loopback on one host; nothing here bounds what NIXL does over RDMA or `cuda_ipc`.
- **Other models and shapes:** one 3B model with 2 KV heads, one 4,096 / 256 shape, prefix caching off, a 512-token prefill chunk; a larger model or a longer prompt moves both arms.
- **Other layouts:** 1:1 and the pre-chosen 3:1 only; not P/D at its best ratio.
- **Other SLOs:** the goodput words hold at TTFT 1.59 s and mean TPOT 0.032 s, both set from one idle engine in the pilot; a looser TTFT bound would count more P/D requests.
- **A maximum throughput:** the rates are the pilot's rungs on finite Poisson traces; R4's pass is a latency bound met, not a capacity.
- **The platform:** the kit proxy, not the platform's gateway, carried both arms; the gateway has no two-phase route (design page, "Platform finding recorded now").

## Raw evidence

- Per-request rows, proxy phase logs and engine scrapes: `run/results/cells/*.json` in each session directory above.
- Engine logs with the UCX protocol tables: `run/results/engine-PD*-consumer-*.log`.
- Scorer output: [`2026-12-03-pd-719-main-score.json`](../../hack/gpu-kit-runs/2026-12-03-pd-719-main-score.json).
- Termination proof: `termination.txt` and `termination-describe.txt` in each session directory.
- The proxy's stdout files listed in each `SHA256SUMS` (`proxy/*.jsonl.out`) are not committed, because the repository ignores `*.out`; the proxy's per-request phases are also inside each cell's JSON.
