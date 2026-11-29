# gpu-platform-control-plane

A Kubernetes control plane that runs GPUs as a shared platform for many tenants: quota, model serving, training admission and operations.

Results below come from kind clusters, CPU stubs and short paid sessions on single rented A10G cards.
Each one links its record and names the condition it was measured under.
The full record, with every run, negative result and correction, is [docs/19_PROJECT_RECORD.md](docs/19_PROJECT_RECORD.md).

## What it does

- **Quota.** A `GPUQuotaPolicy` sets an aggregate GPU ceiling per tenant.
  The controller syncs it into a namespace `ResourceQuota` for serving or a Kueue `ClusterQueue` for training, and supplies the gateway's rate limits.
- **Serving.** An `InferenceDeployment` is reconciled into an owned Deployment and Service, or into a pinned vLLM engine with `spec.engine.vllm`.
  A tenant-aware gateway maps an API key to a tenant, applies that tenant's token bucket (in memory, or shared through Redis), routes by model and can hold contenders back with HoldCap admission.
- **Training.** An `MLTrainingJob` becomes a queued `batch/v1` Job admitted through [Kueue](https://kueue.sigs.k8s.io/); this project does not reimplement a scheduler.
  With `distributed.maxRestarts` set, a distributed job is stopped whole on a failure and restarted once the old attempt is gone.
- **Operations.** `NodeHealth` taints a node on lost readiness and on DCGM-reported Xid 79 or ECC DBE faults.
  Each tenant gets a boundary bundle (RBAC, default-deny NetworkPolicy, Pod Security baseline, LimitRange).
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

| Result | Measured under | Record |
|---|---|---|
| HoldCap admission cut the premium tenant's TTFT p99 to 0.280, 0.283 and 0.305 of Off's on three traces; every contender completed, at a median 1.26 to 1.38 times Off's | EKS, one g5.xlarge Spot A10G, one run; Runs 1 and 2, against an Off that bound no priority, missed their verdict | [run 3](hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md) |
| A 2-rank NCCL training job resumed from its checkpoint in 8 of 8 fault cases (rank kill, DCGM fault, two kinds of instance loss), each ending with the reference run's final parameters | EKS, three g5.xlarge with EFS, two cases per fault kind | [full stage](hack/distributed-restart-eks/2026-11-04-full/README.md) |
| Xid 79 and ECC DBE faults were each detected, tainted and displaced in 5 of 5 repetitions; single-bit ECC and no fault stayed quiet 5 of 5 | Faults injected into DCGM on a real A10G (kind on EC2); no hardware fault observed | [result](docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md) |
| Three gateway replicas admitted 192 requests with per-Pod buckets and 64 with the shared Redis store, against a one-bucket bound of 64.90 | kind, CPU stub, one tenant, three repetitions; no Redis HA, no GPU | [run 2](hack/gateway-shared-ratelimit/2026-11-22-run2/README.md) |
| A release with a TTFT regression or a never-Ready candidate failed verification and was restored to the last known good spec | CI on kind with a CPU stub; not vLLM deployment automation or GitOps rollback | [design and scope](hack/serving-release.md) |
| 8 req/s was the highest stable rate on the pilot's ladder, but the 150 s saturation stage at 8 req/s did not hold | One g5.xlarge Spot A10G, vLLM, Qwen2.5-3B, 512 tokens in and 128 out, two sessions; not a maximum capacity | [docs/17](docs/17_SERVING_RELEASE_AND_CAPACITY.md#capacity-overload-and-recovery-on-one-a10g-673) |
| The per-tenant boundary (RBAC, NetworkPolicy, Pod Security, ClusterQueue `namespaceSelector`) passed 23 of 23 checks | kind with Calico, not EKS | [design](docs/superpowers/specs/2026-11-07-tenant-boundary-design.md) |

Negative results, such as the KV-cache admission guard that missed its target and was declared invalid, are in the [project record](docs/19_PROJECT_RECORD.md#the-measurement-first) and [docs/11](docs/11_WHAT_THIS_MEASURED.md).

## Upstream contributions

Work on vLLM, SGLang, llm-d, AIBrix and Kubernetes, with each thread's status and evidence, is indexed in [oss/README.md](oss/README.md).

## Get started on kind

Requires Docker, Go, kind, kubectl and kubebuilder.

```bash
# a local 3-node cluster (control plane + 2 workers)
kind create cluster --config hack/kind-config.yaml

# build the controller and run the controller tests (envtest)
make build
make test

# the shared Kueue fixtures, required before a GPUQuotaPolicy with trainingQuota works
kubectl apply -k config/kueue
```

`make deploy` applies `config/default`, which includes the admission webhooks and needs cert-manager.
`config/default-no-webhook` is the same operator without admission validation.
Simulated GPU capacity on kind, and why `config/kueue` sits outside `config/default`, are covered in the [project record](docs/19_PROJECT_RECORD.md#local-development).

## Documentation

| Document | What it covers |
|---|---|
| [docs/19_PROJECT_RECORD.md](docs/19_PROJECT_RECORD.md) | Full record: every result, scope by area, milestones |
| [docs/01_REFERENCE_ARCHITECTURE.md](docs/01_REFERENCE_ARCHITECTURE.md) | Reference architecture |
| [docs/02_CONTROL_PLANE_API.md](docs/02_CONTROL_PLANE_API.md) | The CRDs |
| [docs/05_LLM_SERVING_GATEWAY.md](docs/05_LLM_SERVING_GATEWAY.md) | Serving gateway |
| [docs/17_SERVING_RELEASE_AND_CAPACITY.md](docs/17_SERVING_RELEASE_AND_CAPACITY.md) | Release verification and A10G capacity |
| [docs/11_WHAT_THIS_MEASURED.md](docs/11_WHAT_THIS_MEASURED.md) | Findings that survived, and claims this project does not make |
| [docs/10_WHAT_I_GOT_WRONG.md](docs/10_WHAT_I_GOT_WRONG.md) | Mistakes and what changed |
| [docs/runbook/OPERATOR_RUNBOOK.md](docs/runbook/OPERATOR_RUNBOOK.md) | Operator runbook |

## Scope

None of this has served production traffic or run in a high-availability setup.
What each area has built, measured and not yet done is in the [scope table](docs/19_PROJECT_RECORD.md#scope).

## License

[Apache 2.0](LICENSE)
