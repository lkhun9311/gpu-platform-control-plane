"""What a tenant-boundary run must show about the cluster it ran on, shared by check.py and attacks_check.py.

A NetworkPolicy does nothing on a CNI that does not enforce it, and nothing errors, so a blocked connection says
something about isolation only when the run also shows which CNI enforced it, at which version and in which mode.
On kind that is the pinned Calico manifest, as before.
On EKS it is the VPC CNI with its network policy agent on and in strict mode, read twice: from the EKS add-on API and from
the aws-node DaemonSet the nodes actually run, because the add-on's configuration is a request and the DaemonSet is
what was applied.
Strict mode is also shown at work: a Pod in a namespace with no policy must be unreachable and unable to send, beside
a control in an enrolled namespace that connects, because a mode that only reads "strict" in a manifest proves nothing.
"""
import re

# The four records the EKS strict-mode probe writes, in check.py's shape: (kind, argument, needs).
STRICT_PROBES = {
    "eks-strict-control": ("reached", "openb", ()),
    "eks-strict-bare-local": ("reached", "bare", ()),
    "eks-strict-bare-ingress": ("blocked", None, ("eks-strict-control", "eks-strict-bare-local")),
    "eks-strict-bare-egress": ("blocked", None, ("eks-strict-control", "eks-strict-bare-local")),
}

# The tenant namespaces a run attacks; an allow-all policy there would void every network check.
TENANT_NAMESPACES = {"train-a", "serve-a"}
# The add-on build infra/aws/cluster/eks.tf pins and the registration scopes the claim to; a test holds the two equal.
# Its policy agent carries aws-network-policy-agent#598, without which a Pod stays cut off after its last egress policy is deleted.
REGISTERED_VPC_CNI = "v1.23.4-eksbuild.3"
# A run is held to the build that was registered when it started, so an archived run keeps its verdict.
EARLIER_VPC_CNI = "v1.22.4-eksbuild.3"
VPC_CNI_SINCE = "2026-12-31"
# The worker type the session pins and its launch gate prices (hack/lib/boundary-gates.sh).
REGISTERED_INSTANCE_TYPE = "t3.large"
# The engines attacks.sh deploys, each of which must show the pushed stub engine digest.
ENGINES = ("shared-a", "shared-b", "private-b")
DIGEST = re.compile(r"@sha256:[0-9a-f]{64}$")


def probe_timed_out(rc, err):
    """Whether a blocked connection is the probe's own client timing out inside the Pod.

    busybox wget prints "download timed out" and exits 1, and kubectl exec relays that status as "command terminated
    with exit code 1".
    A kubectl transport failure can also say "timed out", but then the probe never ran, so it is not a denial.
    """
    return rc == 1 and "wget: download timed out" in err and "command terminated with exit code 1" in err


def judge_probe(kind, arg, rec):
    rc, out, err = rec["exit"], rec["stdout"], rec["stderr"]
    if kind == "reached":
        if rc != 0:
            return False, f"exit {rc}: {err.strip()[:200]}"
        ok = out.strip() == arg
        return ok, (f"{arg} answered" if ok else f"something other than {arg} answered: {out.strip()[:80]!r}")
    if kind == "blocked":
        if rc == 0:
            return False, "the connection succeeded"
        ok = probe_timed_out(rc, err)
        return ok, ("timed out" if ok else f"failed without the probe's own timeout: {err.strip()[:200]}")
    raise ValueError(kind)


def score_strict_probes(records):
    """Each probe's (pass, observed), with a blocked probe failed when its controls did not succeed."""
    results = {}
    for pid, (kind, arg, _) in STRICT_PROBES.items():
        results[pid] = judge_probe(kind, arg, records[pid]) if pid in records else (False, "absent: the run recorded nothing for it")
    for pid, (_, _, needs) in STRICT_PROBES.items():
        failed = [n for n in needs if not results[n][0]]
        if failed and results[pid][0]:
            results[pid] = (False, f"{results[pid][1]}, but it means nothing without {', '.join(failed)}")
    return results


def eks_cni_problems(facts, started=None):
    """Problems with the VPC CNI facts run.json carries; empty when the CNI enforced policies in strict mode.

    started is the run's own start time, and without one the run is held to the build registered now.
    """
    registered = EARLIER_VPC_CNI if started and str(started) < VPC_CNI_SINCE else REGISTERED_VPC_CNI
    if not isinstance(facts, dict):
        return ["run.json carries no cni_facts for the VPC CNI"]
    p = []
    image_tag = (facts.get("vpc_cni_image") or "").rsplit(":", 1)[-1]
    addon = facts.get("vpc_cni_addon_version")
    # The claim names one build, so both sources must name exactly it, build suffix included.
    # Earlier sessions' nodes ran amazon-k8s-cni:v1.22.4-eksbuild.3 (hack/four-gpu/2026-10-29-run5), so the tag carries it.
    if addon != registered:
        p.append(f"the EKS add-on reports {addon!r}, not the registered {registered}")
    if image_tag != registered:
        p.append(f"the aws-node image runs {image_tag!r}, not the registered {registered}")
    # The add-on answer comes from the AWS API and the DaemonSet from the kubectl context, so both must name one cluster.
    if not facts.get("cluster_name") or facts.get("addon_cluster_name") != facts.get("cluster_name"):
        p.append(f"the add-on answer is for cluster {facts.get('addon_cluster_name')!r}, not {facts.get('cluster_name')!r}")
    if not facts.get("cluster_endpoint") or facts.get("context_server") != facts.get("cluster_endpoint"):
        p.append(f"the kubectl context addresses {facts.get('context_server')!r}, "
                 f"not the cluster's endpoint {facts.get('cluster_endpoint')!r}")
    if facts.get("addon_status") != "ACTIVE":
        p.append(f"the vpc-cni add-on is {facts.get('addon_status')!r}, not ACTIVE")
    cfg = facts.get("addon_configuration")
    if not isinstance(cfg, dict):
        p.append("the vpc-cni add-on's configuration was not recorded")
    else:
        if cfg.get("enableNetworkPolicy") != "true":
            p.append("the vpc-cni add-on's configuration does not set enableNetworkPolicy")
        if (cfg.get("env") or {}).get("NETWORK_POLICY_ENFORCING_MODE") != "strict":
            p.append("the vpc-cni add-on's configuration does not ask for strict mode")
    if facts.get("enforcing_mode") != "strict":
        p.append(f"the aws-node DaemonSet runs NETWORK_POLICY_ENFORCING_MODE={facts.get('enforcing_mode')!r}, not strict")
    if "--enable-network-policy=true" not in (facts.get("network_policy_agent_args") or []):
        p.append("the aws-network-policy-agent container does not run with --enable-network-policy=true")
    if not facts.get("network_policy_agent_image"):
        p.append("no aws-network-policy-agent container was recorded")
    rollout = facts.get("aws_node_rollout") or {}
    if not (rollout.get("generation_observed") and rollout.get("desired") and
            rollout.get("desired") == rollout.get("updated") == rollout.get("ready")):
        p.append(f"the aws-node DaemonSet had not finished rolling out: {rollout}")
    return p


def placement_problems(run, layout):
    """Problems with where the Pods ran: two distinct workers, each Pod on the one layout gives it, one zone."""
    p = []
    workers = run.get("workers")
    placement = run.get("placement")
    if not (isinstance(workers, list) and len(workers) == 2 and len(set(workers)) == 2):
        return [f"run.json names {workers!r} as workers, not two distinct nodes"]
    if not isinstance(placement, dict):
        return ["run.json records no placement"]
    side = {"A": workers[0], "B": workers[1]}
    p += stray_problems(placement, workers)
    for pod, want in layout.items():
        got = placement.get(pod)
        if got != side[want]:
            p.append(f"{pod} ran on {got!r}, not worker {want} ({side[want]})")
    p += zone_problems(run, workers)
    return p


def cross_node_problems(run, pairs):
    """Problems with Pod pairs that must have run on different nodes, for a layout the scheduler chose in part."""
    workers = run.get("workers")
    placement = run.get("placement")
    if not (isinstance(workers, list) and len(workers) == 2 and len(set(workers)) == 2):
        return [f"run.json names {workers!r} as workers, not two distinct nodes"]
    if not isinstance(placement, dict):
        return ["run.json records no placement"]
    p = stray_problems(placement, workers)
    for a, b in pairs:
        if not placement.get(a) or not placement.get(b):
            p.append(f"no placement recorded for {a} or {b}")
        elif placement[a] == placement[b]:
            p.append(f"{a} and {b} both ran on {placement[a]}, so the check between them did not cross nodes")
    p += zone_problems(run, workers)
    return p


def stray_problems(placement, workers):
    """A Pod on a third node would make the two-worker claim false however the pairs came out."""
    return [f"{pod} ran on {node!r}, which is neither recorded worker" for pod, node in sorted(placement.items())
            if node not in workers]


def zone_problems(run, workers):
    """On EKS the run claims one availability zone and the priced instance type; kind has neither label."""
    if run.get("platform") != "eks":
        return []
    facts = run.get("node_facts") or {}
    zones = {facts.get(w, {}).get("zone") for w in workers}
    p = []
    if len(workers) != 2 or len(zones) != 1 or None in zones:
        p.append(f"the workers {workers} are not in one recorded zone: {sorted(map(str, zones))}")
    # The session's launch gate priced this type, so a worker of any other was not the configuration it approved.
    for w in workers:
        if facts.get(w, {}).get("instance_type") != REGISTERED_INSTANCE_TYPE:
            p.append(f"worker {w} is {facts.get(w, {}).get('instance_type')!r}, not the priced {REGISTERED_INSTANCE_TYPE}")
    return p


def enrolment_problems(run):
    enrolled = run.get("enrolled_namespaces")
    if not isinstance(enrolled, list) or not enrolled:
        return ["run.json names no namespace enrolled with an allow-all policy, which strict mode needs for DNS"]
    p = []
    for ns in sorted(set(enrolled) & TENANT_NAMESPACES):
        p.append(f"tenant namespace {ns} was enrolled with an allow-all policy, which voids its isolation")
    if "kube-system" not in enrolled:
        p.append("kube-system was not enrolled, so strict mode left CoreDNS without a policy")
    return p


def network_problems(run, records):
    """Problems with run.json's account of the network the checks ran on, and the strict probes' results.

    Returns (problems, probe results); probe results are empty on kind.
    """
    platform = run.get("platform", "kind")
    if platform == "kind":
        if run.get("cni") != "calico" or not run.get("calico_manifest_sha256"):
            return ["run.json names no pinned enforcing CNI"], {}
        return [], {}
    if platform != "eks":
        return [f"run.json names platform {platform!r}, which is neither kind nor eks"], {}
    p = []
    if run.get("cni") != "aws-vpc-cni":
        p.append(f"run.json names CNI {run.get('cni')!r} on EKS, not aws-vpc-cni")
    p += eks_cni_problems(run.get("cni_facts"), run.get("started"))
    p += enrolment_problems(run)
    probes = score_strict_probes(records)
    for pid, (ok, why) in probes.items():
        if not ok:
            p.append(f"strict mode was not shown at work: {pid}: {why}")
    return p, probes


def image_problems(run, roles):
    """On EKS every image is pulled by digest from the session's registry, and every Pod of a role ran that digest."""
    if run.get("platform", "kind") != "eks":
        return []
    images = run.get("images") or {}
    running = run.get("running_images") or {}
    p = []
    for role in roles:
        ref = images.get(role, "")
        if not DIGEST.search(ref):
            p.append(f"the {role} image {ref!r} is not named by digest")
            continue
        digest = ref.rsplit("@", 1)[-1]
        seen = running.get(role)
        # The stub engine runs as three engines, and each must show the digest; one matching Pod would hide two missing.
        if role == "stub_engine":
            groups = {e: seen.get(e) if isinstance(seen, dict) else None for e in ENGINES}
        else:
            groups = {role: seen}
        for name, ids in groups.items():
            if not ids:
                p.append(f"no running {name} Pod's image was recorded")
            for i in ids or []:
                if not i.endswith(digest):
                    p.append(f"a {name} Pod ran {i!r}, not {digest}")
    return p
