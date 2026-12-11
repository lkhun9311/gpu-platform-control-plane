# Inference lab roadmap, 2027 H1

Decided on 2026-12-11 after three independent reviews of a proposed 2027 H1 plan, and revised the same day against the current upstream state.
This repository becomes the lab where upstream inference defects are reproduced and measured before and after a fix.
It does not grow new platform features in H1.
It supersedes the ordering in `2026-10-31-inference-portfolio-roadmap.md`.

## What changes

The proposal listed eight platform themes.
Four are kept, because each asks a question no upstream test already answers and can be shown on hardware this lab can afford.
Deferred: SLO autoscaling, cost optimisation, engine-level admission control, new tenant-isolation features, billing expansion and GPU fragmentation reruns.
Existing tenant admission, boundary tests and metering are maintained, not extended.

## Upstream state checked on 2026-12-11

- llm-d-router `docs/operations.md` now states the standalone fail-open contract: a request whose `ext_proc` stream fails after Envoy sent it the body fails with `500`, and Envoy fails open with the full body only once its health checks mark every EPP host unhealthy.
  The B0 finding of October (the body dropped on fail-open, measured on v1.0.0 on kind) is therefore described as fixed; item 1 checks that contract instead of re-reporting the defect.
- llm-d-router #2854 (merged 2026-10-05) clears a restarted engine's indexed blocks when its KV-event sequence moves backwards without a replay endpoint.
- dynamo issue 20589: Dynamo's KV indexer listener never requests a replay when it starts late, so a worker serving only cached prompts stays invisible to KV-aware selection; a fix is offered upstream and awaits a maintainer answer.

## The four items

| # | Question no upstream test answers | First deliverable | Done when | Cost |
|---|---|---|---|---|
| 1 | Does the documented standalone fail-open contract hold on the current chart: 500 before the health checks fail, full body after, never a bodyless request? | A kind harness that kills the EPP at fixed points of a body upload and classifies every request as 500, full body or bodyless | Run against the current chart, and against v1.0.0 where it must show the October loss, so the harness is known to see it | free (kind) |
| 2 | After a worker restarts, how long does each KV-aware router keep routing to cache it no longer has, with and without replay? | A simulator trace run through the llm-d EPP and the Dynamo KV router (mocker engine), each with a restart mid-trace, recording per request the router's predicted hit and the worker's real one | Both routers have rows for replay on and off, and the stale window is a measured number per configuration | free (CPU) |
| 3 | What does a request lose when a prefill or decode worker dies during KV transfer, as opposed to the gateway failures of item 1? | A P/D failure harness on llm-d-inference-sim that kills prefill or decode at fixed transfer points and records each request's outcome and recovery time | Every failure point has an outcome on the simulator, then one two-node A10G run confirms the same table on real engines | about USD 2–3 of Spot |
| 4 | Do the vllm #69271 (HF3FS saves of preempted requests) and #72220 (sliding-window block ids after an offload cache reset) fixes survive later vLLM releases, where upstream tests run only at merge time? | A pinned GPU check that runs each scenario on the fixed commit and with the fix reverted, then on each new vLLM release tag | Reverting either fix turns its check red, and the check is green on the latest release | about USD 1 a release on one A10G |

Order: 2 first (it ties dynamo 20589 and llm-d #2854 into one measured question and needs no GPU), then 1, 3 and 4.

## Evidence rules

- Correctness is shown on CPU first (simulators, kind, envtest); a paid run only confirms it.
- A simulator result says nothing about latency or throughput, and the records say so.
- Distributed evidence is named by its topology: two single-A10G nodes over TCP, or one g5.12xlarge (four A10Gs over PCIe).
  Neither is evidence about RDMA, NVLink or large-scale serving, and no record claims it.
- Every paid run is registered, rehearsed on kind, Spot first, and needs the owner's approval; On-Demand only after a decision with the owner.
- A harness is trusted only after it has been shown to see the failure it looks for (item 1 on v1.0.0, item 4 with the fix reverted).

## GPU budget per month

| Line | Use |
|---|---|
| Single-GPU validation | Item 4 and engine-PR confirmation on g5.2xlarge |
| Distributed fund, accrued | The two-node run of item 3 in Q1, one g5.12xlarge run in Q2 |
| Lab sessions | EKS sessions and their non-GPU overhead |
| Reserve | On-Demand when Spot has no capacity, decided with the owner |
