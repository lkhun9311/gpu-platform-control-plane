# Observe study: three observability cells on one A10G

Registered before any run.
The session is `STUDY=observe hack/eks-gitops-session.sh`, unattended, on one g5.xlarge Spot card in the `gpu_single`
group.
It ran on EKS on 2026-12-26: cells B and C have a result and cell A did not start ([results](../../../results/2026-12-26-observe-eks/README.md)).
Everything below except this status and the device plugin's namespace in step 3 is as registered before that run.

## What runs, in order

1. Before the card: `run.sh prepare` pins its tooling from the commit, builds `capacityrun` statically, removes the
   GitOps engine `qwen25-3b-holdcap`, applies this study's engine (`engine.yaml`: the GitOps engine's image, profile
   and revision, served as `qwen2.5-3b-instruct`, admission Off), the DCGM exporter with power and framebuffer fields
   added, a tenant key for `serve-a` and a client Pod on the CPU node.
2. On the card, `run.sh run` (the pinned copy):
   - **Cell B, GPU observability timeline.** A 60 s warm-up at 2 req/s, then two orders of three 300 s phases,
     `idle → steady (3 req/s) → burst (8 req/s)` and `idle → burst → steady`, through the gateway.
     `sampler.py` in the client Pod scrapes the engine's `/metrics` and the exporter once a second onto the Pod's clock.
     `experiments/gpu-observability-timeline/timeline.py` scores it.
   - **Cell C, sustained capacity.** `experiments/gateway-sustained-capacity/ladder.py` chooses each step.
     Holds of 900 s (60 s warm-up excluded) on the grid 5, 6, 7, 8 req/s, starting at 6, one path then the other at each
     rung with the same seed, direct to the engine's Service and through the gateway's Service.
     Repetition 1 searches until each path's bracket closes; repetition 2 starts at repetition 1's highest holding rung
     with at most two holds per path and the path order reversed.
     After each path's search, one cycle: baseline at a quarter of its holding rate (at least 1.5 req/s) for 150 s,
     1.5 times the holding rate for 90 s, the baseline again for 240 s.
     Between steps the runner waits until the engine holds no request, then 30 s.
3. Still on the card, `observe_fault_cell` in the session: the observe engine is deleted, Argo CD's applications are
   cleared as `STUDY=e2e` clears them, the NVIDIA device plugin is applied again from this commit in `kube-system`, images of this commit
   are pushed to the `gpu-platform-e2e/*` repositories, and `hack/otel-load-kind.sh TARGET=existing ENGINE=vllm` runs
   **cell A, the collector fault cell** (`experiments/otel-collector-fault/CONTRACT.md`): nine blocks, control,
   graceful and abrupt three times each, tenant `otel-a` on the pinned vLLM engine with `max_tokens` 16 and `otel-b` on
   the stub.

## Verdicts

| Cell | PASS | Otherwise |
|---|---|---|
| A, collector fault | `experiments/otel-collector-fault/score.py` says PASS, its gates A1 to A7: control blocks clean; each fault applied (collector gone at least 30 s, replaced by a new Pod); every request of a fault block answered, with p99 in the fault window at most 1.5 x the pooled control p99 + 50 ms; every block that lost a span shows it in its own `export_error` or inferred drop; every incomplete trace inside its fault window; Ready within 60 s of the restore with complete traces after; usage totals recovered | FAIL, INCONCLUSIVE (no fault block produced an export error) or INVALID, as that contract defines them |
| B, timeline | `timeline.py` says VALID: every engine and device series present in at least 95% of the expected ticks of every phase, no gap over 3 s, every value finite and in range, one device UUID, every device sample attributed to the engine Pod, no engine restart, no unsent planned request | INVALID, with the checks that failed; a refusal (exit 2) when a phase is short or missing |
| C, capacity | the report is complete: every search closed and every cycle that had a holding rate ran, with no invalid hold | INCOMPLETE, naming what is missing; a hold is INVALID when a planned arrival was never sent or over 1% of sends left more than 100 ms late |

A hold *holds* when, in each of three equal sub-windows, goodput (requests completed under the token contract with
TTFT at most 2,000 ms, over requests planned) is at least 0.99 and p99 TTFT is at most 2,000 ms, and the last third's
median TTFT is not above 2 x the first third's plus 100 ms.
The workload, token contract, quantile method and recovery rule are the A10G capacity study's
(`experiments/a10g-capacity/kit/contract.json`); `test_ladder.py` fails if the copies drift.

## What each cell may claim

- A: that a collector outage of 90 s, graceful or abrupt, was detected by the gateway's own counters and alert rules,
  and what it cost the requests in flight.
  Never "lossless": the cell expects loss and measures whether it is seen.
  The GPU does not change the judged quantity, which lives in the gateway's exporter; the real engine is in the path so
  the spans and the request latencies are those of a real stream, not a stub's.
- B: what utilisation, power, framebuffer, KV usage, queue and TTFT did on one card while load changed, on one clock,
  and the reserved GPU-seconds against the utilisation-weighted ones.
  Never a split by tenant: one engine serves every tenant and no device counter says whose request a kernel ran for.
  The directional readings (utilisation rising with load) are reported, never gated.
- C: the highest grid rate that held for 15 minutes on each path, as a bracket (`6 held, 7 did not`), and the paired
  holds at each rung both paths ran.
  Never a finer number than the grid, never a capacity of the gateway alone, and the two repetitions are within one
  session on one engine, not independent sessions.

## Budget and cost (estimates, not measurements)

The session's `SERVE_BUDGET` is the worst case of every bound: 900 + 600 (node and plugin) + 17,400 (`OBSERVE_BUDGET`)
+ 7,200 (`OTEL_FAULT_BUDGET`) + 2,400 (its clearing, push and plugin) + 600 + 300 = 29,400 s, so `TTL_MINUTES` must be
at least 550.
Expected rather than worst: about 6.5 h of card and 7.5 h of cluster.
At 0.62 USD/h for the g5.xlarge Spot card and 0.31 USD/h for EKS with two t3.large, that is about 4.0 + 2.3 = 6.3 USD,
about 8,900 KRW at 1,400 KRW/USD; the worst case is about 8.0 USD, 11,200 KRW.

## Reduced registered variant

Set `OBSERVE_VARIANT=reduced` to run the separately registered reduced cell under the lower paid-session cost cap.
It drops the ladder's second repetition, so its report makes no agreement-between-repetitions claim.
It drops six of the nine collector fault blocks, leaving one control, one graceful fault and one abrupt fault block.
It keeps the ladder grid, 900 s holds, sub-windows, overload and recovery cycle, and the complete observability timeline.
It also keeps every collector fault kind, the pacing and timing settings, and all scorer gates.
The reduced defaults make `SERVE_BUDGET` 19,400 s and require `TTL_MINUTES` of at least 384 after the cluster allowance.
Its evidence is scored only against the `-reduced` ladder and collector fault contracts and is never reported as the full cell.

## Rehearsal

`bash hack/eks-serve/observe-study/rehearse-kind.sh`, under the host's kind lock with `flock` where one is kept, runs
prepare and run on a kind cluster with the benchharness stub (`MAX_RUNNING`, 96 by default, so the scaled grid has a
bracket) and the contract's time compressed by 0.1.
It must end with the timeline INVALID for the device series only, since the stub serves the KV-cache and TTFT series,
and the ladder report complete.
Cell A's own rehearsal is `hack/otel-load-kind.sh` with `BLOCKS` on kind, which has no GPU, so `ENGINE=vllm` is first run
on the card.
