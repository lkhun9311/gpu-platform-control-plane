# Pooled against dedicated cards for two tenants on two A10Gs: registration

Registered 2026-12-12, before any card for it is bought.
Study ID `pooled-vs-dedicated-2026-12-12` (`internal/bench/study.go`, `StudyPooledDedicated`).
Scorer `hack/eks-serve/pool-study/score_pool.py`, tested by `test_score_pool.py` and `test_manifest.py` beside it.
Status: run once on 2026-12-23, all six cells complete; the result is on [its page](../../../results/2026-12-23-pooled-vs-dedicated/README.md), and sections 1 to 7 are as registered before it.
The runner and the GPU case phase are built, and the kind rehearsal has run on a commit of this branch; section 8 records them as gates 1 to 3.

## 1. Why this study

The noisy-neighbour result (`results/2026-10-01-noisy-neighbor/README.md`) measured one engine shared by two tenants against one tenant alone on it, and bought no arm with more than one card.
The GPU-hours-saved result (`results/2026-12-12-gpu-hours-saved/README.md`) showed one shared card meeting a registered SLO, against solo references run one after the other on the same card; it says itself that two GPUs were never run at once.
So the platform's own deployment choice for two tenants and two cards has not been measured: give each tenant its own card, or put both tenants on both cards behind the gateway.
That is the question here, at equal GPU count, with both topologies built from the platform's own tenant mechanism.

## 2. Design

### 2.1 Arms

| arm | premium-1 reaches | standard-noisy reaches | cards |
|---|---|---|---|
| `Dedicated2` | `pool-premium/qwen-premium` only | `pool-contender/qwen-contender` only | 2, one engine each |
| `Pooled2` | `pool-shared/qwen-a` and `pool-shared/qwen-b` | the same two | 2, one engine each |

- **How the topology is made:** each tenant's `GPUQuotaPolicy` names a `targetNamespace`, and the gateway resolves a tenant's backends only inside it (`internal/gateway/router.go`, `backendsFor`).
  `Dedicated2` points the two tenants at two namespaces with one engine each; `Pooled2` points both at one namespace with two engines.
  `targetNamespace` is immutable, so a cell deletes and recreates the two policies, and it deletes the other arm's engines before creating its own, so no leftover engine can join an arm's candidate set.
- **Every engine** is `Qwen/Qwen2.5-3B-Instruct` at revision `aa8e7253…04d1`, image `vllm/vllm-openai@sha256:0a51ea5b…d967`, profile `v0.27.1-a10g` (prefix caching off, as the saved study's engines), admission `Off`, one replica, one card.
- **Every engine names `spec.routing.policy: LeastQueue`,** including the dedicated ones, where it has one candidate and so changes nothing.
  It is named so the gateway stamps `X-Routing-Policy` and `X-Routing-Backend` on every answered request, which is how the scorer checks the topology from the rows (`routingPolicyFor` returns no policy, and writes no header, unless every candidate names one).
- **Fresh engines and a fresh gateway every cell.**

### 2.2 Load

The GPU-hours-saved study's load, unchanged: the three frozen two-tenant traces of the lab diagnostic, `trace-off-1.jsonl` to `trace-off-3.jsonl` in `hack/eks-serve/holdcap-study/diagnostic/` (blocks 851, 852, 853), checked against that directory's `SHA256SUMS`, through the same sender (pool 600, engine-token count).
Both tenants' rows are replayed in both arms.
The Ginkgo spec "the pooled-against-dedicated study" in `internal/bench/study_test.go` pins the registry entry to the saved study's in everything but the ID and the arms.

### 2.3 Order

Per block, sha256 of `<seed>/<arm>` ascending, the rule `holdcap-study/run.sh` already uses, fixed before any run:
851 `Dedicated2 Pooled2`, 852 `Pooled2 Dedicated2`, 853 `Dedicated2 Pooled2`.
`Dedicated2` runs first in two of three blocks; with an odd number of blocks no order of two arms balances, and this one was not chosen by looking at anything.
Six cells, one per block and arm.

## 3. Endpoints

All from the rows, with the saved study's definitions (`score_saved.py`): served is HTTP 200, no error, `[DONE]`, a first content event and the engine's own count at the tenant's limit; a request not served is infinitely slow, never dropped.

Per cell:
- premium TTFT p99 and served share (the saved study's SLO: p99 at most 600 ms, served at least 0.995);
- contender p50 and p95 latency to the last token and the share within 25 s (SLO: at least 0.99 within 25 s);
- how each tenant's answered requests spread over the backends.

Per block: `Pooled2` less `Dedicated2` for the premium p99 and the contender p95.

## 4. What counts, fixed now

The comparison is descriptive.
Three blocks, one run each, give no interval, and the assignment is a fixed order rather than a randomisation, so no p-value is claimed.
The scorer prints, for each endpoint, "lower in 3 of 3 blocks", "higher in 3 of 3 blocks" or "mixed", and nothing stronger.

Registered expectations, each stated with what would contradict it:
- **E1, primary.** Premium TTFT p99 is higher under `Pooled2` than under `Dedicated2` in 3 of 3 blocks, because pooling sends the contender's 40,000-character prefills to both engines the premium tenant uses.
  Contradicted if it is lower in any block.
- **E2.** Contender p95 to the last token is lower under `Pooled2` in 3 of 3 blocks, because its prefills can use two engines.
  Contradicted if it is higher in any block.
- **E3, reported.** Whether each arm meets the saved study's SLO in each block.
  No expectation is registered; it is the deployment question in the form an operator would ask it.

If E1 and E2 both hold, the result is a trade-off with a direction, which is what is worth saying in either case; if either is contradicted, that is the finding.

## 5. Validity

The scorer refuses a cell, and the study is incomplete, when:
- the block's trace does not hash to the diagnostic's frozen sum;
- the rows are not one per trace request, or a row is stamped with another study or arm, another trace, or another tenant than the trace gives it;
- an answered row was routed under a policy other than `LeastQueue`, or reached a backend its arm does not give its tenant (tested for both tenants in both directions, and broken on purpose once each);
- a row lacks its replay timing, or was dispatched more than 50 ms after its scheduled instant;
- the samples leave a gap over 15 s across the replay, its start and last return counted as edges, or show a Pod other than the cell's own or a restart;
- the runner did not mark the cell complete, or wrote `STOPPED` for the run.

The runner must also check, per cell, before and after the replay, and stop the study at the first failure:
- each engine's `non-default args` line is the `v0.27.1-a10g` profile's, vLLM 0.27.1;
- the arm's engines are on two different GPU nodes, and only the arm's engines exist in the study namespaces;
- each tenant resolves to exactly one policy, with the registered tier and namespace;
- no gateway fallback, and every check of the scorer above, run on the cell before it is marked complete;
- the Argo revisions, gateway and operator images and gateway arguments equal the first cell's.

Stopping: one attempt; a Spot reclaim makes the session incomplete and is never replaced with On-Demand; no capacity at purchase stops the session before a card bills.

## 6. Cost

Rates as the workstream rules state them: g5.xlarge Spot about $0.62 an hour, the cluster with two t3.large about $0.31 an hour, 1,400 KRW to the dollar; NAT data at the $0.059 a GB the 2026-12-09 registration used.
Durations from the GPU-hours-saved session (cells of 638 to 654 s, engines ready 158 to 174 s after the cell began) and the 2026-12-09 session (setup, first start, scale-down).
These are estimates, not a bill.

| item | expected | deadline-bound |
|---|---:|---:|
| two cards: setup 15 min, first start 10 min, six cells of about 11 min, scale-down 6 min, 1.6 h each | 3.2 card-h, $2.00 | the GPU deadline the session arms, 229 min each (below): 7.6 card-h at the $0.80 Spot gate, $6.11 |
| cluster | 2.3 h, $0.70 | the kill switch at `TTL_MINUTES=300` and the 40 min the session allows its destroy: 5.7 h, $1.76 |
| NAT: image on two nodes 19.5 GB, model at 14 engine starts 86.8 GB, other 3 GB | $6.45 | $6.45 |
| **total** | **about $9.2, 12,800 KRW** | **about $14.3, 20,000 KRW** |

The cards' bound is the session's `PREFIX_GPU_BUDGET` for `GPUCASE_PHASES=pool`, 13,410 s: node 900 s, plugin 600 s, setup 900 s, the cards' scale-down 600 s and its requests 300 s, the phase's 60 s guard and 600 s stop reserve, the release before the study 300 s, its engines' first start 1,500 s, six cells of 1,200 s, the release after it 300 s and the collector's deletion 150 s.
The session arms the GPU deadline at that budget rounded up to whole minutes plus five, 224 + 5 = 229 min, and refuses a `TTL_MINUTES` below (13,410 + 3,600) / 60, rounded up: 284.

**Amendment, 2026-12-22, before any card for this study was bought and before any data exists.**
The deadline-bound column above replaces the registered 6.7 card-h and $5.33, the cluster's 4.0 h and $1.24, and the total of about $13.0 and 18,200 KRW.
The cards' figure was 2,400 s of node, plugin and setup and 900 s of scale-down around the study; the code that was built also keeps the phase's guard, its stop reserve, a release on each side of the study, the collector's deletion and the five minutes the session adds, so the deadline it arms is 229 min, not 3.3 h.
The cluster's figure was not the kill switch's bound; 5.7 h is.
The expected column, the load, the arms, the endpoints and every threshold are unchanged.

The operator's opt-in node weight cache (`--engine-weight-cache-dir`) would cut the model's NAT share to the two first starts, about $0.73, but it changes the operator's arguments, which is the owner's decision.

## 7. What it can and cannot claim

If it runs and E1 and E2 hold, it can say: on two A10Gs behind this gateway, for this two-tenant load, pooling both tenants over both cards gave the premium tenant a higher TTFT p99 and the contender a lower p95 to its last token than one card per tenant, in each of three traces, one run each; and whether each topology met the SLO the saved study registered.

It cannot say:
- anything with an interval or a significance level;
- anything about more than two cards, other models, other loads, or saturation throughput;
- that the dedicated premium tenant was "as good as alone": no victim-alone cell runs at the same time, and the saved study's solo cells are another session;
- anything about MIG, MPS or time-slicing, or about a policy other than `LeastQueue` for the pool;
- that namespace scoping isolates tenants against a hostile client; it measures routing, not security.

## 8. Gates before purchase

1. **Built:** `hack/eks-serve/pool-study/run.sh` with its engines in `hack/eks-serve/pool-study/study.yaml`: the cell loop of section 2, the runner's checks of section 5, and the scorer's row checks run after each cell so a failing cell stops before the next is paid for.
2. **Built:** the `pool` phase in `hack/eks-serve/gpu-case/run.sh` and its GPU budget in `hack/eks-gitops-session.sh`; `hack/test/check-train-session-refusals.sh` pins the phase name and the 284-minute minimum for the phase alone (section 6).
3. **Run:** a kind rehearsal of the runner against stub engines from a clean detached worktree at 6898f8b6a, a commit of this branch, on 2026-12-23 (earlier ones ran at 807ea632, an unpublished build, and at c53dfecd8, stopped in its fourth cell): six cells complete with 4,019 to 4,143 rows and 84 samples each, each tenant on its own engine under `Dedicated2` and both tenants on both engines under `Pooled2`, the harness built and checked from 6898f8b6a, the scorer's verdict produced; the vLLM argument checks and Argo identity run only on EKS.
4. The owner approves this registration and the spend.
5. `go test ./internal/bench/` and `bash hack/python-ci.sh` pass at the commit that runs.
6. The Spot gate reads at most $0.80 and two g5.xlarge can be bought.

The launch, once every gate holds:

```
STUDY=gpucase GPUCASE_PHASES=pool TTL_MINUTES=300 hack/eks-gitops-session.sh
```

300 minutes is the 284-minute minimum the session computes for this phase alone, with 16 minutes to spare; the registration said 265, which section 6's amendment corrects.
The session builds `benchharness` before it buys anything and the runner replays with that build, refusing one that was not built from the checked-out commit.

Before the launch, the operator and gateway the cluster runs must be the ones this study needs.
Since #1003, Argo deploys both from the `deploy` branch, where CI records the image digests of each `main` commit it built, and `main` and `dev` carry placeholders on a `.invalid` host that nothing can pull.
So the first `main` CI run after the promotion that carries this study must have recorded a deployment on `deploy`.
The session refuses before any purchase when `deploy` is missing, behind `main`, rolled back, built from other source than the launching checkout, or carries an InferenceDeployment CRD without `spec.routing` (`deploy_launch_gate` in `hack/lib/deploy-pin.sh`).
