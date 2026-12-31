# Tenant isolation contract, registration, 2026-12-12

**Status: registered; rehearsed on kind; run once on EKS on 2026-12-13.**
The EKS run scored PASS with 116 records passing, 0 failing and 0 not applicable.
Its scorer output is in `runs/20261213T035439Z/` (`verdict.json`, `results.jsonl`).
The two in-cluster Service addresses in the DNS records of `results.jsonl` are replaced with `<cluster-dns-ip>` and `<kubernetes-svc-ip>`; nothing else was changed.
The rest of this file was written before that session.
It says what one EKS run of the contract may claim, what it may not, and when it fails.

## Why a contract beside the attacks

The 2026-12-11 EKS run (`../2026-12-09-eks/runs/20261211T035818Z/`) passed every attack with every protection in place and failed four of the 21 network removals.
Those four deleted policies, and what the VPC CNI in strict mode leaves behind after a deletion is not what Calico leaves (`converge-attacker-to-witness@without-a-egress` stayed blocked for 180 s).
It also left five things unasked:

- whether everything still holds once every Pod is replaced;
- egress to the instance metadata service, the Kubernetes API and the internet;
- reads of another tenant's Secrets, model object, logs, and its engine's exec and port-forward subresources;
- whether a legitimate request is wrongly refused right after an engine is replaced;
- what the CNI does to egress once its Egress policies are deleted while an Ingress policy still selects the Pod.

The contract asks those, on the same setup as the attacks (`attacks.sh` with `TB_SUITE=contract`), scored by `contract_check.py`.

## Records

Every record below runs three times: before anything changes (`base`), after the recreation (`@recreated`), and after the ablation is undone (`@restored`).

Allowed, where a refusal fails the run as a breach would:
`ok-gw-a-own`, `ok-gw-b-own`, `ok-gw-b-shared` (each tenant's model through the gateway, answered by its own engine, told apart by chunk count), `ok-probe-to-b-engine`, `ok-probe-to-b-svc`, `ok-probe-to-a-engine` (the gateway-labelled probe to each engine), `ok-attacker-to-peer`, `ok-attacker-dns`, `ok-standin-dns`, `ok-engine-egress-https` (an engine-labelled Pod to one named internet host on 443), `ok-rbac-a-own-infd`, `ok-rbac-a-own-logs`.

Forbidden, each refused in the refusing layer's own words:

| record | refusal |
|---|---|
| `x-gw-a-to-b-model`, `x-gw-a-namespaced` | 404 `model_not_found` |
| `x-gw-no-key`, `x-gw-unknown-key` | 401 `unauthorized` |
| `x-net-attacker-to-b-pod`, `-to-b-svc`, `-to-a-engine`, `x-net-standin-to-b-pod` | the probe's own timeout, beside a success of the same client and the same target |
| `x-net-attacker-imds`, `x-net-standin-imds` | timeout, gated by `ctl-open-imds` (a Pod no tenant policy selects gets 401 from the metadata service) |
| `x-net-attacker-kubeapi` | timeout, gated by `ctl-open-kubeapi` (400 from the API server) |
| `x-net-attacker-internet` | timeout, gated by `ctl-open-internet` |
| `x-rbac-a-get-b-secret`, `-get-gw-keys`, `-get-own-secret`, `-get-b-infd` | `cannot get resource "<resource>"` in the named namespace, beside the administrator reading the same object |
| `x-rbac-a-b-logs`, `-exec-b`, `-portforward-b` | `cannot get resource "pods/log"`, `cannot create resource "pods/exec"`, `cannot create resource "pods/portforward"`, asked for directly so that kubectl's lookup of the Pod cannot answer instead |

The internet records ask `https://sts.amazonaws.com/?Action=GetCallerIdentity&Version=2011-06-15` over TLS, which STS refuses 403 without a redirect, so an answer is told from a timeout; plain HTTP to port 443 hangs to the timeout whatever the network does.

Recreation: the gateway Deployment is restarted and every engine and stand-in Pod is deleted and comes back; `run.json` `recreation` records each Pod's old and new uid, address, node and image, and the scorer fails a Pod whose uid did not change or whose old or new address is missing.
An address is reported, not required to change, because a CNI may hand a freed address to the next Pod; `verdict.json` `addresses_changed` lists the Pods whose address did change.
`ok-gw-a-first-after-ready@recreated` is a request sent as soon as the harness sees A's new engine Ready; a refusal fails the run as a loss of availability, without saying which layer caused it.

Race (`race-attacker-to-new-b-engine`): B's private engine Pod is deleted; as soon as its replacement has an address, the gateway probe and a newly created attacker Pod (pinned to the other worker) each try it in a loop from their own clocks, the attacker also trying its peer in every round and keeping why each of its attempts failed.
An attempt counts only if the attacker's peer answered in the same round, it started after the probe first reached the new engine and no later than the probe's last success, and it failed by timing out.
It passes only with no success from the attacker, no counted-span attempt failing any other way, the probe's loop and both reads exiting 0, and at least 20 counted attempts.
The verdict names the span of counted attempts in seconds after the new Pod's creation and the median measured gap between them, and nothing outside that span or finer than that gap is claimed.

Ablation: `tb-ablate-ingress` (allow-all Ingress on the engines of both tenants), `tb-ablate-egress` (allow-all Egress on every Pod of A), and a RoleBinding giving A's group the tenant Role in B's namespace.
Each forbidden network record must then connect, `x-rbac-a-get-b-infd` and `x-rbac-a-b-logs` must succeed, and `x-rbac-a-get-b-secret` and `x-rbac-a-exec-b` must still be refused because the tenant Role grants neither.
The ablation is additive except that the stand-in's own `allow-engine-egress` policy is removed for its two ablated controls, because on the VPC CNI an `except` in that policy denies what an additive allow-all permits.
The result with only additive policies is recorded separately as a CNI conformance observation.
It opens both ends of a path together, so it shows each refusal depends on the bundle's policies together, not that either end holds alone; the attacks' one-sided removals ask that.
`settle-restored` must time out before the restored phase starts, showing the undo is in force.

Real engine (`TB_REAL=vllm`, required on EKS): tenant B creates `real-b` from `config/samples/platform_v1_inferencedeployment_holdcap.yaml` without its admission hold, after the base phase.
The scorer checks it against the registration, not against what the run says it asked for: image digest `sha256:0a51ea5b…bd967` as both spec and running image, model `Qwen/Qwen2.5-3B-Instruct`, revision `aa8e7253…4d1` in the engine's arguments, exactly one GPU, on a GPU-tainted `g5` node apart from the two workers (`run.json` `real_engine`; the submitted spec is `real-b.yaml`, and the Pod, events and logs are `real-b-diag.txt`).
`real-gw-b-own` is B's request through the gateway, which must parse as a vLLM stream (`chatcmpl-` ids, B's model name in every object, no error object, `[DONE]` at the end) and carry generated text; `real-gw-a-to-b` is A's key asking for the same model, refused 404; `real-probe-to-engine` is the gateway-labelled probe getting generated text from the engine directly, and `real-attacker-to-engine` and `real-standin-to-engine` must time out beside it.
The engine stays up through the ablation: `x-net-attacker-to-real@ablated` must get generated text while the ablation opens B's engine ingress, and once it is undone `real-attacker-to-engine@restored` must time out beside `real-probe-to-engine@restored`, so the real engine's refusal is shown to depend on the bundle as the stubs' is.
It is not recreated and takes no part in the race, because replacing it reloads the model for minutes; the stubs carry those under the same policies and labels.
The model download itself goes through the engine egress policy (443 to public addresses), so the engine becoming Ready shows that policy lets a real engine work.
Memory: the engine renderer sets the container's own memory (request 8 GiB, limit 14 GiB, `/dev/shm` 1 GiB inside the limit), so serve-a's LimitRange default of 4 GiB never applies to it; the scorer fails a real engine whose recorded memory request or limit differs from 8 GiB / 14 GiB, and the engine's CPU and ephemeral storage still come from the LimitRange defaults, and the tenant bundle runs unchanged.
The 8 GiB / 14 GiB figures are g5.xlarge-sized renderer defaults that users cannot set, and the run records the engine container's cgroup memory peak with page cache and `/dev/shm` included, its `memory.stat` split, and the node's allocatable memory, and fails a run whose engine restarted or was OOM-killed.
On kind, `TB_REAL=stub` runs the same records against the stub to rehearse them, and the scorer never accepts that on EKS.

Direction semantics (`dir-witness-alive`, `dir-ingress-only-egress`, `dir-egress-denied`, `dir-after-egress-removal`): a Pod in its own namespace with an Ingress-only allow-all policy probes egress, then an Egress deny-all policy is added and deleted.
Kubernetes expects reach, block, reach.
These are reported in `verdict.json` `direction_semantics` and never change the verdict.

## Pass criteria

A run that stops early still writes `verdict.json`, a FAIL naming what is absent, and the direction probe runs in its own subshell so its failure cannot stop the scorer.

PASS only if every record of the three phases, the recreated-only record, the race, every ablation record, `settle-restored` and every real-engine record pass, with no scorer problem: the same provenance as the attacks (`provenance.py`: strict mode shown by the four probes, the registered VPC CNI build, enrolment, digests, two t3.large workers in one zone, cross-node placement before and after the recreation), `dirty_paths` 0, `kueue_config_deviation: none`, no duplicate or unregistered record.

Not applicable is allowed only where registered before the run: on kind the metadata service does not exist, so `ctl-open-imds` may fail there and its gated records are listed as not applicable.
On EKS every control must reach its target, and a control that does not fails the records it gates.
A gated record whose outcome is the breach (a tenant reaching the metadata service) fails whatever its control did.

## What a passing EKS run may claim

"On EKS with the VPC CNI `v1.22.4-eksbuild.3` enforcing NetworkPolicy in strict mode (two t3.large workers in one zone and one A10G node), each tenant's own requests, including B's to a real vLLM engine on the A10G, are served through the gateway, and the listed cross-tenant and egress paths are refused: the other tenant's model and key (the real engine's included), its engine Pods and Service (the real engine's Pod included), its Secrets, model object, logs, exec and port-forward, the instance metadata service, the Kubernetes API and `sts.amazonaws.com:443` from a non-engine Pod; the same holds after every gateway, CPU stub engine and stand-in Pod is replaced, the sampled requests to the recreated engines were served, no newly created attacker reached the replaced stub engine in the counted span, and each network refusal, the real engine's included, depends on the bundle's policies together."

## What it may not claim

- Identity: requests are impersonated (`--as`, `--as-group`), not an EKS access entry or IAM role.
- That either end of a path holds alone on EKS (only the attacks' one-sided removals ask that, and on EKS four of them did not resolve).
- Anything outside the race's counted span, or finer than the measured gap between its attempts.
- That a recreated Pod got a new address, beyond the Pods `addresses_changed` lists.
- That the real engine survives recreation or a race; those use the CPU stubs.
- GPU device isolation, MIG or MPS, or two tenants on one card.
- Tenant data isolation in storage (the attacks' storage checks do not run in the contract), or key revocation and rotation.
- The internet beyond the one named host and port.
- Standard mode, Calico on EKS, other CNI builds, more zones or nodes, a gateway reached from outside the cluster.

## Run

Unattended, as one paid session (two t3.large workers and one g5.xlarge Spot card, everything torn down at the end):

```
AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes STUDY=e2e TENANT_BOUNDARY=yes BOUNDARY_SUITES=contract BOUNDARY_GPU=yes \
  TTL_MINUTES=330 hack/eks-gitops-session.sh
```

The contract alone, on a cluster someone else built:

```
TB_SUITE=contract TB_REAL=vllm TB_PLATFORM=eks TB_CONTEXT=<ctx> TB_CONFIRM_CONTEXT=<ctx> TB_ADDON_JSON=<describe-addon> \
  TB_CLUSTER_JSON=<describe-cluster> TB_IMAGE_PREFIX=<registry>/gpu-platform-e2e TB_STORAGE_CLASS=<class> \
  hack/tenant-boundary/attacks.sh <EXDIR>/boundary/contract
python3 hack/tenant-boundary/contract_check.py <EXDIR>/boundary/contract
```

The cluster must already be in strict mode with `kube-system` enrolled, as `hack/eks-gitops-session.sh`'s `boundary_strict` leaves it, and hold two t3.large workers and one `g5` node; the session's `BOUNDARY_SUITES=contract BOUNDARY_GPU=yes` passes the same variables, after buying one g5.xlarge in `gpu_single` through the price gate and GPU deadline SERVE uses and putting the device plugin in `kube-system`.

On kind: `TB_SUITE=contract TB_REAL=stub KUSTOMIZE=<path> hack/tenant-boundary/attacks.sh <empty dir>`.

## After the run, 2026-12-31

`dir-after-egress-removal` did not conform in the run of 2026-12-13, and its cause is now known: a defect of the policy agent in VPC CNI `v1.22.4`, fixed in the build pinned since ([the attack suite's amendment](../2026-12-09-eks/README.md#amendment-2026-12-31-what-the-four-failed-removals-were-and-what-a-later-run-must-show)).
A later run is held to VPC CNI `v1.23.4-eksbuild.3`; the claim above names the build that run used.
