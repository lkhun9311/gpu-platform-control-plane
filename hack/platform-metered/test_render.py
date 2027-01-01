"""Tests of render.py on objects built here, so no kustomize and no cluster is needed.

Each rule is first shown to pass on a small platform that keeps it, and then broken once.
A broken rule must be named by a problem that starts with the rule's name, so a rule that stopped looking fails here.
hack/test/check-platform-metered.sh breaks the same rules in the real overlay.
"""
import copy
import os
import sys
import tempfile
import unittest

import yaml

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import render  # noqa: E402

DIGEST = "@sha256:" + "a" * 64
GW_NS = "gpu-platform-control-plane-system"


def obj(kind, name, ns, wave, **spec):
    d = {"apiVersion": "v1", "kind": kind, "metadata": {"name": name, "annotations": {render.WAVE: str(wave)}}}
    if ns:
        d["metadata"]["namespace"] = ns
    if spec:
        d["spec"] = spec
    return d


def workload(kind, name, ns, wave, labels, container, volumes=None):
    pod = {"containers": [container]}
    if volumes:
        pod["volumes"] = volumes
    return obj(kind, name, ns, wave, selector={"matchLabels": labels}, template={"metadata": {"labels": labels}, "spec": pod})


def platform():
    """A platform in the shape of config/platform-metered that keeps every rule."""
    gw = {"app.kubernetes.io/name": "gpu-platform-control-plane", "app.kubernetes.io/component": "gateway"}
    return [
        obj("Namespace", "control-api", None, -2),
        workload("Deployment", "postgres", "control-api", -1, {"app": "postgres"}, {
            "name": "postgres", "image": "postgres" + DIGEST,
            "env": [{"name": "POSTGRES_PASSWORD", "valueFrom": {"secretKeyRef": {"name": "control-api-db", "key": "password"}}}]}),
        obj("Service", "postgres", "control-api", -1, selector={"app": "postgres"}),
        workload("Deployment", "control-api", "control-api", 0, {"app": "control-api"}, {
            "name": "control-api", "image": "registry.invalid/control-api" + DIGEST,
            "env": [{"name": "CONTROL_API_DB_URL", "value": "jdbc:postgresql://postgres:5432/control_api"},
                    {"name": "CONTROL_API_GRPC_TLS_PRIVATE_KEY_FILE", "value": "/etc/tls/tls.key"}]},
            volumes=[{"name": "config", "secret": {"secretName": "control-api-config"}}]),
        obj("Service", "control-api", "control-api", 0, selector={"app": "control-api"}),
        workload("Deployment", "gateway-redis", GW_NS, -1, {"app": "redis"}, {"name": "redis", "image": "redis:7" + DIGEST}),
        obj("Service", "gateway-redis", GW_NS, -1, selector={"app": "redis"}),
        workload("StatefulSet", "gateway", GW_NS, 1, gw, {
            "name": "gateway", "image": "registry.invalid/gateway" + DIGEST,
            "args": ["--rate-limit-redis-addr=gateway-redis:6379", "--usage-bearer-token-file=/etc/token/token"],
            "env": [{"name": "GATEWAY_API_KEY_SECRET", "value": "gateway-api-keys"}]},
            volumes=[{"name": "token", "secret": {"secretName": "gateway-usage-token"}}]),
        obj("CronJob", "billing-rate", "control-api", 1, jobTemplate={"spec": {"template": {"spec": {
            "containers": [{"name": "billing", "image": "registry.invalid/billing" + DIGEST, "env": [
                {"name": "BILLING_CONTROL_API_TARGET", "value": "dns:///control-api.control-api.svc:9090"}]}],
            "volumes": [{"name": "ca", "configMap": {"name": "control-api-ca"}}]}}}}),
    ]


LISTED = [("control-api", "Secret", "control-api-db"), ("control-api", "Secret", "control-api-config"),
          (GW_NS, "Secret", "gateway-usage-token"), (GW_NS, "Secret", "gateway-api-keys"),
          ("control-api", "ConfigMap", "control-api-ca")]


def by(docs, kind, name):
    return next(d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name)


def container(d):
    return render.containers(render.pod_spec(d))[0]


class Rules(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.tsv = os.path.join(self.dir.name, "secrets.tsv")
        self.write_list(LISTED)

    def write_list(self, rows):
        with open(self.tsv, "w", encoding="utf-8") as f:
            f.write("# a comment\n")
            for ns, kind, name in rows:
                f.write("%s\t%s\t%s\tkeys\n" % (ns, kind, name))

    def problems(self, docs, kind=False):
        return render.check(docs, self.tsv, kind=kind)

    def refused(self, docs, rule, kind=False):
        got = self.problems(docs, kind=kind)
        self.assertTrue(got, "the broken render passed")
        self.assertTrue(all(p.startswith(rule + ":") for p in got), "expected only %s, got %s" % (rule, got))

    def test_the_platform_keeps_every_rule(self):
        self.assertEqual(self.problems(platform()), [])

    def test_no_object_is_not_a_pass(self):
        self.refused([], "empty")

    def test_a_secret_in_the_render_is_refused(self):
        docs = platform() + [obj("Secret", "control-api-db", "control-api", -1)]
        got = self.problems(docs)
        self.assertTrue(any(p.startswith("secret-object:") for p in got), got)

    def test_a_literal_password_is_refused(self):
        docs = platform()
        container(by(docs, "Deployment", "postgres"))["env"] = [{"name": "POSTGRES_PASSWORD", "value": "hunter2"}]
        got = self.problems(docs)
        self.assertTrue(any(p.startswith("secret-value:") and "POSTGRES_PASSWORD" in p for p in got), got)

    def test_a_file_variable_must_name_a_path(self):
        docs = platform()
        container(by(docs, "Deployment", "control-api"))["env"][1]["value"] = "not-a-path"
        self.refused(docs, "secret-value")

    def test_a_token_passed_as_an_argument_is_refused(self):
        docs = platform()
        container(by(docs, "StatefulSet", "gateway"))["args"].append("--usage-bearer-token=abc")
        self.refused(docs, "secret-value")

    def test_a_private_key_in_any_text_is_refused(self):
        docs = platform() + [obj("ConfigMap", "ca", "control-api", 0)]
        docs[-1]["data"] = {"tls.key": "-----BEGIN EC PRIVATE KEY-----\nMHc\n"}
        self.refused(docs, "secret-value")

    def test_a_url_with_a_password_is_refused(self):
        docs = platform()
        container(by(docs, "Deployment", "control-api"))["env"][0]["value"] = "jdbc:postgresql://postgres:5432/x?u=postgres://a:b@postgres:5432"
        self.refused(docs, "secret-value")

    def test_a_stored_password_is_refused(self):
        docs = platform() + [obj("ConfigMap", "users", "control-api", 0)]
        docs[-1]["data"] = {"application.yaml": 'password: "{noop}pw"'}
        self.refused(docs, "secret-value")

    def test_a_reference_the_list_does_not_name_is_refused(self):
        docs = platform()
        render.pod_spec(by(docs, "Deployment", "control-api"))["volumes"].append({"name": "x", "secret": {"secretName": "new-secret"}})
        self.refused(docs, "secret-list")

    def test_an_optional_reference_may_be_left_out_or_listed(self):
        docs = platform()
        spec = render.pod_spec(by(docs, "CronJob", "billing-rate"))
        spec["volumes"].append({"name": "meter", "secret": {"secretName": "gpu-meter-export-token", "optional": True}})
        self.assertEqual(self.problems(docs), [])
        self.write_list(LISTED + [("control-api", "Secret", "gpu-meter-export-token")])
        self.assertEqual(self.problems(docs), [])

    def test_an_object_that_one_pod_needs_is_not_optional(self):
        docs = platform()
        spec = render.pod_spec(by(docs, "CronJob", "billing-rate"))
        for order in ((True, False), (False, True)):
            spec["volumes"] = [{"name": "ca", "configMap": {"name": "control-api-ca"}}] + [
                {"name": "m%d" % i, "secret": {"secretName": "gpu-meter-export-token", **({"optional": True} if o else {})}} for i, o in enumerate(order)]
            self.refused(docs, "secret-list")

    def test_a_listed_secret_nothing_refers_to_is_refused(self):
        self.write_list(LISTED + [("billing", "Secret", "left-over")])
        self.refused(platform(), "secret-list")

    def test_an_empty_list_is_an_error_and_not_a_pass(self):
        self.write_list([])
        with self.assertRaises(ValueError):
            self.problems(platform())

    def test_an_object_without_a_wave_is_refused(self):
        docs = platform()
        del by(docs, "Service", "gateway-redis")["metadata"]["annotations"]
        self.refused(docs, "wave")

    def test_a_wave_that_is_not_a_number_is_refused(self):
        docs = platform()
        by(docs, "Service", "gateway-redis")["metadata"]["annotations"][render.WAVE] = "first"
        self.refused(docs, "wave")

    def test_a_database_beside_its_reader_is_refused(self):
        docs = platform()
        by(docs, "Deployment", "postgres")["metadata"]["annotations"][render.WAVE] = "0"
        self.refused(docs, "order")

    def test_a_store_named_by_an_argument_must_come_first(self):
        docs = platform()
        for kind in ("Deployment", "Service"):
            by(docs, kind, "gateway-redis")["metadata"]["annotations"][render.WAVE] = "1"
        self.refused(docs, "order")

    def test_a_service_named_across_namespaces_must_come_first(self):
        docs = platform()
        by(docs, "CronJob", "billing-rate")["metadata"]["annotations"][render.WAVE] = "0"
        self.refused(docs, "order")

    def test_an_object_beside_its_namespace_is_refused(self):
        docs = platform()
        by(docs, "Namespace", "control-api")["metadata"]["annotations"][render.WAVE] = "-1"
        self.refused(docs, "order")

    def test_the_gateway_beside_the_control_api_is_refused(self):
        docs = platform()
        by(docs, "StatefulSet", "gateway")["metadata"]["annotations"][render.WAVE] = "0"
        self.refused(docs, "order")

    def test_a_tag_without_a_digest_is_refused(self):
        docs = platform()
        container(by(docs, "Deployment", "postgres"))["image"] = "postgres:16-alpine"
        self.refused(docs, "image")

    def test_the_kind_form_takes_the_built_tag_only(self):
        docs = platform()
        container(by(docs, "StatefulSet", "gateway"))["image"] = "gateway:platform-metered"
        self.assertEqual(self.problems(docs, kind=True), [])
        self.refused(docs, "image")
        container(by(docs, "StatefulSet", "gateway"))["image"] = "gateway:latest"
        self.assertTrue(any("gateway:latest" in p for p in self.problems(docs, kind=True)))

    def test_the_kind_form_refuses_a_placeholder(self):
        docs = platform()
        container(by(docs, "StatefulSet", "gateway"))["image"] = "registry.invalid/gateway@" + render.PLACEHOLDER
        self.assertEqual(self.problems(docs), [])
        self.refused(docs, "image", kind=True)

    def test_a_deployment_with_the_gateway_labels_is_refused(self):
        docs = platform()
        twin = copy.deepcopy(by(docs, "StatefulSet", "gateway"))
        twin["kind"], twin["metadata"]["name"] = "Deployment", "gateway-old"
        self.refused(docs + [twin], "unmetered")


    def test_a_claim_names_the_class_of_the_cluster_and_none_on_kind(self):
        def claiming(name):
            spec = {"storageClassName": name} if name else {}
            docs = platform() + [obj("PersistentVolumeClaim", "postgres", "control-api", -1, accessModes=["ReadWriteOnce"], **spec)]
            by(docs, "StatefulSet", "gateway")["spec"]["volumeClaimTemplates"] = [{"metadata": {"name": "usage"}, "spec": dict(spec)}]
            return docs
        self.assertEqual(self.problems(claiming(render.STORAGE_CLASS)), [])
        self.refused(claiming(None), "storage")
        self.refused(claiming("another"), "storage")
        self.assertEqual(len(render.check_storage(claiming(None), False)), 2)
        self.assertEqual(render.check_storage(claiming(None), True), [])
        self.assertEqual(len(render.check_storage(claiming(render.STORAGE_CLASS), True)), 2)
        self.assertEqual(render.same(claiming(render.STORAGE_CLASS), claiming(None)), [])


class Forms(unittest.TestCase):
    def test_the_kind_form_may_differ_in_images_only(self):
        base, kind = platform(), platform()
        container(by(kind, "StatefulSet", "gateway"))["image"] = "gateway:platform-metered"
        self.assertEqual(render.same(base, kind), [])
        container(by(kind, "StatefulSet", "gateway"))["args"].append("--admission-mode=off")
        self.assertEqual(len(render.same(base, kind)), 1)
        self.assertEqual(len(render.same(base, platform()[1:])), 1)
        self.assertTrue(render.same([], []))


def app(name, path):
    return {"apiVersion": "argoproj.io/v1alpha1", "kind": "Application", "metadata": {"name": name, "namespace": "argocd"},
            "spec": {"source": {"path": path, "targetRevision": "deploy"}}}


class Roots(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        for path in ("config/argocd", "config/argocd-metered", "config/platform-metered", "config/crd", "config/gateway",
                     "config/serving", "config/samples"):
            os.makedirs(os.path.join(self.dir.name, path))
            open(os.path.join(self.dir.name, path, "kustomization.yaml"), "w").close()
        self.default = [app("gpu-platform-root", "config/argocd"), app("gpu-platform-gateway", "config/gateway"),
                        app("gpu-platform-serving", "config/serving"), app("gpu-platform-samples", "config/samples"),
                        app("gpu-platform-crds", "config/crd")]
        self.metered = [app("gpu-platform-metered-root", "config/argocd-metered"),
                        app("gpu-platform-metered", "config/platform-metered"), app("gpu-platform-crds", "config/crd")]

    def problems(self):
        return render.roots(self.default, self.metered, self.dir.name)

    def test_the_two_roots_as_they_are(self):
        self.assertEqual(self.problems(), [])

    def test_the_metered_root_may_not_keep_the_single_gateway(self):
        self.metered.append(app("gpu-platform-gateway", "config/gateway"))
        self.assertTrue(self.problems())

    def test_the_metered_root_may_not_deploy_a_holdcap_engine(self):
        with open(os.path.join(self.dir.name, "config/crd/engine.yaml"), "w") as f:
            f.write("spec:\n  admission:\n    mode: HoldCap\n")
        self.assertTrue(any("HoldCap" in p and "engine.yaml" in p for p in self.problems()))

    def test_the_metered_root_may_not_keep_the_serving_session(self):
        self.metered.append(app("gpu-platform-serving", "config/serving"))
        self.assertTrue(self.problems())

    def test_the_metered_root_may_not_drop_another_application(self):
        self.metered = self.metered[:2]
        self.assertTrue(self.problems())

    def test_the_default_root_may_not_deploy_the_metered_platform(self):
        self.default.append(app("gpu-platform-metered", "config/platform-metered"))
        self.assertTrue(any("existing cluster" in p for p in self.problems()))

    def test_a_shared_application_must_be_the_same_under_both(self):
        self.metered[2] = app("gpu-platform-crds", "config/crd")
        self.metered[2]["spec"]["source"]["targetRevision"] = "main"
        self.assertTrue(any("gpu-platform-crds" in p for p in self.problems()))

    def test_the_platform_application_must_name_the_overlay(self):
        self.metered[1] = app("gpu-platform-metered", "config/crd")
        self.assertTrue(any("not config/platform-metered" in p for p in self.problems()))

    def test_a_path_that_does_not_exist_is_refused(self):
        os.remove(os.path.join(self.dir.name, "config/platform-metered/kustomization.yaml"))
        self.assertTrue(any("no kustomization.yaml" in p for p in self.problems()))


class Split(unittest.TestCase):
    def test_the_waves_come_out_in_order_and_whole(self):
        with tempfile.TemporaryDirectory() as out:
            self.assertEqual(render.split(platform(), out), [-2, -1, 0, 1])
            total = 0
            for w in (-2, -1, 0, 1):
                docs = render.load(os.path.join(out, "wave-%d.yaml" % w))
                self.assertTrue(all(render.wave(d) == w for d in docs))
                total += len(docs)
            self.assertEqual(total, len(platform()))

    def test_an_object_without_a_wave_stops_the_split(self):
        docs = platform()
        del docs[3]["metadata"]["annotations"]
        with tempfile.TemporaryDirectory() as out, self.assertRaises(ValueError):
            render.split(docs, out)
        with tempfile.TemporaryDirectory() as out, self.assertRaises(ValueError):
            render.split([], out)

    def test_the_rollouts_of_a_wave_are_its_deployments_and_stateful_sets(self):
        self.assertEqual(render.rollouts(platform()), [
            ("deployment", "control-api", "postgres"), ("deployment", "control-api", "control-api"),
            ("deployment", GW_NS, "gateway-redis"), ("statefulset", GW_NS, "gateway")])
        loose = platform()[1]
        del loose["metadata"]["namespace"]
        with self.assertRaises(ValueError):
            render.rollouts([loose])

    def test_a_document_that_is_no_object_is_an_error(self):
        with tempfile.TemporaryDirectory() as d:
            p = os.path.join(d, "x.yaml")
            with open(p, "w", encoding="utf-8") as f:
                yaml.safe_dump_all([{"kind": "Service"}], f)
            with self.assertRaises(ValueError):
                render.load(p)


if __name__ == "__main__":
    unittest.main()
