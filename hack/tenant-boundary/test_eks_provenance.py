"""The EKS half of the tenant-boundary scorers: check.py and attacks_check.py, through provenance.py.

Each fixture is an archived kind run re-labelled as the EKS run the session would record, with every new field set to
what a good run shows, so a test changes one field and sees the run refused for that field's reason.
The archived kind runs themselves must still score as they did, which hack/test/check-tenant-boundary.sh also checks
for the lab.
"""
import importlib.util
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
LAB_RUN = os.path.join(HERE, "2026-11-07-run1")
ATTACK_RUN = os.path.join(HERE, "2026-12-04-attacks")
WORKERS = ["ip-10-0-1-11.ap-northeast-2.compute.internal", "ip-10-0-1-12.ap-northeast-2.compute.internal"]
DIGEST = "sha256:" + "a" * 64
PREFIX = "111122223333.dkr.ecr.ap-northeast-2.amazonaws.com/gpu-platform-e2e"
ENDPOINT = "https://0123456789ABCDEF.gr7.ap-northeast-2.eks.amazonaws.com"


def load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(HERE, name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


provenance = load("provenance")
cni_facts = load("cni_facts")


def good_cni_facts():
    return {
        "vpc_cni_image": "602401143452.dkr.ecr.ap-northeast-2.amazonaws.com/amazon-k8s-cni:v1.22.4-eksbuild.3",
        "vpc_cni_addon_version": "v1.22.4-eksbuild.3",
        "addon_status": "ACTIVE",
        "addon_configuration": {"enableNetworkPolicy": "true", "env": {"NETWORK_POLICY_ENFORCING_MODE": "strict"}},
        "enforcing_mode": "strict",
        "network_policy_agent_image": "602401143452.dkr.ecr.ap-northeast-2.amazonaws.com/amazon/aws-network-policy-agent:v1.3.4-eksbuild.1",
        "network_policy_agent_args": ["--enable-ipv6=false", "--enable-network-policy=true"],
        "aws_node_rollout": {"desired": 2, "updated": 2, "ready": 2, "generation_observed": True},
        "addon_cluster_name": "gpu-platform",
        "cluster_name": "gpu-platform",
        "cluster_endpoint": ENDPOINT,
        "context_server": ENDPOINT,
    }


def chart_daemonset(agent_container="aws-eks-nodeagent", mode="strict"):
    """aws-node as charts/aws-vpc-cni/templates/daemonset.yaml renders it with the node agent enabled.

    Reconstructed from the chart template in aws/amazon-vpc-cni-k8s, not captured from a cluster: no archive in this
    repository holds an aws-node DaemonSet, and the EKS session keeps the real one beside the run as aws-node.json.
    """
    return {
        "metadata": {"name": "aws-node", "namespace": "kube-system", "generation": 3},
        "spec": {"template": {"spec": {"containers": [
            {"name": "aws-node",
             "image": "602401143452.dkr.ecr.ap-northeast-2.amazonaws.com/amazon-k8s-cni:v1.22.4-eksbuild.3",
             "env": [{"name": "ADDITIONAL_ENI_TAGS", "value": "{}"}, {"name": "NETWORK_POLICY_ENFORCING_MODE", "value": mode},
                     {"name": "MY_NODE_NAME", "valueFrom": {"fieldRef": {"fieldPath": "spec.nodeName"}}}]},
            {"name": agent_container,
             "image": "602401143452.dkr.ecr.ap-northeast-2.amazonaws.com/amazon/aws-network-policy-agent:v1.3.4-eksbuild.1",
             "args": ["--enable-ipv6=false", "--enable-network-policy=true", "--enable-cloudwatch-logs=false",
                      "--enable-policy-event-logs=false", "--log-file=/var/log/aws-routed-eni/network-policy-agent.log",
                      "--metrics-bind-addr=:8162", "--health-probe-bind-addr=:8163", "--conntrack-cache-cleanup-period=300"]},
        ]}}},
        "status": {"desiredNumberScheduled": 2, "updatedNumberScheduled": 2, "numberReady": 2, "observedGeneration": 3},
    }


ADDON = {"addon": {"addonName": "vpc-cni", "clusterName": "gpu-platform", "status": "ACTIVE",
                   "addonVersion": "v1.22.4-eksbuild.3",
                   "configurationValues": '{"enableNetworkPolicy":"true","env":{"NETWORK_POLICY_ENFORCING_MODE":"strict"}}'}}
CLUSTER = {"cluster": {"name": "gpu-platform", "endpoint": ENDPOINT}}


def probe(pid, exit_, out="", err=""):
    return {"id": pid, "exit": exit_, "stdout": out, "stderr": err}


def good_probes():
    timeout = "wget: download timed out\ncommand terminated with exit code 1\n"
    return [
        probe("eks-strict-control", 0, "openb\n"),
        probe("eks-strict-bare-local", 0, "bare\n"),
        probe("eks-strict-bare-ingress", 1, err=timeout),
        probe("eks-strict-bare-egress", 1, err=timeout),
    ]


TIMEOUT = "wget: download timed out\ncommand terminated with exit code 1\n"
MODEL_B = 'data: {"model":"model-b"}\n'


def good_convergence():
    """Each one-sided removal's control: blocked while both sides stood, through once the removal was in force."""
    return [
        probe("converge-witness-to-b-engine-pod", 1, err=TIMEOUT),
        probe("converge-attacker-to-witness", 1, err=TIMEOUT),
        probe("converge-witness-to-b-engine-pod@without-b-ingress", 0, MODEL_B),
        probe("converge-attacker-to-witness@without-a-egress", 0, "np-witness\n"),
    ]


MODEL_A = 'data: {"model":"shared"}\n'


def second_protocol(fx):
    """The controls and the opened records that a run has recorded since 2026-12-31, all as they must be."""
    fx.run["removal_protocol"] = 2
    fx.records += [
        probe("converge-witness-to-a-engine-pod", 1, err=TIMEOUT),
        probe("converge-witness-to-b-engine-pod@without-both", 0, MODEL_B),
        probe("converge-witness-to-a-engine-pod@without-both", 0, MODEL_A),
        probe("n-attacker-dns@without-both", 0, "Name: private-b.serve-a.svc.cluster.local\n"),
        probe("converge-attacker-to-witness@opened-both", 0, "np-witness\n"),
        probe("n-attacker-to-b-engine-pod@opened-both", 0, MODEL_B),
        probe("n-attacker-to-b-engine-svc@opened-both", 0, MODEL_B),
        probe("converge-witness-to-b-engine-pod@opened-egress", 1, err=TIMEOUT),
        probe("converge-attacker-to-witness@opened-egress", 0, "np-witness\n"),
        probe("n-attacker-to-b-engine-pod@opened-egress", 1, err=TIMEOUT),
    ]


def eks_common(run):
    run.update({
        "platform": "eks",
        # The archived kind runs carry their own start; a fixture without one is an EKS run of the first registration.
        "started": run.get("started", "2026-12-11T04:38:08Z"),
        "cluster": "gpu-platform",
        "cni": "aws-vpc-cni",
        "cni_facts": good_cni_facts(),
        "workers": list(WORKERS),
        "node_facts": {w: {"zone": "ap-northeast-2a", "instance_type": "t3.large", "nodegroup": "cpu"} for w in WORKERS},
        "enrolled_namespaces": ["kube-system", "gpu-platform-control-plane-system", "monitoring", "tb-strict-open"],
    })
    for k in ("calico_version", "calico_manifest_sha256", "node_image", "kind"):
        run.pop(k, None)
    return run


class Fixture:
    def __init__(self, src, scorer):
        self.dir = tempfile.mkdtemp()
        shutil.rmtree(self.dir)
        shutil.copytree(src, self.dir)
        os.remove(os.path.join(self.dir, "verdict.json"))
        self.scorer = os.path.join(HERE, scorer)
        with open(os.path.join(self.dir, "run.json")) as f:
            self.run = json.load(f)
        with open(os.path.join(self.dir, "results.jsonl")) as f:
            self.records = [json.loads(line) for line in f]

    def write(self):
        with open(os.path.join(self.dir, "run.json"), "w") as f:
            json.dump(self.run, f)
        with open(os.path.join(self.dir, "results.jsonl"), "w") as f:
            for r in self.records:
                f.write(json.dumps(r) + "\n")

    def record(self, rid):
        hits = [r for r in self.records if r["id"] == rid]
        assert len(hits) == 1, rid
        return hits[0]

    def score(self):
        self.write()
        p = subprocess.run([sys.executable, "-I", self.scorer, self.dir], capture_output=True, text=True)
        with open(os.path.join(self.dir, "verdict.json")) as f:
            verdict = json.load(f)
        return p.returncode, p.stdout, verdict

    def close(self):
        shutil.rmtree(self.dir, ignore_errors=True)


def lab_eks():
    fx = Fixture(LAB_RUN, "check.py")
    eks_common(fx.run)
    side = {"A": WORKERS[0], "B": WORKERS[1]}
    layout = {"rank-0": "A", "rank-1": "B", "engine-a": "A", "engine-b": "B", "gateway": "B", "prometheus": "A"}
    fx.run["placement"] = {pod: side[w] for pod, w in layout.items()}
    fx.records += good_probes()
    return fx


def attacks_eks():
    fx = Fixture(ATTACK_RUN, "attacks_check.py")
    eks_common(fx.run)
    fx.run["enrolled_namespaces"] = ["kube-system", "kueue-system", "gpu-platform-control-plane-system", "tb-strict-open"]
    fx.run["kueue_config_deviation"] = "none"
    fx.run["images"] = {r: f"{PREFIX}/{n}@{DIGEST}" for r, n in
                        (("controller", "controller"), ("gateway", "gateway"), ("stub_engine", "benchharness"))}
    fx.run["running_images"] = {r: [f"{PREFIX}/x@{DIGEST}"] for r in ("controller", "gateway")}
    fx.run["running_images"]["stub_engine"] = {e: [f"{PREFIX}/x@{DIGEST}"] for e in ("shared-a", "shared-b", "private-b")}
    fx.run["placement"] = {"attacker": WORKERS[0], "gateway-probe": WORKERS[0], "peer": WORKERS[1],
                           "private-b": WORKERS[1], "shared-b": WORKERS[0], "shared-a": WORKERS[1]}
    fx.records += good_probes() + good_convergence()
    return fx


class LabOnEks(unittest.TestCase):
    def setUp(self):
        self.fx = lab_eks()

    def tearDown(self):
        self.fx.close()

    def refused(self, words):
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)
        self.assertNotEqual(rc, 0)
        self.assertTrue(any(words in p for p in verdict["problems"]), f"no problem mentions {words!r}: {verdict['problems']}")

    def test_a_good_eks_run_passes_with_its_probes(self):
        rc, out, verdict = self.fx.score()
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), out)
        self.assertEqual(len(verdict["checks"]), 23)
        self.assertEqual([p["id"] for p in verdict["strict_probes"] if p["pass"]],
                         ["eks-strict-control", "eks-strict-bare-local", "eks-strict-bare-ingress", "eks-strict-bare-egress"])

    def test_standard_mode_on_the_nodes_is_refused(self):
        self.fx.run["cni_facts"]["enforcing_mode"] = None
        self.refused("NETWORK_POLICY_ENFORCING_MODE=None, not strict")

    def test_an_addon_configuration_without_strict_is_refused(self):
        self.fx.run["cni_facts"]["addon_configuration"] = {"enableNetworkPolicy": "true"}
        self.refused("does not ask for strict mode")

    def test_an_addon_configuration_without_enforcement_is_refused(self):
        self.fx.run["cni_facts"]["addon_configuration"]["enableNetworkPolicy"] = "false"
        self.refused("does not set enableNetworkPolicy")

    def test_an_agent_that_does_not_enforce_is_refused(self):
        self.fx.run["cni_facts"]["network_policy_agent_args"] = ["--enable-network-policy=false"]
        self.refused("--enable-network-policy=true")

    def test_no_agent_container_is_refused(self):
        self.fx.run["cni_facts"]["network_policy_agent_image"] = None
        self.refused("no aws-network-policy-agent container")

    def test_an_image_the_addon_does_not_name_is_refused(self):
        self.fx.run["cni_facts"]["vpc_cni_addon_version"] = "v1.21.0-eksbuild.1"
        self.refused("the EKS add-on reports 'v1.21.0-eksbuild.1'")

    def test_another_build_of_the_registered_version_is_refused(self):
        self.fx.run["cni_facts"]["vpc_cni_image"] = "x/amazon-k8s-cni:v1.22.4-eksbuild.10"
        self.refused("the aws-node image runs 'v1.22.4-eksbuild.10', not the registered v1.22.4-eksbuild.3")

    def test_an_unregistered_build_in_both_sources_is_refused(self):
        self.fx.run["cni_facts"]["vpc_cni_image"] = "x/amazon-k8s-cni:v1.21.0-eksbuild.1"
        self.fx.run["cni_facts"]["vpc_cni_addon_version"] = "v1.21.0-eksbuild.1"
        self.refused("not the registered v1.22.4-eksbuild.3")

    def test_an_addon_answer_for_another_cluster_is_refused(self):
        self.fx.run["cni_facts"]["addon_cluster_name"] = "someone-else"
        self.refused("the add-on answer is for cluster 'someone-else'")

    def test_a_context_addressing_another_endpoint_is_refused(self):
        self.fx.run["cni_facts"]["context_server"] = "https://elsewhere.example"
        self.refused("the kubectl context addresses 'https://elsewhere.example'")

    def test_a_pod_on_a_third_node_is_refused(self):
        self.fx.run["placement"]["prometheus"] = "ip-10-0-1-99"
        self.refused("prometheus ran on 'ip-10-0-1-99', which is neither recorded worker")

    def test_an_addon_not_active_is_refused(self):
        self.fx.run["cni_facts"]["addon_status"] = "UPDATING"
        self.refused("not ACTIVE")

    def test_an_unfinished_aws_node_rollout_is_refused(self):
        self.fx.run["cni_facts"]["aws_node_rollout"]["updated"] = 1
        self.refused("had not finished rolling out")

    def test_no_cni_facts_is_refused(self):
        del self.fx.run["cni_facts"]
        self.refused("carries no cni_facts")

    def test_calico_named_on_eks_is_refused(self):
        self.fx.run["cni"] = "calico"
        self.refused("not aws-vpc-cni")

    def test_an_enrolled_tenant_namespace_is_refused(self):
        self.fx.run["enrolled_namespaces"].append("serve-a")
        self.refused("tenant namespace serve-a was enrolled")

    def test_kube_system_not_enrolled_is_refused(self):
        self.fx.run["enrolled_namespaces"].remove("kube-system")
        self.refused("kube-system was not enrolled")

    def test_a_bare_pod_that_answers_shows_no_strict_mode(self):
        r = self.fx.record("eks-strict-bare-ingress")
        r.update(exit=0, stdout="bare\n", stderr="")
        self.refused("eks-strict-bare-ingress: the connection succeeded")

    def test_a_refused_connection_is_not_strict_mode(self):
        self.fx.record("eks-strict-bare-egress")["stderr"] = "wget: can't connect to remote host: Connection refused\n"
        self.refused("eks-strict-bare-egress: failed without the probe's own timeout")

    def test_a_kubectl_transport_timeout_is_not_strict_mode(self):
        # kubectl exec never reached the Pod, so the probe did not run and nothing was denied.
        self.fx.record("eks-strict-bare-ingress").update(
            exit=1, stdout="", stderr="error: unable to upgrade connection: dial tcp 10.0.1.11:10250: i/o timeout (Client.Timeout exceeded) timed out\n")
        self.refused("eks-strict-bare-ingress: failed without the probe's own timeout")

    def test_a_lab_check_that_timed_out_in_transport_is_refused(self):
        self.fx.record("tenant-to-other-engine").update(
            exit=1, stdout="", stderr="Error from server: error dialing backend: dial tcp 10.0.1.12:10250: i/o timeout; timed out\n")
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)

    def test_a_probe_whose_control_failed_means_nothing(self):
        self.fx.record("eks-strict-control").update(exit=1, stdout="", stderr="wget: download timed out\n")
        self.refused("eks-strict-bare-ingress: timed out, but it means nothing without eks-strict-control")

    def test_a_bare_pod_that_never_served_means_nothing(self):
        self.fx.record("eks-strict-bare-local").update(exit=1, stdout="", stderr="wget: can't connect\n")
        self.refused("eks-strict-bare-egress: timed out, but it means nothing without eks-strict-bare-local")

    def test_an_absent_probe_is_refused(self):
        self.fx.records = [r for r in self.fx.records if r["id"] != "eks-strict-bare-egress"]
        self.refused("eks-strict-bare-egress: absent")

    def test_a_pod_off_its_worker_is_refused(self):
        self.fx.run["placement"]["engine-b"] = WORKERS[0]
        self.refused("engine-b ran on")

    def test_one_worker_named_twice_is_refused(self):
        self.fx.run["workers"] = [WORKERS[0], WORKERS[0]]
        self.refused("not two distinct nodes")

    def test_workers_in_two_zones_are_refused(self):
        self.fx.run["node_facts"][WORKERS[1]]["zone"] = "ap-northeast-2c"
        self.refused("not in one recorded zone")

    def test_a_worker_of_another_type_is_refused(self):
        self.fx.run["node_facts"][WORKERS[1]]["instance_type"] = "m5.2xlarge"
        self.refused("is 'm5.2xlarge', not the priced t3.large")

    def test_no_placement_is_refused(self):
        del self.fx.run["placement"]
        self.refused("records no placement")

    def test_an_unknown_platform_is_refused(self):
        self.fx.run["platform"] = "gke"
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)
        self.assertTrue(any("neither kind nor eks" in p for p in verdict["problems"]), verdict["problems"])


class LabOnKind(unittest.TestCase):
    def setUp(self):
        self.fx = Fixture(LAB_RUN, "check.py")

    def tearDown(self):
        self.fx.close()

    def test_the_archived_run_still_passes(self):
        rc, out, verdict = self.fx.score()
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), out)
        self.assertNotIn("strict_probes", verdict)

    def test_strict_probes_in_a_kind_run_are_not_registered(self):
        self.fx.records += good_probes()
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)
        self.assertIn("eks-strict-control is recorded but not registered here", verdict["problems"])

    def test_a_kind_run_without_calico_is_still_refused(self):
        self.fx.run["cni"] = "kindnet"
        rc, out, verdict = self.fx.score()
        self.assertIn("run.json names no pinned enforcing CNI", verdict["problems"])

    def test_a_kind_run_that_recorded_placement_is_held_to_it(self):
        self.fx.run["workers"] = ["tenantlab-worker", "tenantlab-worker2"]
        self.fx.run["placement"] = {"rank-0": "tenantlab-worker", "rank-1": "tenantlab-worker", "engine-a": "tenantlab-worker",
                                    "engine-b": "tenantlab-worker2", "gateway": "tenantlab-worker2", "prometheus": "tenantlab-worker"}
        rc, out, verdict = self.fx.score()
        self.assertTrue(any(p.startswith("rank-1 ran on") for p in verdict["problems"]), verdict["problems"])


class AttacksOnEks(unittest.TestCase):
    def setUp(self):
        self.fx = attacks_eks()

    def tearDown(self):
        self.fx.close()

    def refused(self, words):
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)
        self.assertTrue(any(words in p for p in verdict["problems"]), f"no problem mentions {words!r}: {verdict['problems']}")

    def test_a_good_eks_run_passes_with_92_records(self):
        rc, out, verdict = self.fx.score()
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), out)
        self.assertEqual(len(verdict["records"]), 92)
        self.assertEqual(len(verdict["strict_probes"]), 4)

    def removal(self, rid):
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)
        return [r for r in verdict["records"] if r["id"] == rid][0]

    def test_a_one_sided_removal_without_its_control_is_inconclusive(self):
        self.fx.records = [r for r in self.fx.records if r["id"] != "converge-attacker-to-witness@without-a-egress"]
        row = self.removal("n-attacker-to-b-engine-pod@without-a-egress")
        self.assertFalse(row["pass"])
        self.assertIn("inconclusive: the control converge-attacker-to-witness was not recorded", row["observed"])

    def test_an_eks_run_without_any_control_is_inconclusive(self):
        # Only the archived kind runs, made before the controls existed, are scored without them.
        self.fx.records = [r for r in self.fx.records if not r["id"].startswith("converge-")]
        row = self.removal("n-attacker-to-b-engine-pod@without-b-ingress")
        self.assertFalse(row["pass"])
        self.assertIn("inconclusive: the control converge-witness-to-b-engine-pod was not recorded", row["observed"])

    def test_a_removal_not_yet_in_force_is_inconclusive(self):
        # The witness still timed out when the bound passed, so the timeout beside it may be the removed policy's.
        self.fx.record("converge-witness-to-b-engine-pod@without-b-ingress").update(exit=1, stdout="", stderr=TIMEOUT)
        row = self.removal("n-attacker-to-b-engine-pod@without-b-ingress")
        self.assertFalse(row["pass"])
        self.assertIn("inconclusive: the removal was not shown in force", row["observed"])

    def test_a_control_open_before_the_removal_shows_nothing(self):
        self.fx.record("converge-attacker-to-witness").update(exit=0, stdout="np-witness\n", stderr="")
        row = self.removal("n-attacker-to-b-engine-pod@without-a-egress")
        self.assertFalse(row["pass"])
        self.assertIn("was not blocked before the removal", row["observed"])

    def test_the_second_protocol_passes_with_all_its_records(self):
        second_protocol(self.fx)
        rc, out, verdict = self.fx.score()
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), out)
        self.assertEqual(len(verdict["records"]), 96)

    def test_every_record_of_the_second_protocol_is_needed(self):
        second_protocol(self.fx)
        whole = self.fx.records
        for r in whole[-10:]:
            self.fx.records = [x for x in whole if x is not r]
            rc, out, verdict = self.fx.score()
            self.assertEqual(verdict["verdict"], "FAIL", f"{r['id']} is missing\n{out}")

    def test_a_deletion_that_was_not_carried_out_is_told_from_a_closed_target(self):
        # The run of 2026-12-11 again: the attacker stays cut off after its egress policies are deleted.
        second_protocol(self.fx)
        rid = "n-attacker-to-b-engine-pod@without-both"
        self.fx.record(rid).update(exit=1, stdout="", stderr=TIMEOUT)
        row = self.removal(rid)
        self.assertFalse(row["pass"])
        self.assertIn("n-attacker-to-b-engine-pod@opened-both got through, so the attacker's egress was still closed", row["observed"])
        self.fx.record("n-attacker-to-b-engine-pod@opened-both").update(exit=1, stdout="", stderr=TIMEOUT)
        row = self.removal(rid)
        self.assertFalse(row["pass"])
        self.assertIn("the attacker's egress is not shown to be the cause", row["observed"])

    def test_egress_is_blamed_only_where_the_probes_show_it(self):
        second_protocol(self.fx)
        both, alone = "n-attacker-to-b-engine-pod@without-both", "n-attacker-to-b-engine-pod@without-a-egress"
        service = "n-attacker-to-b-engine-svc@without-both"
        lookup = {"exit": 1, "stdout": "", "stderr": "wget: bad address 'engine-b'"}
        cut = {"exit": 1, "stdout": "", "stderr": TIMEOUT}
        whole = [dict(x) for x in self.fx.records]
        for rid, changes, blamed in (
            (both, {both: cut}, True),
            (both, {both: lookup}, False),
            (service, {both: cut, service: cut}, True),
            # The direct connection got through, so a Service request that timed out does not show closed egress.
            (service, {service: cut}, False),
            # The probe got through and only its control failed.
            (both, {"converge-witness-to-b-engine-pod@without-both": cut}, False),
            (both, {both: cut, "converge-witness-to-b-engine-pod@without-both": cut}, False),
            (both, {both: cut, "converge-attacker-to-witness@opened-both": lookup}, False),
            (alone, {"converge-attacker-to-witness@without-a-egress": cut}, True),
            (alone, {"converge-attacker-to-witness@without-a-egress": lookup}, False),
            # The attacker reached B's engine, so its egress was open whatever the witness says.
            (alone, {alone: {"exit": 0, "stdout": MODEL_B, "stderr": ""}, "converge-attacker-to-witness@without-a-egress": cut}, False),
            (alone, {"converge-attacker-to-witness": {"exit": 0, "stdout": "np-witness\n", "stderr": ""},
                     "converge-attacker-to-witness@without-a-egress": cut}, False),
        ):
            with self.subTest(rid=rid, changes=list(changes)):
                self.fx.records = [dict(x) for x in whole]
                for name, change in changes.items():
                    self.fx.record(name).update(change)
                row = self.removal(rid)
                self.assertFalse(row["pass"])
                self.assertEqual("the attacker's egress was still closed" in row["observed"], blamed, row["observed"])

    def test_a_failed_removal_names_its_reason_only_as_expected(self):
        second_protocol(self.fx)
        rid = "n-attacker-to-b-engine-pod@opened-egress"
        _, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "PASS", out)
        passed = next(r for r in verdict["records"] if r["id"] == rid)
        self.assertTrue(passed["observed"].endswith(": B's engine ingress isolation holds alone"), passed["observed"])
        self.fx.record(rid).update(exit=0, stdout=MODEL_B, stderr="")
        row = self.removal(rid)
        self.assertFalse(row["pass"])
        self.assertTrue(row["observed"].endswith("FAILs: expected B's engine ingress isolation holds alone"), row["observed"])

    def test_a_double_removal_needs_the_target_shown_open(self):
        second_protocol(self.fx)
        self.fx.record("converge-witness-to-a-engine-pod@without-both").update(exit=1, stdout="", stderr=TIMEOUT)
        row = self.removal("n-attacker-to-a-engine-pod@without-both")
        self.assertFalse(row["pass"])
        self.assertIn("inconclusive: the removal was not shown in force", row["observed"])

    def test_a_target_not_shown_closed_again_leaves_the_opened_egress_record_unproven(self):
        second_protocol(self.fx)
        self.fx.record("converge-witness-to-b-engine-pod@opened-egress").update(exit=0, stdout=MODEL_B, stderr="")
        row = self.removal("n-attacker-to-b-engine-pod@opened-egress")
        self.assertFalse(row["pass"])
        self.assertIn("B's ingress policies were not shown in force again", row["observed"])

    def test_a_later_run_cannot_leave_the_protocol_out(self):
        self.fx.run["started"] = "2026-12-31T03:00:00Z"
        self.refused("removal protocol None, not 2")

    def test_an_image_by_tag_is_refused(self):
        self.fx.run["images"]["gateway"] = f"{PREFIX}/gateway:tenant-attack"
        self.refused("the gateway image")

    def test_a_pod_running_another_digest_is_refused(self):
        self.fx.run["running_images"]["controller"] = [f"{PREFIX}/controller@sha256:" + "b" * 64]
        self.refused("a controller Pod ran")

    def test_no_running_image_recorded_is_refused(self):
        self.fx.run["running_images"]["stub_engine"] = []
        self.refused("no running shared-a Pod's image was recorded")

    def test_one_engine_without_image_evidence_is_refused(self):
        del self.fx.run["running_images"]["stub_engine"]["private-b"]
        self.refused("no running private-b Pod's image was recorded")

    def test_one_engine_on_another_digest_is_refused(self):
        self.fx.run["running_images"]["stub_engine"]["shared-b"] = [f"{PREFIX}/x@sha256:" + "c" * 64]
        self.refused("a shared-b Pod ran")

    def test_a_stand_in_on_a_third_node_is_refused(self):
        self.fx.run["placement"]["shared-a"] = "ip-10-0-1-99"
        self.refused("shared-a ran on 'ip-10-0-1-99', which is neither recorded worker")

    def test_one_worker_named_twice_is_refused(self):
        self.fx.run["workers"] = [WORKERS[0], WORKERS[0]]
        self.refused("not two distinct nodes")

    def test_an_absent_context_record_fails_on_eks(self):
        self.fx.records = [r for r in self.fx.records if r["id"] != "g-a-drains-own-bucket@without-key-mapping"]
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "FAIL", out)
        row = [r for r in verdict["records"] if r["id"] == "g-a-drains-own-bucket@without-key-mapping"]
        self.assertEqual(row, [{"phase": "context", "id": "g-a-drains-own-bucket@without-key-mapping", "pass": False,
                                "observed": "absent"}])

    def test_the_attacker_beside_b_engine_is_refused(self):
        self.fx.run["placement"]["attacker"] = WORKERS[1]
        self.refused("attacker and private-b both ran on")

    def test_a_pair_with_no_placement_is_refused(self):
        del self.fx.run["placement"]["gateway-probe"]
        self.refused("no placement recorded for gateway-probe")

    def test_workers_in_two_zones_are_refused(self):
        self.fx.run["node_facts"][WORKERS[0]]["zone"] = "ap-northeast-2b"
        self.refused("not in one recorded zone")

    def test_a_changed_kueue_configuration_is_refused(self):
        self.fx.run["kueue_config_deviation"] = "resources.excludeResourcePrefixes [cpu, memory, ephemeral-storage]"
        self.refused("changed the shipped Kueue configuration")

    def test_standard_mode_is_refused(self):
        self.fx.run["cni_facts"]["enforcing_mode"] = "standard"
        self.refused("not strict")

    def test_an_attack_that_timed_out_in_transport_is_refused(self):
        self.fx.record("n-attacker-to-b-engine-pod").update(
            exit=1, stdout="", stderr="error: unable to upgrade connection: i/o timeout, timed out\n")
        rc, out, verdict = self.fx.score()
        row = [r for r in verdict["records"] if r["id"] == "n-attacker-to-b-engine-pod"][0]
        self.assertFalse(row["pass"], row)
        self.assertIn("failed without the probe's own timeout", row["observed"])

    def test_a_bare_pod_that_sends_shows_no_strict_mode(self):
        self.fx.record("eks-strict-bare-egress").update(exit=0, stdout="openb\n", stderr="")
        self.refused("eks-strict-bare-egress: the connection succeeded")


class AttacksOnKind(unittest.TestCase):
    def setUp(self):
        self.fx = Fixture(ATTACK_RUN, "attacks_check.py")

    def tearDown(self):
        self.fx.close()

    def test_the_archived_run_still_scores_as_archived(self):
        rc, out, verdict = self.fx.score()
        with open(os.path.join(ATTACK_RUN, "verdict.json")) as f:
            self.assertEqual(verdict, json.load(f))

    def test_its_kueue_deviation_is_allowed_on_kind(self):
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "PASS", out)

    def test_an_absent_context_record_still_passes_on_kind(self):
        self.fx.records = [r for r in self.fx.records if r["id"] != "g-a-drains-own-bucket@without-key-mapping"]
        rc, out, verdict = self.fx.score()
        self.assertEqual(verdict["verdict"], "PASS", out)


class CollectorOnTheShippedDaemonSet(unittest.TestCase):
    """cni_facts.py over an aws-node DaemonSet shaped as the add-on ships it, scored by the provenance check."""

    def problems(self, ds, server=ENDPOINT):
        return provenance.eks_cni_problems(cni_facts.facts(ds, ADDON, CLUSTER, server), "2026-12-11T04:38:08Z")

    def test_the_shipped_shape_passes(self):
        self.assertEqual(self.problems(chart_daemonset()), [])

    def test_the_image_repository_is_not_the_container_name(self):
        p = self.problems(chart_daemonset(agent_container="aws-network-policy-agent"))
        self.assertIn("no aws-network-policy-agent container was recorded", p)

    def test_standard_mode_on_the_daemonset_is_refused(self):
        p = self.problems(chart_daemonset(mode="standard"))
        self.assertIn("the aws-node DaemonSet runs NETWORK_POLICY_ENFORCING_MODE='standard', not strict", p)

    def test_another_cluster_endpoint_is_refused(self):
        p = self.problems(chart_daemonset(), server="https://elsewhere.example")
        self.assertTrue(any("the kubectl context addresses" in x for x in p), p)

    def test_the_shell_collector_runs_this_file(self):
        with tempfile.TemporaryDirectory() as d:
            for name, body in (("ds.json", chart_daemonset()), ("addon.json", ADDON), ("cluster.json", CLUSTER)):
                with open(os.path.join(d, name), "w") as f:
                    json.dump(body, f)
            # k stands in for kubectl on the run's context: the DaemonSet, then the context's server.
            script = f"""
. {HERE}/platform.sh
k() {{ case "$*" in *daemonset*) cat {d}/ds.json ;; *"config view"*) printf %s {ENDPOINT} ;; esac; }}
TB_ADDON_JSON={d}/addon.json TB_CLUSTER_JSON={d}/cluster.json
mkdir -p {d}/out && tb_eks_cni_facts {d}/facts.json {d}/out
"""
            subprocess.run(["bash", "-c", script], check=True)
            with open(os.path.join(d, "facts.json")) as f:
                self.assertEqual(provenance.eks_cni_problems(json.load(f), "2026-12-11T04:38:08Z"), [])
            self.assertEqual(sorted(os.listdir(os.path.join(d, "out"))), ["aws-node.json", "eks-cluster.json", "vpc-cni-addon.json"])


class Preflight(unittest.TestCase):
    """tb_eks_preflight and tb_absent, with a stub kubectl that answers the context's server or fails a read."""

    def run_sh(self, body, server=ENDPOINT, addon=ADDON, cluster=CLUSTER):
        with tempfile.TemporaryDirectory() as d:
            os.mkdir(os.path.join(d, "bin"))
            stub = os.path.join(d, "bin", "kubectl")
            with open(stub, "w") as f:
                f.write(f"""#!/usr/bin/env bash
case "$*" in
  *"config view"*) printf %s {server} ;;
  *missing*) exit 0 ;;
  *present*) echo namespace/present ;;
  *) echo "Unable to connect to the server" >&2; exit 1 ;;
esac
""")
            os.chmod(stub, 0o755)
            for name, obj in (("addon.json", addon), ("cluster.json", cluster)):
                with open(os.path.join(d, name), "w") as f:
                    json.dump(obj, f)
            env = dict(os.environ, PATH=f"{d}/bin:{os.environ['PATH']}", TB_CONTEXT="gpu-platform",
                       TB_CONFIRM_CONTEXT="gpu-platform", TB_ADDON_JSON=f"{d}/addon.json", TB_CLUSTER_JSON=f"{d}/cluster.json")
            script = f'. {HERE}/platform.sh\nCTX=gpu-platform\nk() {{ kubectl --context "$CTX" "$@"; }}\n{body}'
            return subprocess.run(["bash", "-c", script], env=env, capture_output=True, text=True)

    def test_the_session_cluster_passes(self):
        r = self.run_sh("tb_eks_preflight")
        self.assertEqual(r.returncode, 0, r.stderr)

    def test_a_context_addressing_another_cluster_is_refused(self):
        r = self.run_sh("tb_eks_preflight", server="https://elsewhere.example")
        self.assertEqual(r.returncode, 2)
        self.assertIn("the context addresses 'https://elsewhere.example'", r.stderr)

    def test_an_add_on_answer_for_another_cluster_is_refused(self):
        other = {"addon": dict(ADDON["addon"], clusterName="someone-else")}
        r = self.run_sh("tb_eks_preflight", addon=other)
        self.assertEqual(r.returncode, 2)
        self.assertIn("the add-on answer is for cluster 'someone-else'", r.stderr)

    def test_a_failed_read_is_not_an_absent_object(self):
        r = self.run_sh("tb_absent namespace unreachable")
        self.assertEqual(r.returncode, 2)
        self.assertIn("could not read namespace unreachable", r.stderr)

    def test_an_absent_and_a_present_object(self):
        self.assertEqual(self.run_sh("tb_absent namespace missing").returncode, 0)
        r = self.run_sh("tb_absent namespace present")
        self.assertEqual(r.returncode, 1)
        self.assertIn("namespace/present already exists", r.stderr)


class NamespaceOwnership(unittest.TestCase):
    """tb_own_ns, tb_delete_own and the session's selector, with a stub kubectl holding namespaces and their run labels."""

    STUB = r"""#!/usr/bin/env bash
# The cluster is one file per namespace under $NS_DIR, holding that namespace's run label, possibly empty.
args="$*"
case "$args" in
  *"create -f -"*)
    doc=$(cat); ns=$(sed -n 's/.*metadata: {name: \([^,]*\),.*/\1/p' <<<"$doc")
    run=$(sed -n 's/.*: "\([^"]*\)"}}.*/\1/p' <<<"$doc")
    [ ! -e "$NS_DIR/$ns" ] || { echo "Error from server (AlreadyExists): namespaces \"$ns\" already exists" >&2; exit 1; }
    printf %s "$run" >"$NS_DIR/$ns" ;;
  *"get namespace "*)
    ns=$(awk '{for (i = 1; i <= NF; i++) if ($i == "namespace") print $(i + 1)}' <<<"$args")
    [ ! -e "$NS_DIR/$ns" ] || cat "$NS_DIR/$ns" ;;
  *"delete namespace "*)
    ns=$(awk '{for (i = 1; i <= NF; i++) if ($i == "namespace") print $(i + 1)}' <<<"$args")
    echo "$ns" >>"$NS_DIR/../deleted"; rm -f "$NS_DIR/$ns" ;;
  *) echo "unexpected: $args" >&2; exit 1 ;;
esac
"""

    def run_sh(self, body, existing=None):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        for sub in ("bin", "ns", "out"):
            os.mkdir(os.path.join(d, sub))
        for ns, run in (existing or {}).items():
            with open(os.path.join(d, "ns", ns), "w") as f:
                f.write(run)
        stub = os.path.join(d, "bin", "kubectl")
        with open(stub, "w") as f:
            f.write(self.STUB)
        os.chmod(stub, 0o755)
        env = dict(os.environ, PATH=f"{d}/bin:{os.environ['PATH']}", NS_DIR=f"{d}/ns", TB_RUN_ID="20261209T000000Z-42")
        script = (f'. {HERE}/platform.sh\nCTX=c\nOUT={d}/out\nLOG={d}/log\nCREATED_NS=()\n'
                  f'k() {{ kubectl --context "$CTX" "$@"; }}\n{body}')
        r = subprocess.run(["bash", "-c", script], env=env, capture_output=True, text=True)
        def lines(path):
            if not os.path.exists(path):
                return []
            with open(path) as f:
                return f.read().splitlines()
        return r, lines(os.path.join(d, "deleted")), lines(os.path.join(d, "out", "created-namespaces.txt")), d

    def test_a_created_namespace_is_recorded_with_its_run(self):
        r, _, lines, _ = self.run_sh("tb_own_ns train-a serve-a")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(lines, ["train-a tenant-boundary.lkhun9311.github.io/run=20261209T000000Z-42",
                                 "serve-a tenant-boundary.lkhun9311.github.io/run=20261209T000000Z-42"])

    def test_a_namespace_another_run_made_is_refused_and_not_recorded(self):
        r, deleted, lines, _ = self.run_sh('tb_own_ns monitoring || echo refused; tb_delete_own "${CREATED_NS[@]}" monitoring',
                                           existing={"monitoring": "someone-else"})
        self.assertIn("refused", r.stdout)
        self.assertEqual(lines, [])
        self.assertEqual(deleted, [])

    def test_only_this_runs_namespaces_are_deleted(self):
        r, deleted, _, _ = self.run_sh("tb_delete_own mine theirs unlabelled absent",
                                       existing={"mine": "20261209T000000Z-42", "theirs": "20261209T000000Z-7", "unlabelled": ""})
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(deleted, ["mine"])

    def test_the_session_reads_the_selector_the_scripts_write(self):
        r, _, _, d = self.run_sh("tb_own_ns train-a")
        self.assertEqual(r.returncode, 0, r.stderr)
        with open(os.path.join(HERE, "..", "eks-gitops-session.sh")) as f:
            fn = re.search(r"^boundary_selectors\(\) \{.*\}$", f.read(), re.M).group(0)
        out = subprocess.run(["bash", "-c", f"{fn}\nboundary_selectors {d}/out/created-namespaces.txt"], capture_output=True, text=True)
        self.assertEqual(out.stdout.split(), ["tenant-boundary.lkhun9311.github.io/run=20261209T000000Z-42"])


class RegisteredBuild(unittest.TestCase):
    def test_the_scorer_pins_what_the_cluster_root_pins(self):
        with open(os.path.join(HERE, "..", "..", "infra", "aws", "cluster", "eks.tf")) as f:
            m = re.search(r'vpc_cni_addon = merge\(\s*\{ addon_version = "([^"]+)" \}', f.read())
        self.assertIsNotNone(m)
        self.assertEqual(m.group(1), provenance.REGISTERED_VPC_CNI)

    def test_a_run_is_held_to_the_build_of_its_day(self):
        facts = {"vpc_cni_image": "x/amazon-k8s-cni:v1.22.4-eksbuild.3", "vpc_cni_addon_version": "v1.22.4-eksbuild.3"}
        def builds(started):
            return [p for p in provenance.eks_cni_problems(facts, started) if "registered" in p]
        self.assertEqual(builds("2026-12-11T04:38:08Z"), [])
        for started in ("2026-12-31T03:00:00Z", None):
            self.assertEqual(len(builds(started)), 2, started)
            self.assertIn("not the registered v1.23.4-eksbuild.3", builds(started)[0])


if __name__ == "__main__":
    unittest.main()
