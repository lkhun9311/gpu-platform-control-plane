# Prefix routing, Triton against vLLM, and Open WebUI on EKS: plan, registration and cost

**Ran 2026-12-06 (section 8):** routing P1, P2 and P4 held in both blocks and P3 in `shared-942`, but the verdict is incomplete because a sampler defect left gaps in one cell; Open WebUI passed 23 of 23; Triton failed at startup, so no Triton numbers exist.
Evidence: [`../2026-12-06-gpu-case/`](../2026-12-06-gpu-case/README.md).

**Plan, 2026-12-05.** Approved to run on Spot only within $25; worst case about $19.3 at `TTL_MINUTES=355` (section 7).
**Triton rerun, registered 2026-12-08 before purchase (section 9):** Triton against vLLM alone, on `/v1/completions`, possibly on g5.2xlarge.
The registration in force is section 2 as amended by the "Amended after codex's" paragraphs in section 6, by section 7 and, for the Triton rerun, by section 9; the stop recorded below was the state on 2026-12-04 and is kept as history.
Pre-registered routing predictions, P1 to P5, are judged by `hack/eks-serve/gpu-case/score_routing.py`:
- P1: PrefixAffinity's prefix-cache hit ratio exceeds LeastQueue's by at least 0.2.
- P2: PrefixAffinity's TTFT p99 over the requests that are not compulsory misses (a compulsory miss is the first request for its prefix group) is lower.
- P3: in `shared-942`, at least four of the five requests that set each arm's full p99 are compulsory misses scheduled before 15 s.
- P4: PrefixAffinity's goodput (successful requests with TTFT at most 2,000 ms, per second) is not lower.
- P5: the full p99, reported and not judged.

Written 2026-12-04 on `feat/prefix-routing-gpu-case`, branched from `dev` at `4017d27a`.
The owner approved one paid session for this case with a hard cap of **$25 in total**, and later asked that it run on EKS through the repository's existing path (`infra/aws`, `hack/eks-gitops-session.sh`, its TTL kill switch and GPU deadline), with four extra checks on the same cluster.
**Status: nothing was bought.** The estimate fits under the cap, but the session cannot yet run the registered case as asked, for the reasons in "Why it stopped".
What this branch does carry: an explanation of the earlier `shared-942` failure, measured from the committed archive at no cost, and the gateway route that the Open WebUI diagnostics footer needs.

## 1. The earlier failure this run had to explain: `shared-942`, 2026-10-28

The registered study (`docs/superpowers/specs/2026-10-27-prefix-aware-routing-design.md`, "Run 2") was NOT MET because in `shared-942` the `PrefixAffinity` TTFT p99 (3,139.0 ms) was not below `LeastQueue`'s (3,129.2 ms) or `RoundRobin`'s (2,577.0 ms).

`hack/prefix-route/explain_tail.py` reads only that run's `raw.jsonl` and traces; its output is `run2-tail-explained.txt` beside this file.
A **compulsory miss** is the first request in the trace for its prefix group: no routing policy can give it a cache hit. Each shared trace has 77 of them among 482 to 521 requests.

Measured on the archive (not predicted):

| block | arm | p99 ms | rows setting the p99 | of them compulsory misses | p99 of the other rows ms |
|---|---|---:|---:|---:|---:|
| shared-942 | RoundRobin | 2577.0 | 5 | 4 | 1781.7 |
| shared-942 | LeastQueue | 3129.2 | 5 | 5 | 1997.9 |
| shared-942 | PrefixAffinity | 3139.0 | 5 | 5 | **1115.0** |
| shared-941 | PrefixAffinity | 1314.4 | 5 | 5 | 1007.8 |
| shared-943 | PrefixAffinity | 1655.7 | 6 | 6 | 968.1 |

- In `shared-942` the five rows that set `PrefixAffinity`'s p99 are indexes 6, 12, 13, 16 and 17, all compulsory misses scheduled in the first 12.1 s, while both engines were still cold.
- The same five rows set `LeastQueue`'s p99, on the same backends, with TTFTs within 10 ms of each other (4,033 against 4,042, 3,519 against 3,520, ...).
  `PrefixAffinity` routes an unmatched request by least queue, so on these rows it *is* `LeastQueue`.
- `RoundRobin` was lower only because its rotation happened to put index 12 on `qwen-a` and 13 on `qwen-b`, where the other two policies saw a tie in the gateway's outstanding counts (4/4, then 5/5) and placed both on `qwen-b`.
- On every row that was not a compulsory miss, `PrefixAffinity`'s p99 was 1,115.0 ms against 1,997.9 and 1,781.7 ms.

So the failure is not a hot backend made by affinity, and not the load escape: it is a burst of cold first requests at trace start, placed by a rule that counts requests and not their prefill work.
A miss is about 16 engine steps of prefill and a hit about one (the design page's own figures), and the gateway's outstanding count weighs them alike.
That is a hypothesis about the cause, consistent with every row above; it is not yet tested on a GPU.

## 2. What the paid run would register (frozen only when the session can run)

### (a) PrefixAffinity against LeastQueue, two vLLM replicas

- Engines, model, profile, gateway defaults, sender and traces: as registered on 2026-10-27, unchanged (two g5.xlarge, Qwen2.5-3B-Instruct at `aa8e7253`, `v0.27.1-a10g-prefix-cache`).
- Blocks: `shared-942` (the failed block) and `shared-941`, both frozen traces byte for byte, each with `LeastQueue` then `PrefixAffinity` in the registered Latin-square order, engines and gateway restarted per cell.
  A new seed would need a new registered study in `internal/bench/study.go`; reusing two frozen blocks keeps the traces checksummed and makes this a replication of run 2 on fresh cards.
- Endpoints: H from `vllm:prefix_cache_hits_total` / `vllm:prefix_cache_queries_total` (both engines, deltas per cell); client TTFT p50/p99 over every row; the same p99 split into compulsory misses and the rest; goodput = requests that succeed **and** have TTFT at most 2,000 ms, per second of trace (2,000 ms is the a10g-capacity contract's p99 bound, borrowed, not derived).
- Pre-registered predictions, each judged in both blocks:
  - P1: `PrefixAffinity`'s H exceeds `LeastQueue`'s by at least 0.2 (run 2: +0.27 to +0.29).
  - P2: `PrefixAffinity`'s p99 over the non-compulsory rows is below `LeastQueue`'s.
  - P3: in `shared-942`, at least 4 of the 5 rows setting each arm's full p99 are compulsory misses scheduled before 15 s.
  - P4: `PrefixAffinity`'s goodput is at least `LeastQueue`'s.
  - P5 (the claim run 2 failed): `PrefixAffinity`'s full p99 is below `LeastQueue`'s. Predicted **not** to hold reliably in `shared-942`, because §1 says the full p99 there is set by rows routed identically; a pass would not contradict §1, a fail would confirm it.
- Gateway first content: `gpuaas_gateway_time_to_first_content_seconds` is added by PR #758, which is **open, not merged** on 2026-12-04, so it would not be on the cluster; client-side TTFT only.

### (b) Triton Inference Server (vLLM backend) against plain vLLM

- Images: `nvcr.io/nvidia/tritonserver:26.10-vllm-python-py3` (amd64 `sha256:3f35350e…ad7b`, label `com.nvidia.vllm.version=0.31.0+88641915`, 10.78 GiB compressed) against `vllm/vllm-openai:v0.31.0` (`sha256:c1c9f6fd…67c3`, 8.41 GiB), so both run vLLM 0.31.0. Read from the registries on 2026-12-04.
- Same model and revision, same engine arguments (prefix caching off, the `v0.27.1-a10g` values), same client: `vllm bench serve --backend openai-chat` against each server's OpenAI-compatible endpoint (Triton's OpenAI frontend), random 1,024-token inputs, 128 output tokens, concurrency 1, 4 and 16, 200 prompts each.
- Fairness across cards: round 1 vLLM on node A and Triton on node B, round 2 swapped; the rounds are reported separately and never averaged into one figure.
- Endpoints: TTFT p50/p99 and output tokens per second from the client; operational cost as measured facts only: image size, time from Pod creation to Ready, resident memory, and the number of configuration files each needs.
- Not a ranking of the two products in general: one model, one card type, one vLLM version.
- Unverified before purchase: that Triton's OpenAI frontend starts in the 26.10 image without extra packages; the kind rehearsal must show it (it can on CPU, the frontend imports do not need a GPU).

### (c) Open WebUI, unmodified, through the gateway

- One streamed chat end to end; the tenant key deleted from the api-keys Secret, then the same chat refused with 401; an engine killed mid-stream, expected by `docs/05_LLM_SERVING_GATEWAY.md` to close the client's stream and count `gpuaas_gateway_responses_cut_short_total{cause="upstream_aborted"}`.
- Screen 1, the diagnostics footer: an Open WebUI Filter function sets the body field `gpuaas_correlation_id` to the reply's message id in its inlet (the gateway strips it before the engine; the OpenAI `user` field is left alone), and its outlet reads `GET /v1/gpuaas/requests/{id}` with the same tenant key (this branch, commit "add a tenant-scoped request diagnostics route"); the footer shows tenant, replica, routing reason, **gateway first content** (never labelled TTFT), admission wait and trace id. Output tokens come from Open WebUI's own usage, not the gateway.
- Screens 2 and 3 only if the cap allows; a cache hit is shown only from vLLM's aggregate counters, never per request.

### Extras the owner asked for on the same cluster, in priority order (dropped from the bottom first)

1. Usage ledger: streamed load with request-id dedup, lost and duplicated events counted (kind: 510 requests, 0 lost).
2. Tenant-boundary checks through the gateway (the subset of PR #748's suite that needs no kind-only mechanism).
3. Leader takeover drill (PR #749, on `dev`).
4. First-content and inter-event histograms (PR #758): **dropped already**, not merged.

## 3. Cost estimate, itemised

Prices: g5.xlarge On-Demand $1.237/h (the price gate's reading, `hack/prefix-route/2026-10-28-run2/prefix-route-study/price.txt`); cluster $0.26/h (EKS control plane $0.10, one t3.large $0.1043, one NAT gateway $0.059, `hack/eks-gitops-session.sh` header); NAT data $0.059/GB.
No load balancer: every client reaches the gateway by port-forward, as in run 2.

| item | hours or GB | rate | estimate |
|---|---|---|---:|
| cluster, apply to destroy | 4.3 h | $0.26/h | $1.12 |
| two g5.xlarge, purchase to scale-down | 2 × 3.0 h | $1.237/h | $7.42 |
| NAT: vLLM 0.27.1 image on two nodes | 18.2 GB | $0.059 | $1.07 |
| NAT: model for 10 engine starts (2 first + 4 cells × 2) | 61.8 GB | $0.059 | $3.65 |
| NAT: Triton 26.10 and vLLM 0.31.0 images, one node each | 19.2 GB | $0.059 | $1.13 |
| NAT: model for 4 Triton/vLLM starts | 24.7 GB | $0.059 | $1.46 |
| NAT: Open WebUI and small images | 3 GB | $0.059 | $0.18 |
| **expected total** | | | **about $16** |

Worst case, as the session's clocks bound it at `TTL_MINUTES=330`: the GPU deadline scales the cards to zero at about 5.3 h, $13.11; the cluster at most 5.5 h with the watchdog alive, $1.43; NAT data at most the downloads above, $8.49 — **about $23**, under the $25 cap with $2 of margin.
That margin does not cover a second attempt of anything, so the session would stop at the first failed cell rather than retry.
The account's budget alarms have all fired this month (session header), so AWS sends no warning; the TTL kill switch and the GPU deadline are the only bounds, and the TTL watchdog runs on this machine.

## 4. Why it stopped before purchase

1. **The cluster runs `main`, not this branch.** Argo CD deploys every Application at `targetRevision: main` (`config/argocd/root.yaml`, `serving.yaml`) from CI-built images. The diagnostics route (screen 1) is only on this branch, PR #758 is open, and the takeover drill (PR #749) is on `dev`. Getting them onto the cluster needs a merge to `dev` and a promotion to `main`, which this task may not do and which the owner approves as a release step.
2. **No session mode runs this case.** `hack/eks-gitops-session.sh` has `STUDY=prefixroute`, which runs the frozen twelve-cell study only (about $19 alone on 2026-10-28). Triton, Open WebUI and the extras have no mode, gates or kind rehearsal yet; the repository's rule is that a mode is rehearsed end to end on kind before any card is bought (run 1 of the prefix study was lost to a gap a rehearsal would have shown).
3. **The margin is thin.** $23 worst case against $25 leaves no room for a retry, and run 2's NAT data was never measured, only bounded.

What would let it run: promote the routing-case tooling and the diagnostics route to `main` (owner's step), add `STUDY=gpucase` to the session with the §2 cells and a kind rehearsal, then buy with `TTL_MINUTES=330`.

## 5. Teardown and actual cost

Nothing was created. Checked at 2026-12-04T12:16:19Z with the read-only profile in ap-northeast-2 (`teardown-check.txt`): zero EKS clusters, EC2 instances not terminated, NAT gateways available or pending, load balancers (v2 and classic), EBS volumes, Elastic IPs and Auto Scaling groups.
**Actual cost of this session: $0.**

## 6. $0 preparation after the stop, 2026-12-04

Nothing below bought anything; every run is on this machine, on kind or in a container.

**What is ready on the branch** (each a commit of its own):

| piece | where | state |
|---|---|---|
| diagnostics route, correlated by `gpuaas_correlation_id` (stripped before the engine; `user` passes through), request id reuse finds the newest, trace id filled only when tracing is on | `internal/gateway/diagnostics.go` | unit-tested, four mutations caught |
| `STUDY=gpucase` session mode: the prefix study's gates P1 to P4, GPU deadline and scale-down, budget 14,700 s, so `TTL_MINUTES` at least 305 | `hack/eks-gitops-session.sh` | refusals tested offline (`check-train-session-refusals.sh`, five new cases) |
| GPU case runner: routing, Triton, Open WebUI phases; a phase that does not complete fails the case | `hack/eks-serve/gpu-case/run.sh` | written, not rehearsed end to end (see the gate list) |
| four frozen routing cells through the study's own runner | `PREFIX_CELLS` in `prefix-route-study/run.sh` | the registered twelve are unchanged without it; bad entries refused (shown) |
| P1 to P5 scorer | `hack/eks-serve/gpu-case/score_routing.py` | run on run 2's archive as a self-check only: the predictions were written after seeing run 2, so run 2 holding them is not evidence |
| Triton against vLLM phase | `triton.sh`, `score_triton.py` | written; client Pod on the idle engine's node (codex review) |
| Open WebUI Filter and "View trace" Action | `hack/eks-serve/gpu-case/owui/` | rehearsed on kind (below), offline card tests |

**Kind rehearsal of item (c)**, `rehearse-owui-kind.sh`, stub engines (`benchharness stub-serve`), unmodified Open WebUI v0.13.4: the first full run passed 22 of 23 checks.
A streamed chat got its diagnostics card (gateway first content 188 ms, a stub's number); a repeated long prefix was routed `prefix_none` then `prefix_match` twice to one replica; team-b's third and fourth quick requests were refused 429 while team-a's concurrent chat completed; a deleted key was refused 401; killing both stub engines mid-stream incremented `gpuaas_gateway_responses_cut_short_total{cause="upstream_aborted"}` and the record said `upstream_aborted`.
The one failure was the check's own expectation of what Open WebUI stores for a cut reply (it stored nothing), and the check was corrected to judge the stored length.
That run used the earlier `user` correlation; the rerun with `gpuaas_correlation_id` and the screenshots is listed below with its status.

**Not done, and why.** The machine is shared, and heavy work goes through a gate that waits for memory, load and a free kind slot.
- The rerun of the kind rehearsal with `gpuaas_correlation_id`, and its screenshots marked "kind rehearsal, stub engines", waited 30 minutes at the gate and was stopped under the owner's rule; no screenshot exists yet.
- The Triton runtime check (`triton-frontend-check.sh`) waited 30 minutes too and was stopped; only the static check in `triton-frontend-check.txt` was done.
- The routing phase has not been rehearsed on kind with `PREFIX_CELLS` (`PREFIX_CELLS=... hack/eks-serve/prefix-route-study/rehearse-kind.sh`, about an hour and a third kind cluster).
- The Triton and Open WebUI phases of `run.sh` cannot be rehearsed on kind as written (no GPU, no Argo); they run for the first time on the paid cluster unless a stub variant is added.
- The owner's extras: usage ledger, tenant-boundary suite and takeover drill are not wired into `STUDY=gpucase` and were not rehearsed; the histograms of PR #758 stay dropped (not merged).

**Gates before purchase**, in order:
1. Owner approves the branch's merge to `dev` and promotion to `main` (Argo deploys only `main`).
2. The kind rehearsal of item (c) passes every check on the promoted commit, with the screenshots taken there.
3. The Triton runtime check passes.
4. The routing subset passes on kind with stub engines.
5. The worst case is recomputed at purchase time with the price gate's reading; at `TTL_MINUTES=330` it is about $23 (section 3), under the $25 cap.

**Amended after codex's fifth review (2026-12-04), before any purchase.**
- The Triton phase is budgeted for both rounds at their worst, 4,800 s, so the case's GPU budget is 16,500 s and the session refuses `TTL_MINUTES` below 335; the plan buys with 340.
- In `STUDY=gpucase` the AWS-side GPU deadline is the budget plus five minutes, 280 minutes, instead of the watchdog less ten, so the cards' worst case no longer grows with the TTL.
- The session refuses `gpucase` unless a passing record of `triton-frontend-check.sh` for the pinned image exists (`triton-frontend-runtime.txt`); three offline cases show a missing, a failed and another image's record refused.
- Triton is asked for its own served name, `qwen`; the tokenizer stays the Hugging Face id for both engines.
- Worst case recomputed: two g5.xlarge for 280 minutes at $1.237, $11.55; the cluster for 340 minutes at $0.26, $1.47; NAT data for every download including both images on both nodes and the client image, about 154.5 GB at $0.059, $9.12. **About $22.1**, under the $25 cap. An estimate, not a bill.

**Amended after codex's sixth review (2026-12-04), before any purchase.** This supersedes the numbers of the fifth.
- The phases run routing, then Open WebUI, then Triton. Open WebUI uses the routing cells' engines, which are still up, so no engine starts for it, and its Pod is started before the routing cells, without a GPU.
  Its budget, 1,500 s, covers the scenarios, up to 900 s for the killed engines to come back, and a 180 s hold for screenshots; every wait inside it is bounded by the phase's deadline.
- Each phase starts only when its whole budget remains before the deadline.
- The Triton gate reads the pin from `triton.sh`, the image the paid phase runs, and requires the check script to test that same image; `triton.sh` now pins the amd64 manifest the check tests.
- Budget 17,100 s, so `TTL_MINUTES` at least 345; the plan buys with 350. GPU deadline: 290 minutes.
- Worst case: two g5.xlarge for 290 minutes, $11.96; the cluster for 350 minutes, $1.52; NAT data about 166.9 GB (adding the killed engines' model downloads), $9.85. **About $23.3**, under the $25 cap. An estimate, not a bill.

**Gate attempts, 2026-12-04, third pass.** The Open WebUI kind rehearsal with `gpuaas_correlation_id` waited the full 30 minutes at the shared heavy-work gate and timed out with nothing started (exit 124); under the owner's rule the routing subset and the Triton runtime check were not attempted after it. No screenshot exists. No kind cluster or container of this case is left.

**Amended after codex's eighth review (2026-12-04), before any purchase.**
- Each phase now reserves only the budgets of the selected phases after it, and the cards' release before Triton has a budget of its own, 300 s, checked before the engines are deleted.
- The kill scenario asks for a long answer and kills as soon as Open WebUI shows the reply streaming (at most 3 s); whether it landed mid-stream is judged by the gateway's `upstream_aborted` record.
- Budget 17,400 s, so `TTL_MINUTES` at least 350; the plan buys with 355. GPU deadline 295 minutes.
- Worst case: $12.17 for the cards, $1.54 for the cluster, $9.85 for NAT data: **about $23.6**, under the $25 cap.

**Gate status at the end of 2026-12-04 (the night stop).**
- Done, gate 2: the Open WebUI kind rehearsal passed 23 of 23 checks from commit `3710b9d5` with nothing uncommitted, and the three screenshots marked "kind rehearsal, stub engines" are in `hack/eks-serve/gpu-case/rehearsal-20261204-owui/screens/` with `CAPTIONS.txt` tying each number to `scenarios.json`.
  An earlier pass of the same rehearsal also passed 23 of 23 while the card was invisible on screen: Open WebUI 0.13 renders a reply's structured output, not its content. The filter now writes the card into both, and the check reads what the screen reads.
- Open, gate 1: promotion of `dev` to `main` (approved by the owner; the owner's step).
- Open, gate 3: the Triton runtime check. Its image pull was cancelled at the night stop before the check ran, so `triton-frontend-runtime.txt` does not exist and the session refuses `STUDY=gpucase` until it does.
- Open, gate 4: the routing subset on kind (`CPUSET=16-31 PREFIX_CELLS="shared-941:LeastQueue shared-941:PrefixAffinity shared-942:LeastQueue shared-942:PrefixAffinity" hack/eks-serve/prefix-route-study/rehearse-kind.sh`, then `score_routing.py <EXDIR>/prefix-route-study --capacity-tokens 513000 --engine-unpinned`); not run.
- codex reviewed through round 8; the round-8 fixes and everything after (the card's output path, the CPU pinning) have not been reviewed.

## 7. 2026-12-05: approved to run now, on Spot only

The owner approved the run on 2026-12-05 within the same $25 cap, and set the rule that paid GPU runs use Spot: a card that cannot be bought or is reclaimed stops the run, with no switch to On-Demand.
Gates closed since section 6: the Triton runtime check passed (`triton-frontend-runtime.txt`), the routing subset ran on kind with stub engines (`routing-rehearsal-20261205/`), and `dev` was promoted to `main` (#774).

What changed for Spot, before any purchase:
- `infra/aws/cluster`: `gpu_capacity_type` (default `ON_DEMAND`, so every other session plans as before); `STUDY=gpucase` passes `SPOT`.
- P1 reads the current Spot price of g5.xlarge in every zone and refuses when the dearest is over `GPUCASE_MAX_SPOT` ($0.80); P2 reads the Spot G and VT quota (48 vCPU) instead of the On-Demand one. Both were run read-only: g5.xlarge was $0.6372 to $0.6442 an hour, passing at $0.80 and refused at $0.50; 8 vCPU fit and 64 were refused.
- After the case, any GPU instance that ended with `Server.SpotInstanceTermination` is recorded in `gpu-case/spot-interruptions.txt` and the run is reported incomplete.

Worst case at `TTL_MINUTES=355`: two g5.xlarge for the 295-minute GPU deadline at the $0.80 ceiling, $7.87; the cluster for 355 minutes, $1.54; NAT data, $9.85. **About $19.3**, under the $25 cap. At the listed $0.6442 the cards are $6.33.

## 8. 2026-12-06: the run

Bought with `TTL_MINUTES=355` from `main` at `1398dcdb`; evidence and the full account in [`../2026-12-06-gpu-case/README.md`](../2026-12-06-gpu-case/README.md).

| prediction | `shared-941` | `shared-942` |
|---|---|---|
| P1 hit ratio, PrefixAffinity against LeastQueue | PASS 0.8201 against 0.5576 | PASS 0.8191 against 0.5310 |
| P2 TTFT p99 without compulsory misses | PASS 1005.3 against 2015.7 ms | PASS 1115.0 against 1840.9 ms |
| P3 tail set by cold misses | not registered | PASS 5 of 5 in both arms |
| P4 goodput | PASS 0.809 against 0.796 req/s | PASS 0.789 against 0.781 req/s |
| P5 full p99, not judged | 1315.7 against 2039.4 ms | 3150.6 against 3153.6 ms |

- **Verdict: incomplete.** `shared-942-LeastQueue` fails the study's sample gap rule (gaps up to 59.0 s, 56 samples against 84 to 85), because the sampler crashed on a doubled engine load read and dropped those samples (#789). The rule stands, so P1 to P4 are reported and are not a verdict.
- P5 in `shared-942` was lower by 3.0 ms, which section 1 predicted is set by rows both policies route alike; it is not read as a gain.
- Open WebUI: 23 of 23 checks, against the real engines.
- Triton against vLLM: stopped in round 1. vLLM exited at startup on `VLLM_PORT=tcp://172.20.232.198:8000`, the link variable of its own Service named `vllm`, and the wait ran 1,500 s on a Pod that had failed (#790).
- Cost: an estimate of at most about $10 (cards at most $2.32, cluster about $0.60, NAT data unmeasured and at most about $6.8).

A rerun after #789 and #790 is the owner's decision; its scope and cost are not registered here.

## 9. 2026-12-08: the Triton-only rerun, registered before purchase

The 2026-12-08 run ([`../2026-12-08-gpu-case/`](../2026-12-08-gpu-case/README.md)) completed routing and Open WebUI, and Triton served 0 of 200.
The owner approved a paid rerun on 2026-12-08, Spot only and within the $25 cap.

- **Scope.** `GPUCASE_PHASES=triton` only.
  Routing and Open WebUI stand as reported for 2026-12-08 and are not rerun.
- **Client, superseding section 2.** Both servers are benchmarked with `vllm bench serve --backend openai --endpoint /v1/completions` (#850), not `--backend openai-chat`.
  Triton 26.10's OpenAI frontend passed list-of-parts chat content into the Qwen chat template, which raised `TypeError` on every request.
  Neither arm applies a chat template now, so the comparison no longer covers chat templating.
- **Instance type.** `GPUCASE_INSTANCE_TYPE=g5.2xlarge` if g5.xlarge Spot still has no capacity.
  At 09:20Z the Spot placement score of two g5.xlarge was 1 in every Seoul zone, and of two g5.2xlarge 9 in two of them.
  Both carry one A10G 24 GB; g5.2xlarge has 8 vCPU and 32 GiB against 4 and 16.
- **What stays comparable.** Both arms run on the same type in the same session, with the nodes swapped between rounds, so the Triton-against-vLLM comparison is internal.
  On g5.2xlarge its absolute TTFT, throughput, ready time and memory are not comparable with the routing and Open WebUI phases or the a10g profile, which ran on g5.xlarge.
  Triton's OpenAI frontend runs on the CPU, so more vCPU may narrow a gap in Triton's favour; that is a hypothesis, not a measurement.
  If the run is on g5.2xlarge, no g5.xlarge Triton number exists, and the report says so.
- **Cost.** The session's GPU deadline does not shrink with the phases, so the worst case is section 7's, about $19.3 at the $0.80 ceiling.

## 10. 2026-12-08: the Triton rerun's result

Run on two g5.2xlarge Spot instances from `dev` at `2cdb537b`; evidence and the full account in [`../2026-12-08-gpu-case-triton/README.md`](../2026-12-08-gpu-case-triton/README.md).

- Both engines completed 200 of 200 requests in all twelve cells, with equal token totals.
- Triton's median TTFT was 1.1% to 2.1% above vLLM's, and its output throughput 0.8% to 1.0% below, in both rounds.
- The client was patched on the cluster to leave `repetition_penalty` out of Triton's requests, and the two engines did not sample alike; both are described there.

## 11. 2026-12-09: three sweeps a round, registered before purchase

The owner approved one more Triton-only session on 2026-12-09, with a new ceiling of **$15** for it alone.
Section 10's result is one sweep per round with vLLM always first and the two engines sampling differently, so it gives no interval and cannot separate the gap from the order or the sampling.

**What the committed rows already give, at $0.** From the twelve result files of section 10, Triton's mean TTFT less vLLM's, with a Welch 95% interval over each cell's 200 requests (`mean_ttft_ms` and `std_ttft_ms`):

| concurrency | round 1 | round 2 |
|---|---|---|
| 1 | +2.08 ms, +1.86 to +2.29 | +2.12 ms, +1.89 to +2.36 |
| 4 | +2.26 ms, -6.07 to +10.59 | +2.59 ms, -5.71 to +10.89 |
| 16 | +5.68 ms, -52.56 to +63.92 | +6.10 ms, -52.41 to +64.62 |

At concurrency 1 the requests run one at a time, so they are close to independent, and the interval excludes zero in both rounds.
At 4 and 16 requests queue behind each other, so the interval treats dependent requests as independent and is at best indicative; neither excludes zero.
These are within-run intervals, and none of them speaks to order or sampling.

**What changes in the apparatus.**
- `TRITON_SWEEPS=3`: each round runs every engine at every concurrency three times, so each concurrency has six paired sweeps.
- The engine measured first alternates from sweep to sweep across both rounds, three sweeps each way.
- Both servers decode greedily with vLLM's own defaults: `--generation-config=vllm` for vLLM, `"generation_config": "vllm"` in Triton's `model.json`, and `--temperature 0` from the client to both.
  On 2026-12-08 vLLM's defaults came from the model's `generation_config.json` (`temperature` 0.7, `top_k` 20, `top_p` 0.8; its `repetition_penalty` 1.05 was overridden by the client's 1.0 for vLLM only), and what Triton used was not recorded.
- `--save-detailed` keeps each request's generated text, so sampling parity is shown, not assumed.
- Everything else is section 9's: `GPUCASE_PHASES=triton`, `/v1/completions`, the same images, engine settings, prompts, seed and concurrencies, the node swap between rounds.

**What is reported, with no pass bar.** For each concurrency, Triton's mean TTFT less vLLM's in each of the six sweeps, their mean and a 95% t interval over the six (five degrees of freedom), the same split three and three by which engine ran first, and, at concurrency 1, how many of the 1,200 generated texts the two servers returned identical.
The per-cell table stays as before.
`score_triton.py <dir> 3` prints both; with one sweep it prints `2026-12-08-gpu-case-triton/gpu-case/triton-score.txt` byte for byte from that run's rows.
The `triton-table.txt` the session itself wrote came from the scorer as it was on that day, before the completeness checks, and has fewer columns, so it is not reproduced.

**What would void it.** A cell short of 200 completions, or with output tokens other than 200 × 128, as before.
Triton's frontend refusing `temperature` would stop the first Triton cell; that field is part of the OpenAI completions request the frontend implements, but no run has sent it yet.

**Instance type.** g5.2xlarge, as section 10, so that this run repeats its condition; the result is again not comparable in absolute terms with the g5.xlarge phases.

**Cost.** The session now counts only its selected phases in its GPU budget, and a sweep is budgeted 1,500s, because section 10's round 1 sweep took 1,358s.
Triton alone with three sweeps therefore has a GPU budget of 15,600s, and the cards' deadline is 265 minutes, against the full case's 370-minute TTL.
Expected, from section 10's session (1.72h) plus four more sweeps of about 1,358s (1.5h): two cards for about 2.8h at about $0.72 ($4.0), the cluster for about 3.2h at $0.364 ($1.2), and NAT for both images and the model on both nodes, about $3.8; about **$9**.
Worst: two cards to the 265-minute deadline at the $0.80 gate ($7.1), the cluster for the 320-minute TTL ($1.9), and NAT as above; about **$12.8**, within the $15 ceiling.

**Before any money:** the kind rehearsal (`rehearse-triton-kind.sh` with `TRITON_SWEEPS=3`) completing all six sweeps and the score; `check-triton-phase.sh`, `check-triton-score.sh` and `check-train-session-refusals.sh` passing; and `triton-frontend-check.sh` passing on the pinned image, which now also checks that `generation_config` is an engine argument and that the frontend's request model accepts a completions request with `temperature` 0 (it refuses `repetition_penalty`, as on 2026-12-08).

Launch: `SESSION_CONFIRM=yes AWS_PROFILE=gpu-lab STUDY=gpucase GPUCASE_PHASES=triton TRITON_SWEEPS=3 GPUCASE_INSTANCE_TYPE=g5.2xlarge TTL_MINUTES=320 hack/eks-gitops-session.sh`, with the Spot gate at $0.80 as before.
