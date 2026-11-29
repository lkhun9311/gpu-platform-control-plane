# Kubernetes-native GPUaaS Control Plane

## Current state (2026-11-11)

This is the one current summary; the other entry documents link here instead of restating it, and every older
status banner below and elsewhere is historical unless it says otherwise. Each row names its latest evidence.

| area | state | latest evidence |
|---|---|---|
| GPU fault path (`--gpu-fault-source=dcgm`) | built; scored on a real A10G with values injected into DCGM's cache (not induced hardware faults). Run 2 (2026-10-27): Xid 79 and double-bit ECC each reacted 5 of 5, the stale-latched check failed. Run 3 (2026-11-01): both arms 5 of 5, stale-latched and recovery PASS, one CUDA job on the card after recovery. Ran on kind on one EC2 instance, not EKS | `hack/gpu-fault/2026-11-01-run3/verdict.txt` |
| NodeHealth objects | `--provision-nodehealth` gives every node that advertises `nvidia.com/gpu` a `NodeHealth` and removes the ones it made when the node is gone; the flag is off by default, so without it they are hand-created or written by the session runners | `internal/controller/nodehealth_provision.go`, `docs/06_OBSERVABILITY_BENCHMARK_FAILURE.md` |
| Distributed training restart (`distributed.maxRestarts`) | built; whole-job restart with a stop barrier and fencing. EKS, three `g5.xlarge`, two ranks: `full` (2026-11-04), `retarget` (2026-11-05, H1 REFUTED), `corelimit` (2026-11-06, H2 SUPPORTED). The full-stage medians are that revision's; later stages changed the recovery | `hack/distributed-restart-eks/2026-11-06-corelimit/README.md` |
| Multi-Pod distributed jobs (`distributed.worldSize`) | built; ranks as Pods of an Indexed Job with a headless Service, two nodes on EKS | `experiments/multi-pod-ddp/README.md` |
| Gateway | built; on EKS since 2026-10-12, serving one tenant through HoldCap to a controller-rendered vLLM engine; the HoldCap product path ran three registered times | `hack/eks-serve/holdcap-study/runs/20261021T021149Z/README.md` |
| Slurm | on EC2 since 2026-11-07: one t3.medium head and two g5.xlarge workers, Slurm 23.11. Run 2 held every registered check: GPU isolation (4 of 4), memory-limit OOM confined to the job (3 of 3), an account GPU limit (2 of 2), and a GPU fault written into the health signal that drained the node and requeued the job onto the other worker. One run of each check, no multi-node jobs, no Pyxis/Enroot. The earlier container lab on one host (declared GPUs, cgroups off) is kept as it was | `hack/slurm-ec2-20261107T190644Z/README.md`, `experiments/slurm-lab/README.md` |
| Tenant boundary | per-tenant RBAC, default-deny NetworkPolicy, Pod Security baseline, LimitRange and a ClusterQueue `namespaceSelector`, rendered from `config/tenant/bundle.yaml.tmpl`. On kind with Calico: 23 of 23 checks; not on EKS | `hack/tenant-boundary/2026-11-07-run1/results.jsonl` |
| Alerts | six rules; four delivered firing and resolved to a test webhook on kind with a fake exporter | `docs/06_OBSERVABILITY_BENCHMARK_FAILURE.md` |
| Operations ledger | 2 of 6 tables, projected from a cluster once | `docs/07_OPERATIONS_LEDGER_AND_EVIDENCE.md` |
| AWS `cluster` state | applied and destroyed by each paid session, not held between them | the session archives under `hack/` |
| Spending controls | detection and per-session bounds, not a cumulative cap: a monthly AWS Budget of $30 that emails at 10, 80 and 100 percent; each paid session's price gate, TTL watchdog and GPU deadline schedule; the nightly destroy workflow; the On-Demand G and VT quota, 128 vCPU in `ap-northeast-2` since 2026-11-01; an SCP limiting instance families to `t3`, `g4dn`, `g5` and `g7e`, and one limiting regions to `ap-northeast-2` and `us-east-1` | `infra/aws/bootstrap/budget.tf`, `infra/aws/org/scp/` |
| Network | nodes have no public addresses; outbound traffic leaves through one NAT gateway, so workloads can reach the internet | `infra/aws/cluster/vpc.tf` |

Raw records of several earlier kind experiments (Argo CD self-heal, simulated MIG, fragmentation, CPU DDP) were
kept in the gitignored `ex/` directory and are not in this repository; their pages say so beside the numbers.

> **Status (written 2026-08-07, revised to 2026-10-22).** The date used to read 2026-08-07 alone while the
> banner below carried facts from September and October; the 2026-10-22 revision changed the gateway's EKS
> line and the number of cluster cycles, and left the rest as it was. This document surveys the whole project; the areas it covers are at different
> stages, matched here to the evidence table now in [the project record](19_PROJECT_RECORD.md#scope) — this banner does not upgrade or soften any of them.
> **Built:** `NodeHealth` (node readiness — but the CR is hand-created *(historical: an opt-in provisioner since 2026-11-07, see "Current state" above)*, and by default no GPU fault signal
> reaches it; since 2026-10-27 an opt-in path, `--gpu-fault-source=dcgm`, reads Xid and double-bit ECC from
> the DCGM exporter into it and can displace Kueue work from the node, built, unit-tested and rehearsed on a
> fake exporter, its paid run registered in `docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md` and not yet scored on a card *(historical: scored on a card on 2026-10-27 and 2026-11-01, see "Current state" above)*), `GPUQuotaPolicy` (quota), `InferenceDeployment` (serving), `MLTrainingJob` +
> Kueue (training admission). **Built, unit-tested, deployed on kind, and on EKS served once:** the gateway — the 2026-09-25 GitOps cycle reached it on a real cluster and the request ended at `403 no_policy`, which was as far as it got until 2026-10-12, when one tenant's streaming request was routed through it under HoldCap admission to a controller-rendered vLLM engine on an A10G and answered (`hack/eks-serve/runs/20261012T095840Z/README.md`). That is one request at a time on an idle backend, so it shows routing and serving, not that the gateway held anything; three later sessions put a replayed two-tenant load through the same path (Finding 9 of `docs/11_WHAT_THIS_MEASURED.md`, product-path row). **Built and MEASURED
> on a paid GPU:** the M5-b admission guard and benchmark harness — four repetitions on 2026-09-03 and an
> engine-level scheduler microtest on 2026-09-04. The guard failed: 83.7x against a pre-registered 1.25x
> premium-tail target, and the harness declared the run invalid rather than reporting a protection claim;
> its KV-occupancy threshold was unreachable at this load and its static control admitted no contender, so it failed one configuration, not KV-aware admission in general.
> The 1.25x had no derivation; what the run taught instead, checked against vLLM's and NVIDIA's documentation,
> is in "What the targets were based on" of `docs/11_WHAT_THIS_MEASURED.md`.
> **Built, and run for real on kind:** failure & recovery (M7) — a `WorkloadRun` CRD, a controller and a
> driver, with a recorded run in which deleting a serving Pod produced a recovery trail nobody wrote by
> hand. **Type and CRD built, and has declared a paid run's load:** `GpuSharingBenchmark` / performance isolation — the API type, the
> generated CRD and 33 envtest specs exist. The spec is immutable once created — a protocol change is a new
> registration — and the CRD also refuses a retry, a two-model shared instance, one tenant on both sides of
> the comparison, a closed-loop arrival mode, a qps that is not a positive plain decimal, sample sizes below
> the registered floors, and a status that claims `Completed` without naming a report. Each of those rules was
> deleted in turn to check which specs it holds. Since 2026-10-01 `cmd/benchharness` compiles a CR into the
> paid runner's load (`cmd/benchharness/compileplan.go:78`), and two paid runs that day logged "load compiled
> from a GpuSharingBenchmark" (`hack/m5c-20261001-*/log.txt:312`). There is still no status writer, so the
> result is the harness's and not the CR's. **Partly built, and projected for the first time on 2026-09-30:** the SQLite ledger and the
> `platformctl` CLI — storage, projector and reader for 2 of 6 tables, projected from a cluster once outside a
> test (`hack/ledger-first-projection.md`). **Applied and destroyed, not
> applied now:** the `cluster` half of the AWS hosting path — its first apply, on 2026-08-31, failed on all
> four node groups against an SCP deny; on 2026-09-18 a full apply of 96 resources succeeded and a
> hand-dispatched teardown removed all 96, verified by resource ID
> (`hack/eks-cluster-cycle-20260918.md`). That cluster carried no GPU node, no load balancer and no Argo CD.
> The second cycle, on 2026-09-25, carried Argo CD and was torn down and checked by hand per service
> (`docs/superpowers/specs/2026-09-25-gitops-rehearsal-on-clean-kind.md`); its "What this licenses"
> section excludes GPU scheduling, LoadBalancer and EBS behaviour, so those teardown cases remain untested.
> This banner said "applied and destroyed twice" until 2026-10-22; five paid sessions have applied and destroyed
> it since, each with a GPU node and Argo CD, and each recorded its post-destroy billing query in
> `billing-after-destroy.txt`: `hack/eks-serve/runs/20261012T095840Z/`, the three runs under
> `hack/eks-serve/holdcap-study/runs/`, and `hack/multi-pod-ddp-eks-20261022T004202Z/`. **Withdrawn once,
> then re-measured, then observed on hardware:** the queuelab reclaim result. Twelve runs on a kind cluster
> carried the banner `device: NOT OBSERVED`; a $3.90 session then reproduced it on four A10Gs, eight runs
> accepted by `-require-device`, and the banner is gone. Owner wait separates by 28.8 s there against 29.0 s
> on kind, so the result survived its own instrument. A second study then showed reservation and use coming
> apart by a factor of four while every reservation-based figure stayed the same, and found that a duty cycle
> synchronised with the exporter's collection interval is reported by whichever single phase the sampler
> happens to sit on -- zero in the run that was measured, but as plausibly a full 98. Every GPU in the kind
> clusters is still simulated by a fake device plugin, and those runs are still reservation.
>
> **Built, and the reason the paid numbers are worth reading:** a characterization harness that pins what
> each GPU-renting script does before it may be run against a card. Four runners, 68 recorded cases (2026-10-09), each
> driving the real script with recording stubs and diffing the AWS calls, the exit status, what the operator
> was told and what the run directory held. It fixes the host side only, which is stated where it is used
> rather than left to be assumed.

A Kubernetes-native control plane for multi-tenant GPU inference workloads — GPU quota, node readiness, LLM serving, performance isolation, noisy-neighbor benchmarking, and observability-driven operations.

This project is **not** a vLLM demo. It treats GPU inference workloads as declarative Kubernetes platform resources and builds the control plane around them.

## What this is / is not

|                      |                                                                                              |
|----------------------|----------------------------------------------------------------------------------------------|
| **What this is**     | A Kubernetes-native GPUaaS control plane                                                     |
| **What this is not** | An LLM demo, a data platform, a full MLOps stack, or a scene-retrieval/vector-index platform |
| **Killer feature**   | A GPU control-plane prototype and a contention **measurement** lab. Performance isolation is what the lab measures, not what this platform delivers — and the first protection claim it tested, the KV-cache-aware guard, failed at 83.7x against a pre-registered 1.25x bar. A later gateway rule, hold-cap, cut the premium TTFT p99 to about 0.30 of no admission in three registered blocks on one A10G at one load, and a fixed spacing tuned at that load tied it within 15% ([Finding 9](11_WHAT_THIS_MEASURED.md)). What the lab *did* produce, under the frozen execution contract: the victim's TTFT p99 is **23.0x** its isolated value when one competing tenant joins the engine (five repetitions, 2026-10-01, 23,274 of 23,275 premium requests completed, no interval published). **Splitting the card** was measured by an earlier three-arm pilot at a shorter prompt and timeout — 27.2x shared against 14.5x split, two repetitions — and reversed by a fifteen-cell rerun on 2026-10-02 at the longer prompt, `timeSlicing` 14,868 ms against `shared`'s 4,001, answer INCONCLUSIVE; the loads must not be combined ([findings](11_WHAT_THIS_MEASURED.md)) |
| **The missing integration** | Narrowed on 2026-10-11, not closed. `InferenceDeployment` can now describe one engine: `spec.engine.vllm` renders the pinned vLLM profile the admission study measured on an A10G, and `spec.admission: HoldCap` adds the engine cap and has the gateway hold per backend once `status.admission` reports it in force (`api/v1/inferencedeployment_types.go`, `internal/controller/inference_engine.go`). A paid session checked the rendered engine's arguments, the status and the rollout on a real A10G; it ran no gateway and measured no latency (`hack/holdcap-conformance/runs/20261011T030610Z/README.md`). The spec still carries no free-form args or volumes, so any other engine is outside it, and the chain test (`hack/m5b-chain-live.sh`) still registers a **zero-replica no-op image** purely to give the gateway a route to resolve, with vLLM deployed beside it by a shell script. A request served through the gateway to a controller-rendered engine was shown once, on EKS through the GitOps path on 2026-10-12, with one tenant and one request at a time (`hack/eks-serve/runs/20261012T095840Z/README.md`) |
| **Core demo**        | Separately tested components, not one chain. The chain test predates the engine field: `hack/m5b-chain-live.sh` registers a zero-replica no-op image purely so the gateway can resolve a route, and vLLM is deployed beside it. The honest sequence is: quota admission (tested), gateway identity and limits (tested), contention measured by a separate harness, recovery recorded by `WorkloadRun` |
| **Evidence**         | CRDs, controllers and the gateway (code and unit tests) exist. So do a benchmark write-up (`hack/m5d-writeup.md`), a Grafana dashboard (`config/prometheus/operator_dashboard.json`) and three failure reports (`hack/chaos-fr*.md`). The **operations ledger** is partly built — storage, projector, reader and `cmd/platformctl` for 2 of its 6 tables, projected from a cluster once outside a test on 2026-09-30. ⚠️ Two earlier versions of this row were wrong in opposite directions. It once called all four "planned evidence types, not yet produced", which was false of the repository. It then said `evidence/` "holds five `.gitkeep` files and nothing else", which stopped being true when `evidence/README.md` was committed — that file is now the only tracked thing under `evidence/`, and it exists to say the tree is empty on purpose and to point at `docs/captures/`, `experiments/*/README.md` and `hack/*.log`, which is where the evidence actually lives |

## The main contribution

A multi-tenant GPUaaS control plane that:

1. admits GPU workloads through layered quota control,
2. mirrors node readiness and taints an unhealthy node — it does **not** validate a GPU or gate serving on GPU qualification, which needs a fault signal this project has no hardware for,
3. routes LLM traffic through a tenant-aware gateway,
4. measures noisy-neighbor effects under GPU sharing,
5. records failures, benchmarks, and lifecycle events as evidence.

## Core CRDs

| CRD                   | Role                                         | Status (2026-07)                                                                                                     |
|-----------------------|----------------------------------------------|----------------------------------------------------------------------------------------------------------------------|
| `InferenceDeployment` | declare a model-serving intent               | type + serving reconciler (Deployment/Service, phase ladder) — M4-a merged                                           |
| `GPUQuotaPolicy`      | per-tenant GPU quota / rate limit            | type + reconciler (ResourceQuota sync, drift recovery) — M3 merged; `rateLimit` feeds the M4-b gateway — **M4-b merged, gateway built, unit-tested, deployed on kind, and reached on EKS only to the point of authentication** (2026-09-25, `403 no_policy`); since 2026-10-12 it has served one request on EKS (`hack/eks-serve/runs/20261012T095840Z/README.md`) |
| `NodeHealth`          | GPU node intake and operational state        | type + reconciler (observe + taint, finalizer, drift recovery) — M2/M3 merged; **by default no GPU fault signal reaches it**; the opt-in DCGM path (`internal/controller/nodehealth_gpufault.go`, 2026-10-27) reads Xid and double-bit ECC from the exporter, is unit-tested, and has not been scored on a card *(2026-11-07: it has, twice; see "Current state")* |
| `GpuSharingBenchmark` | declare a noisy-neighbor / sharing benchmark | type + CRD + 33 envtest specs, per spec `2026-07-04-gpusharingbenchmark-crd-design.md` and its 2026-09-30 amendment; the spec is immutable once created. `CompilePlan` (`internal/bench/plan.go`) compiles a spec into the harness invocation or refuses it with a reason per unsupported value — called from `cmd/benchharness` since 2026-10-01, and two paid runs that day took their load from a CR. The committed sample is one of the specs it refuses. No status writer, so no result is recorded through this path (M5) |
| `WorkloadRun`         | record a workload execution                  | type + reconciler + driver — `internal/controller/workloadrun_controller.go` (320 lines). A Pod kill was recorded automatically as `Ready → Pending → Ready` with Ready again at 20 s on the run's elapsed clock on kind (`hack/m7-evidence-trail.log`); that clock starts about 8 s before the kill, and the target was a GPU-less stub told to delay its readiness by 8 s, so 20 s is neither an outage duration nor a serving recovery time. It is not a general-purpose ledger |
| `MLTrainingJob`       | Kueue-admitted training job                  | type + full reconciler — translates to a `batch/v1` Job admitted through Kueue, two-tenant cohort borrowing/reclaim preemption, run end-to-end on kind (`hack/m6-kind-e2e.md`) — **M6 merged and built**. It is not the only milestone with a live run record: M7 (`hack/m7-evidence-trail.log`), the gateway chain and the three chaos scenarios have theirs |

Milestone numbering is unified across all docs and the README: M1 skeleton/CRDs · M2 NodeHealth reconciliation contract · M3 enforcement (taint + ResourceQuota) · M4 serving (M4-a InferenceDeployment, M4-b gateway) · M5-a AWS hosting (Terraform/CI/GitOps, operator on EKS) · M5-b real-GPU flagship (benchmark + admission guard) · M5-c depth (cost/fairness frontier + sharing-mode matrix) · M5-d technical write-up · M6 training admission (Kueue — promoted from stretch 2026-07-04) · M7 failure/evidence (`WorkloadRun`). Older drafts that used other numberings defer to this.

## Execution boundary (honest framing)

The control-plane logic (CRDs, controllers, admission, quota, gateway routing) runs and is tested locally against a kind cluster with **simulated GPU capacity**. Anything that requires real hardware — DCGM metrics, MPS / time-slicing, eBPF runqueue correlation, measured p99 under contention — is marked clearly and is executed only on a **real GPU node** (e.g. AWS a10g). Where a result has not been measured on real hardware, the docs say so rather than inventing numbers. Methodology and null results are reported honestly.

## Document map

| Doc                                     | Contents                                                                           |
|-----------------------------------------|------------------------------------------------------------------------------------|
| `01_REFERENCE_ARCHITECTURE.md`          | one-page architecture, non-goals, execution boundary                               |
| `02_CONTROL_PLANE_API.md`               | CRD family, 4-layer admission                                                      |
| `03_GPU_NODE_LIFECYCLE.md`              | NodeHealth, intake runbook, lifecycle                                              |
| `04_GPU_GOVERNANCE_AND_ISOLATION.md`    | **killer feature**: isolation + noisy-neighbor benchmark                           |
| `05_LLM_SERVING_GATEWAY.md`             | tenant-aware gateway, Open WebUI boundary                                          |
| `06_OBSERVABILITY_BENCHMARK_FAILURE.md` | observability layers, failure reports                                              |
| `07_OPERATIONS_LEDGER_AND_EVIDENCE.md`  | ledger schema, evidence matrix                                                     |
| `08_INTERVIEW_DEFENSE.md` — **not in this repository** | interview Q&A. `.gitignore` publishes `docs/00`–`07` and `09` only, so this file is untracked and exists on the author's machine alone. This row promised a reader a document they cannot open |
| `09_AWS_INFRA_ARCHITECTURE.md`          | M5-a/M5-b AWS architecture: Terraform states, network, OIDC, GitOps, cost/teardown |

## README vs this doc

The repository `README.md` should be a 30-second summary — the positioning line, the demo path, and links to evidence — and link here for detail. This document is the full overview; the README is the front door.

## One-line positioning

> Kubernetes-native GPUaaS control plane with multi-tenant performance isolation: declare GPU inference workloads as `InferenceDeployment`, govern resources and nodes with `GPUQuotaPolicy` and `NodeHealth`, route tenant LLM traffic through a gateway, and quantify p99 interference under GPU sharing with a noisy-neighbor benchmark.
