# gpu-platform-control-plane

**A Kubernetes control plane that lets several teams share GPUs for serving LLMs and training models, with per-team quotas, rate limits and fault handling.**

[![Platform overview: the AWS account, the EKS namespaces, the managed services and the cost guards](docs/architecture/A-clean.png)](docs/architecture/README.md)

Eleven architecture drawings and a short walkthrough video, with where each path has run: [docs/architecture/](docs/architecture/README.md).

| Key result | Where it ran | Details |
|---|---|---|
| A gateway admission rule cut the premium tenant's TTFT p99 to 0.280 to 0.305 of the Off baseline's, on three traces | EKS, one A10G | [result](results/2026-10-21-holdcap-eks/README.md) |
| A 2-GPU training job resumed from its checkpoint in 8 of 8 injected faults, ending with the reference run's parameters | EKS, three A10Gs | [result](results/2026-11-04-distributed-restart-eks/README.md) |
| On one shared engine at one load, a long-prompt tenant raised another's TTFT p99 23.0x over that tenant alone (174 ms to 3,998 ms); no arm gave each tenant its own card | Rented A10G | [result](results/2026-10-01-noisy-neighbor/README.md) |

Development and regression on kind; measurements on EKS and rented A10G GPUs.
Every measured result, failures included: [results/INDEX.md](results/INDEX.md).

<!-- Open WebUI capture goes here, after the next GPU run, with that run's real numbers only:
![Open WebUI answering through the gateway](results/screens/open-webui.png) -->

A Kubernetes control plane for serving LLM inference, and admitting training, on GPUs shared by several tenants.
It deploys model servers (a pinned vLLM engine among them) behind a tenant-aware gateway, queues training jobs through Kueue, holds each tenant to a GPU quota and taints nodes that lose readiness or, opt-in, report a DCGM GPU fault.

Results below come from kind clusters, CPU stubs and short paid sessions on rented A10G instances, most of them on one card.
Each one links its record and names the condition it was measured under.
The fuller record, including negative results and corrections, is [docs/19_PROJECT_RECORD.md](docs/19_PROJECT_RECORD.md).

## What it does

- **Quota.** A `GPUQuotaPolicy` sets an aggregate GPU ceiling per tenant; `spec.gpuClass` is recorded but not enforced per class.
  The controller syncs it into a namespace `ResourceQuota` for serving or a Kueue `ClusterQueue` for training, and supplies the gateway's rate limits.
- **Serving.** An `InferenceDeployment` is reconciled into an owned Deployment and Service, or into a pinned vLLM engine with `spec.engine.vllm`.
  A tenant-aware gateway maps an API key to a tenant, applies that tenant's token bucket and routes by model.
  It runs in one of two profiles: one replica with in-memory buckets, where HoldCap admission can hold contenders back, or several replicas sharing buckets through Redis, with admission off.
  A per-tenant in-flight cap (`--tenant-max-inflight`, or `maxOpenRequests` in the tenant's policy) is kept on whichever store is in use.
  The policy's `maxOutputTokens` caps the output one request may ask for, and `tokensPerMinute` the tokens the tenant may use per minute, charged from the engine's own count.
  When several `InferenceDeployment`s serve one model, `spec.routing.policy` spreads its requests by `RoundRobin`, `LeastQueue`, `PrefixAffinity` or `PendingPrefill`; it does not apply alongside HoldCap.
  `spec.backend` selects the native engine or KServe.
  `spec.endpointSelection: Delegated` has the operator render a Gateway API `InferencePool` and an llm-d endpoint picker for the deployment; the gateway then sends each request to the Pod that picker names, and refuses it when the picker gives no usable answer.
  While the picker has no ready Pod or its name is held by something else, a release of that deployment is not reported `READY`.
- **Usage and billing.** The gateway records a usage row per request it resolved to a tenant, in a SQLite ledger behind a disk spool, and exports it at `/usage/records` behind a bearer token; it also exports spans and usage counters over OTLP.
  The [Control API](services/control-api/README.md) (Java, Spring Boot) issues and revokes keys, pulls the ledger by cursor into PostgreSQL, and serves usage totals with an `ingested_through` time over gRPC.
  The [billing service](services/billing/README.md) (Kotlin, Spring Batch) rates a closed window against a versioned price table, leaves the invoice open while the Control API's ledger is behind the window's end, fails the run on a mismatch between billed and metered usage, and finalizes in USD, with KRW shown, only on an exchange rate within its age limit.
- **Delivery and cost safety.** Terraform builds the bootstrap (CI roles over GitHub OIDC, ECR with immutable tags, state bucket and key), the cluster (VPC, EKS, CPU and GPU node groups, EFS when asked for) and Argo CD; Argo CD's root app tracks `main`, and everything written against this repository's own CRDs or images comes from the `deploy` branch, where CI commits each `main` build's manifests with its two image digests ([design](docs/superpowers/specs/2026-12-22-deploy-branch-design.md)).
  A paid session takes a lease, arms a TTL kill switch and an AWS-side GPU deadline before any GPU starts, and disarms only after a destroy that returned zero and a residue census in which every query was answered and found nothing; a scheduled Lambda reaper and AWS Budgets work without the session.
- **Training.** An `MLTrainingJob` becomes a queued `batch/v1` Job admitted through [Kueue](https://kueue.sigs.k8s.io/); this project does not reimplement a scheduler.
  With `distributed.maxRestarts` set, a failed distributed job is stopped whole, and a new attempt starts only after the old Job, Pods and Workload are gone and every node that held a rank is Ready or recorded as fenced: an operator or the runner records in an annotation that the machine is already off, and the controller trusts that record; it does not fence machines itself.
- **Operations.** `NodeHealth` taints a node on lost readiness and, opt-in with `--gpu-fault-source=dcgm`, on DCGM-reported Xid 79 or ECC DBE faults; `--gpu-fault-evict-workloads` also deactivates the Kueue Workloads of Job-owned GPU Pods on it, reactivating ordinary ones later while restartable distributed jobs follow the restart handoff; a GPU Pod with no Job owner, or whose Job has no Kueue Workload, is reported and left running.
  A per-tenant boundary bundle (RBAC, default-deny NetworkPolicy, Pod Security baseline, LimitRange) is rendered from one template for GitOps onboarding.
  Prometheus rules, dashboards and a [runbook](docs/runbook/OPERATOR_RUNBOOK.md) cover serving, and a CI script verifies a release and restores the last known good spec.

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

The code behind each step is mapped in the [project record](docs/19_PROJECT_RECORD.md#serving-lifecycle).
The restore runs on a CPU stub in CI; it is not an in-cluster rollback.

## Highlights

Each row is a bounded experiment under the stated condition; its repetitions are not a rate or a reliability estimate.

| Result | Measured under | Record |
|---|---|---|
| HoldCap admission cut the premium tenant's TTFT p99 to 0.280 to 0.305 of Off's; every contender completed, at a median 1.26 to 1.38 times Off's | EKS, one g5.xlarge Spot A10G, one run on three fixed traces; Off binds priority by tier; limits 0.85 on the p99 ratio and 1.5 on the median; runs 1 and 2, against an Off that bound no priority, missed their verdict | [run 3](hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md) |
| A 2-rank NCCL training job resumed from its checkpoint in 8 of 8 injected faults, each ending with the reference run's final parameters | EKS, three g5.xlarge with EFS, a 30-step test trainer; rank kill, DCGM fault and two kinds of instance termination, two cases each; revision `f8ae0f94` | [full stage](hack/distributed-restart-eks/2026-11-04-full/README.md) |
| Xid 79 and ECC DBE faults were each detected, tainted and displaced 5 of 5 times; single-bit ECC and no fault stayed quiet 5 of 5 | Values injected into DCGM on a real A10G (kind on EC2), displaced onto a simulated GPU, both flags on; no hardware fault; a re-admission defect, since fixed, undid the first placement in 5 of run 2's 10 fault repetitions | [result](docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md) |
| Three gateway replicas admitted 64 requests with the shared Redis store and 192 with per-Pod buckets, against a one-bucket bound of 64.90 | One tenant at 60 req/min, burst 5, open loop at 10 req/s for 60 s, three repetitions; kind, CPU stub; one Redis Pod, no HA | [run 2](hack/gateway-shared-ratelimit/2026-11-22-run2/README.md) |
| Planted bad candidates failed verification and were restored to the last known good spec; a failed candidate keeps the gate red | CI on kind, CPU stub; candidates whose stub delays the first content chunk 2.5 s against a 1,000 ms bound, or never Ready; not vLLM deployment automation or GitOps rollback | [design and scope](hack/serving-release.md), [CI run](https://github.com/lkhun9311/gpu-platform-control-plane/actions/runs/45046898293) |
| 8 req/s passed the 50 s pilot window but not the 150 s saturation stage; $0.166 per 1M output tokens at 8 req/s over the 50 s pilot window ($0.158 over the 135 s window of the saturation stage, which did not hold), $1.16 to $1.19 at 12 req/s counting only requests within the 2,000 ms TTFT target; these count the tokens of each window's arrivals, and by an estimate of the tokens emitted inside the window the first two are $0.162 and $0.156 (correction, 2026-12-23) | One g5.xlarge Spot A10G, vLLM v0.27.1, Qwen2.5-3B, 512 tokens in and 128 out, two sessions; not a maximum capacity. Cost is the Spot price recorded before launch ($0.5895/h) over the measured window, not a bill | [docs/17](docs/17_SERVING_RELEASE_AND_CAPACITY.md#capacity-overload-and-recovery-on-one-a10g-673), [cost](experiments/a10g-capacity/cost/REPORT.md) |
| The per-tenant boundary bundle (RBAC, NetworkPolicy, Pod Security, ClusterQueue `namespaceSelector`) passed 23 of 23 lab checks; attacked on kind through the real gateway, controller-rendered CPU stub engines and a running Kueue, every attack was refused, and with a protection removed, 16 of 21 checks failed, 4 still held and 1, an administrator's action, stayed allowed (92 of 92 records as expected) | Throwaway kind clusters with Calico; CPU stub engines; Kueue told to ignore CPU, memory and ephemeral storage, without which a bundled training namespace admits nothing | [design](docs/superpowers/specs/2026-11-07-tenant-boundary-design.md), [attacks](hack/tenant-boundary/2026-12-04-attacks/README.md) |
| On EKS the same suite passed on 2026-12-31 with 96 of 96 records as expected: 37 of 37 attack and control records with every protection in place, and 24 of 24 checks that take a protection away. The first run, on 2026-12-11, failed with 88 of 92, all four of them checks that remove a network policy (#1095) | EKS, two t3.large nodes, the VPC CNI enforcing NetworkPolicy in strict mode, CPU stub engines, one run of each; no GPU node, so nothing here is about isolation on a GPU | [result](hack/tenant-boundary/2026-12-09-eks/runs/20261231T094221Z/README.md), [first run](hack/tenant-boundary/2026-12-09-eks/runs/20261211T035818Z/README.md) |
| `PendingPrefill` moved the full TTFT p99 by less than the 240.1 ms spread of repeated runs against `PrefixAffinity` in all four block and step-budget pairs; a 2048-token step budget lowered it against 512 by more than that spread in all four (2,610.1 to 1,972.2 ms and 2,470.3 to 1,865.7 ms on one block) | EKS deployed by Argo CD from `main`, two g5.xlarge Spot A10Gs, one vLLM 0.27.1 replica per card, Qwen2.5-3B, two frozen traces of 482 and 483 requests, one replay per cell; hypotheses registered before the run | [result](results/2026-12-09-routing-2x2/README.md) |
| 300 of 300 traced requests through the gateway were found in Jaeger, and the usage counters the gateway exported over OTLP equalled its ledger | EKS built by this repository's Terraform and Argo CD, one t3.large node, CPU stub engines, two tenants, 300 streamed requests at concurrency 16; no GPU | [result](results/2026-12-11-otel-eks/README.md) |
| Three gateway replicas sharing Redis sustained 6,000 to 8,000 req/s against one replica's 3,000, under a TTFT p99 of 250 ms and at most 0.1% failed requests | kind on one machine, a CPU stub engine with a fixed 20 ms to the first token, three repetitions; not EKS and not a served model | [result](results/2026-12-12-gateway-ha-kind/README.md) |
| A metered gateway replica moved to another node was ready with its ledger volume 26 to 29 s after the deletion, and every completed request was on exactly one invoice except the 114 whose record two cells destroy or leave behind on purpose | EKS, two Spot t3.large in one zone, a CPU stub engine, three moves in one run | [result](results/2026-12-31-metered-replicas-eks/README.md) |
| Readiness and an error-rate canary accepted a rollout in six of six cells while 480 of 480 answers came from the wrong model; the per-replica check refused it within 0.3 s, and acting on it ended the wrong answers within 2.6 s with no failed request | EKS, two On-Demand g5.xlarge A10Gs, vLLM 0.27.1, two small Qwen2.5 models, a wrong replica left behind by hand, 24 cells in three repetitions | [result](results/2027-01-01-wrong-answers-eks/README.md) |

Negative results, such as the KV-cache admission guard that missed its target and was declared invalid, are in the [project record](docs/19_PROJECT_RECORD.md#the-measurement-first) and [docs/11](docs/11_WHAT_THIS_MEASURED.md).

## Upstream open-source work

Pull requests, validation of other authors' pull requests and issue reproductions on vLLM, SGLang, llm-d, AIBrix and Kubernetes are indexed with each one's status in [oss/README.md](oss/README.md).

## Get started on kind

Requires Docker, Go, kind and kubectl; the Makefile downloads its own controller-gen, kustomize and envtest binaries.

```bash
# build the controller and run the controller tests (envtest, no cluster needed)
make build
make test

# a local 3-node cluster (control plane + 2 workers)
kind create cluster --config hack/kind-config.yaml

# Kueue itself, then this project's shared Kueue fixtures (needed before a GPUQuotaPolicy with trainingQuota works)
kubectl apply --server-side -f https://github.com/kubernetes-sigs/kueue/releases/download/v0.18.3/manifests.yaml
kubectl apply -k config/kueue
```

To run the operator in the cluster, build and load its image (`make docker-build`, then `kind load docker-image controller:latest --name platform`), install cert-manager, and run `make deploy`, which applies `config/default` with its admission webhooks.
`config/default-no-webhook` is the same operator without admission validation.
Simulated GPU capacity on kind, and why `config/kueue` sits outside `config/default`, are covered in the [project record](docs/19_PROJECT_RECORD.md#local-development).

## Documentation

| Document | What it covers |
|---|---|
| [docs/19_PROJECT_RECORD.md](docs/19_PROJECT_RECORD.md) | Full record: results, scope by area, milestones |
| [docs/01_REFERENCE_ARCHITECTURE.md](docs/01_REFERENCE_ARCHITECTURE.md) | Reference architecture |
| [docs/02_CONTROL_PLANE_API.md](docs/02_CONTROL_PLANE_API.md) | The CRDs |
| [docs/05_LLM_SERVING_GATEWAY.md](docs/05_LLM_SERVING_GATEWAY.md) | Serving gateway |
| [docs/17_SERVING_RELEASE_AND_CAPACITY.md](docs/17_SERVING_RELEASE_AND_CAPACITY.md) | Release verification and A10G capacity |
| [docs/21_FEATURE_COMPATIBILITY.md](docs/21_FEATURE_COMPATIBILITY.md) | Which serving features work together, built from the rules that refuse them |
| [docs/22_MODEL_ARTIFACT_ACCESS.md](docs/22_MODEL_ARTIFACT_ACCESS.md) | How a tenant's model is downloaded from the object store, and what refuses another tenant's |
| [docs/11_WHAT_THIS_MEASURED.md](docs/11_WHAT_THIS_MEASURED.md) | Findings that survived, and claims this project does not make |
| [docs/10_WHAT_I_GOT_WRONG.md](docs/10_WHAT_I_GOT_WRONG.md) | Mistakes and what changed |
| [docs/runbook/OPERATOR_RUNBOOK.md](docs/runbook/OPERATOR_RUNBOOK.md) | Operator runbook |

## Scope

None of this has served production traffic or run in a high-availability setup.
What each area has built, measured and not yet done is in the [scope table](docs/19_PROJECT_RECORD.md#scope).

## License

[Apache 2.0](LICENSE)
