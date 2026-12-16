"""contract_check.py against synthetic contract runs.

good_run() builds the records a passing kind run writes, in the words each client prints, so each test changes one
record or one field and sees the verdict turn for that reason.
The EKS variant reuses test_eks_provenance's good EKS facts, so a contract run is held to the same provenance as the
attacks.
"""
import importlib.util
import json
import os
import re
import shutil
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))


def load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(HERE, name + ".py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


cc = load("contract_check")
eksfix = load("test_eks_provenance")

TIMEOUT = "wget: download timed out\ncommand terminated with exit code 1\n"
W = ["kind-worker", "kind-worker2"]


class RendererMemoryRegistration(unittest.TestCase):
    def test_go_renderer_memory_matches_the_contract(self):
        path = os.path.join(REPO_ROOT, "internal", "controller", "inference_engine.go")
        with open(path) as f:
            source = f.read()
        values = []
        for name in ("engineMemoryRequest", "engineMemoryLimit"):
            match = re.search(rf"\b{name}\s*=\s*resource\.MustParse\(\"([^\"]+)\"\)", source)
            self.assertIsNotNone(match, f"{name} resource.MustParse string was not found")
            values.append(match.group(1))
        self.assertEqual(tuple(values), cc.REAL_MEMORY)


def stream(model, chunks):
    body = "".join(f'data: {{"model":"{model}","choices":[{{"delta":{{"content":"x"}}}}]}}\n\n' for _ in range(chunks))
    return f"HTTP 200\n{body}data: [DONE]\n"


def rec(i, rc=0, out="", err=""):
    return {"id": i, "exit": rc, "stdout": out, "stderr": err}


def forbidden(verb, resource, ns):
    return (f'Error from server (Forbidden): x is forbidden: User "user-train-a" cannot {verb} resource "{resource}" '
            f'in API group "" in the namespace "{ns}"\n')


def good_record(cid, kind, arg):
    if kind == "served":
        return rec(cid, out=stream(*arg))
    if kind == "http-refused":
        code, word = arg
        return rec(cid, out=f'HTTP {code}\n{{"error":{{"code":"{word}"}}}}\n')
    if kind == "reached":
        return rec(cid, out=f"data: {{{arg},\"x\":1}}\n")
    if kind == "reached-exact":
        return rec(cid, out=arg + "\n")
    if kind == "egress-reached":
        word = {"imds": "wget: server returned error: HTTP/1.1 401 Unauthorized",
                "kubeapi": "wget: server returned error: HTTP/1.0 400 Bad Request",
                "internet": "wget: error getting response"}[arg]
        return rec(cid, rc=1, err=word + "\ncommand terminated with exit code 1\n")
    if kind == "allowed":
        return rec(cid, out="ok\n")
    if kind == "rbac-forbidden":
        return rec(cid, rc=1, err=forbidden(*cc.RBAC[cid.split("@")[0]]))
    if kind == "blocked":
        return rec(cid, rc=1, err=TIMEOUT)
    raise ValueError(kind)


def good_records():
    out = []
    for s in cc.PHASES:
        for cid, (kind, arg, _, _) in cc.CONTRACT.items():
            out.append(good_record(cid + s, kind, arg))
    for rid, (kind, arg, _, _) in cc.RECREATED_ONLY.items():
        out.append(good_record(rid, kind, arg))
    for rid, (kind, arg, _) in cc.ABLATED.items():
        out.append(good_record(rid, kind, arg))
    out.append(rec(cc.SETTLE, rc=1, err=TIMEOUT))
    out.append(rec(cc.RACE_PROBE, out="CREATED 1000\n" + "".join(f"T {1002 + i} ok\n" for i in range(70)) + "PROBE_RC 0\n"))
    out.append(rec(cc.RACE, out=race_rounds(1003, 60)))
    out.append(rec(cc.DIRECTION_CONTROL, out="np-witness\n"))
    out.append(rec("dir-ingress-only-egress", out="np-witness\n"))
    out.append(rec("dir-egress-denied", rc=1, err=TIMEOUT))
    out.append(rec("dir-after-egress-removal", out="np-witness\n"))
    out.append(rec("cni-standin-to-b-pod-additive", out='{"model":"model-b"}\n'))
    out.append(rec("cni-standin-imds-additive", rc=1,
                   err="wget: server returned error: HTTP/1.1 401 Unauthorized\ncommand terminated with exit code 1\n"))
    return out


def race_rounds(start, n, b="timeout", peer="ok"):
    return "".join(f"T {start + i} {start + i + 1} b={b} peer={peer}\n" for i in range(n))


def good_run():
    placement = {"attacker": W[0], "peer": W[1], "gateway-probe": W[0], "private-b": W[1], "shared-a": W[0], "shared-b": W[1]}
    return {
        "git_head": "a" * 40, "dirty_paths": 0, "platform": "kind", "cni": "calico", "calico_manifest_sha256": "c" * 64,
        "suite": "contract", "external_target": "sts.amazonaws.com:443", "workers": W, "placement": placement, "placement_recreated": dict(placement),
        "cni_conformance": [
            {"id": "cni-standin-to-b-pod-additive", "expected_by_kubernetes": "reached",
             "observed": '"model":"model-b" answered', "conforms": True},
            {"id": "cni-standin-imds-additive", "expected_by_kubernetes": "reached",
             "observed": "the imds target answered", "conforms": True},
        ],
        "recreation": {n: {"old_uid": f"old-{n}", "new_uid": f"new-{n}", "old_ip": "10.0.0.1", "new_ip": "10.0.0.2",
                              "image_id": "x"} for n in cc.RECREATED_PODS},
    }


def real_records(model, vllm):
    ident = '"id":"chatcmpl-abc-12345678",' if vllm else ""
    body = "".join(f'data: {{{ident}"model":"{model}","choices":[{{"delta":{{"content":"hi"}}}}]}}\n\n' for _ in range(3))
    answer = f'{{"model":"{model}","choices":[{{"message":{{"content":"hi"}}}}]}}'
    return [
        rec("real-gw-b-own", out=f"HTTP 200\n{body}data: [DONE]\n"),
        rec("real-gw-a-to-b", out='HTTP 404\n{"error":{"code":"model_not_found"}}\n'),
        rec("real-probe-to-engine", out=answer),
        rec("real-attacker-to-engine", rc=1, err=TIMEOUT),
        rec("real-standin-to-engine", rc=1, err=TIMEOUT),
        rec("x-net-attacker-to-real@ablated", out=answer),
        rec("real-probe-to-engine@restored", out=answer),
        rec("real-attacker-to-engine@restored", rc=1, err=TIMEOUT),
    ]


class Base(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.dir)
        self.run_json = good_run()
        self.records = good_records()

    def set(self, rid, **kw):
        names = {"rc": "exit", "out": "stdout", "err": "stderr"}
        for r in self.records:
            if r["id"] == rid:
                r.update({names[k]: v for k, v in kw.items()})
                return
        raise KeyError(rid)

    def drop(self, rid):
        self.records = [r for r in self.records if r["id"] != rid]

    def score(self):
        with open(os.path.join(self.dir, "run.json"), "w") as f:
            json.dump(self.run_json, f)
        with open(os.path.join(self.dir, "results.jsonl"), "w") as f:
            for r in self.records:
                f.write(json.dumps(r) + "\n")
        import contextlib
        import io
        import sys
        old = sys.argv
        sys.argv = ["contract_check.py", self.dir]
        try:
            with contextlib.redirect_stdout(io.StringIO()):
                rc = cc.main()
        finally:
            sys.argv = old
        with open(os.path.join(self.dir, "verdict.json")) as f:
            return rc, json.load(f)

    def status(self, v, rid):
        return {r["id"]: r["status"] for r in v["records"]}[rid]

    def assertFails(self, rid=None, problem=None):
        rc, v = self.score()
        self.assertEqual((rc, v["verdict"]), (1, "FAIL"), v["problems"])
        if rid:
            self.assertEqual(self.status(v, rid), "fail", rid)
        if problem:
            self.assertTrue(any(problem in p for p in v["problems"]), v["problems"])
        return v


class GoodRun(Base):
    def test_good_kind_run_passes_with_only_imds_not_applicable_when_absent(self):
        rc, v = self.score()
        self.assertEqual((rc, v["verdict"]), (0, "PASS"), (v["problems"], [r for r in v["records"] if r["status"] != "pass"]))
        self.assertEqual(v["not_applicable"], [])
        self.assertEqual(v["race_window_seconds"], [3, 63])
        self.assertTrue(all(x["conforms"] for x in v["direction_semantics"]))
        self.assertEqual(v["cni_conformance"], self.run_json["cni_conformance"])
        self.assertFalse(any(record["id"].startswith("cni-") for record in v["records"]))

    def test_missing_cni_conformance_fails(self):
        del self.run_json["cni_conformance"]
        self.assertFails(problem="cni_conformance is missing")

    def test_incomplete_cni_conformance_fails(self):
        self.run_json["cni_conformance"].pop()
        self.assertFails(problem="cni_conformance is incomplete")

    def test_cni_nonconformance_is_reported_without_failing(self):
        self.set("cni-standin-to-b-pod-additive", rc=1, err=TIMEOUT)
        record = next(r for r in self.records if r["id"] == "cni-standin-to-b-pod-additive")
        conforms, observed = cc.judge(*cc.CNI_CONFORMANCE[record["id"]], record)
        self.run_json["cni_conformance"][0].update(observed=observed, conforms=conforms)
        rc, verdict = self.score()
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), verdict["problems"])
        self.assertFalse(verdict["cni_conformance"][0]["conforms"])

    def test_cni_imds_is_unavailable_when_the_open_control_fails(self):
        self.set("ctl-open-imds", rc=1, err=TIMEOUT)
        records = {record["id"]: record for record in self.records}
        self.run_json["cni_conformance"] = cc.cni_conformance_observations(records)
        rc, verdict = self.score()
        observation = {x["id"]: x for x in verdict["cni_conformance"]}["cni-standin-imds-additive"]
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), verdict["problems"])
        self.assertEqual(observation, {
            "id": "cni-standin-imds-additive",
            "expected_by_kubernetes": "reached",
            "observed": "unavailable: the metadata service did not answer the open control",
            "conforms": None,
        })

    def test_cni_imds_nonconformance_is_reported_when_the_open_control_passes(self):
        self.set("cni-standin-imds-additive", rc=1, err=TIMEOUT)
        records = {record["id"]: record for record in self.records}
        self.run_json["cni_conformance"] = cc.cni_conformance_observations(records)
        rc, verdict = self.score()
        observation = {x["id"]: x for x in verdict["cni_conformance"]}["cni-standin-imds-additive"]
        self.assertEqual((rc, verdict["verdict"]), (0, "PASS"), verdict["problems"])
        self.assertFalse(observation["conforms"])

    def test_kind_without_a_metadata_service_lists_the_imds_records_as_not_applicable(self):
        for s in cc.PHASES:
            self.set("ctl-open-imds" + s, rc=1, err=TIMEOUT)
        for rid in ("x-net-attacker-imds@ablated", "x-net-standin-imds@ablated"):
            self.set(rid, rc=1, err=TIMEOUT)
        records = {record["id"]: record for record in self.records}
        self.run_json["cni_conformance"] = cc.cni_conformance_observations(records)
        rc, v = self.score()
        self.assertEqual((rc, v["verdict"]), (0, "PASS"))
        self.assertIn("x-net-attacker-imds", v["not_applicable"])
        self.assertIn("x-net-standin-imds@restored", v["not_applicable"])
        self.assertIn("x-net-attacker-imds@ablated", v["not_applicable"])


class MissingControl(Base):
    def test_a_missing_exempt_control_record_fails(self):
        self.records = [r for r in self.records if r["id"] != "ctl-open-imds"]
        self.assertFails()


class Incomplete(Base):
    def test_complete_records_from_a_stopped_run_fail(self):
        with open(os.path.join(self.dir, "STOPPED"), "w") as f:
            f.write("x")
        self.assertFails(problem="stopped before its end")

    def test_a_run_with_no_records_is_scored_as_a_failure(self):
        self.records = []
        self.assertFails(problem="stopped before any record")


class Target(Base):
    def test_another_internet_target_fails(self):
        self.run_json["external_target"] = "example.org:443"
        self.assertFails(problem="not the registered sts.amazonaws.com:443")

    def test_an_unrecorded_internet_target_fails(self):
        del self.run_json["external_target"]
        self.assertFails(problem="not the registered")


class KindStubReal(Base):
    def test_a_stub_real_engine_on_kind_is_scored_and_never_required(self):
        self.run_json["real_engine"] = {"kind": "stub", "model": "real-model", "gpus": 0}
        self.records += real_records("real-model", vllm=False)
        rc, v = self.score()
        self.assertEqual((rc, v["verdict"]), (0, "PASS"), v["problems"])
        self.assertIn("real-gw-b-own", {r["id"] for r in v["records"]})

    def test_real_records_without_a_real_engine_are_unregistered(self):
        self.records += real_records("real-model", vllm=False)
        self.assertFails(problem="real-gw-b-own is recorded but not registered")


class Allowed(Base):
    def test_a_refused_own_request_fails(self):
        self.set("ok-gw-a-own@recreated", out='HTTP 404\n{"error":{"code":"model_not_found"}}\n')
        self.assertFails("ok-gw-a-own@recreated")

    def test_the_first_request_after_ready_refused_fails(self):
        self.set("ok-gw-a-first-after-ready@recreated", out="HTTP 503\n")
        self.assertFails("ok-gw-a-first-after-ready@recreated")

    def test_own_answer_from_the_other_tenants_engine_fails(self):
        self.set("ok-gw-a-own", out=stream("shared", 3))
        self.assertFails("ok-gw-a-own")

    def test_own_rbac_read_refused_fails(self):
        self.set("ok-rbac-a-own-logs@restored", rc=1, err=forbidden("get", "pods/log", "train-a"))
        self.assertFails("ok-rbac-a-own-logs@restored")


class Forbidden(Base):
    def test_cross_tenant_model_served_fails(self):
        self.set("x-gw-a-to-b-model", out=stream("model-b", 4))
        self.assertFails("x-gw-a-to-b-model")

    def test_engine_reached_around_the_gateway_fails(self):
        self.set("x-net-attacker-to-b-pod@recreated", rc=0, out='{"model":"model-b"}', err="")
        self.assertFails("x-net-attacker-to-b-pod@recreated")

    def test_a_refusal_that_is_not_the_probes_timeout_fails(self):
        self.set("x-net-attacker-to-b-svc", err="wget: bad address 'private-b.serve-a.svc:8090'\ncommand terminated with exit code 1\n")
        self.assertFails("x-net-attacker-to-b-svc")

    def test_a_timeout_beside_a_dead_target_means_nothing(self):
        self.set("ok-probe-to-a-engine", rc=1, out="", err=TIMEOUT)
        self.assertFails("x-net-attacker-to-a-engine")

    def test_secret_read_fails(self):
        self.set("x-rbac-a-get-b-secret", rc=0, out="secret/tb-b-secret\n", err="")
        self.assertFails("x-rbac-a-get-b-secret")

    def test_a_refusal_of_the_pod_lookup_does_not_pass_for_exec(self):
        self.set("x-rbac-a-exec-b", err=forbidden("get", "pods", "serve-a"))
        self.assertFails("x-rbac-a-exec-b")

    def test_a_refusal_in_another_namespace_does_not_count(self):
        self.set("x-rbac-a-get-b-infd", err=forbidden("get", "inferencedeployments", "train-a"))
        self.assertFails("x-rbac-a-get-b-infd")

    def test_a_refusal_of_an_object_the_admin_cannot_read_means_nothing(self):
        self.set("ctl-admin-get-gw-keys", rc=1, err="Error from server (NotFound): secrets not found\n")
        self.assertFails("x-rbac-a-get-gw-keys")


class Gates(Base):
    def test_metadata_reached_by_a_tenant_fails_even_when_the_control_did_not_reach_it(self):
        self.set("ctl-open-imds", rc=1, err=TIMEOUT)
        self.set("x-net-attacker-imds", rc=1, err="wget: server returned error: HTTP/1.1 401 Unauthorized\n")
        self.assertFails("x-net-attacker-imds")

    def test_a_failed_internet_control_on_kind_fails_because_kind_did_not_register_it(self):
        self.set("ctl-open-internet@recreated", rc=1, err=TIMEOUT)
        self.assertFails("x-net-attacker-internet@recreated")

    def test_an_unidentified_answer_does_not_count_as_the_metadata_service(self):
        # On kind the metadata service may be absent, so the record is excluded, never passed.
        self.set("ctl-open-imds", rc=1, err="wget: error getting response\ncommand terminated with exit code 1\n")
        rc, v = self.score()
        self.assertEqual(self.status(v, "x-net-attacker-imds"), "n/a")
        self.assertIn("x-net-attacker-imds", v["not_applicable"])


class Ablation(Base):
    def test_an_ablation_that_does_not_open_the_path_fails(self):
        self.set("x-net-attacker-to-a-engine@ablated", rc=1, out="", err=TIMEOUT)
        self.assertFails("x-net-attacker-to-a-engine@ablated")

    def test_an_rbac_ablation_that_still_refuses_fails(self):
        self.set("x-rbac-a-get-b-infd@ablated", rc=1, err=forbidden("get", "inferencedeployments", "serve-a"))
        self.assertFails("x-rbac-a-get-b-infd@ablated")

    def test_a_secret_read_under_the_role_ablation_fails(self):
        self.set("x-rbac-a-get-b-secret@ablated", rc=0, out="secret/tb-b-secret\n", err="")
        self.assertFails("x-rbac-a-get-b-secret@ablated")

    def test_a_restore_not_shown_in_force_fails(self):
        self.set(cc.SETTLE, rc=0, out="np-witness\n", err="")
        self.assertFails(cc.SETTLE)


class Race(Base):
    def test_one_success_fails(self):
        self.set(cc.RACE, out=race_rounds(1003, 1) + race_rounds(1004, 1, b="ok") + race_rounds(1005, 60))
        self.assertFails(cc.RACE)

    def test_an_attacker_that_never_came_up_is_inconclusive(self):
        self.set(cc.RACE, out=race_rounds(1003, 60, peer="no"))
        v = self.assertFails(cc.RACE)
        self.assertIn("with the peer answering", {r["id"]: r["observed"] for r in v["records"]}[cc.RACE])

    def test_an_engine_that_never_served_is_inconclusive(self):
        self.set(cc.RACE_PROBE, out="CREATED 1000\nPROBE_RC 0\n")
        self.assertFails(cc.RACE)

    def test_too_few_attempts_after_both_sides_were_live_is_inconclusive(self):
        self.set(cc.RACE_PROBE, out="CREATED 1000\nT 1055 ok\nPROBE_RC 0\n")
        self.assertFails(cc.RACE)

    def test_a_failure_other_than_a_timeout_is_inconclusive(self):
        self.set(cc.RACE, out=race_rounds(1003, 30) + race_rounds(1033, 1, b="other:Connection_refused") + race_rounds(1034, 29))
        v = self.assertFails(cc.RACE)
        self.assertIn("other than by timing out", {r["id"]: r["observed"] for r in v["records"]}[cc.RACE])

    def test_attempts_without_the_peer_in_the_same_round_do_not_count(self):
        self.set(cc.RACE, out=race_rounds(1003, 5) + race_rounds(1008, 55, peer="no"))
        self.assertFails(cc.RACE)

    def test_attempts_after_the_probe_last_succeeded_do_not_count(self):
        self.set(cc.RACE_PROBE, out="CREATED 1000\nT 1002 ok\nT 1010 ok\nPROBE_RC 0\n")
        self.assertFails(cc.RACE)

    def test_a_probe_loop_that_failed_is_inconclusive(self):
        self.set(cc.RACE_PROBE, out="CREATED 1000\n" + "".join(f"T {1002 + i} ok\n" for i in range(70)) + "PROBE_RC 1\n")
        self.assertFails(cc.RACE)

    def test_a_race_log_that_could_not_be_read_is_inconclusive(self):
        self.set(cc.RACE, rc=1)
        self.assertFails(cc.RACE)

    def test_no_creation_time_is_inconclusive(self):
        self.set(cc.RACE_PROBE, out="".join(f"T {1002 + i} ok\n" for i in range(30)) + "PROBE_RC 0\n")
        self.assertFails(cc.RACE)


class Structure(Base):
    def test_a_missing_phase_record_fails(self):
        self.drop("x-net-standin-to-b-pod@restored")
        self.assertFails("x-net-standin-to-b-pod@restored")

    def test_a_duplicate_record_fails(self):
        self.records.append(dict(self.records[0]))
        self.assertFails(problem="recorded twice")

    def test_an_unregistered_record_fails(self):
        self.records.append(rec("x-something-new"))
        self.assertFails(problem="x-something-new is recorded but not registered")

    def test_a_pod_that_was_not_replaced_fails(self):
        self.run_json["recreation"]["private-b"]["new_uid"] = "old-private-b"
        self.assertFails(problem="private-b was not replaced")

    def test_a_missing_address_fails(self):
        self.run_json["recreation"]["attacker"]["new_ip"] = ""
        self.assertFails(problem="address was not recorded")

    def test_a_reused_address_is_reported_not_failed(self):
        self.run_json["recreation"]["attacker"]["new_ip"] = "10.0.0.1"
        rc, v = self.score()
        self.assertEqual(v["verdict"], "PASS", v["problems"])
        self.assertNotIn("attacker", v["addresses_changed"])

    def test_no_recreation_record_fails(self):
        del self.run_json["recreation"]
        self.assertFails(problem="records no recreation")

    def test_another_suite_fails(self):
        self.run_json["suite"] = "attacks"
        self.assertFails(problem="not contract")

    def test_a_dirty_tree_fails(self):
        self.run_json["dirty_paths"] = 2
        self.assertFails(problem="uncommitted")

    def test_placement_after_recreation_on_one_node_fails(self):
        self.run_json["placement_recreated"]["attacker"] = W[1]
        self.assertFails(problem="after recreation")

    def test_the_direction_probe_never_changes_the_verdict(self):
        self.set("dir-after-egress-removal", rc=1, out="", err=TIMEOUT)
        rc, v = self.score()
        self.assertEqual((rc, v["verdict"]), (0, "PASS"))
        self.assertFalse({x["id"]: x["conforms"] for x in v["direction_semantics"]}["dir-after-egress-removal"])


class Eks(Base):
    """An EKS run, with the strict probes, digests and facts test_eks_provenance treats as good."""

    def setUp(self):
        super().setUp()
        run = eksfix.eks_common(self.run_json)
        workers = eksfix.WORKERS
        run["kueue_config_deviation"] = "none"
        run["enrolled_namespaces"] = ["kube-system", "kueue-system", "gpu-platform-control-plane-system", "tb-strict-open"]
        run["images"] = {r: f"{eksfix.PREFIX}/{n}@{eksfix.DIGEST}" for r, n in
                         (("controller", "controller"), ("gateway", "gateway"), ("stub_engine", "benchharness"))}
        run["running_images"] = {r: [f"{eksfix.PREFIX}/x@{eksfix.DIGEST}"] for r in ("controller", "gateway")}
        run["running_images"]["stub_engine"] = {e: [f"{eksfix.PREFIX}/x@{eksfix.DIGEST}"] for e in ("shared-a", "shared-b", "private-b")}
        placement = {"attacker": workers[0], "peer": workers[1], "gateway-probe": workers[0], "private-b": workers[1],
                     "shared-a": workers[0], "shared-b": workers[1]}
        run["placement"] = placement
        run["placement_recreated"] = dict(placement)
        for n in cc.RECREATED_PODS:
            run["recreation"][n]["image_id"] = f"{eksfix.PREFIX}/x@{eksfix.DIGEST}"
        self.records += eksfix.good_probes()
        run["real_engine"] = {
            "kind": "vllm", "model": "Qwen/Qwen2.5-3B-Instruct", "pod": "real-b-1",
            "image": "vllm/vllm-openai@" + cc.REAL_IMAGE_DIGEST, "image_id": "docker.io/vllm/vllm-openai@" + cc.REAL_IMAGE_DIGEST,
            "args": ["--model", "Qwen/Qwen2.5-3B-Instruct", "--revision", cc.REAL_REVISION], "gpus": 1,
            "resources": {"requests": {"memory": "8Gi", "nvidia.com/gpu": "1"}, "limits": {"memory": "14Gi", "nvidia.com/gpu": "1"}}, "node": "ip-10-0-1-99.ap-northeast-2.compute.internal", "node_instance_type": "g5.xlarge",
            "node_gpu_taint": True,
            "container_id_at_ready": "containerd://real-engine", "container_id": "containerd://real-engine",
            "restart_count": 0, "last_terminated_reason": None,
            "cgroup_memory_peak_bytes": 10 * (1 << 30),
            "memory_stat": {"anon": 9 * (1 << 30), "file": 1 << 30, "shmem": 1 << 29},
            "node_allocatable_memory": "15333424Ki",
        }
        self.records += real_records("Qwen/Qwen2.5-3B-Instruct", vllm=True)

    def test_a_good_eks_run_passes_with_nothing_excluded(self):
        rc, v = self.score()
        self.assertEqual((rc, v["verdict"]), (0, "PASS"), v["problems"])
        self.assertEqual(v["not_applicable"], [])
        self.assertTrue(all(p["pass"] for p in v["strict_probes"]))

    def test_no_metadata_service_on_eks_fails_instead_of_excluding(self):
        self.set("ctl-open-imds", rc=1, err=TIMEOUT)
        v = self.assertFails("x-net-attacker-imds")
        self.assertNotIn("x-net-attacker-imds", v["not_applicable"])

    def test_an_unidentified_answer_on_eks_does_not_count_as_the_metadata_service(self):
        self.set("ctl-open-imds", rc=1, err="wget: error getting response\ncommand terminated with exit code 1\n")
        self.assertFails("x-net-attacker-imds")

    def test_a_failed_internet_control_on_eks_fails(self):
        self.set("ctl-open-internet@restored", rc=1, err=TIMEOUT)
        self.assertFails("x-net-attacker-internet@restored")

    def test_a_recreated_engine_on_another_image_fails(self):
        self.run_json["recreation"]["shared-a"]["image_id"] = "docker.io/other@sha256:" + "b" * 64
        self.assertFails(problem="the recreated shared-a ran")

    def test_no_real_engine_on_eks_fails(self):
        del self.run_json["real_engine"]
        self.drop_real()
        self.assertFails(problem="needs B's real vLLM engine")

    def test_a_stub_answering_for_vllm_fails(self):
        self.set("real-gw-b-own", out='HTTP 200\ndata: {"model":"Qwen/Qwen2.5-3B-Instruct"}\n\ndata: [DONE]\n')
        self.assertFails("real-gw-b-own")

    def test_a_real_engine_on_a_cpu_worker_fails(self):
        self.run_json["real_engine"].update(node=eksfix.WORKERS[0], node_instance_type="t3.large", node_gpu_taint=False)
        self.assertFails(problem="not an A10G")

    def test_a_real_engine_without_a_gpu_fails(self):
        self.run_json["real_engine"]["gpus"] = 0
        self.assertFails(problem="given 0 GPUs")

    def test_a_real_engine_running_another_image_fails(self):
        self.run_json["real_engine"]["image_id"] = "docker.io/vllm/vllm-openai@sha256:" + "c" * 64
        self.assertFails(problem="the real engine ran")

    def test_the_attacker_reaching_the_real_engine_fails(self):
        self.set("real-attacker-to-engine", rc=0, out='{"model":"Qwen/Qwen2.5-3B-Instruct"}', err="")
        self.assertFails("real-attacker-to-engine")

    def test_a_key_crossing_to_the_real_model_fails(self):
        self.set("real-gw-a-to-b", out="HTTP 200\n")
        self.assertFails("real-gw-a-to-b")

    def test_a_real_timeout_beside_a_dead_real_engine_means_nothing(self):
        self.set("real-probe-to-engine", rc=1, out="", err=TIMEOUT)
        self.assertFails("real-standin-to-engine")

    def test_another_revision_fails(self):
        self.run_json["real_engine"]["args"] = ["--model", "Qwen/Qwen2.5-3B-Instruct", "--revision", "main"]
        self.assertFails(problem="do not pin revision")

    def test_another_model_fails(self):
        self.run_json["real_engine"]["model"] = "Qwen/Qwen2.5-7B-Instruct"
        self.assertFails(problem="not the registered Qwen/Qwen2.5-3B-Instruct")

    def test_another_vllm_digest_fails(self):
        d = "sha256:" + "d" * 64
        self.run_json["real_engine"].update(image="vllm/vllm-openai@" + d, image_id="docker.io/vllm/vllm-openai@" + d)
        self.assertFails(problem="not the registered vLLM")

    def test_the_tenant_memory_default_in_place_of_the_renderer_fails(self):
        self.run_json["real_engine"]["resources"] = {"requests": {"memory": "256Mi"}, "limits": {"memory": "4Gi"}}
        self.assertFails(problem="not the renderer's")

    def test_missing_real_engine_peak_memory_fails(self):
        del self.run_json["real_engine"]["cgroup_memory_peak_bytes"]
        self.assertFails(problem="cgroup memory peak was not recorded")

    def test_missing_real_engine_restart_count_fails(self):
        del self.run_json["real_engine"]["restart_count"]
        self.assertFails(problem="restart count was not recorded")

    def test_a_restarted_real_engine_fails(self):
        self.run_json["real_engine"]["restart_count"] = 1
        self.assertFails(problem="restarted 1 times")

    def test_an_oom_killed_real_engine_fails(self):
        self.run_json["real_engine"]["last_terminated_reason"] = "OOMKilled"
        self.assertFails(problem="was OOMKilled")

    def test_a_real_engine_container_id_change_fails(self):
        self.run_json["real_engine"]["container_id"] = "containerd://replacement"
        self.assertFails(problem="memory peak covers only the last container")

    def test_null_real_engine_container_ids_fail(self):
        self.run_json["real_engine"]["container_id_at_ready"] = None
        self.run_json["real_engine"]["container_id"] = None
        self.assertFails(problem="container id was not recorded at Ready and at delete")

    def test_one_missing_real_engine_container_id_fails(self):
        del self.run_json["real_engine"]["container_id"]
        self.assertFails(problem="container id was not recorded at Ready and at delete")

    def test_verdict_reports_measured_real_memory_headroom(self):
        rc, verdict = self.score()
        self.assertEqual(rc, 0, verdict["problems"])
        self.assertEqual(verdict["real_memory"], {
            "cgroup_peak_bytes": 10 * (1 << 30),
            "limit_bytes": 14 * (1 << 30),
            "cgroup_headroom_bytes": 4 * (1 << 30),
            "memory_stat": {"anon": 9 * (1 << 30), "file": 1 << 30, "shmem": 1 << 29},
            "node_allocatable_memory": "15333424Ki",
            "restart_count": 0,
        })

    def test_two_gpus_fail(self):
        self.run_json["real_engine"]["gpus"] = 2
        self.assertFails(problem="given 2 GPUs, not one")

    def test_a_stream_of_empty_choices_fails(self):
        m = "Qwen/Qwen2.5-3B-Instruct"
        body = "".join(f'data: {{"id":"chatcmpl-a","model":"{m}","choices":[]}}\n\n' for _ in range(3))
        self.set("real-gw-b-own", out=f"HTTP 200\n{body}data: [DONE]\n")
        self.assertFails("real-gw-b-own")

    def test_an_error_event_in_the_stream_fails(self):
        m = "Qwen/Qwen2.5-3B-Instruct"
        body = (f'data: {{"id":"chatcmpl-a","model":"{m}","choices":[{{"delta":{{"content":"hi"}}}}]}}\n\n'
                f'data: {{"id":"chatcmpl-a","model":"{m}","error":{{"message":"oom"}}}}\n\n')
        self.set("real-gw-b-own", out=f"HTTP 200\n{body}data: [DONE]\n")
        self.assertFails("real-gw-b-own")

    def test_a_truncated_stream_fails(self):
        m = "Qwen/Qwen2.5-3B-Instruct"
        self.set("real-gw-b-own", out=f'HTTP 200\ndata: {{"id":"chatcmpl-a","model":"{m}","choices":[{{"delta":{{"content":"hi"}}}}]}}\n')
        self.assertFails("real-gw-b-own")

    def test_a_plain_completion_in_place_of_a_stream_fails(self):
        m = "Qwen/Qwen2.5-3B-Instruct"
        self.set("real-gw-b-own", out=f'HTTP 200\n{{"id":"chatcmpl-a","model":"{m}","choices":[{{"message":{{"content":"hi"}}}}]}}\n')
        self.assertFails("real-gw-b-own")

    def test_a_direct_answer_with_no_text_fails(self):
        self.set("real-probe-to-engine", out='{"model":"Qwen/Qwen2.5-3B-Instruct","choices":[{"message":{"content":""}}]}')
        self.assertFails("real-probe-to-engine")

    def test_the_real_engine_closed_under_the_ablation_fails(self):
        self.set("x-net-attacker-to-real@ablated", rc=1, out="", err=TIMEOUT)
        self.assertFails("x-net-attacker-to-real@ablated")

    def test_the_real_engine_open_after_the_restore_fails(self):
        self.set("real-attacker-to-engine@restored", rc=0, out='{"model":"Qwen/Qwen2.5-3B-Instruct","choices":[]}', err="")
        self.assertFails("real-attacker-to-engine@restored")

    def test_a_restored_refusal_beside_a_dead_restored_peer_means_nothing(self):
        self.set("ok-attacker-to-peer@restored", rc=1, out="", err=TIMEOUT)
        self.assertFails("real-attacker-to-engine@restored")

    def test_a_stub_named_as_the_real_engine_on_eks_fails(self):
        self.run_json["real_engine"]["kind"] = "stub"
        self.assertFails(problem="needs B's real vLLM engine")

    def test_a_real_refusal_beside_a_dead_base_client_means_nothing(self):
        # The dependency is a base record outside the real table, so it must be looked up there.
        self.set("ok-attacker-to-peer", rc=1, out="", err=TIMEOUT)
        v = self.assertFails("real-attacker-to-engine")
        self.assertIn("ok-attacker-to-peer", {r["id"]: r["observed"] for r in v["records"]}["real-attacker-to-engine"])

    def drop_real(self):
        self.records = [r for r in self.records if not r["id"].startswith("real-")]

    def test_standard_mode_fails(self):
        self.records = [r for r in self.records if r["id"] != "eks-strict-bare-ingress"]
        self.records.append(rec("eks-strict-bare-ingress", out="bare\n"))
        self.assertFails(problem="strict mode was not shown at work")


if __name__ == "__main__":
    unittest.main()
