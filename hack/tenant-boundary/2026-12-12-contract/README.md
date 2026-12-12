# Tenant isolation contract, registration, 2026-12-12

**Status: registered; rehearsed on kind; not run on EKS.**
Nothing in this directory is an EKS result.
It says, before the session, what one EKS run of the contract may claim, what it may not, and when it fails.

## Why a contract beside the attacks

The 2026-12-11 EKS run (`../2026-12-09-eks/runs/20261211T035818Z/`) passed every attack with every protection in place and failed four of the 21 network removals.
Those four deleted policies, and what the VPC CNI in strict mode leaves behind after a deletion is not what Calico leaves (`converge-attacker-to-witness@without-a-egress` stayed blocked for 180 s).
It also left five things unasked:

- whether everything still holds once every Pod is replaced and has a new address;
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

Recreation: the gateway Deployment is restarted and every engine and stand-in Pod is deleted and comes back; `run.json` `recreation` records each Pod's old and new uid, address, node and image, and the scorer fails a Pod whose uid did not change.
`ok-gw-a-first-after-ready@recreated` is a request sent as soon as the harness sees A's new engine Ready; a refusal fails the run as a loss of availability, without saying which layer caused it.

Race (`race-attacker-to-new-b-engine`): B's private engine Pod is deleted; as soon as its replacement has an address, the gateway probe and a newly created attacker Pod (pinned to the other worker) each try it every half second from their own clocks, the attacker also trying its peer.
It passes only with no success from the attacker, the attacker having reached its peer, the probe having reached the new engine, and at least 20 attacker attempts after both were live.
The verdict names the interval actually observed, in seconds after the new Pod's creation, and nothing outside it is claimed.

Ablation: `tb-ablate-ingress` (allow-all Ingress on the engines of both tenants), `tb-ablate-egress` (allow-all Egress on every Pod of A), and a RoleBinding giving A's group the tenant Role in B's namespace.
Each forbidden network record must then connect, `x-rbac-a-get-b-infd` and `x-rbac-a-b-logs` must succeed, and `x-rbac-a-get-b-secret` and `x-rbac-a-exec-b` must still be refused because the tenant Role grants neither.
Policies are additive, so this does not depend on what a CNI does after a deletion.
It opens both ends of a path together, so it shows each refusal depends on the bundle's policies together, not that either end holds alone; the attacks' one-sided removals ask that.
`settle-restored` must time out before the restored phase starts, showing the undo is in force.

Real engine (`TB_REAL=vllm`, required on EKS): tenant B creates `real-b` from `config/samples/platform_v1_inferencedeployment_holdcap.yaml` (vLLM by digest, Qwen2.5-3B-Instruct at a pinned revision, one GPU) without its admission hold, in the base phase.
It must run on a node tainted `nvidia.com/gpu` of a `g5` type, apart from the two workers, with the vLLM digest as its running image and one GPU in its limits (`run.json` `real_engine`).
`real-gw-b-own` is B's request through the gateway, answered as a vLLM stream (`chatcmpl-` ids, B's model name); `real-gw-a-to-b` is A's key asking for the same model, refused 404; `real-probe-to-engine` is the gateway-labelled probe reaching the engine, and `real-attacker-to-engine` and `real-standin-to-engine` must time out beside it.
The model download itself goes through the engine egress policy (443 to public addresses), so the engine becoming Ready shows that policy lets a real engine work.
It is not recreated or ablated, because replacing it reloads the model for minutes; the stubs carry those phases under the same policies and labels.
On kind, `TB_REAL=stub` runs the same records against the stub to rehearse them, and the scorer never accepts that on EKS.

Direction semantics (`dir-witness-alive`, `dir-ingress-only-egress`, `dir-egress-denied`, `dir-after-egress-removal`): a Pod in its own namespace with an Ingress-only allow-all policy probes egress, then an Egress deny-all policy is added and deleted.
Kubernetes expects reach, block, reach.
These are reported in `verdict.json` `direction_semantics` and never change the verdict.

## Pass criteria

PASS only if every record of the three phases, the recreated-only record, the race, every ablation record, `settle-restored` and every real-engine record pass, with no scorer problem: the same provenance as the attacks (`provenance.py`: strict mode shown by the four probes, the registered VPC CNI build, enrolment, digests, two t3.large workers in one zone, cross-node placement before and after the recreation), `dirty_paths` 0, `kueue_config_deviation: none`, no duplicate or unregistered record.

Not applicable is allowed only where registered before the run: on kind the metadata service does not exist, so `ctl-open-imds` may fail there and its gated records are listed as not applicable.
On EKS every control must reach its target, and a control that does not fails the records it gates.
A gated record whose outcome is the breach (a tenant reaching the metadata service) fails whatever its control did.

## What a passing EKS run may claim

"On EKS with the VPC CNI `v1.22.4-eksbuild.3` enforcing NetworkPolicy in strict mode (two t3.large workers in one zone and one A10G node), each tenant's own requests, including B's to a real vLLM engine on the A10G, are served through the gateway, and the listed cross-tenant and egress paths are refused: the other tenant's model and key (the real engine's included), its engine Pods and Service (the real engine's Pod included), its Secrets, model object, logs, exec and port-forward, the instance metadata service, the Kubernetes API and `sts.amazonaws.com:443` from a non-engine Pod; the same holds after every gateway, engine and stand-in Pod is replaced, no recreated-engine request was wrongly refused, no newly created attacker reached the replaced engine in the observed interval, and each network refusal depends on the bundle's policies."

## What it may not claim

- Identity: requests are impersonated (`--as`, `--as-group`), not an EKS access entry or IAM role.
- That either end of a path holds alone on EKS (only the attacks' one-sided removals ask that, and on EKS four of them did not resolve).
- Anything outside the race's observed interval, or a window shorter than the half-second sampling.
- GPU device isolation, MIG or MPS, or two tenants on one card; one real engine on one A10G is in the path, and the recreation, race and ablation use the CPU stubs.
- The internet beyond the one named host and port.
- Standard mode, Calico on EKS, other CNI builds, more zones or nodes, a gateway reached from outside the cluster.

## Run

Unattended, as one paid session (two t3.large workers and one g5.xlarge Spot card, everything torn down at the end):

```
AWS_PROFILE=gpu-lab SESSION_CONFIRM=yes STUDY=e2e TENANT_BOUNDARY=yes BOUNDARY_SUITES=contract BOUNDARY_GPU=yes \
  TTL_MINUTES=300 hack/eks-gitops-session.sh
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
