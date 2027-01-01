# gpu-platform-control-plane

Kubernetes-native control plane that manages GPUs as a platform resource.

This is the full project record, moved here from the README on 2026-11-29 ([#716](https://github.com/lkhun9311/gpu-platform-control-plane/issues/716)) with its content unchanged and its links rewritten to resolve from `docs/`.
Where it says "the README" or "this section", it means this page.
The [README](../README.md) is now a short front page that links here.

## Overview

This is a Kubernetes control plane that treats GPUs as tenant resources.
A tenant gets an aggregate GPU ceiling from a `GPUQuotaPolicy`, serves models through `InferenceDeployment` objects, and runs training as `MLTrainingJob` objects admitted through Kueue.
Serving follows one lifecycle: **deploy → admission → observe → restore**.
The operator renders the serving Deployment and Service from the CR, the tenant-aware gateway admits requests by what the controller reports in force, status and metrics show what is actually serving, and a CI job restores a failed release to its last known good spec.
The restore runs on a CPU stub in CI ([#677](https://github.com/lkhun9311/gpu-platform-control-plane/pull/677)); it is not an in-cluster rollback.

## Serving lifecycle

```mermaid
flowchart LR
  deploy["Deploy<br/>InferenceDeployment CR<br/>→ owned Deployment + Service"]
  admit["Admission<br/>controller reports the mode in force<br/>→ gateway admits per tenant"]
  observe["Observe<br/>status.phase and conditions,<br/>gateway metrics and alerts"]
  restore["Restore<br/>last known good CR spec<br/>(CI, CPU stub)"]
  deploy --> admit --> observe --> restore
  restore -. "re-deploy" .-> deploy
```

| Step | What the code does | Where |
|---|---|---|
| Deploy | `Reconcile` creates or updates a Deployment and a Service owned by the `InferenceDeployment`. The container comes from `spec.image` and `spec.model`, or, with `spec.engine.vllm` set, `mutateEngineDeployment` renders the pinned vLLM engine instead. `computeInfDPhase` maps the rollout to `status.phase` | [`inferencedeployment_controller.go`](../internal/controller/inferencedeployment_controller.go), [`inference_engine.go`](../internal/controller/inference_engine.go) |
| Admission | The gateway resolves the API key to a tenant and applies that tenant's token bucket. `admissionInForce` reports HoldCap in `status.admission` only once the capped engine is the only Pod serving. The gateway reads that status, not the spec alone (`backendAdmission`), and picks the admitter per backend (`admissionFor`) | [`inference_admission.go`](../internal/controller/inference_admission.go), [`server.go`](../internal/gateway/server.go), [`ratelimit.go`](../internal/gateway/ratelimit.go), [`router.go`](../internal/gateway/router.go), [`holdcap.go`](../internal/gateway/holdcap.go) |
| Observe | `status.phase` with the `Available`, `AdmissionInForce` and `EngineInForce` conditions; gateway metrics, alert rules, dashboards and the runbook's serving section, revised in [#679](https://github.com/lkhun9311/gpu-platform-control-plane/pull/679) to say what they measure | [`metrics.go`](../internal/gateway/metrics.go), [`gateway_rules.yaml`](../config/prometheus/gateway_rules.yaml), [`operator_dashboard.json`](../config/prometheus/operator_dashboard.json), [`OPERATOR_RUNBOOK.md`](runbook/OPERATOR_RUNBOOK.md) |
| Restore | The reconciler watches the Deployment and Service it owns (`SetupWithManager`) and re-applies the fields it renders when they change. A release is verified and, on failure, restored to the last known good CR spec by `hack/serving-release.sh` in CI, on a CPU stub ([#677](https://github.com/lkhun9311/gpu-platform-control-plane/pull/677)) | [`inferencedeployment_controller.go`](../internal/controller/inferencedeployment_controller.go), [`serving-release.sh`](../hack/serving-release.sh), [`serving-release.yml`](../.github/workflows/serving-release.yml) |

## Headline results

Each row says what was measured, under which run, with links to the evidence.
A row whose result is not measured yet says so and claims nothing.

| Result | As measured | Evidence |
|---|---|---|
| HoldCap admission on the product path, EKS, one A10G | Run 3's registered verdict: **observed on these traces**. On one g5.xlarge Spot A10G in EKS, deployed by Argo CD, switching one `InferenceDeployment` from Off to HoldCap cut the premium tenant's TTFT p99 to **0.280, 0.283 and 0.305** of Off's in blocks 851, 852 and 853 (limit 0.85), against an Off that binds priority by tier. Every contender completed, at a median 1.26 to 1.38 times Off's (limit 1.5); 0 refusals, 0 preemptions; every cell valid. One run of one card on three traces is one observation, not a rate. Runs 1 and 2, against an Off that bound no priority, missed their registered verdict ("not met") | [run 3](../hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md); registered in [the design page](superpowers/specs/2026-10-15-holdcap-on-the-product-path-design.md#run-3-the-bound-off-registered-2026-10-21-before-it-ran) before it ran; product [`329cba2`](https://github.com/lkhun9311/gpu-platform-control-plane/tree/329cba20b5f391b37d5c47fd89c5bee73efa2057), tooling [`53ce5f1`](https://github.com/lkhun9311/gpu-platform-control-plane/tree/53ce5f12973f3e3e93e06b73baab3a6067cfc940); raw rows per cell in [`cells/`](../hack/eks-serve/holdcap-study/runs/20261021T021149Z/holdcap-study/cells/); [run 1](../hack/eks-serve/holdcap-study/runs/20261015T050622Z/README.md), [run 2](../hack/eks-serve/holdcap-study/runs/20261015T225425Z/README.md) |
| Shared tenant rate limit across gateway replicas, kind, CPU stub | One tenant at 60 requests a minute with burst 5, open loop at 10 requests a second for 60 s, on one kind node. Three gateway replicas admitted **192** in each of three repetitions with per-Pod memory buckets and **64** with the shared Redis store, against a one-bucket bound of 64.90; admitted equalled the stub backend's served count in every arm. With Redis stopped, the default local policy kept answering with per-replica buckets and the closed policy refused with 503. Not large scale, not Redis high availability, no GPU, loopback latency only; HoldCap is not supported in this multi-gateway profile | [run 2](../hack/gateway-shared-ratelimit/2026-11-22-run2/README.md), with its per-request rows and `score.txt`; [design](superpowers/specs/2026-11-21-gateway-shared-ratelimit-design.md); [#670](https://github.com/lkhun9311/gpu-platform-control-plane/pull/670) |
| Metered gateway replicas, EKS, CPU stub | Three replicas with a ledger volume each on two Spot `t3.large` in one zone, one run. `gateway-1` was moved to the other node three times and was ready with its volume **26 to 29 s** after the deletion, against a registered bound of 120 s. In ten cells every completed request was on exactly one invoice, except the **114** whose record two cells destroy or leave behind on purpose. No other zone, no node that dies with its volume, no real engine | [result](../results/2026-12-31-metered-replicas-eks/README.md); [registration](superpowers/specs/2026-12-28-kind-studies-eks-registration.md); [#1145](https://github.com/lkhun9311/gpu-platform-control-plane/issues/1145) |
| A rollout that serves the wrong model, EKS, two A10Gs | A replica of another model was left behind the Service by hand. In six of six cells readiness and an error-rate canary accepted the rollout while **480 of 480** answers were wrong. Golden prompts refused it after 1.1 to 2.1 s, the per-replica check within **0.3 s**. With the release step acting, the wrong answers ended within 2.6 s, 2 to 8 of 240, and no request failed. Two small models, one replica, light load; how often a rollout leaves such a replica is not measured | [result](../results/2027-01-01-wrong-answers-eks/README.md); [registration](superpowers/specs/2026-12-27-wrong-answers-registration.md); [#1128](https://github.com/lkhun9311/gpu-platform-control-plane/issues/1128) |
| Release verification and restore in CI, kind, CPU stub | In the CI run on the pull request's final commit, the self-test passed: the healthy candidate passed, and the slow-first-content (`ttft-regression`) and never-Ready candidates failed and were restored, each restore passing the same Ready check and gateway smoke. With the saved spec corrupted, the self-test failed as it must, and the CI job asserting that passed. A manual gate run with the never-Ready candidate was red, with the candidate failed and restored. A release pipeline on a CPU stub only: not vLLM deployment automation, GitOps rollback or zero downtime | [design and scope](../hack/serving-release.md); [self-test run](https://github.com/lkhun9311/gpu-platform-control-plane/actions/runs/45046898293) at `bfa4772`; [gate run](https://github.com/lkhun9311/gpu-platform-control-plane/actions/runs/45046828971) at `ba23017`; [#677](https://github.com/lkhun9311/gpu-platform-control-plane/pull/677) |
| One serving alert delivered, kind, CPU stub | With a model left with no engine Pod, `GatewayUpstreamErrorsReachingClients` reached a webhook receiver through Alertmanager **367.2 s** after the fault started, most of it the rule's 57 s to first match and its 5-minute hold; the resolved notification arrived 297.7 s after the fault ended, and exactly one of each was received. Not a page to a person, not a GPU engine | [record](../hack/gateway-alert-delivery.md) and [evidence](../hack/gateway-alert-delivery-20261122T160709Z/), run at `e08e6e3b`; [#679](https://github.com/lkhun9311/gpu-platform-control-plane/pull/679) |
| Capacity, overload and recovery on one A10G | Two included sessions, reported separately; the first launch was excluded after a Spot reclaim. On one g5.xlarge Spot A10G with vLLM v0.27.1, Qwen2.5-3B, 512 tokens in and 128 out and prefix caching off, the highest stable rate of the pilot's ladder was **8 req/s** in both sessions (p99 TTFT 1,688.9 and 1,643.6 ms, n=385 each); 10 req/s was unstable. The 150 s saturation stage at 8 req/s then **did not hold** in either (p99 TTFT 3,698.1 and 3,547.6 ms, n=1,095 each, against 2,000 ms). A 90 s overload at 12 req/s completed every request, with p99 TTFT near 37 s, and the contract's recovery rule found recovery **60 s** after it in both sessions. Each of six warm engine restarts served again after 43.9 to 53.8 s. Running sequences peaked at 64, the profile's `--max-num-seqs`, while KV cache usage peaked at 9.9% or less. Not a maximum A10G capacity, not latency through the gateway, not HA | [results](https://github.com/lkhun9311/gpu-platform-control-plane/blob/b69771ceb790b002fc43e2bd57e95aeeb19eb5d8/experiments/a10g-capacity/RESULTS.md), [contract](https://github.com/lkhun9311/gpu-platform-control-plane/blob/b69771ceb790b002fc43e2bd57e95aeeb19eb5d8/experiments/a10g-capacity/CONTRACT.md) committed before the first session, [attempt ledger](https://github.com/lkhun9311/gpu-platform-control-plane/blob/b69771ceb790b002fc43e2bd57e95aeeb19eb5d8/experiments/a10g-capacity/attempts.md); raw runs [s2](https://github.com/lkhun9311/gpu-platform-control-plane/tree/b69771ceb790b002fc43e2bd57e95aeeb19eb5d8/experiments/a10g-capacity/runs/s2/run/results) and [s3](https://github.com/lkhun9311/gpu-platform-control-plane/tree/b69771ceb790b002fc43e2bd57e95aeeb19eb5d8/experiments/a10g-capacity/runs/s3/run/results); [#678](https://github.com/lkhun9311/gpu-platform-control-plane/pull/678), [docs/17](17_SERVING_RELEASE_AND_CAPACITY.md#capacity-overload-and-recovery-on-one-a10g-673) |

The noisy-neighbour contention measurement and the invalid admission-guard run are summarised under [The measurement, first](#contention-and-the-admission-guard-in-brief).

## Latest results (2026-10-27 to 2026-11-08)

Operations work: recovering training from faults, diagnosing nodes, isolating tenants, and running Slurm next to Kubernetes.
Each row links its record, which names its registration, its scorer and what it does not show.
Every paid run was on rented A10Gs in ap-northeast-2, and each record states how its teardown was checked.

| Area | Result | Record |
|---|---|---|
| Distributed training restart on EKS | A 2-rank NCCL job on three g5.xlarge with EFS resumed from the same checkpoint in all eight fault cases (rank kill, DCGM fault, instance terminated with a spare, instance terminated waiting for a replacement, two each), every one ending with the reference run's final parameters. Recovery medians: rank kill 47.2 s, DCGM fault 37.7 s, spare node 346.3 s, replacement node 411.2 s | [full stage](../hack/distributed-restart-eks/2026-11-04-full/README.md) |
| Why a rank kill took 47 s | A registered hypothesis that core dumps of the killed rank held the restart, tested by arms never pooled: rank kill with core limit 0 has a median of 8.7 s against 46.9 s with the inherited limit, three each; H2 SUPPORTED, after the previous hypothesis was REFUTED | [corelimit stage](../hack/distributed-restart-eks/2026-11-06-corelimit/README.md) |
| GPU fault reaction | DCGM-reported Xid 79 and ECC DBE faults on a real A10G (kind on EC2) were each detected, tainted and displaced in 5 of 5 repetitions (detect median 1.627 s Xid, 1.448 s ECC); single-bit ECC and no fault stayed quiet 5 of 5. A later drill found the displaced Workload could be reactivated while its Pod still terminated; the counterfactual medians and the fix are recorded beside the table | [result](superpowers/specs/2026-10-27-gpu-fault-reaction-design.md) |
| Slurm on EC2 | One t3.medium head and two g5.xlarge workers, Slurm 23.11: GPU isolation (B1, 4 of 4), memory-limit OOM confined to the job (B2, 3 of 3), an account GPU limit (B3, 2 of 2), and a GPU fault that drained the node and requeued the job onto the other worker, resuming one step after its checkpoint with the reference parameters (B4). Run 1 scored every check NOTRUN because the workers never saw a start signal on NFS; run 2 moved the signals to S3 | [run 2](../hack/slurm-ec2-20261107T190644Z/README.md) |
| Linux diagnosis | Five memory-limit cases on kind, 15 of 15 as registered, including a Pod that is `Succeeded` with exit 0 while its container reason is `OOMKilled` | [results](../experiments/linux-diagnosis/README.md) |
| Network diagnosis | Seven cases (DNS, packet loss, refused and timed-out connections), 21 of 21, each told apart by a capture on the client | [results](../experiments/network-diagnosis/README.md) |
| Tenant boundary | Per-tenant RBAC, default-deny NetworkPolicy, Pod Security baseline and a ClusterQueue `namespaceSelector`, rendered from one template. On kind with Calico: 23 of 23 checks (2 allowed, 8 refused by RBAC, 4 by admission, 6 connections reached, 3 timed out). On EKS the longer suite was judged FAIL on 2026-12-11 with 88 of 92 records as expected, and PASS on 2026-12-31 with 96 of 96 after a newer network plugin and stricter controls | [design](superpowers/specs/2026-11-07-tenant-boundary-design.md), [run](../hack/tenant-boundary/2026-11-07-run1/results.jsonl), [EKS run](../hack/tenant-boundary/2026-12-09-eks/runs/20261211T035818Z/README.md), [second EKS run](../hack/tenant-boundary/2026-12-09-eks/runs/20261231T094221Z/README.md) |

## Upstream open-source validation

<a id="vllm-58420-srpf-scheduling-and-its-starvation-threshold"></a>
<a id="other-upstream-threads-measured-with-this-repository"></a>
Upstream contribution work (vLLM, SGLang, llm-d, AIBrix, Kubernetes), with the kits, session scripts and run records behind each thread, is indexed with its status in [`oss/README.md`](../oss/README.md); the case studies are in [`docs/16_OSS_VALIDATION_CASE_STUDIES.md`](16_OSS_VALIDATION_CASE_STUDIES.md).

## The measurement, first

### Contention and the admission guard, in brief

| Result | As measured | Evidence |
|---|---|---|
| Noisy neighbour, one shared engine | A measurement of contention, not of isolation. Victim TTFT p99 is about **23.0x** its isolated value with one engine serving both tenants: 174 ms isolated against 3,998 ms shared, the median of five repetitions per arm, on a rented A10G on 2026-10-01. The run bought no split-card arm | [section below](#the-frozen-contract-run); collected at [`7b69214`](https://github.com/lkhun9311/gpu-platform-control-plane/tree/7b6921439c41f32843fba9fe6eeb793e64a30732); config [`platform_v1_gpusharingbenchmark_executable.yaml`](https://github.com/lkhun9311/gpu-platform-control-plane/blob/7b6921439c41f32843fba9fe6eeb793e64a30732/config/samples/platform_v1_gpusharingbenchmark_executable.yaml); raw rows in [the evidence release](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/evidence-m5c-2026-10-01), digests in [docs/12](12_EVIDENCE_CHECKSUMS.md), analysis version [`cc920d3`](https://github.com/lkhun9311/gpu-platform-control-plane/tree/cc920d34a574576eae320043dae90bdfcfff1fdd); per-repetition values in [docs/13](13_PER_REPETITION_VALUES.md) |
| KV-cache-aware admission guard (M5-b) | A negative result. On a paid GPU run on 2026-09-03 the guard missed its pre-registered premium-tail target, and the harness declared the run invalid and made no protection claim. The KV-occupancy signal the guard was named for never fired at this load; its refusals came from the waiting-queue condition. The measured ratios stay in the write-up and are not on this screen, because the raw rows behind them are not public | [write-up](../hack/m5d-writeup.md), [analysis](superpowers/specs/2026-09-04-the-layer-not-the-signal.md), [record listing](captures/m5b-run-20260903-091356/numbers.md). The run's session log records the gateway built at [`559fec3`](https://github.com/lkhun9311/gpu-platform-control-plane/tree/559fec3511200c1b6373ee0cc8d7a49b7281c475) and the engine digest pinned in [`config/vllm/deployment.yaml`](https://github.com/lkhun9311/gpu-platform-control-plane/blob/559fec3511200c1b6373ee0cc8d7a49b7281c475/config/vllm/deployment.yaml) at that commit. The raw rows and that log are not public |

The two measured rows are different runs under different loads with different isolated baselines, so they are not compared or combined.

### The frozen-contract run

The control plane is the instrument. This is what it measured on a rented A10G under the **frozen execution
contract** — ten cells, five repetitions per arm, 2026-10-01:

| Arm | Victim TTFT p99 (median of 5) | vs isolated | Premium completed | Timeouts |
|---|---:|---:|---:|---:|
| Isolated (`R1`) | 174 ms | 1.0x | 23,275 / 23,275 | 0 |
| One engine, both tenants (`shared`) | 3,998 ms | **23.0x** | 23,274 / 23,275 | 0 |

**One competing tenant on the same card takes the victim's tail from 174 ms to four seconds, while total
output throughput stays level — 589.2 against 589.3 tok/s.** The latency cost is not confined to the tail:
the median also rose, 87.8 ms to 161.3 ms (1.84x), and the damage grows with the percentile (p95 16.4x,
p99 23.0x). The mechanism is that one contending prompt occupies the engine far longer than the victim's
tail budget, so what has to be divided is not the card — it is a request already in flight.

**The load, stated because it moves the number.** Premium prompts of 1,174 characters, which the served
tokenizer counts as **256 tokens** — the value `baseline.inputTokens` declares — and contender prompts of
42,579 characters at **8,192 tokens**. Rate 9.4045/s, 505 s per cell, seed 11, `timeoutMs` 60,000.

**What this run does not say.** It bought no split-card arm, so it makes no claim about `timeSlicing`.
It publishes **no confidence interval**: five repetitions of one trace show repetition stability under one
fixed load, not variation over loads, seeds or machines. The five per-repetition ratios are
22.96 · 23.01 · 22.95 · 22.93 · 22.97 — an **observed range, not an interval**. The p99 is over *completed*
premium requests, and one of `shared`'s 23,275 did not complete: an HTTP 502 in repetition 3.
Three ratios can be formed from this evidence and they differ in the fourth significant figure, so the one
being quoted has to be named. The registered estimand is the ratio of per-repetition medians: under the
registered rounding that is `3998/174` = **22.977**, and at raw precision the same medians give **22.969**.
The **pooled-request** ratio is **22.972**, and it is the one the pre-registered reading 4 computes -- its
aggregation was never specified, which [a dated post-hoc
amendment](superpowers/specs/2026-09-10-does-splitting-the-card-buy-protection.md) records rather than
settles retroactively. "About 23.0x" is the only summary that does not depend on the choice.

### The earlier three-arm pilot, and why it is not the headline

A ninth paid pilot (2026-09-13, `hack/m5c-20260913-011031`, commit `85ae2fa`) bought three arms at two
repetitions each. It was the only run here that measured a split card **until 2026-10-02**, when the same
three arms were bought at the longer prompt and that arm reversed — the ⚠️ below carries the result:

| Arm | Victim TTFT p99 | vs isolated | Contender served | Timeouts |
|---|---:|---:|---:|---:|
| Isolated (`R1`) | 69.5 ms | 1.0x | — | 0 |
| One engine, both tenants (`shared`) | 1,892.2 ms | **27.2x** | 278/278 | 0 |
| Two engines, half a card each (`timeSlicing`) | 1,007.5 ms | **14.5x** | 278/278 | 0 |

**Splitting the card halved the victim's tail and the contender still finished all of its work — it paid in
latency instead.** Both sharing modes missed a pre-registered 2x bar at that load, and on a ladder holding
the contender byte-identical the same `timeSlicing` arm *passes* at 1.16 and 2.31 requests a second and
breaches at 4.61.

⚠️ **A five-repetition run at the longer prompt reversed that arm, and the reversal is published.** On
2026-10-02 the same three arms were bought again — fifteen cells, `hack/m5c-20261002-014903`, commit
`b97d88e` — and `timeSlicing` came back at **14,868 ms against `shared`'s 4,001**, which is 3.7x *worse* than
the control it beats in the table above. The answer changed from `5 (timeSlicing)` to `3`
(**INCONCLUSIVE**). The arrival schedule was identical; the premium prompt was **256 tokens instead of 68** —
the count the engine itself reported on every premium row of both archives — and the timeout 60s instead of
30s. The prompt length is the leading explanation. The timeout is a **weaker** rival and not an excluded one,
and the earlier wording here overstated that: the longest request either run completed is 19.752 s against
the pilot's own 30 s ceiling, so raising it to 60 s **censored nothing** — that part is measured. What it does
not establish is that the timeout had no effect at all, because the harness sizes its idle connection pool as
`ceil(rate × timeout_seconds)` (`internal/bench/httpsender.go`), so the two runs did not only differ in when
a request would be abandoned; they used differently sized clients. So the row above is **one load's result**, and what the later run adds is that a different load gave a
different answer — not a measurement of how the answer varies with load, and not a demonstration that this row
is unstable. See `docs/superpowers/specs/2026-09-10-does-splitting-the-card-buy-protection.md`, "The result,
2026-10-02".

⚠️ **That pilot ran a different load, and the two tables must not be combined.** It predates the input-length
resolution: its premium prompts were 200 characters — the generator's flag default, which the tokenizer
counts as 68 tokens and which corresponds to no `inputTokens` declaration at all — with `timeoutMs` 30,000
and two repetitions. Dividing 23.0x by 14.5x, or reading 27.2x against 23.0x as an effect of the
calibration, would be an unregistered comparison. The seventh amendment to the design spec records what is
frozen now and why.

### Can a reader check this?

Both tables were recomputed from their runs' raw rows with the command the harness ships:

```
go run ./cmd/benchharness report $(for f in raw-*.jsonl; do case $f in raw-warmup-*) ;; *) echo --raw $f ;; esac; done)
```

**The sample behind each tail is published, not just the tail.** The registration requires it — a pooled
p99 hides how many repetitions it came from, and five tight ones mean something five scattered ones do not:

| arm | per-repetition premium TTFT p99 (ms) | median |
|---|---|---:|
| `R1` | 174.078 · 173.832 · 174.297 · 174.387 · 174.034 | **174.078** |
| `shared` | 3996.117 · 4000.349 · 4000.510 · 3998.338 · 3997.887 | **3998.338** |

The median of each row is that arm's registered point estimate, and their ratio is the registered object.
The spread of a row is an **observed range, not a confidence interval**. Under the registered rounding the
ratio is 3998/174 = 22.977; at raw precision the same medians give 22.969, and the pooled-request ratio
is 22.972. The three are named where the table is introduced, because reading 4 computes the pooled one.

⚠️ **The rows are not in this repository; they are attached to a release.** One line in `.gitignore` excludes
the directory a paid run writes, and the evidence is carried in a sibling **private** repository that also
holds the engineering journal, the defect records and the cost ledger — working notes rather than
portfolio material. The rows are 15 MB and 29 MB; 900 KB and 1.8 MB compressed, so size was never the
reason.

Two things are public, and they do different work. The **commitment** is every evidence file's sha256 in
[docs/12_EVIDENCE_CHECKSUMS.md](12_EVIDENCE_CHECKSUMS.md), published before anyone asked for a copy: a
hash cannot be reversed, so it reveals nothing, but it fixes *when* the claim was made. The **download** is
two archives attached to [the evidence release](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/evidence-m5c-2026-10-01), which a hash cannot substitute for — `hack/verify-published-evidence.sh`
recomputes every published figure from them without a GPU and exits 0 only if all of them match — for the
ninth pilot that now includes asserting that the report withholds its answer, which reading 4e (2026-10-03)
makes it do for a load measured before the registration froze one. The ten-cell
download is a derivative: two files have an account identifier and a GPU UUID masked, two are withheld, and
`docs/12` lists which, so its digest is a new one rather than the committed `92d54eb3…`. The evidence also carries its own inner chain: every raw row
names the trace checksum it was replayed from, and every manifest names the prompt corpus that trace was
cut from, so a *sample* of rows is enough to establish provenance.

A reader who never asks still takes the figures on trust, and that is narrowed rather than removed. The
stronger guarantee is the pre-registration: the load, the rounding, the percentile convention and the
readings were frozen in dated amendments before the run, and `hack/m5c-gpu-session.sh` buys the whole thing
again from a commit.

The findings, their bounds, and the claims this project is **not** entitled to make are in
[docs/11_WHAT_THIS_MEASURED.md](11_WHAT_THIS_MEASURED.md); the mistakes are in
[docs/10_WHAT_I_GOT_WRONG.md](10_WHAT_I_GOT_WRONG.md).

⚠️ **A CR declared the load above; nothing has written its `status.result`.** The distinction matters
and this paragraph used to collapse it. `benchharness compile-plan` turned
`config/samples/platform_v1_gpusharingbenchmark_executable.yaml` into the environment the runner reads, the
instance logged `load compiled from a GpuSharingBenchmark, sha256 304fe77c…`, and
`hack/m5c-matrix.sh:163-186` refuses to start if any value the CR declared is missing from that block. So the
CRD is the *declaration* the table above was measured under. What it is not is the *recorder*: no controller
writes `status.result`, so the numbers reach a reader through a report rather than through the type's own
status. That gap is the honest state of the flagship, and
[the record of what blocks it](superpowers/specs/2026-07-04-gpusharingbenchmark-crd-design.md) names three
bindings rather than a missing afternoon of work.

**Two paid runs on 2026-10-01, and the first one failed.** The morning run compiled the same CR at commit
`471b86b`, completed **cell 1 of 10**, and then **stopped itself on a cell boundary**: measured cell time was
15.7 min against the runner's assumed 10, so ten cells need about 212 min and the deadline was 160. It cost
**$0.25** and bought one cell, not a comparison. The afternoon run, after the deadline and the credential
guard were both derived from the matrix's own stopping rule, completed **10 of 10 cells** in about 126
minutes for **$1.44** — commit `7b69214`, and the table at the top of [this section](#the-measurement-first) is that run. Total spend for
the pair: **$1.69**. *(These are estimates from the runs' durations and list prices; no billing reconciliation is archived for either run, so "spend" means estimated spend. Labelled 2026-11-07.)*

Both commits are the tree the evidence was **collected** from, which each run's archive records in its own
`commit.txt`. Neither is the version that **analysed** it: the figures quoted here were recomputed later,
and that analysis version is now pinned: `cc920d3` in [docs/12](12_EVIDENCE_CHECKSUMS.md) ("Published
analysis"). `hack/verify-published-evidence.sh` distinguishes the two — it reads the archive's `commit.txt`
and accepts an `ANALYSIS_COMMIT` to require a specific scorer.

⚠️ An earlier version of this section ended **"the table above is still the ninth pilot's"**, which stayed
true for exactly as long as the morning failure was the only CR-driven run. It was left standing after the
afternoon run replaced the headline, so the file said the measurement was from 2026-10-01 at the top and from
2026-09-13 here. The correction is recorded rather than quietly applied, because a reader who saw the old
text should be able to tell which sentence moved.

## Review and drill records

How the 2026-10-27 to 2026-11-08 results above were checked, and how the runbook was exercised.

| Area | Result | Record |
|---|---|---|
| Runbook and drill | The on-call role was played by a participant given only the runbook, not by a human operator; the scenarios were injected and scored outside it. The participant acted as the on-call engineer for three incidents (pending job, GPU fault, lost node) and resolved all three safely with no intervention. The drill found the re-admission loop above and gaps in the runbook, which were then fixed | [runbook](runbook/OPERATOR_RUNBOOK.md), [drill](../hack/drill/README.md) |
| Review | Nine area reviews on 2026-11-07 covered the controllers, the safety mechanisms and the results published by then; they are not independent peer review. A finding was fixed only after it was checked against the code and the raw records, and fixes were mutated to confirm a test fails without them | [r1](superpowers/specs/2026-11-07-review-r1-restart-controller.md) to [r9](superpowers/specs/2026-11-07-review-r9-public-docs.md), [architecture](superpowers/specs/2026-11-07-architecture-review-design.md) |

## Scope

The control plane is organized into the following areas:

The **State** column is the point of this table: several areas below are designed and written up but have
no code in this repository, and saying which is which is more useful to a reader than a uniform list.

| Area                   | What it does                                                                                     | State |
|------------------------|--------------------------------------------------------------------------------------------------|-------|
| Node readiness         | Mirror a Node's `Ready` condition into a `NodeHealth` CR and taint on degradation                | Built. Until 2026-11 this row said the CR was hand-created and there was no GPU-specific fault detection; both have changed. `--provision-nodehealth` gives every GPU node a `NodeHealth`, and the operator scrapes each node's DCGM exporter and taints and displaces work on an Xid 79 or ECC DBE fault ([result](superpowers/specs/2026-10-27-gpu-fault-reaction-design.md)). The faults were injected into DCGM's cache on a real A10G; no hardware fault has been observed |
| Multi-tenant quota     | Sync an aggregate per-tenant GPU ceiling from `GPUQuotaPolicy` into a namespace `ResourceQuota`, or into a Kueue `ClusterQueue` for training, and supply the gateway's rate limits | Built. There is no isolation policy in the type — the earlier wording said so and the API has never had one. Isolation is a separate per-tenant bundle rendered from `config/tenant/bundle.yaml.tmpl` (RBAC, default-deny NetworkPolicy, Pod Security baseline, LimitRange), and each generated ClusterQueue now carries a `namespaceSelector` for its tenant's namespaces; proven on kind with Calico, not on EKS ([design](superpowers/specs/2026-11-07-tenant-boundary-design.md)). `spec.gpuClass` is recorded and **not** enforced per class: one aggregate `requests.nvidia.com/gpu` key is capped regardless of class |
| Inference serving      | Manage serving workloads declaratively via `InferenceDeployment`                                 | Built. One engine is describable: `spec.engine.vllm` renders the pinned vLLM profile of the admission study, and `spec.admission: HoldCap` serves it under the rule of Finding 9. A paid session checked the rendered arguments, the status and the rollout on an A10G, with no gateway and no latency measured ([record](../hack/holdcap-conformance/runs/20261011T030610Z/README.md)) |
| Training admission     | Translate `MLTrainingJob` into queued `batch/v1` Jobs admitted through Kueue (M6)                | Built. A distributed job with `distributed.maxRestarts` above 0 is stopped whole on a failure and restarted only once the old attempt's Job, Pods and Workload are gone and every node that held a rank is Ready or fenced; measured on EKS in the [latest results](#latest-results-2026-10-27-to-2026-11-08) table. It also reports what the tenant waited: `admitToRunningSeconds` on the CR and a histogram beside it, and it refuses the window when Kueue carried no usable stamp, when it never saw the admission, or when the interval comes out negative. **It does not establish continuous observation**: if the admission stamp was persisted and this controller was then down while the Pod became ready, the next transition it sees subtracts the stamp from `now` and publishes a figure that includes the downtime, with `Observed=True`. What the field means is admission to *first observed* readiness |
| Gateway                | Tenant-aware serving gateway: API key → tenant, token bucket, model routing, proxy, metrics      | Built, unit-tested and **deployed on kind** — in front of a stub backend ([observability](../hack/observability-kind.md), [chaos](../hack/chaos-fr002-serving-pod-killed.md)), driven by the benchmark harness through its real pipeline with no GPU ([path](../hack/m5b-gateway-path.md)), chained to a real vLLM running on CPU ([chain](../hack/m5b-chain-live-evidence.log), where the `InferenceDeployment` is a routing record and not a vLLM deployment), and deployed into the kind cluster of the paid A10G sessions. **Deployed to EKS through the GitOps path on 2026-09-25** — Argo CD installed by its own Terraform root, `config/argocd/root.yaml` applied, and the gateway it deployed answered `/readyz` 200, refused an unregistered key with 401 `unauthorized`, and accepted a key from the Secret with 403 `no_policy`. That is authentication reaching the key store, **not** proof of serving: no backend was deployed, and `device-plugin`, `observability` and `samples` are manual and stayed `OutOfSync`, so the claim is about the automated baseline ([pre-registration and result](superpowers/specs/2026-09-25-gitops-rehearsal-on-clean-kind.md)). **On 2026-10-12 it served a request on EKS**: a second GitOps cycle routed one tenant's streaming request through it, under HoldCap admission, to a controller-rendered vLLM engine on an A10G, and the answer came back 200; the engine recovered from a deleted Pod and answered again, and the teardown left nothing billing ([record](../hack/eks-serve/runs/20261012T095840Z/README.md)). One request at a time, in one session: not operation. The token bucket is per Pod: two replicas admitted 68 against a bound of 34.90, 1.95x, in three of three repetitions on kind, which is why the gateway runs one replica ([experiment](../experiments/gateway-replica-limit/README.md)). That is still the deployed default: `config/gateway` runs one replica on the memory store, and HoldCap is supported only there. Since #670, `--rate-limit-store=redis` shares one bucket per tenant across replicas as a separate multi-gateway profile with admission off, measured on kind in the headline results above |
| Admission guard        | KV-cache-aware three-arm admission guard and open-loop benchmark harness (M5-b)                  | **Built and measured on a paid GPU.** The guard missed its pre-registered 1.25x premium-tail target at 83.7x over four repetitions, and the harness declared the run invalid rather than reporting a protection claim. Re-analysing the same rows at no further spend then found the occupancy signal the milestone was named for had been unreachable by construction and never fired at all ([write-up](../hack/m5d-writeup.md), [analysis](superpowers/specs/2026-09-04-the-layer-not-the-signal.md)) |
| Performance isolation  | Measure multi-tenant noisy-neighbor p99 contention under GPU sharing                             | **Measured on a rented A10G — the table in [The measurement, first](#the-measurement-first).** Under the frozen contract the victim's TTFT p99 is **23.0x** its isolated value with one shared engine, five repetitions, 23,274 of 23,275 premium requests completed, no interval published. This run bought no **split card**. The earlier three-arm pilot measured it at a shorter prompt and timeout, 27.2x shared and 14.5x split over two repetitions, and a fifteen-cell rerun on 2026-10-02 at the longer prompt reversed it: `timeSlicing` 14,868 ms against `shared`'s 4,001, answer INCONCLUSIVE (the ⚠️ block under [The measurement, first](#the-measurement-first); [pre-registration and result](superpowers/specs/2026-09-10-does-splitting-the-card-buy-protection.md)). Nine paid pilots and six capacity-ladder sessions produced it. What is **not** built: the `GpuSharingBenchmark` CRD registers the protocol and refuses a badly declared one, and nothing writes its `status.result` — so the numbers are a harness result rather than a control-plane one. The defects the instrument had before it could be trusted are described in [docs/10](10_WHAT_I_GOT_WRONG.md) rather than here |
| Paid-run harness       | Pin what a GPU-renting script does before it can be run against a card                            | Built, and enforced: `make spot-lifecycle` is a prerequisite of `make infra-validate`, which CI runs. Four runners, 68 recorded scenarios plus one source-order assertion — 69 checks (counted on 2026-10-09 from the `run_scenario` calls per `scenarios_*` function: 16 microtest, 11 price-of-protection, 23 m5c, 18 queuelab, and the single assertion at `characterize.sh:938`; earlier figures in this row, 53, 72 and 64, were wrong or overtaken): every scenario runs the real script with `aws` and `sleep` replaced by recording stubs and diffs the AWS calls, exit status, messages and run-directory contents against a golden. It pins the **host** side. What it cannot tell — whether a cluster then comes up — is covered separately by two rehearsals that run for real on a local kind cluster: `hack/test/rehearse-bringup.sh` extracts the GPU-free span of a session's user-data, and `hack/test/rehearse-m5c-matrix.sh` runs the M5-c matrix itself with stub engines and simulated devices |
| Failure & recovery     | Inject failure scenarios and record an operational evidence trail                                | Built — `WorkloadRun` CRD, controller and driver — and **run for real**: deleting a serving Pod produced a trail nobody wrote by hand, and the run exposed a defect envtest could not. Two of three scenarios are recordable ([evidence](../hack/m6-kind-e2e.md)) |
| Ledger                 | A SQLite ledger projecting CR/status/events                                                      | **Storage, projector, reader and a CLI** — 2 of 6 tables. `cmd/platformctl` dispatches `workload-runs project`, `list` and `get`; the earlier "no command yet" was stale. **It has now projected a cluster**: one `WorkloadRun` from an M7 run, `seen=1 written=1 events-new=3`, and a second pass reported `events-already=3` so the idempotence is measured ([record](../hack/ledger-first-projection.md)). Four of the six tables still do not exist, and nothing runs the projector on a schedule |
| CLI                    | A `platformctl` CLI                                                                              | **Four commands** — `workload-runs project\|get\|list` against the ledger, `usage invoice\|reconcile` over the gateway's usage ledgers, `gpu-usage` over the GPU meter's, and `incident` over exported logs |

Training admission (M6) uses [Kueue](https://kueue.sigs.k8s.io/) as the admission engine — this project does not reimplement a scheduler; it provides the `MLTrainingJob` abstraction and the status translation on top of Kueue. For training GPUs, Kueue owns the admission quota (`GPUQuotaPolicy` syncs to ClusterQueue/ResourceFlavor rather than double-counting the same GPUs in a namespace ResourceQuota).

## Architecture

The control plane owns the CRDs and reconciles them into native cluster objects. The data plane is ordinary Kubernetes resources created and garbage-collected through owner references.

## Status

The project is built milestone by milestone.

Each finished milestone is tagged and released, so the code at any stage can be read or checked out
directly from the [Releases](https://github.com/lkhun9311/gpu-platform-control-plane/releases) page.

| Milestone | Scope | Status |
|---|---|---|
| [M1](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m1-skeleton) | Project skeleton and the four core CRDs, verified with envtest | Done |
| [M2](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m2-reconcilers) | Idempotent reconciliation with finalizers and drift recovery (NodeHealth reference) | Done |
| [M3](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m3-enforcement) | Taint unhealthy nodes (NodeHealth enforcement) and sync per-tenant quota into ResourceQuota | Done |
| [M4-a](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m4-serving) | `InferenceDeployment` → Deployment/Service with a phase ladder | Done |
| [M4-b](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m4-serving) | Tenant-aware serving gateway: API key → tenant, token bucket → 429, model routing, proxy, metrics | Done |
| [M5-a](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m5-a-hosting) | AWS hosting: Terraform state bootstrap, EKS, OIDC CI → ECR, Argo CD GitOps, ephemeral apply/destroy with a TTL kill switch | Code done and offline-validated. **`bootstrap` is applied** (state bucket, KMS key, OIDC provider, CI roles, ECR, budget). **`cluster` is not applied now, and has been applied before** — the first attempt, on 2026-08-31, failed on all four node groups against an SCP that denied every `ec2:CreateLaunchTemplate` in the account (`infra/aws/org/scp/README.md`), and the remote state held resources until they were removed on 2026-09-03. On **2026-09-18 it was applied and destroyed in one deliberate cycle**: 96 resources created, one t3.large and **no GPU instance**, then a hand-dispatched teardown that destroyed all 96 and left nothing behind that a check by resource ID could find ([record](../hack/eks-cluster-cycle-20260918.md)). The runner could not reach the API, so the two ordered Argo steps were skipped — nothing was lost because no Argo CD was installed. **That path was tested on 2026-09-25**: a second cycle installed Argo CD from `infra/aws/argo-bootstrap`, applied the GitOps root, met all six pre-registered bars and destroyed the cluster 25 minutes later at about $0.26/h, and the teardown was confirmed by asking EKS, EC2, Auto Scaling and ELB **by hand afterwards** — the session's own verdict was a FAIL it should not have reported, because it compared a tag listing that still named resources the EC2 API had already dropped. The seven-service check now in `hack/eks-gitops-session.sh` is the fix that followed, and it has not yet run against a live teardown ([record](superpowers/specs/2026-09-25-gitops-rehearsal-on-clean-kind.md)) |
| [M5-b](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m5-b-admission-guard) | Three-arm KV-cache-aware admission guard measured on a paid GPU, with an open-loop harness whose pre-registered checks withheld the protection claim. The guard missed its 1.25x premium-tail target at **83.7x** over four repetitions and the run was declared invalid. Re-scoring the same evidence later, at no further spend, showed the arm that matched isolation's tail had admitted **none** of the contending tenant's work — because its bucket was configured smaller than the contender's prompt, which a tail-only reading would have reported as the best result in the study | **Run.** Four paid repetitions 2026-09-03, engine-level scheduler microtest 2026-09-04. A negative result with a measured mechanism ([pre-registration](superpowers/specs/2026-09-05-the-price-of-protection.md)) |
| M5-c | Cost/fairness frontier and sharing-mode matrix (exclusive / time-slicing / MPS) — hardens the M5-b evidence | Card chosen by arithmetic rather than by preference: `SharingPlan.Validate` refuses a T4, which leaves each engine 284 KV tokens against a 7,695-token prompt. All three arms' manifests and the run script are written. **Run on rented cards nine times from 2026-09-10 to 09-13, and through the same runner again from 2026-10-01 (the fifteen-cell rerun, instrument checks and the S1 confirmation), and "tested" was the wrong word for them before that** — this line said "written and tested" until 2026-09-10, when reading the runner, rehearsing it against a kind cluster, writing the code for its own readings, running the runner itself, and then attacking the result with a second engine and a mutation battery found 37 defects — among them that neither sharing arm could deploy at all (both overlays targeted a namespace nothing creates), that the control arm had no device plugin, that one pre-registered reading was unreachable because an earlier one subsumed it, and that a port-forward race left two of four arms completing nothing while the report called the result a censored tail. All 37 are fixed and each is pinned by a test that was deliberately broken to confirm it fires. That 37 counts this pass only — the pilots that followed found defects 41 through 56, sixteen more, fixed the same way. Three of the last thirteen were in the readings themselves, computing a quantity the pre-registration had not asked for while every unit test stayed green. Its deferral used to be justified by device attribution, which was never the obstacle — `hack/m5c-matrix.sh` deliberately runs no observer on the sharing node. The real reason was that its `shared` arm is M5-b's topology on an engine whose budget and policy were unsettled, and those are settled now. **Pre-registered 2026-09-10** against the same bars the previous study used, carried forward rather than chosen, with the outcome space the last one left uncovered closed in advance ([pre-registration](superpowers/specs/2026-09-10-does-splitting-the-card-buy-protection.md), [sizing](../hack/m5c-sharing-sizing.md)) |
| M5-d | Technical write-up with the measured numbers | Reasoning, pre-registered checks and stated limits were written BEFORE the run so they could not be fitted to it, and the markers are filled from paid evidence. **Closed on a measured negative.** A successor study then took the same question to the engine's own scheduler — eight configurations, three repetitions, no timeouts — and the best of them holds the premium tail at **20.7x** an isolated baseline against a 2x bar, with its median missing by 2.8x. A contending prompt occupies the engine for about a second and the tail budget is a tenth of that, so dividing the work does not divide the machine ([write-up](../hack/m5d-writeup.md), [result](superpowers/specs/2026-09-08-the-load-needs-an-upper-gate.md)) |
| [M6](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/m6-training-admission) | Training admission: `MLTrainingJob` → Job + Kueue Workload; two-tenant cohort borrowing and quota-reclaim preemption, run end to end on kind | Done ([evidence](../hack/m6-kind-e2e.md)) |
| [queuelab](https://github.com/lkhun9311/gpu-platform-control-plane/releases/tag/queuelab) | Queue-policy measurement lab: censoring-aware list/watch lifecycle ledger replayed against real Kueue | Withdrawn once, re-measured, then observed on hardware. Twelve kind runs the runner's own gates accept ([result](../hack/queuelab-reclaim-first-result.md)) carried the banner `device: NOT OBSERVED`, so every GPU-second in them is a second of reservation. A $3.90 session on four A10Gs then ran eight more, all accepted by `-require-device`, and **`queuelabrun -compare` prints its comparison without that line**. Owner wait separates by 28.8 s there against 29.0 s on kind, so the result survived its own instrument. A second study then separated **reservation from use**: two sets of runs reserved 51.084 and 50.802 GPU-seconds — the same to within a twentieth of their floor — while the card did 48.115 and 12.193 observed device-seconds, a factor of four with every reservation-based figure unchanged ([observation](superpowers/specs/2026-09-05-the-device-was-never-observed.md), [idling](superpowers/specs/2026-09-06-does-reservation-track-use.md), [runner](../hack/queuelab-gpu-session.sh)) |
| M7 | Inject failure scenarios and record an operational evidence trail (`WorkloadRun`) | CRD, controller and a single-controller driver, tested on envtest; the trail refuses rather than concludes when it has a hole. `hack/m7-evidence-trail.sh` **has been run**: a real Pod deletion produced Ready → Pending → Ready in a trail nobody wrote by hand, and the run exposed a defect envtest could not (recovery credited to the healthy state the run began in). **DegradedNode has now been recorded too**: a throwaway kind cluster with a worker is the machine whose disruption nobody minds, and stopping that worker's kubelet produced `Ready → Quarantine → Ready` at 0s, 46s and 48s with the verdict `Recovered` — every phase published by the operator rather than by the script. **BackendFallback** was removed from the type because what it injects and what a `WorkloadRun` observes are different things: a backend there is a whole `InferenceDeployment`, and the scenario removes the head one so a second absorbs the traffic, which shows up in the gateway's fallback counter rather than as one target returning to health. (The reason given here until 2026-09-27 — that a scaled-to-zero backend reports Ready and so is invisible — was corrected when a security review showed that blind spot was also an exploit: editing a target's replicas to 0 mid-run turned an observed failure into `Recovered`. The watcher now requires a ready replica.) |

**What has not been exercised.** Every GPU in the kind clusters is simulated by a fake device plugin, and
most of this repository has only ever met one of those. More than thirty paid EC2 sessions did not — 57 run
directories under `hack/` carry an instance id (2026-10-09, one of them a run still in flight) and the earliest sessions predate that convention — across
M5-b, M5-c, the capacity ladders, the price-of-protection sweep and queuelab. The State and Status columns
above say per row which is which rather than leaving
it to be inferred. This paragraph used to say nothing here had ever run against real hardware, which
contradicted the two rows directly above it. Two distinctions worth stating plainly, because they are easy
to blur:

- The admission guard and its benchmark harness **have** seen a GPU: four paid repetitions on 2026-09-03,
  which is where the numbers in the M5-b and M5-d rows come from. The sentence here used to say they never
  had, and that was written before the run and not updated after it. What preceded the run still stands: the
  metrics fixture is a real capture from the pinned vLLM image and replaced a synthetic one whose
  assumptions it falsified; the guard has been driven through engage and release against a running vLLM; and
  the whole chain — harness, gateway, engine — has carried a request and returned a `kv_cache_pressure`
  rejection ([evidence](../hack/m5b-chain-live-evidence.log)). That chain work was on a CPU build, where the
  engine queues before its cache fills, so it exercised the WAITING arm of the engage condition and not the
  KV-usage arm. **The paid run did not exercise the second one either** — this line used to say it did, and
  `hack/m5d-writeup.md` contradicts it: the occupancy limb was unreachable by construction (a 386,912-token
  cache against a 7,695-token prompt), and all of that run's refusals came from the waiting-queue limb.
- The contention benchmark was in this list until 2026-10-09 as "not coded at all"; it is coded now
  (`internal/bench`, `cmd/benchharness`) and produced the 23.0x and 83.7x above.
- The SQLite ledger and `platformctl` were in that sentence until 2026-09-27 and are no longer: `internal/ledger`
  holds migrations, an idempotent projector and a reader for **2 of the 6 designed tables**, and
  `cmd/platformctl` can project from a cluster and read back what it recorded. The other four tables do not
  exist. One run has been projected outside a test, on 2026-09-30 ([record](../hack/ledger-first-projection.md)).

**Flagship benchmark:** KV-cache-aware noisy-neighbor p99 protection — a real-GPU benchmark that compares premium tenant latency under baseline, colocated long-context noisy-neighbor, and Gateway admission-guard modes. It **has** been run on a GPU, and the numbers are a negative result the pre-registered checks refused to call a win: premium TTFT p99 of 82.2 ms isolated against **6,882.0 ms** under the guard, missing the 1.25x target at 83.7x, and the run declared invalid ([write-up](../hack/m5d-writeup.md)). This line used to say there were no numbers; there are, and they say the guard did not work.

## The queuelab reclaim result: withdrawn once, and now re-measured

On 2026-08-02 this repository published a live measurement of Kueue quota-reclaim preemption. **It was wrong
and it was withdrawn.** The experiment has since produced a result the runner's own gates accept: twelve
runs, two per cell across two dose regimes, two arms and two workers, carrying
`verdict: admissible-under-implemented-gates` with no failed claims.

Honouring SIGTERM under reclaim discards the work in flight; ignoring it discards none and converts the
victim's remaining service into the quota owner's waiting time, with the preemption recorded as ineffective.
Both arms reproduce across their two runs.

The magnitudes are NOT restated here, deliberately: they were, and they drifted -- this paragraph claimed
four runs after the set had grown to twelve. The result page carries them and is re-derivable from the
records with `queuelabrun -compare`.

What the result supports is a MODEL, `held = min(remaining service, grace)`, checked in both dose regimes
and at the kink between them, rather than any single figure: the owner's wait responds to dose by twelve
seconds across two levels, so it is not a property of the platform and must not be quoted as one. The
honouring arm's own hold measures below the harness's resolution floor and is reported as unresolved rather
than as a small number. Every ledger time is when a watch event ARRIVED, and the gap to the kubelet's own
stamp bounds what is resolvable at all. The GPU is simulated, so these are seconds of RESERVATION and the
records say so. Details, and what the result does not support, are in
[hack/queuelab-reclaim-first-result.md](../hack/queuelab-reclaim-first-result.md).

Three of this platform's defences were broken the same way — each expressed a guarantee in terms of a field
the tenant writes — and each was found by attacking it rather than reading it:
[hack/tenant-writable-fields.md](../hack/tenant-writable-fields.md).

**The result that survived contact with review** is the other regime. An unresponsive workload defeats
quota reclaim completely while its remaining service fits inside the Pod's termination grace period — it
finishes, nothing is discarded, and the owner waits the whole of that service with the preemption recorded
as ineffective. Once remaining service exceeds grace, it is killed at exactly the grace boundary. So
`terminationGracePeriodSeconds`, set per Pod by the tenant being preempted, is the bound on how badly a
quota-restoration promise can be broken:
[hack/queuelab-grace-boundary.md](../hack/queuelab-grace-boundary.md).

What follows is the account of the withdrawn one, kept because the reason it was wrong is the reason the
gates exist.

Nothing was ever preempted: the lab's workload ran `sleep` as PID 1, and a container's PID 1 ignores
`SIGTERM` without an explicit handler, so the jobs ran to completion and were re-executed. A later review
found the experiment's design confounded as well, independently of that bug.

`queuelabrun` **refuses by design to emit a countable result it cannot stand behind** — it exits non-zero and
names the validity claims that failed. The earlier result counted because a run that looked fine was allowed
to count; the runs above count because each one proves it held its worker exclusively for the whole window,
qualified the node it ran on, and observed continuously, and says so in a record a reader can re-derive the
verdict from.

The full account — five mistakes, what each one's evidence was, and what changed — is in
[docs/10_WHAT_I_GOT_WRONG.md](10_WHAT_I_GOT_WRONG.md).

Its counterpart is [docs/11_WHAT_THIS_MEASURED.md](11_WHAT_THIS_MEASURED.md) — **ten findings
that survived**, each citing the pre-registration it was measured against, and a table of the four
claims this project is **not** entitled to make. Among them: a 2-GPU job left Pending with 2 GPUs free
while the platform reported it `Running` in 145 of 145 samples; an admission guard that measured 83.7x
against its own 1.25x bar and was declared invalid; a registered 6-cell campaign in which supplying
a GPU-aware scheduler configuration stranded nothing in 3 of 3 runs while supplying none stranded in 2
of 3; and a gateway admission rule that cut a premium tenant's TTFT p99 to about 0.30 of no admission on
an A10G, which a fixed spacing tuned at the same load matched within 15%. If you read one page in this
repository, read that one.

## Tech stack

- Go, controller-runtime, scaffolded with [kubebuilder](https://book.kubebuilder.io/)
- kind for the local cluster, envtest for controller tests
- Kueue (training admission), kube-prometheus-stack (metrics)

## Local development

Requires Docker, Go, kind, kubectl, and kubebuilder.

```bash
# create the local 3-node cluster (control-plane + 2 workers)
kind create cluster --config hack/kind-config.yaml

# generate manifests and build the controller binary
make manifests
make build

# run controller tests (envtest)
make test

# the shared Kueue fixtures — REQUIRED before any GPUQuotaPolicy with trainingQuota works
kubectl apply -k config/kueue
```

`make deploy` applies `config/default`, which includes the admission webhooks and therefore needs
cert-manager installed first.
`config/default-no-webhook` is the same operator with admission validation off, for a cluster that cannot run cert-manager.

`config/kueue` is deliberately outside `config/default`. Its resources are cluster-scoped and referenced by
name — the ClusterQueue the policy controller writes points at a ResourceFlavor called exactly `gpu` — and
`config/default` applies a `namePrefix`, which would rename the flavor out from under that reference.

Applying it is easy to forget, and forgetting it used to fail silently: the ClusterQueue sits
`Active=False FlavorNotFound`, every training Job submitted to it stays suspended, and the policy still read
`Synced=True`. The policy now carries a second condition for exactly this, so the state is visible:

```bash
kubectl get gpuquotapolicy <name> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
# Synced=True QuotaSynced
# Admitting=False ClusterQueueInactive     <- the fixture is missing
```

Simulated GPU capacity on a **kind** worker node, only for end-to-end scheduling/quota-*enforcement* validation (the GPUQuotaPolicy controller itself needs no GPU capacity — it writes a `requests.nvidia.com/gpu` ResourceQuota; capacity matters only when sample pods actually request GPU):

```bash
kubectl patch node platform-worker --subresource=status --type=json \
  -p='[{"op":"add","path":"/status/capacity/nvidia.com~1gpu","value":"4"},
       {"op":"add","path":"/status/allocatable/nvidia.com~1gpu","value":"4"}]'
```

> This node-status patch holds on kind because no device plugin reconciles GPU capacity there. On a real cluster (e.g. EKS) the kubelet/device plugin owns node status and would overwrite it, so advertise simulated capacity with a device-plugin-style DaemonSet instead.

## Repository layout

```
api/            CRD types
internal/       the substance: five reconcilers, the serving gateway,
                the admission guard and benchmark harness, the queuelab
                measurement layer
cmd/            controller manager, gateway, benchmark harness, queuelab runner,
                platformctl and the other measurement CLIs
config/         kustomize manifests (CRD, RBAC, manager, gateway, Kueue fixtures,
                Prometheus rules and dashboards, tenant bundle)
hack/           session scripts and their run records (paid EC2 and kind),
                local cluster config, and the repository's own checks
experiments/    one-off questions asked of the platform, kept apart from its code
oss/            upstream contribution work: validation kits, session scripts and
                run records, indexed in oss/README.md
infra/          Terraform for the AWS hosting path (bootstrap applied; cluster applied
                and destroyed on 2026-09-18 and again on 2026-09-25, not applied now)
docs/           design documents, specs, findings and the runbook
test/           e2e test scaffolding
```

Training-to-serving lineage (a served answer traced back to its training data) was checked as an experiment on kind with a CPU model, in [`experiments/mlops-lineage/`](../experiments/mlops-lineage/README.md); it is not a platform feature.

## License

[Apache 2.0](../LICENSE)
