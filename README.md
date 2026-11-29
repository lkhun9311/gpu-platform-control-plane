# gpu-platform-control-plane

A Kubernetes control plane with the primitives for running GPUs as a multi-tenant platform: quota, model serving, training admission and operations.

Results below come from kind clusters, CPU stubs and short paid sessions on rented A10G instances, most of them on one card.
Each one links its record and names the condition it was measured under.
The fuller record, including negative results and corrections, is [docs/19_PROJECT_RECORD.md](docs/19_PROJECT_RECORD.md).

## What it does

- **Quota.** A `GPUQuotaPolicy` sets an aggregate GPU ceiling per tenant.
  The controller syncs it into a namespace `ResourceQuota` for serving or a Kueue `ClusterQueue` for training, and supplies the gateway's rate limits.
- **Serving.** An `InferenceDeployment` is reconciled into an owned Deployment and Service, or into a pinned vLLM engine with `spec.engine.vllm`.
  A tenant-aware gateway maps an API key to a tenant, applies that tenant's token bucket and routes by model.
  It runs in one of two profiles: one replica with in-memory buckets, where HoldCap admission can hold contenders back, or several replicas sharing buckets through Redis, with admission off.
- **Training.** An `MLTrainingJob` becomes a queued `batch/v1` Job admitted through [Kueue](https://kueue.sigs.k8s.io/); this project does not reimplement a scheduler.
  With `distributed.maxRestarts` set, a failed distributed job is stopped whole, and a new attempt starts only after the old Job, Pods and Workload are gone and every node that held a rank is Ready or fenced.
- **Operations.** `NodeHealth` taints a node on lost readiness and, opt-in with `--gpu-fault-source=dcgm`, on DCGM-reported Xid 79 or ECC DBE faults; `--gpu-fault-evict-workloads` also moves the node's Kueue workloads off it.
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
| HoldCap admission cut the premium tenant's TTFT p99 to 0.280, 0.283 and 0.305 of Off's, where Off already binds priority by tier (limit 0.85); all contenders completed, with a median 1.26 to 1.38 times Off's (limit 1.5) | EKS, one g5.xlarge Spot A10G, one run on three fixed traces; Runs 1 and 2, against an Off that bound no priority, missed their verdict | [run 3](hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md) |
| A 2-rank NCCL training job resumed from its checkpoint in 8 of 8 injected fault cases (rank kill, DCGM fault, two kinds of instance termination), each ending with the reference run's final parameters | EKS, three g5.xlarge with EFS, a 30-step test trainer, two cases per fault kind, at the recorded revision `f8ae0f94` | [full stage](hack/distributed-restart-eks/2026-11-04-full/README.md) |
| Xid 79 and ECC DBE faults were each detected, tainted and displaced in 5 of 5 repetitions; single-bit ECC and no fault stayed quiet 5 of 5 | Faults injected into DCGM on a real A10G (kind on EC2), displaced onto a simulated GPU, with both flags on; no hardware fault observed; in 5 of run 2's 10 fault repetitions the first placement was undone by a re-admission defect, since fixed | [result](docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md) |
| Three gateway replicas admitted 192 requests with per-Pod buckets and 64 with the shared Redis store in each of three repetitions, against a one-bucket bound of 64.90 | One tenant at 60 req/min, burst 5, open loop at 10 req/s for 60 s; kind, CPU stub; one Redis Pod, no HA | [run 2](hack/gateway-shared-ratelimit/2026-11-22-run2/README.md) |
| Planted bad candidates (2.5 s TTFT against a 1,000 ms bound, never Ready) failed verification and were restored to the last known good spec; a failed candidate keeps the gate red | CI on kind with a CPU stub; not vLLM deployment automation or GitOps rollback | [design and scope](hack/serving-release.md), [CI run](https://github.com/lkhun9311/gpu-platform-control-plane/actions/runs/45046898293) |
| 8 req/s was the highest rate that passed the pilot ladder's 50 s window; the 150 s saturation stage at 8 req/s (135 s measured) did not hold | One g5.xlarge Spot A10G, vLLM v0.27.1 measured directly with its pinned profile, open-loop arrivals, Qwen2.5-3B, 512 tokens in and 128 out, `--max-num-seqs` 64, prefix caching off, two sessions; not a maximum capacity | [docs/17](docs/17_SERVING_RELEASE_AND_CAPACITY.md#capacity-overload-and-recovery-on-one-a10g-673) |
| The per-tenant boundary bundle (RBAC, NetworkPolicy, Pod Security, ClusterQueue `namespaceSelector`) passed 23 of 23 checks in a lab proof | Throwaway kind cluster with Calico and stand-in Pods; real gateway and engine Pods, Kueue refusing another tenant's queue at run time, and EKS not exercised | [design](docs/superpowers/specs/2026-11-07-tenant-boundary-design.md) |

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
| [docs/11_WHAT_THIS_MEASURED.md](docs/11_WHAT_THIS_MEASURED.md) | Findings that survived, and claims this project does not make |
| [docs/10_WHAT_I_GOT_WRONG.md](docs/10_WHAT_I_GOT_WRONG.md) | Mistakes and what changed |
| [docs/runbook/OPERATOR_RUNBOOK.md](docs/runbook/OPERATOR_RUNBOOK.md) | Operator runbook |

## Scope

None of this has served production traffic or run in a high-availability setup.
What each area has built, measured and not yet done is in the [scope table](docs/19_PROJECT_RECORD.md#scope).

## License

[Apache 2.0](LICENSE)
