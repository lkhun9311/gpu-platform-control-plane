# Architecture drawings

Eleven drawings of the platform as built in this repository, each as an SVG master and a PNG at twice its size.
The overview (A) is a composite of separately tested paths.
B to E each follow one concern and each path in them carries a badge that says where that path has run.
F to K show the structure without badges, so their sections below say where their paths have run.
A to E also come as the drawing alone, without numbers, badges and legend: [A](A-clean.svg), [B](B-clean.svg), [C](C-clean.svg), [D](D-clean.svg) and [E](E-clean.svg).
The drawings carry components and their roles only; measured results live in the pages linked below and in [results/INDEX.md](../../results/INDEX.md).

## Badges

| Badge | Meaning |
|---|---|
| EKS·GPU | the path ran on EKS with a physical GPU |
| EKS·CPU | the path ran on EKS with CPU nodes only |
| LOCAL | the path ran on kind on one machine |
| DESIGN | the path is implemented or registered, and has not run end to end |

A badge sits on a path lane, never on a single component.
HoldCap and the Redis HA profile are alternative gateway profiles with separate badges, because the gateway refuses to run them together ([cmd/gateway/main.go](../../cmd/gateway/main.go)).

## The drawings

### A. Platform overview

[![Platform overview without steps and badges](A-clean.png)](A-clean.svg)

`A-clean` shows the components and their lines only.
It is a composite of separately tested paths and no single run covered the whole picture.
The same layout with numbered steps and the badge of each path follows.

[![First story of the walkthrough](walkthrough/A-walkthrough-poster.png)](walkthrough/A-walkthrough.mp4)

The [walkthrough](walkthrough/A-walkthrough.mp4) goes over the same drawing in six stories and dims everything outside the path it follows.
Each story is also a still:

| Story | Still | Where its path has run |
|---|---|---|
| A tenant's request | [request](walkthrough/A-walkthrough-1-request.svg) | EKS·GPU |
| Usage to invoice | [usage](walkthrough/A-walkthrough-2-usage.svg) | EKS·GPU; the faults that did not pass are in the [results index](../../results/INDEX.md) |
| Training from Kueue to a checkpoint | [training](walkthrough/A-walkthrough-3-training.svg) | EKS·GPU |
| An engine reconciled from its resource | [reconcile](walkthrough/A-walkthrough-4-reconcile.svg) | EKS·GPU |
| Delivery from GitHub to Argo CD | [delivery](walkthrough/A-walkthrough-5-delivery.svg) | EKS·GPU |
| How a session is ended for cost | [cost](walkthrough/A-walkthrough-6-cost.svg) | EKS·GPU for the session script and the GPU deadline |

[![Platform overview](A-platform-overview.png)](A-platform-overview.svg)

The AWS account and region, the services kept between sessions, and the VPC, control plane and file system that each session builds and destroys.
There is no load balancer, ingress or public DNS: the load clients are Pods in the cluster and a person reaches the gateway with `kubectl port-forward` through the EKS API.
The session lease in Parameter Store is written by each session and removed at its verified end, so it stands outside the group that is kept between sessions.
Namespaces are not drawn, because they are not network borders.
HoldCap is dashed because it is optional: an `InferenceDeployment` asks for it with `spec.admission`.
Drawing J shows the network in full.
Illustrates [docs/01_REFERENCE_ARCHITECTURE.md](../01_REFERENCE_ARCHITECTURE.md) and [docs/09_AWS_INFRA_ARCHITECTURE.md](../09_AWS_INFRA_ARCHITECTURE.md).

### B. Inference, tenancy and release

[![Inference, tenancy and release](B-inference-tenancy-release.png)](B-inference-tenancy-release.svg)

Two serving profiles (one shared engine under HoldCap, several engines under a routing policy), the gateway HA profile as an alternative, the tenant boundary and release through Git.
The lower panels are newer: a tenant's model from an object store with a credential the engine never holds, the optional endpoint picker, a release through the Control API, and the monthly budget for lost and late streams.
The picker and the stream budget have no recorded end-to-end run, so they are badged DESIGN.
Mutual TLS to the engines, a rollout without a spare GPU, the Triton engine and the served revision check are in K.
Illustrates [docs/05_LLM_SERVING_GATEWAY.md](../05_LLM_SERVING_GATEWAY.md), [docs/04_GPU_GOVERNANCE_AND_ISOLATION.md](../04_GPU_GOVERNANCE_AND_ISOLATION.md) and [docs/17_SERVING_RELEASE_AND_CAPACITY.md](../17_SERVING_RELEASE_AND_CAPACITY.md).

### C. GPU workload recovery

[![GPU workload recovery](C-gpu-workload-recovery.png)](C-gpu-workload-recovery.svg)

A DCGM fault observed by NodeHealth and the node quarantined, then serving replaced on a healthy card and a distributed training job retired, fenced, re-admitted by Kueue and resumed from its checkpoint.
The serving lane ran on EKS and that session's verdict is NOT PASS: the arm that recreates the engine failed one rule and the other four arms passed ([record](../../hack/serving-failover/runs/eks-session-20261213T065635Z/README.md)).
The card faults were simulated.
Illustrates [docs/03_GPU_NODE_LIFECYCLE.md](../03_GPU_NODE_LIFECYCLE.md).

### D. Usage and invoice integrity

[![Usage and invoice integrity](D-usage-and-invoice-integrity.png)](D-usage-and-invoice-integrity.svg)

The gateway's usage ledger, the Control API's copy, rating in the billing service, and the invoice gate with the states it leaves an invoice in; a cut-short request, a lost record and an ingest gap are kept apart.
The badges are of the session of 2026-12-13, which ran before the Control API's gRPC port required TLS and signed tokens; that port has run on kind since.
Illustrates the usage and billing part of [docs/19_PROJECT_RECORD.md](../19_PROJECT_RECORD.md), with the service pages [services/control-api](../../services/control-api/README.md) and [services/billing](../../services/billing/README.md).

### E. GitOps delivery and cost safety

[![GitOps delivery and cost safety](E-gitops-delivery-and-cost-safety.png)](E-gitops-delivery-and-cost-safety.svg)

Delivery from main through image scan, ECR and a digest pin on the `deploy` branch to Argo CD, rollback by revert, the Terraform roots, and the guards that stop every paid GPU.
Illustrates [docs/09_AWS_INFRA_ARCHITECTURE.md](../09_AWS_INFRA_ARCHITECTURE.md).

### F. Logical application architecture

[![Logical application architecture](F-logical-application.png)](F-logical-application.svg)

The applications and their stores with the interface on each line, without VPC, subnet or account.
A line in the usage colour follows the data: the Control API reads the gateway's ledger and billing reads the Control API.
The request, usage and training paths ran on EKS with a physical GPU.
Redis is optional and ran on kind, and so did a model release over the Control API's gRPC port.
The endpoint picker is optional and design here: no recorded run sends traffic through it.
Mutual TLS to the engine is optional and is drawn in full in K.

The bottom row is the sign-in to the operations console ([cmd/console](../../cmd/console/main.go)).
The browser signs in at Google, and the console server exchanges the code and keeps the ID token in its own memory.
The browser holds a session cookie and never the token.
The Control API verifies that token on each request and alone decides the role and the tenant.
Kubernetes is read for platform administrators only, and so is Prometheus with one exception.
The usage panel gives a tenant's people their own request rate and whether the gateway replicas share one count, from two fixed queries on the gateway's namespace.
The sign-in is design here: on 2026-12-27 it signed one administrator in through Google on a single machine, and the console server has no image and no manifest yet ([design](../superpowers/specs/2026-12-26-console-oidc-sign-in-design.md)).

### G. Inside the Gateway and the Operator

[![Inside the Gateway and the Operator](G-gateway-and-operator-components.png)](G-gateway-and-operator-components.svg)

The gateway's components are in the order in which one request calls them ([internal/gateway/server.go](../../internal/gateway/server.go)).
The request grant is what admission gave the request: the picker client and the proxy ask it again before anything is sent, and a deployment that changed meanwhile ends it ([internal/gateway/grant.go](../../internal/gateway/grant.go)).
The served revision check is a route of its own, and it looks its deployment up by the routing of a chat request.
The operator is one controller manager with its webhooks, its controllers and the parts they call ([cmd/main.go](../../cmd/main.go)).
The gateway row, the GPUQuotaPolicy, inference and training controllers, the GPU fault path and the engine move ran on EKS with a physical GPU.
The WorkloadRun controller and the model download ran on kind.
The NodeHealth provisioner, the GPU meter, the endpoint picker's parts, the request grant, the served revision check, engine TLS, the capacity report and the Triton renderer are design here: they are implemented and no recorded run uses them.

### H. Custom resources

[![Custom resources and the objects they own](H-crd-model.png)](H-crd-model.svg)

The six custom resources with their key fields, the objects their controllers own and the link to Kueue ([api/v1](../../api/v1)).
A GPUQuotaPolicy owns the two Kueue queues when `trainingQuota` is true and a ResourceQuota when it is false.
The release guard holds the release fields of an InferenceDeployment whose owner handed its releases to the Control API.
An InferenceDeployment with `engineTransport: MTLS` also owns a cert-manager Certificate, whose Secret the engine's proxy mounts.
The serving, training, quota and node objects ran on EKS and `WorkloadRun` ran on kind.
`GpuSharingBenchmark`, the InferencePool and the Certificate are design: no controller writes the first one's status and no recorded run uses the other two.
Illustrates [docs/02_CONTROL_PLANE_API.md](../02_CONTROL_PLANE_API.md).

### I. GPU provisioning

[![From Terraform to a working GPU node](I-gpu-provisioning.png)](I-gpu-provisioning.svg)

Terraform creates the GPU node group empty, the session script scales it up, and the node takes work once the device plugin has advertised its card and Kueue has admitted a job to its label.
This path and the fault taint ran on EKS with a physical GPU, with fault values injected into DCGM.
The NodeHealth provisioner is design: the recorded sessions wrote their NodeHealth objects themselves.
Illustrates [docs/03_GPU_NODE_LIFECYCLE.md](../03_GPU_NODE_LIFECYCLE.md) and [docs/09_AWS_INFRA_ARCHITECTURE.md](../09_AWS_INFRA_ARCHITECTURE.md).

### J. Network and traffic

[![Network and traffic of a session cluster](J-network-and-traffic.png)](J-network-and-traffic.svg)

Each arrow starts at the side that opens the connection and carries its protocol and port.
The tables below the drawing are the two route tables and the rules of the three security groups: the cluster's, the nodes' and the file system's.
Some of the rules come from the EKS module, and the drawing holds them to the module version that the Terraform pins.
The VPC has one public and one private subnet in every zone that offers one of the GPU types; the drawing shows the two that hold nodes.
A training session pins its GPUs to one zone, and the EFS file system is refused without that pin.
Images come over the NAT gateway from ECR and from public registries, and the layers of ECR images take the S3 endpoint.
vLLM downloads its model from Hugging Face over the NAT gateway; a model with a manifest digest comes from the object store instead, which has run on kind only.
The rest of this network ran on EKS in every paid session.

These choices suit a cluster that lives for a few hours, and the right column is not built:

| In this lab | Why it is acceptable here | What a long-lived cluster would change (not built) |
|---|---|---|
| One NAT gateway | losing its zone costs a repeated session | one in each zone |
| GPUs in one zone | ranks and their file system stay together, and capacity is bought per session | node groups in several zones with a capacity reservation |
| No interface endpoints | an endpoint bills by the hour in each zone | endpoints for ECR, STS and CloudWatch Logs, so that the calls to AWS leave the NAT path |
| No load balancer | no caller comes from outside the cluster | a load balancer with TLS and a public name in front of the gateway |
| Public API endpoint for one address | the machine that runs the session needs it | the private endpoint only, reached over a VPN or Session Manager |

Illustrates [docs/09_AWS_INFRA_ARCHITECTURE.md](../09_AWS_INFRA_ARCHITECTURE.md).

### K. Engine security and rollout

[![Engine security and rollout](K-engine-security-and-rollout.png)](K-engine-security-and-rollout.svg)

Four parts of the serving side that the other drawings show as one box or one line.

- **Mutual TLS.** A proxy of the platform ends TLS beside the engine, which listens on the loopback address only.
  cert-manager issues both certificates from one CA, and an admission policy limits who may ask that CA.
  The kubelet and the autoscaler have no certificate, so they read health and metrics on a port of their own.
- **Rollout without a spare GPU.** `Wait` keeps every old engine until the new one has a GPU, and `ReplaceOne` stops one old engine first.
  The Deployment controller replaces engines by the strategy the spec asked for, and the operator only reports `CapacityBlocked`.
  A lack of room is not a failed release, so the phase becomes `Degraded` only on evidence that an engine failed.
  Both policies apply to vLLM and to Triton.
- **Triton engine.** The operator writes the model settings into Pod annotations, and the downward API mounts them as the files of Triton's model repository.
  Mutual TLS is refused for a Triton engine.
  Triton itself ran on EKS from the session's own manifests ([record](../../results/2026-12-09-triton-vs-vllm/README.md)), and the operator's rendering of it has not.
- **Served revision.** The Control API reports `READY` after every engine Pod has answered through the gateway and agrees with the release.
  An old Pod that is still draining is asked too.

All four are design here: they are implemented and tested, and no recorded run on a cluster uses them.
Illustrates the designs of [mutual TLS](../superpowers/specs/2026-12-26-gateway-engine-mtls-design.md), the [rollout](../superpowers/specs/2026-12-26-capacity-aware-rollout-design.md) and the [served revision check](../superpowers/specs/2026-12-26-served-revision-check-design.md).

## Keeping the drawings true

The layouts are in [hack/architecture/layouts](../../hack/architecture/layouts), one file for each drawing, and every box and line there names its source: a Terraform address, a manifest, a Go function or a field of a custom resource.
`make docs-check` reads those sources from the files, without Terraform and without a cluster.
It fails when a source is gone, when a value the drawing depends on changed, when something new is in no drawing, or when an SVG is not what its layout draws.
A file that the check cannot read fails too, with its line.
The message names the line of the layout to change.

1. Edit that line, or name the new item with a reason in [hack/architecture/ignore.txt](../../hack/architecture/ignore.txt).
2. Run `make architecture`, or `make architecture-render` on a machine with Chrome and ffmpeg to make the pictures as well.
3. Commit the layout, the SVG, the picture and `rendered.sha256` together.

## Icon credits

AWS Architecture Icons; Kubernetes Icons Set, CC BY 4.0; NVIDIA GUI Icons, CC BY 4.0; CNCF artwork; techicons.dev.
The Go gopher was designed by Renée French and is licensed under Creative Commons Attribution.
