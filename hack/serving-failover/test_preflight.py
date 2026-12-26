"""Drive the preflight through a local kubectl stub so the tests require no cluster."""

import os
from pathlib import Path
import subprocess
import tempfile
import time
import unittest

HERE = Path(__file__).resolve().parent

FAKE_KUBECTL = r"""#!/usr/bin/env python3
import json
import os
import re
import sys
import time

args = sys.argv[1:]
with open(os.environ["FAKE_LOG"], "a") as log:
    print(" ".join(args), file=log)
    if args[-2:] == ["-f", "-"]:
        manifest = sys.stdin.read()
        print(manifest, file=log)
bad = os.environ["FAKE_BAD"]


def attempt(name):
    # Counts this fake's answers per name, so a case can fail the first answers and succeed later.
    path = os.environ["FAKE_LOG"] + "." + name
    n = int(open(path).read()) + 1 if os.path.exists(path) else 1
    with open(path, "w") as f:
        f.write(str(n))
    return n


if args[:1] == ["kustomize"]:
    assert args[1:] == ["config/dcgm-exporter-fault"]
    print("  image: exporter-one:tag\n  image: 'exporter-two:tag'\n  image: exporter-one:tag")
    sys.exit(0)
assert args.pop(0) == "--context"
assert args.pop(0) in ("cpu-eks", "kind-cpu")
assert args.pop(0).startswith("--request-timeout=")
if args[0].startswith("--request-timeout="):
    args.pop(0)
namespace = ""
if args[:1] == ["-n"]:
    _, namespace, *args = args

# The namespace is the one object this fake keeps, so its label and its UID decide what the cleanup may delete.
ns_file = os.environ["FAKE_LOG"] + ".ns"
stored = json.load(open(ns_file)) if os.path.exists(ns_file) else None
if args[:2] == ["create", "--dry-run=client"]:
    print(manifest)
elif args == ["create", "-f", "-"] and not namespace and '"kind": "Namespace"' in manifest:
    made = json.loads(manifest)
    if bad == "namespace":
        made["metadata"].update(labels={"failover-run": "someone-else"}, uid="u-theirs")
    else:
        made["metadata"]["uid"] = "u-ours"
    json.dump(made, open(ns_file, "w"))
    if bad == "namespace":
        sys.exit("Error from server (AlreadyExists): namespaces \"failover-preflight\" already exists")
    if bad == "lost-answer":
        sys.exit("Unable to connect to the server: net/http: timeout awaiting response headers")
elif args[:3] == ["get", "Namespace", "failover-preflight"]:
    if stored:
        if bad == "replaced":
            stored["metadata"].update(labels={}, uid="u-later")
        print(json.dumps(stored))
elif args[:3] == ["delete", "--raw", "/api/v1/namespaces/failover-preflight"]:
    assert json.loads(manifest)["preconditions"] == {"uid": "u-ours"}
    if bad == "cleanup":
        sys.exit("namespace deletion refused")
    os.remove(ns_file)
elif args[:1] == ["get"] and args[-2:] == ["-f", "-"]:
    if bad == "unclaimed":
        print("daemonset.apps/dcgm-exporter")
elif args[:2] == ["get", "namespace/failover-client"]:
    if bad == "leftover-grant":
        print("clusterrole.rbac.authorization.k8s.io/failover-serving-eviction")
elif args[:2] == ["get", "inferencedeployments"]:
    items = [{"metadata": {"name": "qwen25-3b-holdcap", "labels": {"argocd.argoproj.io/instance": "gpu-platform-serving"}}}]
    if bad == "second-engine":
        items.append({"metadata": {"name": "theirs"}})
    print(json.dumps({"items": items}))
elif args[:2] == ["get", "applications"] and namespace == "argocd":
    if bad == "deadline":
        time.sleep(30)
    apps = [{"metadata": {"name": name}, "spec": {"source": {"targetRevision": "main"}},
             "status": {"sync": {"revision": "abc", "status": "Synced"},
                        "health": {"status": "Healthy"}}}
            for name in ("gpu-platform-root", "gpu-platform-operator")]
    if bad == "argo":
        apps.pop()
    if bad == "empty-revision":
        apps[-1]["status"]["sync"].pop("revision")
    print(json.dumps({"items": apps}))
elif args[:2] == ["get", "deploy"] and namespace == "gpu-platform-control-plane-system":
    dep = {"spec": {"template": {"spec": {"serviceAccountName": "operator"}}}}
    print(json.dumps({"items": [dep]}))
elif args[:2] == ["auth", "can-i"]:
    assert args[-3:] == ["-A", "--as", "system:serviceaccount:gpu-platform-control-plane-system:operator"]
    if bad in ("rbac", "rbac-grant") and args[2] == "create":
        print("no")
        sys.exit(1)
    print("yes")
elif args[:1] == ["wait"] and namespace == "failover-preflight":
    assert "pod/probe" in args
elif args[:2] == ["exec", "probe"] and namespace == "failover-preflight":
    assert args[2:] == ["--", "python3", "-c", 'print("exec-ok")']
    print("exec-ok")
elif args == ["get", "--raw", "/api/v1/namespaces/failover-preflight/pods/probe:9400/proxy/"]:
    if bad == "proxy-transient" and attempt("proxy") <= 2:
        sys.exit("Error from server: dial tcp 192.0.2.1:9400: connect: connection refused")
    if bad != "exec-proxy":
        print("directory listing")
elif args[:2] == ["get", "nodes"]:
    print("cpu-node")
elif args == ["create", "--dry-run=server", "-f", "-"]:
    if bad == "rbac" and "kind: ClusterRole" in manifest:
        sys.exit("Error from server (Forbidden): attempt to grant extra privileges")
    if bad == "dry-run" and "kind: NodeHealth" in manifest:
        sys.exit("Error from server (Invalid): NodeHealth was refused")
elif args == ["create", "-f", "-"] and namespace == "failover-preflight":
    pass
elif args[:2] == ["get", "pods"] and namespace == "failover-preflight":
    pods = []
    if bad == "prepull" and "controller" not in args:
        # A whole-second clock reads three seconds between a first answer at x.5 and a second one at x+3.05, after only
        # 2.55 s.
        # The two answers are placed there, so a grace counted on such a clock ends early, and the first answer's
        # instant is recorded so the grace is measured from it.
        first_path = os.environ["FAKE_LOG"] + ".first-pull-error"
        n = attempt("prepull-answer")
        if n == 1:
            time.sleep((0.5 - time.time() % 1) % 1)
            with open(first_path, "w") as f:
                f.write("%f" % time.time())
        elif n == 2:
            time.sleep(max(0.0, int(float(open(first_path).read())) + 3.05 - time.time()))
    with open(os.environ["FAKE_LOG"]) as log:
        images = dict(re.findall(r'^  name: ([-\w]+)\nspec:\n  restartPolicy: Never\n  containers:\n'
                                 r'    - name: probe\n      image: "([^"]+)"', log.read(), re.M))
    for name in args[2:-2]:
        phase, waiting = "Succeeded", ""
        if name == "controller":
            if bad == "controller":
                phase = "Failed"
            if bad == "controller-pull":
                phase, waiting = "Pending", "ErrImagePull"
        elif bad == "prepull":
            phase, waiting = "Pending", "ImagePullBackOff"
        elif bad == "pull-transient" and attempt(name) <= 2:
            phase, waiting = "Pending", "ErrImagePull"
        elif bad == "pull-flapping":
            phase, waiting = "Pending", ("ErrImagePull" if attempt(name) % 2 else "ContainerCreating")
        pods.append({"metadata": {"name": name}, "spec": {"containers": [{"image": images[name]}]}, "status": {
            "phase": phase, "containerStatuses": [{"imageID": "sha256:" + name,
                                                   "state": {"waiting": {"reason": waiting}}}]}})
    print(json.dumps(pods[0] if len(pods) == 1 else {"items": pods}))
elif args == ["logs", "controller"] and namespace == "failover-preflight":
    if bad == "controller":
        print("flag provided but not defined: -gpu-fault-evict-serving")
    else:
        print("Usage of /manager:\n  -gpu-fault-evict-serving" + ("" if bad == "old-image" else "\n  -engine-liveness-probe"))
else:
    sys.exit("unexpected kubectl call: " + " ".join(args))
"""


class Preflight(unittest.TestCase):
    deletes = "delete --raw /api/v1/namespaces/failover-preflight"
    checks = {
        "argo": "get applications",
        "unclaimed": "get namespace/failover-client",
        "rbac": "get deploy -l control-plane=controller-manager",
        "exec-proxy": "name: probe",
        "dry-run": "get nodes",
        "controller": "name: controller",
        "prepull": "name: prepull-0",
    }

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        kubectl = self.tmp / "kubectl"
        kubectl.write_text(FAKE_KUBECTL)
        kubectl.chmod(0o755)
        self.log = self.tmp / "calls"

    def run_preflight(self, bad="", out="out", **overrides):
        self.log.unlink(missing_ok=True)
        Path(str(self.log) + ".ns").unlink(missing_ok=True)
        self.out = self.tmp / out
        env = {**os.environ, "PATH": f"{self.tmp}{os.pathsep}{os.environ['PATH']}",
               "TARGET": "eks", "CONTEXT": "cpu-eks", "CONFIRM_CONTEXT": "cpu-eks",
               "OPERATOR_IMAGE": "registry/controller@sha256:abc", "ENGINE_NS": "",
               "DEADLINE": str(int(time.time()) + 60), "FAKE_LOG": str(self.log), "FAKE_BAD": bad,
               "PREFLIGHT_GRACE_S": "3",
               **overrides}
        return subprocess.run(["bash", HERE / "preflight-cpu.sh", self.out], env=env,
                              capture_output=True, text=True, timeout=15)

    def calls(self):
        return self.log.read_text() if self.log.exists() else ""

    def rows(self):
        return [row.split("\t") for row in (self.out / "checks.tsv").read_text().splitlines()]

    def assert_passed(self, result):
        self.assertEqual(result.returncode, 0, (result.stderr, self.calls()))
        self.assertTrue((self.out / "PASSED").is_file())
        self.assertFalse((self.out / "FAILED").exists())
        self.assertIn(self.deletes, self.calls())

    def assert_failed(self, result, check, reason):
        self.assertEqual(result.returncode, 1, (result.stderr, self.calls()))
        self.assertFalse((self.out / "PASSED").exists())
        failure = (self.out / "FAILED").read_text()
        self.assertTrue(failure.startswith(f"{check}: "), failure)
        self.assertIn(reason, failure)
        self.assertEqual(self.rows()[-1][:2], [check, "FAIL"])
        if check == "namespace":
            self.assertNotIn("delete ", self.calls())
        else:
            self.assertIn(self.deletes, self.calls())
        markers = list(self.checks.values())
        if check in self.checks:
            markers = markers[list(self.checks).index(check) + 1:]
        for marker in markers:
            self.assertNotIn(marker, self.calls())

    def test_success_records_all_checks_and_the_pinned_specs(self):
        self.assert_passed(self.run_preflight())
        rows = self.rows()
        self.assertEqual([row[:2] for row in rows], [[check, "PASS"] for check in self.checks])
        self.assertTrue(all(len(row) == 4 and row[2].isdigit() and row[3] for row in rows))
        self.assertEqual((self.out / "argo-apps.tsv").read_text().splitlines(),
                         [f"{name}\tmain\tabc\tSynced\tHealthy" for name in
                          ("gpu-platform-root", "gpu-platform-operator")])
        calls = self.calls()
        self.assertEqual(calls.count("get applications"), 1)
        self.assertEqual(calls.count("auth can-i"), 4)
        self.assertEqual(calls.count("create --dry-run=server"), 4)
        self.assertIn("hostPID: true", calls)
        self.assertEqual(calls.count("namespace: serve-a"), 2)
        self.assertIn("rollout: Recreate", calls)
        self.assertIn("rollout: Surge", calls)
        self.assertIn("nodeName: cpu-node", calls)
        self.assertIn("--gpu-fault-evict-serving", calls)
        self.assertIn("--help", calls)
        self.assertNotIn("\n  tolerations:", calls.replace("  tolerations: [{operator: Exists}]", ""))
        # The API server reaches a node's Pods only on the ports the EKS node security group opens, 9400 among them.
        self.assertIn('- "http.server"\n        - "9400"', calls)
        self.assertEqual(calls.count('image: "exporter-one:tag"'), 1)
        self.assertIn("sha256:controller", rows[-2][3])

    def test_first_failure_stops_the_checks_and_cleans_up(self):
        for check, reason in (("argo", "gpu-platform-operator"), ("unclaimed", "dcgm-exporter"), ("rbac", "RBAC"),
                              ("exec-proxy", "proxy"), ("dry-run", "NodeHealth"),
                              ("controller", "Failed"), ("prepull", "ImagePullBackOff")):
            with self.subTest(check=check):
                self.assert_failed(self.run_preflight(check, out=check), check, reason)
                log = (self.out / "preflight.log").read_text()
                if check == "rbac":
                    self.assertEqual(self.calls().count("auth can-i"), 4)
                    self.assertIn("attempt to grant extra privileges", log)
                if check == "dry-run":
                    self.assertIn("NodeHealth was refused", log)
                if check == "controller":
                    self.assertIn("flag provided but not defined", log)

    def test_what_the_runner_would_refuse_is_refused_before_a_card_is_bought(self):
        self.assert_failed(self.run_preflight("leftover-grant", out="a"), "unclaimed", "failover-serving-eviction")
        self.assert_failed(self.run_preflight("second-engine", out="b"), "unclaimed", "theirs")

    def test_a_namespace_whose_create_lost_its_answer_is_still_removed(self):
        self.assert_passed(self.run_preflight("lost-answer"))
        self.assertFalse(Path(str(self.log) + ".ns").exists())

    def test_a_namespace_that_replaced_this_runs_is_left_alone(self):
        self.assertEqual(self.run_preflight("replaced").returncode, 0)
        self.assertNotIn("delete ", self.calls())

    def test_argo_requires_a_sync_revision(self):
        self.assert_failed(self.run_preflight("empty-revision"), "argo", "revision")

    def test_rbac_can_pass_with_a_dry_run_grant(self):
        self.assert_passed(self.run_preflight("rbac-grant"))
        self.assertIn("name: failover-serving-eviction", self.calls())
        self.assertIn("namespace: gpu-platform-control-plane-system", self.calls())
        self.assertEqual(self.calls().count("auth can-i"), 4)
        self.assertIn("create pods --subresource=eviction: no", (self.out / "preflight.log").read_text())

    def test_an_image_without_the_liveness_flag_is_refused(self):
        self.assert_failed(self.run_preflight("old-image"), "controller", "engine-liveness-probe")

    def test_controller_image_pull_fails_fast(self):
        start = time.monotonic()
        self.assert_failed(self.run_preflight("controller-pull"), "controller", "ErrImagePull")
        self.assertLess(time.monotonic() - start, 10)

    def test_a_pull_error_the_kubelet_retries_away_does_not_fail(self):
        # A grace far above the two failed polls keeps a loaded machine from turning the retry into a timing failure.
        self.assert_passed(self.run_preflight("pull-transient", PREFLIGHT_GRACE_S="30"))

    def test_a_proxy_refused_before_the_server_binds_is_retried(self):
        self.assert_passed(self.run_preflight("proxy-transient", PREFLIGHT_GRACE_S="30"))
        self.assertEqual(self.calls().count("pods/probe:9400/proxy/"), 3)

    def test_a_pull_error_must_outlast_the_grace(self):
        self.assert_failed(self.run_preflight("prepull"), "prepull", "ImagePullBackOff for 3 s")
        end = time.time()
        first = float(Path(str(self.log) + ".first-pull-error").read_text())
        self.assertGreaterEqual(end - first, 3)

    def test_a_pull_error_between_other_waiting_reasons_still_fails(self):
        self.assert_failed(self.run_preflight("pull-flapping"), "prepull", "ErrImagePull for 3 s")

    def test_deadline_stops_a_blocked_request(self):
        start = time.monotonic()
        self.assert_failed(self.run_preflight("deadline", DEADLINE=str(int(time.time()) + 3)),
                           "argo", "timed out")
        self.assertLess(time.monotonic() - start, 6)

    def test_existing_namespace_is_left_alone(self):
        self.assert_failed(self.run_preflight("namespace"), "namespace", "already exists")

    def test_kind_skips_argo(self):
        self.assert_passed(self.run_preflight(TARGET="kind", CONTEXT="kind-cpu", CONFIRM_CONTEXT="",
                                             OPERATOR_IMAGE="controller:local"))
        self.assertEqual(self.rows()[0][1:], ["SKIP", "0", "kind has no Argo CD"])
        self.assertNotIn("get applications", self.calls())
        self.assertEqual(self.calls().count("namespace: failover\n"), 2)

    def test_explicit_engine_namespace_and_client_image_are_used(self):
        self.assert_passed(self.run_preflight(ENGINE_NS="custom-engine", CLIENT_IMAGE="custom-client:tag"))
        self.assertEqual(self.calls().count("namespace: custom-engine"), 2)
        self.assertIn('image: "custom-client:tag"', self.calls())

    def test_a_namespace_left_behind_is_not_a_pass(self):
        result = self.run_preflight("cleanup")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertFalse((self.out / "PASSED").exists())
        self.assertIn("could not delete namespace", (self.out / "FAILED").read_text())
        self.assertIn("namespace deletion refused", (self.out / "preflight.log").read_text())

    def test_refusals_do_not_touch_the_cluster(self):
        used = self.tmp / "used"
        used.mkdir()
        (used / "evidence").touch()
        for out, reason, env in (("used", "not empty", {}), ("tag", "digest", {"OPERATOR_IMAGE": "manager:tag"}),
                                 ("unconfirmed", "CONFIRM_CONTEXT", {"CONFIRM_CONTEXT": ""}),
                                 ("wrong-eks", "kind context", {"CONTEXT": "kind-cpu", "CONFIRM_CONTEXT": "kind-cpu"}),
                                 ("wrong-kind", "kind context", {"TARGET": "kind"}),
                                 ("no-grace", "PREFLIGHT_GRACE_S", {"PREFLIGHT_GRACE_S": "0"})):
            with self.subTest(out=out):
                result = self.run_preflight(out=out, **env)
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn(reason, result.stderr)
                self.assertEqual(self.calls(), "")


if __name__ == "__main__":
    unittest.main()
