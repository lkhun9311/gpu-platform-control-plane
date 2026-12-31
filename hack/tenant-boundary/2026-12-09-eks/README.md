# Tenant boundary on EKS, registration, 2026-12-09

**Status: run on 2026-12-11 and judged FAIL with 88 of 92 records as expected, and run again on 2026-12-31 under the amendment at the end and judged PASS with 96 of 96.**
The second result is in [runs/20261231T094221Z](runs/20261231T094221Z/README.md).
The first result is in [runs/20261211T035818Z](runs/20261211T035818Z/README.md); this page is the registration and is not changed by it.
The amendment at the end, of 2026-12-31, applies to later runs only.
It says, before the session, what a run of the suite on EKS may claim, what it may not, and when it is void.
The owner approved one CPU-only session at about $2–3; this page is not that approval and does not start it.

## What runs

One session of `hack/eks-gitops-session.sh` with `STUDY=e2e TENANT_BOUNDARY=yes`:

1. The cluster root is applied with `cpu_node_count=2`, `node_instance_type=t3.large`, `network_policy_enabled=true` and `network_policy_strict=false`, so two t3.large workers join the `cpu` group, every GPU group stays at zero, and the VPC CNI enforces NetworkPolicy in the agent's standard mode.
   The `cpu` group is pinned to `private_subnets[0]` (`infra/aws/cluster/eks.tf`), so both workers are in one zone.
2. The GitOps baseline and the end-to-end harness run as `STUDY=e2e` always has.
   No NetworkPolicy exists in their namespaces, so standard mode leaves them open, as the CNI without enforcement did.
3. The harness's Kueue, operator, gateway and `GPUQuotaPolicy` objects are cleared.
   The harness's `ResourceFlavor` and any `ClusterQueue` left are deleted while Kueue still runs, because only Kueue releases their resource-in-use finalizer.
4. The cluster root is planned again with `network_policy_strict=true`; the plan and its inspection share one deadline inside `BW_PLAN`.
   The plan is applied only if its one change is `module.eks.aws_eks_addon.this["vpc-cni"] update`; anything else stops the suite before it starts.
   The session then waits for the `aws-node` rollout, reads `NETWORK_POLICY_ENFORCING_MODE=strict` back from the DaemonSet, gives `kube-system` an allow-all policy, restarts CoreDNS and the EBS CSI controller so they start under strict mode with it, and saves `aws eks describe-addon` for `vpc-cni` and the cluster's name, ARN and endpoint from `aws eks describe-cluster`.
   The full `describe-cluster` answer is not kept, because its `publicAccessCidrs` is the operator's own address, and the strict plan, which holds that address and the prior state, is written to a temporary directory and removed.
5. `hack/tenant-boundary/run.sh` (the lab, 23 checks) and then `hack/tenant-boundary/attacks.sh` (92 records) run with `TB_PLATFORM=eks`.
   The attacks build the controller, gateway and stub engine from the committed tree, push them to the `gpu-platform-e2e/*` ECR repositories under a tag of the run, and run every Pod by the digest the push returned.
6. The namespaces the scripts created are deleted, and no other.
   Each script creates its namespaces with `kubectl create`, which fails on one already there, labelled `tenant-boundary.lkhun9311.github.io/run=<run>` in the same request, and records only those (`created-namespaces.txt`).
   The scripts and the session delete by that label, so a namespace another invocation made under the same name is never deleted.
   The EBS volume of B's claim is waited for until EC2 reports it gone, and the session destroys the cluster as usual.

### Why the namespaces the kind run leaves open get an allow-all policy

Strict mode denies every Pod that no policy selects, CoreDNS included (AWS, [cni-network-policy-configure](https://docs.aws.amazon.com/eks/latest/userguide/cni-network-policy-configure.html), step 1).
Calico on kind leaves such a Pod open.
So on EKS the namespaces the kind run leaves without a policy (`kube-system`, `kueue-system`, `gpu-platform-control-plane-system`, `monitoring`) get one policy, `tb-enrol-allow-all`, that allows everything, which reproduces what kind ran.
The tenant namespaces `train-a` and `serve-a` never get one: `platform.sh` refuses to apply it there, and both scorers fail a run whose `enrolled_namespaces` names either.
What isolates a tenant on EKS is therefore exactly the shipped bundle, as on kind.

### Strict mode shown at work, not only configured

Each script records four probes before its checks (`provenance.STRICT_PROBES`):

| record | expected | why |
|---|---|---|
| `eks-strict-control` | `opena` reaches `openb` (enrolled namespace, the other worker) | the CNI carries traffic at all |
| `eks-strict-bare-local` | `bare` answers itself on 127.0.0.1 | the Pod with no policy is serving |
| `eks-strict-bare-ingress` | `opena` to `bare` times out | strict mode denies a Pod no policy selects; standard mode and Calico would let it through |
| `eks-strict-bare-egress` | `bare` to `openb` times out | the same, outbound |

A blocked probe counts only if both controls succeeded, so a run where nothing can talk fails here rather than passing every denial.
The same rule already holds for every blocked check of the lab and the attacks.

The probes and stand-ins are Pods created directly, which the VPC CNI covers: "Network policies apply to Pods that a controller creates, such as Deployment, StatefulSet, DaemonSet, and Job Pods, and to Pods that you create directly" ([cni-network-policy](https://docs.aws.amazon.com/eks/latest/userguide/cni-network-policy.html), Considerations, read 2026-12-09).
The same page says the agent keys a Pod by its namespace and the part of its name before the last hyphen, and Pods on one node sharing that key share one set of rules.
So the probes are named `opena`, `openb` and `bare`, with no hyphen, and the lab's `rank-0` and `rank-1`, which share the key `rank`, are pinned to different workers, which the scorer holds the recorded placement to.

## What is claimed if it passes

Only for a complete corresponding run, scored PASS by the committed scorer on the committed tree:

- **"23/23 on EKS"**: every check of `check.py` passed, with the four strict probes, on EKS with the VPC CNI enforcing NetworkPolicy in strict mode, the registered build `v1.22.4-eksbuild.3` read both from the add-on API and from the `aws-node` image.
- **"92/92 on EKS"**: every record of `attacks_check.py` (attacks, removals, impact, restores and context) was recorded and passed on the same cluster, with the controller, the gateway and each of the three engines running the pushed digest.

Scope of both claims:

- EKS, Kubernetes as `var.cluster_version`, VPC CNI `v1.22.4-eksbuild.3` (the pin in `eks.tf`), strict mode;
- two t3.large workers in one availability zone;
- **cross-node** where the record shows it: in the lab, `rank-to-rank`, `gateway-to-own-engine`, `monitoring-to-gateway`, `tenant-to-other-engine` and `tenant-to-gateway-metrics` cross nodes, while `gateway-to-other-engine`, `monitoring-to-rank` and `trainer-to-own-engine` stay on one (the layout of `check.PLACEMENT`, which the scorer holds the recorded placement to); in the attacks, the attacker and B's private engine, the attacker and its peer, and the gateway probe and B's private engine are on different nodes (`attacks_check.CROSS_NODE`), and the other placements are recorded, not claimed.

A run that is not complete publishes the exact subset that passed, by record id, and never a fraction of the totals.

## What is not claimed

- **Identity.** Every tenant request is made by impersonation (`--as=user-<t> --as-group=tenant:<t>`) with the session's administrator credential; the checks exercise Kubernetes RBAC and admission on those subjects, not an EKS access entry, an IAM role or the authenticator that would map a real tenant to them.
- **Storage beyond one claim.** B's claim is a gp3 EBS volume through the EBS CSI driver; nothing is claimed about shared EFS, the model store, or any volume a tenant does not bind itself.
- **GPUs.** No GPU is bought; nothing about GPU isolation, device plugins or MIG/MPS sharing.
- **Multiple zones, more nodes, other instance types, Calico on EKS, other VPC CNI versions or standard mode.**
- **The gateway from outside the cluster.** On EKS the attacks reach the gateway through `kubectl port-forward` to its ClusterIP Service, as the M5 design does; no load balancer or ingress is tested.
- **Anything about the e2e harness's result** beyond what its own scorer records.

## Stop rules

The session stops the suite, and the record says which rule stopped it:

1. The strict-mode plan changes anything besides the `vpc-cni` add-on (`strict-plan-changes.txt`).
2. After the apply, the `aws-node` DaemonSet does not run `NETWORK_POLICY_ENFORCING_MODE=strict`, or its rollout or CoreDNS's restart does not finish.
3. The lab or the attacks exceed `BOUNDARY_LAB_BUDGET` (1,200 s) or `BOUNDARY_ATTACK_BUDGET` (4,200 s); the script is sent TERM and then KILL.
4. The TTL kill switch (`TTL_MINUTES`, at least 271 with the default budgets; the session refuses less) or the session lease's reaper fires; the cluster is destroyed regardless of the suite.
   The minimum is derived from the suite's bounded phases (`BW_*` in `hack/eks-gitops-session.sh`, 5,740 s), the two budgets, the harness's 2,100 s and the session's 3,000 s.
5. The GitOps baseline fails: neither the harness nor the suite runs.
   The handoff to the harness fails (Argo CD's applications, the GitOps Kueue or the operator did not clear): the suite does not run, and it also checks for itself that Argo CD holds no application before it clears anything.
6. Before anything is armed or billed, the t3.large On-Demand price in Seoul is above $0.15/h, or the `vpc-cni` `v1.22.4-eksbuild.3` configuration schema does not declare `enableNetworkPolicy` and `env.NETWORK_POLICY_ENFORCING_MODE`, or either answer cannot be read (`hack/lib/boundary-gates.sh`; the answers are kept in `boundary/`).
   `BOUNDARY_MAX_T3_LARGE` can only tighten the $0.15/h ceiling; an override above it or not a finite price is refused.
   The session also refuses, before it arms anything, a Region other than `ap-northeast-2`, any `TF_VAR_` or `TF_CLI_ARGS` variable in its environment (the worker type is pinned with `-var`), a `terraform.tfvars` or `*.auto.tfvars` file in `infra/aws/cluster` (Terraform loads them unasked and `.gitignore` hides them from the clean-tree check), a python3 without PyYAML, and an `EXDIR/boundary` that is not empty.
   This one stops the whole session, not only the suite.

A failure of the e2e harness does not stop the suite, which installs its own copies; it is reported beside it.

## Invalidity

A run is **void**, and nothing from it is published as a result, if any of these hold:

- the scorer lists a provenance problem: the CNI is not the VPC CNI, the add-on API or the `aws-node` image names a build other than `v1.22.4-eksbuild.3`, the add-on answer is for another cluster or the kubectl context addresses another endpoint than `describe-cluster` reports, the add-on is not ACTIVE, enforcement or strict mode is missing from either the add-on configuration or the DaemonSet, the node agent container (`aws-eks-nodeagent`) is absent or not enforcing, or the `aws-node` rollout had not finished;
- any strict probe fails, including a control;
- a tenant namespace was enrolled, or `kube-system` was not;
- the recorded placement does not match the registered layout, a recorded Pod ran on a node that is neither worker, the two workers are not two distinct nodes, they are not in one recorded zone, or either is not a `t3.large`, the type the price gate read;
- an image is not named by digest, a running Pod's image ID is not that digest, or the controller, the gateway or any of the three engines has no image evidence;
- the attacks changed the shipped Kueue configuration (`kueue_config_deviation` is not `none`);
- `dirty_paths` is not 0, or `git_head` is not the commit the session ran.

A record is not committed while `boundary/DO-NOT-ARCHIVE` exists.
The session writes it before the first gate's output and removes it only when its final scan finds the record clean, so a session that stopped early or was killed leaves it in place.
The scan reads every file under `boundary/` for an IPv4 address outside RFC 1918, RFC 6598 shared space (which the tenant bundles' egress policy names), link-local and loopback, and an unreadable file or directory fails the scan as well.

A blocked probe counts only as the probe's own client timing out inside the Pod: exit 1, `wget: download timed out`, and kubectl relaying `command terminated with exit code 1`.
A timeout of kubectl's own stream means the probe never ran, and it fails the check rather than passing as a denial.

A run where provenance holds but checks fail is **not void**: it is a result, and the failing ids are published with what they observed.
The two one-sided removals (`@without-b-ingress`, `@without-a-egress`) count only beside a control: a connection from `np-witness`, blocked by the removed side alone before the removal, that gets through after it within a bound (180 s on EKS) before the attack is probed.
Without that, a timeout could be the removed policy still in force on the node, and the record is reported inconclusive and fails.
In particular, a removal record that stays blocked under strict mode (for example an `@without-both` record, whose namespaces keep egress-only policies after the removal) is reported as what the VPC CNI did, not as a boundary failure, and the run is then not "92/92".

## Cost estimate

Hourly, `ap-northeast-2`, On-Demand list prices **from the repository's last Pricing API reading (2026-08-27, `docs/09_AWS_INFRA_ARCHITECTURE.md`)**:

| item | $/h |
|---|---|
| EKS control plane | 0.100 |
| t3.large × 2 | 0.208 |
| NAT gateway | 0.059 |
| public IPv4 address (the NAT gateway's EIP) | 0.005 |
| **total** | **0.372** |

Expected session: about 25 min to build the cluster and baseline (the 2026-09-25 measurement), up to 35 min of harness, about 20 min of clearing and the strict switch, about 5 min of lab and 25 min of attacks (the kind rehearsals of 2026-12-09 took about 5 and 14 min; the EKS run adds image pushes and longer policy waits), and about 15 min of destroy: about **2.1 h, $0.80**, plus NAT data processing ($0.059/GB) for roughly 3 GB of image pulls and pushes, **about $0.20**, and EBS for minutes, under $0.02.
Expected total **about $1.0**.
Worst case: the TTL at its minimum of 271 min plus the watchdog's 40-min destroy allowance, 5.2 h, **about $1.92**, plus data, **about $2.1**.

**Price records were not refreshed when this registration was first written.**
The AWS SSO session for `gpu-lab` and `gpu-lab-ro` had expired then (2026-12-09), so no read-only pricing or describe call could be made.
So the session makes both reads itself before it arms anything (stop rule 6), keeps the answers in `boundary/prices-t3-large.json` and `boundary/vpc-cni-schema.json`, and refuses on a price above $0.15/h, a schema without either key, or an answer it cannot read.
Both gates were then run against AWS itself on 2026-12-09, after the SSO session was renewed and before any launch.
The price gate read one On-Demand t3.large price in Seoul, $0.104/h, the same as the 2026-08-27 record.
The schema gate refused the real answer: the schema keeps its fields under `definitions` and points at them with `$ref`, and the stub had a flat shape nobody had seen.
Both keys are in the real schema, at `definitions/VpcCni/properties/enableNetworkPolicy` and `definitions/Env/properties/NETWORK_POLICY_ENFORCING_MODE` (enum `standard`, `strict`).
The gate now resolves `$ref`, and its tests serve AWS's own answer, kept in `hack/test/fixtures/vpc-cni-v1.22.4-eksbuild.3-configuration.json`, with one key removed for each refusal case.

## What only EKS can show

These were not and could not be verified on kind, and each is caught by a check rather than assumed:

- that strict mode leaves a Pod no policy selects cut off indefinitely, rather than only until policies are first programmed (the bare probes);
- that the VPC CNI applies egress rules to Service ClusterIPs, so `allow-dns` lets tenants resolve through the `kube-dns` Service and the engine Service records behave as the Pod-IP ones (`dns`, `n-*-svc`);
- that a Pod selected only by egress policies is open for ingress under strict mode, as Kubernetes semantics say, which the `@without-*` removals depend on;
- how long the agent takes to program a deleted or restored policy (`TB_NP_SETTLE`, 30 s by default on EKS; too short shows as a removal or restore that FAILs, never as a pass);
- that the `aws-node` image tag is the add-on's build exactly (`v1.22.4-eksbuild.3`, as earlier sessions' nodes recorded it), which the provenance check requires;
- that the node agent container is named `aws-eks-nodeagent`, as the upstream chart names it; the collector was tested on a DaemonSet reconstructed from that chart, and the run keeps the real one as `aws-node.json`;
- what strict mode does to a Pod whose ingress policies are removed while egress-only policies still select it: the troubleshooting page says that since VPC CNI 1.19.3, in strict mode, "once policies are removed, the pod will fall back to the default deny state", and it does not say whether that applies per direction, which decides the `@without-both` removals;
- that the strict-mode re-plan changes only the add-on (stop rule 1).

## Rerun and rescoring

```
AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes STUDY=e2e TENANT_BOUNDARY=yes TTL_MINUTES=271 hack/eks-gitops-session.sh
python3 hack/tenant-boundary/check.py <EXDIR>/boundary/lab
python3 hack/tenant-boundary/attacks_check.py <EXDIR>/boundary/attacks
```

The kind path is unchanged in what it claims: `hack/tenant-boundary/run.sh <dir>` and `attacks.sh <dir>` still build their own kind cluster with Calico when `TB_PLATFORM` is unset.

## Amendment, 2026-12-31: what the four failed removals were, and what a later run must show

Written before any rerun.
The registration above, and the FAIL of the run it governed, stand as they are.

### Causes

| record | cause | evidence |
|---|---|---|
| `n-attacker-to-b-engine-pod@without-a-egress`, `n-attacker-to-b-engine-pod@without-both`, `n-attacker-to-b-engine-svc@without-both` | a defect of the policy agent that VPC CNI `v1.22.4` ships | below |
| `n-attacker-to-a-engine-pod@without-both` | the removal also deleted `allow-monitoring`, the last policy that selected the attacker, and strict mode denies a Pod that no policy selects | the strict-mode probe `eks-strict-bare-egress` of the same run |

When the last egress policy of a Pod is deleted while an ingress policy still selects it, Kubernetes says its egress is open again.
Policy agent v1.4.0 leaves that egress closed, DNS included ([aws-network-policy-agent#591](https://github.com/aws/aws-network-policy-agent/issues/591)), and v1.4.1 opens it ([#598](https://github.com/aws/aws-network-policy-agent/pull/598)).
The contract run of 2026-12-13 observed the same thing on a Pod of its own: with only an ingress policy it reached the witness (`dir-ingress-only-egress`), and after an egress policy was added and deleted it did not (`dir-after-egress-removal`).
In none of the four did an attack get through; each one failed to show that a removed policy had been needed.
The defect matters beyond the suite, because deleting a tenant's last egress policy would have cut that tenant's Pods off.

### Changes for a run that starts on or after 2026-12-31

- The registered VPC CNI build is `v1.23.4-eksbuild.3`, in `eks.tf`, the schema gate and the scorer; an earlier run is still scored against `v1.22.4-eksbuild.3`.
- Every network removal has a control: `np-witness` reaches the same engine, or the attacker reaches the witness, before the attack is probed.
- `n-attacker-dns@without-both` looks the Service name up on its own, so a failed lookup is not read as a refused connection.
- After the deletions, one policy that allows all egress is added for the attacker, and the attacks are probed again (`@opened-both`).
  Kubernetes makes no difference between the two, so if only the added policy lets the attack through, the deletion was not carried out.
- The removal of A's engine ingress policies is probed with that policy in place, so it tests the engine's isolation and not the strict-mode default.
- With the attacker's egress open and B's policies restored, `n-attacker-to-b-engine-pod@opened-egress` must still be blocked, which shows B's side alone without deleting anything of A's.
- Beside the records, `cni/` keeps the policies, the `PolicyEndpoint` objects and the attacker's eBPF maps at each step; they decide nothing.

No earlier rule is relaxed: the four deletion records stay registered with the same expectation, and a complete run has 96 scored records instead of 92.

### Expected, and what would refute the cause

On `v1.23.4-eksbuild.3` the three deletion records open, and so do the `@opened-both` ones.
The diagnosis is refuted if a deletion record stays blocked on that build, or if the attacker's own egress policy opens nothing.
