# Prefix routing, Triton against vLLM, and Open WebUI on EKS: plan, registration and cost — STOPPED before purchase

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
- Blocks: `shared-942` (the failed block, its frozen trace byte for byte) and one new shared seed, each with `LeastQueue` then `PrefixAffinity`, engines and gateway restarted per cell.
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
- Screen 1, the diagnostics footer: an Open WebUI Filter function sets the body's `user` field to a fresh id in its inlet, and its outlet reads `GET /v1/gpuaas/requests/{id}` with the same tenant key (this branch, commit "add a tenant-scoped request diagnostics route"); the footer shows tenant, replica, routing reason, **gateway first content** (never labelled TTFT), admission wait and trace id. Output tokens come from Open WebUI's own usage, not the gateway.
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
