# Architecture drawings

Five drawings of the platform as built in this repository, each as an SVG master and a PNG at twice its size.
The overview is a composite of separately tested paths; the other four each follow one concern, and each path in them carries a badge that says where that path has run.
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

[![Platform overview](A-platform-overview.png)](A-platform-overview.svg)

The AWS account and region, the VPC with its private and public subnets, the EKS namespaces, the managed services and the cost guards, with numbered request, usage, training and delivery steps.
Illustrates [docs/01_REFERENCE_ARCHITECTURE.md](../01_REFERENCE_ARCHITECTURE.md) and [docs/09_AWS_INFRA_ARCHITECTURE.md](../09_AWS_INFRA_ARCHITECTURE.md).

### B. Inference, tenancy and release

[![Inference, tenancy and release](B-inference-tenancy-release.png)](B-inference-tenancy-release.svg)

Two serving profiles (one shared engine under HoldCap, several engines under a routing policy), the gateway HA profile as an alternative, the tenant boundary, release through Git, and two revisions co-hosted on one A10G.
Illustrates [docs/05_LLM_SERVING_GATEWAY.md](../05_LLM_SERVING_GATEWAY.md), [docs/04_GPU_GOVERNANCE_AND_ISOLATION.md](../04_GPU_GOVERNANCE_AND_ISOLATION.md) and [docs/17_SERVING_RELEASE_AND_CAPACITY.md](../17_SERVING_RELEASE_AND_CAPACITY.md).

### C. GPU workload recovery

[![GPU workload recovery](C-gpu-workload-recovery.png)](C-gpu-workload-recovery.svg)

A DCGM fault observed by NodeHealth and the node quarantined, then serving replaced on a healthy card and a distributed training job retired, fenced, re-admitted by Kueue and resumed from its checkpoint.
Illustrates [docs/03_GPU_NODE_LIFECYCLE.md](../03_GPU_NODE_LIFECYCLE.md).

### D. Usage and invoice integrity

[![Usage and invoice integrity](D-usage-and-invoice-integrity.png)](D-usage-and-invoice-integrity.svg)

The gateway's usage ledger, the Control API's copy, rating in the billing service, and the invoice gate with the states it leaves an invoice in; a cut-short request, a lost record and an ingest gap are kept apart.
Illustrates the usage and billing part of [docs/19_PROJECT_RECORD.md](../19_PROJECT_RECORD.md), with the service pages [services/control-api](../../services/control-api/README.md) and [services/billing](../../services/billing/README.md).

### E. GitOps delivery and cost safety

[![GitOps delivery and cost safety](E-gitops-delivery-and-cost-safety.png)](E-gitops-delivery-and-cost-safety.svg)

Delivery from main through image scan, ECR and a digest pin on the `deploy` branch to Argo CD, rollback by revert, the Terraform roots, and the guards that stop every paid GPU.
Illustrates [docs/09_AWS_INFRA_ARCHITECTURE.md](../09_AWS_INFRA_ARCHITECTURE.md).
