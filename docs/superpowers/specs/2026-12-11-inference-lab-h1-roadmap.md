# Inference lab roadmap, 2027 H1

Decided on 2026-12-11 and checked against the upstream state of that day.
This repository becomes the lab where upstream inference defects are reproduced and measured before and after a fix.
It does not grow new platform features in H1.
It supersedes the ordering in `2026-10-31-inference-portfolio-roadmap.md`.

## What changes

The proposal listed eight platform themes; four are kept, each narrowed to a question upstream tests do not already answer.
Deferred: SLO autoscaling, cost optimisation, engine-level admission control, new tenant-isolation features, billing expansion and GPU fragmentation reruns.
Existing tenant admission, boundary tests and metering are maintained, not extended.

## Upstream state checked on 2026-12-11

- llm-d-router #3843 (merged 2026-11-01, in v1.1.0) fixed the request body lost when standalone Envoy fails open: it set the ext_proc panic threshold to 0 and moved Envoy from 1.33.2 to 1.40.2.
  Its e2e, #3842 (merged 11-06), scales the EPP to zero and waits for 200 through the fallback; it does not kill the EPP during an upload or assert the detection window.
  `docs/operations.md` now states the contract: `500` until the health checks mark every EPP host unhealthy, then fail-open with the full body.
  The October B0 measurement saw the same loss on v1.0.0; it was not a discovery ahead of upstream's own e2e.
- llm-d-router KV events: #2854 (merged 10-05) clears a restarted engine's blocks on a backwards sequence without replay; #4982 (merged 12-08) deprecates `replaySocketPort` and stops requesting replays; #4981 is an open issue that plans to replace replay with snapshots; #4942 (open) handles a forward gap without replay.
  Replay is therefore measurable only on releases up to v1.1.0.
- dynamo issue 20589 (filed by another user on 12-10): a KV indexer listener that starts late sends no replay request at startup and requests one only after its first live batch, so a worker serving only cached prompts stays invisible until then.
  A startup replay was offered on 12-11 and awaits a maintainer answer.
  Dynamo also recovers worker state by query and snapshot (#19452 merged 12-04; #19221 open).
- vLLM CI runs `tests/v1/kv_connector/unit` in `V1 KV Connectors` (GPU) and `V1 Others` (CPU) in `.buildkite/test_areas/misc.yaml`, so the #69271 and #72220 regression tests already run upstream when those steps trigger.
  Both steps list `!vllm/distributed/kv_transfer/` in `source_file_dependencies`; connectors with their own steps (NIXL, Mooncake, offloading, MoRIIO, UMBP, hidden-states, HiSparse) are covered there, the rest are not obviously covered.
- Dynamo runs a nightly KV-transfer migration test (`tests/fault_tolerance/migration/test_vllm.py`), and llm-d's `test/e2e/disruption_test.go` covers decode kills; the simulator models remote prefill as a delay and transfers nothing.

## The items, in order

| # | Question | Done when | Cost |
|---|---|---|---|
| 0 | Can a tenant deploy a Hub model pinned to a commit through an `InferenceDeployment` (`model.storageUri: hf://<org>/<repo>`, `modelRevision`), have the controller render the vLLM engine, and get answers through the gateway with key, quota and rate limit applied, as one repeatable session? | One script brings the path up from nothing and scores it: the engine reaches Ready on the pinned revision, an authenticated request streams back, an unknown key gets `401`, another tenant's model gets `404`, and the usage ledger records the request. Run on kind with a small public model on CPU, then once on one A10G. Items 1 to 3 then run behind this gateway where they touch routing (the llm-d EPP behind it is #773) | free on kind; one Spot A10G session, re-quoted at registration |
| 1 | With standalone Envoy fail-open enabled and the EPP killed during a request upload, does a request answered during health-check detection get `500`, and does every request forwarded after all EPP hosts are marked unhealthy reach the backend with its full body? | Per kill point, the client status and the backend body hash are recorded separately for each phase. Current releases forward 0 bodyless requests of N on v1.1.0 and main; v1.0.0 with Envoy 1.33.2 forwards at least 1, the positive control. Chart, Envoy, EPP and values pinned per arm; the detection window read from rendered values | free (kind) |
| 2 | After a worker restart (stale cache kept) or a late router start (real cache missed), how many requests does each router send on a wrong cache view before it converges? | Two rows per router: worker restart and late router start. Each row records the release and recovery mode it ran (llm-d: live-only and forward gap on main, replay on v1.1.0; Dynamo: with and without the 20589 fix). Misrouted requests are counted as predicted hit with a real miss, or the reverse. A row that never converges reads "not converged within T". No cross-router ranking, since each router runs on its own mock engine | free (CPU) |
| 3a | What does the P/D sidecar return to the client when prefill or decode dies, at each observable step? | An outcome per failure point on llm-d-inference-sim, labelled "sidecar outcomes" because nothing is transferred; prior coverage listed (llm-d #3364, #4095, #3777, #4826 and the disruption e2e; Dynamo's nightly migration test) | free |
| 3b | Does a real engine agree? | Prefill and decode as two processes on one A10G, with a mismatch rule registered before the run; two nodes only for rows that need a network | one Spot session, re-quoted at registration |
| 4 | Does a PR that changes only connector code without its own CI step (for example `kv_connector/v1/hf3fs/`, the code #69271 fixed) run `tests/v1/kv_connector/unit` at all? | Show how the pipeline generator treats `!` in `source_file_dependencies`, and show the result on one such PR. Both steps that run those unit tests (`V1 KV Connectors` on GPU, `V1 Others` on CPU) list `!vllm/distributed/kv_transfer/`, while NIXL, Mooncake, offloading, MoRIIO and UMBP have their own steps. If the tests are skipped, open an upstream CI PR | free |

Item 0 comes first because the other items measure upstream components inside this platform, and the serving path has served one request on EKS once (2026-10-12) but never runs as a repeatable session.
It reuses the existing `InferenceDeployment` CRD, controller and gateway and adds no platform feature.
Models are public and pinned by commit; a gated model needs a Hub token and is not used.
Item 1 comes next because it is narrow, free and has a known positive control.
Item 2 ties dynamo 20589 and llm-d's replay deprecation into one measured question.
The dynamo 20589 follow-up with maintainers continues independently and is not blocked on item 2.

## Evidence rules

- CPU validates modelled invariants; hardware validates hardware-dependent behaviour; a simulator result says nothing about latency, throughput or transfer.
- Every harness is trusted only after it has been shown to see the failure it looks for (item 1 on v1.0.0, item 2 with a forced stale view, item 3 with a known-bad sidecar build).
- Every record carries exact SHAs and image digests, executable commands, seeds, raw rows, repetitions and the cases it does not cover.
- Distributed evidence is named by its topology, and no record claims RDMA, NVLink or large-scale serving.
- Every paid run is registered, rehearsed on kind, Spot first, priced at registration as nodes × billed hours × rate plus overhead and a retry reserve, and needs the owner's approval; On-Demand only after a decision with the owner.
- No EKS cluster is left running between sessions: an idle control plane alone costs about USD 73 a month.
