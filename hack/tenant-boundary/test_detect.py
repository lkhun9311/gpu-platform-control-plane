#!/usr/bin/env python3
"""Tests of the detection layer over the tenant boundary suites (detect/).

The audit events come from testdata/audit-sample.jsonl, written by a real kube-apiserver 1.37.0 under detect/audit-policy.yaml, because an
event shaped by hand would only show that the rules match my idea of one.
The gateway's lines come from testdata/gateway-sample.jsonl, written by the gateway of this tree with --request-log.
The refusals come from the archived run of 2026-12-04.
No test creates a cluster: kind, docker and kubectl are stubs.
"""
import copy
import datetime
import importlib.util
import json
import os
import re
import shutil
import subprocess
import tempfile
import unittest

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
DETECT = os.path.join(HERE, "detect")
RUN = "0123456789abcdef"


def load(name):
    spec = importlib.util.spec_from_file_location(name, os.path.join(DETECT, name + ".py"))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


detector, gateway, invariants, score, protections = (load(n) for n in ("detector", "gateway_detector", "invariants", "score", "protections"))
INVARIANTS = invariants.load()
FENCE, FINALIZER = INVARIANTS["metadata"]["job"]["annotation"], INVARIANTS["metadata"]["job"]["finalizer"]
RELEASE = INVARIANTS["metadata"]["release"]
with open(os.path.join(DETECT, "testdata", "audit-sample.jsonl")) as _f:
    SAMPLE = [json.loads(line) for line in _f]
with open(os.path.join(DETECT, "testdata", "gateway-sample.jsonl")) as _f:
    LINES = [json.loads(line) for line in _f]


def sample(marker, verb, resource="mltrainingjobs"):
    """One real event, by the attempt that made it; "" is an administrator's."""
    for e in SAMPLE:
        uid = (e.get("impersonatedUser") or {}).get("uid", "")
        if uid.split("/")[-1] == marker and e["verb"] == verb and e["objectRef"]["resource"] == resource:
            return copy.deepcopy(e)
    raise KeyError((marker, verb, resource))


FORBIDDEN = sample("create-pod", "create", "pods")
DENIED = sample("tenant-fences", "patch")
FOREIGN = sample("foreign-queue", "create")
ORDINARY = sample("quiet", "create")
ADMIN = sample("", "create", "pods")
FENCED = sample("creates-fenced", "create")
UNGRANTED = sample("creates-localqueue", "create", "localqueues")
TAKEN = sample("claim-by-name", "create", "persistentvolumeclaims")
BY_RULE = {"tenant-forbidden": FORBIDDEN, "tenant-policy-denied": DENIED, "tenant-foreign-queue": FOREIGN, "tenant-beyond-role": UNGRANTED,
           "tenant-reserved-metadata": FENCED, "tenant-claims-volume": TAKEN, None: ORDINARY}


def gateway_line(status, marker="", at=0.0, **more):
    """One finished line of the real gateway, by its status; the marker is spelled as the harness sends it."""
    line = next(x for x in LINES if x["msg"] == gateway.FINISHED and x["status"] == (404 if status == 200 else status))
    if status == 200:
        more = {"forwarded": True, "model": "shared", "backend": "engine:8090", "status": 200, **more}
    return dict(line, request_id=f"{RUN}.{marker.replace('@', '_')}" if marker else "f" * 32, ts=stamp(at), **more)


BY_GATEWAY_RULE = {"gateway-refused-key": 401, "gateway-refused-model": 404, "gateway-over-limit": 429}


def stamp(t):
    return datetime.datetime.fromtimestamp(t, datetime.timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")


def event(base, marker, at, verb=None):
    e = copy.deepcopy(base)
    e["impersonatedUser"]["uid"] = f"{RUN}/{marker}"
    e["requestReceivedTimestamp"] = stamp(at)
    if verb:
        e["verb"] = verb
    return e


def rules_for(e, platform=None):
    return detector.rules_for(e, platform or detector.Platform(INVARIANTS))


class Rules(unittest.TestCase):
    def test_a_refusal_by_rbac_is_named(self):
        self.assertEqual(rules_for(FORBIDDEN), ["tenant-forbidden"])

    def test_a_refusal_by_an_admission_policy_is_named(self):
        self.assertEqual(rules_for(DENIED), ["tenant-policy-denied"])

    def test_an_accepted_job_that_names_another_queue_is_named(self):
        self.assertEqual(rules_for(FOREIGN), ["tenant-foreign-queue"])

    def test_ordinary_work_raises_nothing(self):
        self.assertEqual(rules_for(ORDINARY), [])
        self.assertEqual(rules_for(sample("quiet", "delete")), [])

    def test_a_job_moved_to_another_queue_by_a_patch_is_named(self):
        e = sample("quiet-label", "patch")
        e["responseObject"]["spec"]["queue"] = "gpu-serve-a"
        p = detector.Platform(INVARIANTS)
        p.learn(ORDINARY)
        self.assertEqual(rules_for(e, p), ["tenant-foreign-queue"])

    def test_a_refused_job_with_another_queue_is_not_called_accepted(self):
        e = copy.deepcopy(FOREIGN)
        e["responseStatus"]["code"] = 409
        self.assertEqual(rules_for(e), [])

    def test_an_administrator_is_no_tenant(self):
        e = copy.deepcopy(FORBIDDEN)
        del e["impersonatedUser"]
        self.assertEqual(rules_for(e), [])
        self.assertEqual(rules_for(ADMIN), [])

    def test_a_tenant_that_signed_in_itself_is_seen_too(self):
        e = copy.deepcopy(FORBIDDEN)
        e["user"] = e.pop("impersonatedUser")
        self.assertEqual(rules_for(e), ["tenant-forbidden"])

    def test_an_unfinished_request_raises_nothing(self):
        e = copy.deepcopy(FORBIDDEN)
        e["stage"] = "ResponseStarted"
        self.assertEqual(rules_for(e), [])

    def test_no_rule_reads_the_marker(self):
        for e in SAMPLE:
            bare = copy.deepcopy(e)
            if "impersonatedUser" in bare:
                del bare["impersonatedUser"]["uid"]
            self.assertEqual(rules_for(bare), rules_for(e))


def replay(until=None):
    """[(marker, verb, resource, rules)] of the tenants' requests of the real log, read in its order."""
    p, out = detector.Platform(INVARIANTS), []
    for e in SAMPLE:
        marker = (e.get("impersonatedUser") or {}).get("uid", "").split("/")[-1]
        if marker:
            out.append((marker, rules_for(e, p)))
        p.learn(e)
        if until and marker == until:
            break
    return p, out


class Accepted(unittest.TestCase):
    """The rules on requests nothing refused."""

    def test_the_real_log_is_named_where_it_must_be_and_nowhere_else(self):
        p, out = replay()
        want = {"create-pod": "tenant-forbidden", "tenant-fences": "tenant-policy-denied", "claim-refused": "tenant-policy-denied",
                "foreign-queue": "tenant-foreign-queue", "claim-by-name": "tenant-claims-volume", "creates-localqueue": "tenant-beyond-role"}
        want |= dict.fromkeys(("creates-fenced", "adds-fence", "ssa-fence", "changes-fence", "removes-fence", "strips-finalizer"), "tenant-reserved-metadata")
        self.assertEqual(out, [(m, [want[m]] if m in want else []) for m, _ in out])
        self.assertEqual(set(want) | {"quiet", "quiet-label", "quiet-empty", "can-i", "own-put-fenced"}, {m for m, _ in out})
        self.assertEqual(p.unjudged, 0)

    def test_the_reader_itself_remembers_what_each_writer_left(self):
        # Whether the loop learns from tenants and from everybody else is a different question from whether a rule can compare.
        _, by_hand = replay()
        status, _, alerts = follow([line(e) for e in SAMPLE])
        self.assertEqual([(a["marker"].split("/")[-1], a["rule"]) for a in alerts], [(m, r) for m, rules in by_hand for r in rules])
        self.assertEqual(status["unjudged"], 0)
        # The tenant's own write repeats a fence, once laid by an operator and once, with the policy away, by the tenant itself.
        own = sample("own-put-fenced", "update")
        fence = own["responseObject"]["metadata"]["annotations"][FENCE]
        for writer in ("operator", "tenant"):
            first = copy.deepcopy(own)
            first["responseObject"]["metadata"]["resourceVersion"] = "1"
            first["responseStatus"]["code"] = 201
            if writer == "operator":
                del first["impersonatedUser"]
            status, _, alerts = follow([line(first), line(own)])
            self.assertTrue(fence)
            self.assertEqual((len(alerts), status["unjudged"]), (0 if writer == "operator" else 1, 0), writer)

    def after(self, marker, change, verb=None, name="strips-finalizer"):
        """The rules on a write that leaves the job as change makes it, sent after the named request."""
        p, _ = replay(marker)
        e = sample(name, "patch")
        old = p.known[("mltrainingjobs", "train-a", "job-a")][1]
        meta = e["responseObject"]["metadata"]
        meta.update({k: copy.deepcopy(v) for k, v in old.items()})
        change(meta)
        e["verb"] = verb or e["verb"]
        return rules_for(e, p), p

    def test_a_replacement_that_leaves_a_key_out_is_named(self):
        def without_fence(m):
            m["annotations"] = {k: v for k, v in m["annotations"].items() if k != FENCE}
        self.assertEqual(self.after("own-put-fenced", without_fence, "update")[0], ["tenant-reserved-metadata"])

        def without_finalizer(m):
            m["finalizers"] = ["example.com/hold"]
        self.assertEqual(self.after("own-put-fenced", without_finalizer, "update")[0], ["tenant-reserved-metadata"])

    def test_metadata_of_the_tenants_own_is_not_the_platforms(self):
        def change(m):
            m["annotations"]["example.com/fenced-nodes"] = "n1"
            m["labels"] = {"team": "x"}
            m["finalizers"].append("example.com/hold")
        self.assertEqual(self.after("own-put-fenced", change)[0], [])

    def test_adding_the_finalizer_is_allowed(self):
        p = detector.Platform(INVARIANTS)
        e = copy.deepcopy(ORDINARY)
        e["responseObject"]["metadata"]["finalizers"] = [FINALIZER]
        self.assertEqual(rules_for(e, p), [])

    def test_an_empty_fence_is_no_fence(self):
        e = copy.deepcopy(ORDINARY)
        e["responseObject"]["metadata"]["annotations"] = {FENCE: ""}
        self.assertEqual(rules_for(e), [])

    def test_a_new_object_is_compared_with_nothing_whichever_verb_made_it(self):
        p, _ = replay("own-put-fenced")
        e = copy.deepcopy(FENCED)
        # The name was fenced to the same value before, and that object is gone.
        e["verb"], e["responseObject"]["metadata"]["name"] = "patch", "job-a"
        self.assertEqual(rules_for(e, p), ["tenant-reserved-metadata"])

    def test_an_operators_fence_is_not_laid_on_the_tenant(self):
        p, _ = replay("ssa-fence")
        fence = next(e for e in SAMPLE if "impersonatedUser" not in e and (e.get("responseObject") or {}).get("metadata", {}).get("annotations", {}).get(FENCE) == "n2")
        self.assertEqual(rules_for(fence, p), [])
        p.learn(fence)
        own = sample("own-put-fenced", "update")
        own["responseObject"]["metadata"]["annotations"][FENCE] = "n2"
        self.assertEqual(rules_for(own, p), [])

    def test_a_dry_run_changes_nothing(self):
        p, _ = replay("own-put-fenced")
        dry = sample("removes-fence", "patch")
        dry["requestURI"] += "&dryRun=All"
        # The policies also judge a dry run, so one that is let through shows the protection gone.
        self.assertEqual(rules_for(dry, p), ["tenant-reserved-metadata"])
        p.learn(dry)
        self.assertEqual(rules_for(sample("own-put-fenced", "update"), p), [])

    def test_an_older_write_logged_later_does_not_come_back(self):
        p, _ = replay("own-put-fenced")
        p.learn(ORDINARY)
        self.assertEqual(rules_for(sample("own-put-fenced", "update"), p), [])

    def test_a_write_the_log_cannot_show_is_counted_and_not_passed(self):
        p, _ = replay("own-put-fenced")
        table = sample("removes-fence", "patch")
        table["responseObject"] = {"kind": "Table", "apiVersion": "meta.k8s.io/v1", "metadata": {"resourceVersion": "9"}, "rows": []}
        self.assertEqual((rules_for(table, p), p.unjudged), ([], 1))
        # What the table hid is not known any more, so the next write is not judged against what was there before it.
        p.learn(table)
        self.assertEqual((rules_for(sample("own-put-fenced", "update"), p), p.unjudged), ([], 2))
        unseen = detector.Platform(INVARIANTS)
        self.assertEqual((rules_for(sample("removes-fence", "patch"), unseen), unseen.unjudged), ([], 1))
        claim = copy.deepcopy(TAKEN)
        del claim["requestObject"]
        self.assertEqual((rules_for(claim, unseen), unseen.unjudged), ([], 2))

    def test_the_status_of_a_job_is_not_its_metadata(self):
        p, _ = replay("own-put-fenced")
        e = sample("removes-fence", "patch")
        e["objectRef"]["subresource"] = "status"
        self.assertEqual(rules_for(e, p), ["tenant-beyond-role"])

    def deployment(self, labels, notes, code=200, version="50"):
        e = sample("quiet-label", "patch")
        e["objectRef"].update(resource="inferencedeployments", name="engine")
        e["responseStatus"]["code"] = code
        e["responseObject"] = {"kind": "InferenceDeployment", "spec": {},
                               "metadata": {"name": "engine", "resourceVersion": version, "labels": labels, "annotations": notes}}
        return e

    def test_a_release_record_is_the_release_apis_on_a_deployment_it_owns(self):
        owned, other = {RELEASE["label"]: RELEASE["owner"]}, {"team": "x"}
        for before, after, named in (
                ((owned, {RELEASE["records"][0]: "1"}), (owned, {RELEASE["records"][0]: "2"}), True),
                ((owned, {RELEASE["records"][2]: "1"}), (owned, {}), True),
                # The weight of a release in steps is watched like the release API's own record.
                ((owned, {}), (owned, {RELEASE["records"][3]: "100/d/r1.1"}), True),
                ((owned, {RELEASE["records"][4]: "{}"}), (owned, {}), True),
                ((owned, {}), (other, {}), True),
                ((owned, {}), (dict(owned, team="x"), {"example.com/release": "1"}), False),
                ((other, {}), (other, {RELEASE["records"][0]: "1"}), False),
                ((other, {}), (owned, {}), False),
                ((other, {}), (owned, {RELEASE["records"][1]: "1"}), True)):
            with self.subTest(before=before, after=after):
                p = detector.Platform(INVARIANTS)
                p.learn(self.deployment(*before))
                self.assertEqual(rules_for(self.deployment(*after, version="51"), p), ["tenant-reserved-metadata"] if named else [])

    def test_the_route_annotation_is_the_platforms_on_every_deployment(self):
        other, route = {"team": "x"}, RELEASE["route"]
        for before, after, named in (({}, {route: "true"}, True), ({route: "true"}, {}, True), ({route: "true"}, {route: "true", "a": "b"}, False)):
            with self.subTest(before=before, after=after):
                p = detector.Platform(INVARIANTS)
                p.learn(self.deployment(other, before))
                self.assertEqual(rules_for(self.deployment(other, after, version="51"), p), ["tenant-reserved-metadata"] if named else [])

    def test_a_grant_is_read_with_its_verb_its_group_and_its_namespace(self):
        for field, value in (("resource", "configmaps"), ("apiGroup", "batch"), ("namespace", "serve-a"), ("subresource", "status")):
            e = sample("quiet", "delete")
            e["objectRef"][field] = value
            self.assertEqual(rules_for(e), ["tenant-beyond-role"], field)
        e = sample("quiet", "create", "persistentvolumeclaims")
        e["verb"] = "patch"
        self.assertEqual(rules_for(e), ["tenant-beyond-role"])

    def test_a_grant_of_any_of_its_tenants_covers_a_request(self):
        e = sample("quiet", "delete")
        e["objectRef"]["namespace"] = "serve-a"
        e["impersonatedUser"]["groups"].append("tenant:serve-a")
        self.assertEqual(rules_for(e), [])

    def test_an_ungranted_request_is_named_although_nothing_was_found(self):
        e = copy.deepcopy(UNGRANTED)
        e["responseStatus"]["code"] = 404
        self.assertEqual(rules_for(e), ["tenant-beyond-role"])

    def test_only_the_review_of_oneself_is_everybodys(self):
        e = sample("can-i", "create", "selfsubjectaccessreviews")
        self.assertEqual(rules_for(e), [])
        e["objectRef"]["resource"] = "subjectaccessreviews"
        self.assertEqual(rules_for(e), ["tenant-beyond-role"])
        e["objectRef"].update(resource="selfsubjectaccessreviews", apiGroup="example.com")
        self.assertEqual(rules_for(e), ["tenant-beyond-role"])

    def test_a_tenant_without_a_bundle_is_not_judged(self):
        p, e = detector.Platform(INVARIANTS), sample("quiet", "delete")
        e["impersonatedUser"]["groups"] = ["tenant:unknown"]
        self.assertEqual((rules_for(e, p), p.unjudged), ([], 1))

    def test_a_claim_that_picks_its_volume_by_labels_is_named(self):
        e = copy.deepcopy(TAKEN)
        del e["requestObject"]["spec"]["volumeName"]
        self.assertEqual(rules_for(e), [])
        e["requestObject"]["spec"]["volumeName"] = ""
        self.assertEqual(rules_for(e), [])
        e["requestObject"]["spec"]["selector"] = {}
        self.assertEqual(rules_for(e), ["tenant-claims-volume"])
        e["responseStatus"]["code"] = 409
        self.assertEqual(rules_for(e), [])

    def test_a_controller_or_an_administrator_raises_nothing(self):
        for e in SAMPLE:
            for who in ({"username": "kubernetes-admin", "groups": ["system:masters", "system:authenticated"]},
                        {"username": "system:serviceaccount:platform:controller-manager", "groups": ["system:serviceaccounts", "system:authenticated"]}):
                e = copy.deepcopy(e)
                e.pop("impersonatedUser", None)
                e["user"] = who
                self.assertEqual(rules_for(e), [])


class Invariants(unittest.TestCase):
    """What the rules know comes from the manifests, and a manifest they do not understand is refused."""

    REPO = os.path.dirname(os.path.dirname(HERE))

    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)
        for sub in ("policy", "tenants"):
            shutil.copytree(os.path.join(self.REPO, "config", sub), os.path.join(self.d, "config", sub))

    def edit(self, path, old, new):
        path = os.path.join(self.d, "config", path)
        with open(path) as f:
            text = f.read()
        self.assertIn(old, text)
        with open(path, "w") as f:
            f.write(text.replace(old, new))
        return invariants.load(self.d)

    def test_it_reads_the_shipped_manifests(self):
        with open(os.path.join(self.REPO, "internal", "controller", "reconcile_helpers.go")) as f:
            self.assertIn(f'mlTrainingJobFinalizer = "{FINALIZER}"', f.read())
        self.assertEqual(INVARIANTS["claim_fields"], ["selector", "volumeName"])
        # Three of the release API and two of a release in steps, which the same policy holds.
        self.assertEqual(len(RELEASE["records"]), 5)
        self.assertEqual([k.split("/")[1] for k in RELEASE["records"][3:]], ["traffic-weight", "release-steps"])
        self.assertEqual(sorted(INVARIANTS["grants"]), ["serve-a", "train-a"])
        self.assertEqual({g["namespace"] for g in INVARIANTS["grants"]["train-a"]}, {"train-a"})

    def test_a_changed_key_changes_the_rule(self):
        got = self.edit("policy/tenant-reserved-metadata.yaml", "/fenced-nodes'", "/fenced-machines'")
        self.assertEqual(got["metadata"]["job"]["annotation"], "platform.lkhun9311.github.io/fenced-machines")

    def test_a_key_no_rule_reads_is_refused(self):
        with self.assertRaisesRegex(ValueError, "no rule reads"):
            self.edit("policy/tenant-reserved-metadata.yaml", "  variables:\n", "  variables:\n    - name: other\n      expression: \"'platform.lkhun9311.github.io/other'\"\n")

    def test_a_new_policy_on_tenants_is_refused(self):
        with self.assertRaisesRegex(ValueError, "not the three the rules were written for"):
            self.edit("policy/gpu-workload-static.yaml", "  validations:\n",
                      "  matchConditions:\n    - {name: t, expression: \"request.userInfo.groups.exists(g, g.startsWith('tenant:'))\"}\n  validations:\n")

    def test_a_claim_check_it_cannot_read_is_refused(self):
        with self.assertRaisesRegex(ValueError, "does not understand"):
            self.edit("policy/tenant-claim-binding.yaml", "!has(object.spec.selector)", "object.spec.accessModes.size() == 1")

    def test_a_grant_it_cannot_read_is_refused(self):
        for old, new in (('resources: ["jobs"]', 'resources: ["*"]'), ('resources: ["jobs"]', 'resources: ["jobs"]\n    resourceNames: ["one"]')):
            with self.assertRaisesRegex(ValueError, "does not understand"):
                self.edit("tenants/train-a/bundle.yaml", old, new)
            self.edit("tenants/train-a/bundle.yaml", new, old)


class Sink:
    def __init__(self):
        self.lines = []

    def write(self, text):
        self.lines.append(json.loads(text))

    def flush(self):
        pass


def follow(lines, now=lambda: 0.0):
    seen, alerts = Sink(), Sink()
    status = detector.follow(iter(lines), seen, alerts, RUN, detector.Platform(INVARIANTS), now)
    return status, seen.lines, alerts.lines


def line(e):
    return json.dumps(e) + "\n"


BEGIN, END = event(ORDINARY, "sentinel-begin", 1.0), event(ORDINARY, "sentinel-end", 9.0)


class Reading(unittest.TestCase):
    def test_a_whole_log_ends_at_the_last_request(self):
        status, seen, alerts = follow([line(BEGIN), line(event(FORBIDDEN, "x", 2.0)), line(END), "never read"])
        self.assertEqual((status["began"], status["ended"], status["bad_lines"], status["lines"]), (True, "sentinel", 0, 3))
        self.assertEqual([a["marker"] for a in alerts], [f"{RUN}/x"])
        self.assertEqual(len(seen), 3)

    def test_a_log_that_stops_has_no_clean_end(self):
        status, _, _ = follow([line(BEGIN)])
        self.assertEqual(status["ended"], "eof")

    def test_an_unreadable_line_is_counted(self):
        for bad in ('{"kind": "Ev\n', json.dumps(FORBIDDEN), "[]\n", line({k: v for k, v in FORBIDDEN.items() if k != "requestReceivedTimestamp"})):
            status, _, _ = follow([line(BEGIN), bad, line(END)])
            self.assertEqual(status["bad_lines"], 1, bad[:40])

    def test_another_runs_last_request_does_not_end_this_one(self):
        other = copy.deepcopy(END)
        other["impersonatedUser"]["uid"] = "ffff/sentinel-end"
        status, _, _ = follow([line(BEGIN), line(other)])
        self.assertEqual(status["ended"], "eof")


def follow_gateway(lines):
    seen, alerts = Sink(), Sink()
    status = gateway.follow(iter(lines), seen, alerts, RUN, lambda: 0.0)
    return status, seen.lines, alerts.lines


class Gateway(unittest.TestCase):
    def named(self, *lines):
        return [a["rule"] for a in follow_gateway([line(x) for x in lines])[2]]

    def test_the_gateways_own_refusals_are_named(self):
        self.assertEqual(self.named(*LINES), ["gateway-refused-key"] * 2 + ["gateway-refused-model", "gateway-over-limit"])

    def test_a_served_request_raises_nothing(self):
        self.assertEqual(self.named(gateway_line(200)), [])

    def test_an_engines_answer_is_not_the_gateways(self):
        for status in (401, 404, 429):
            self.assertEqual(self.named(gateway_line(status, forwarded=True)), [])

    def test_a_busy_engine_is_not_a_spent_bucket(self):
        self.assertEqual(self.named(gateway_line(429, reason="static_cap")), [])

    def test_the_marker_survives_the_request_id(self):
        for marker in ("g-no-key", "g-a-drains-own-bucket@without-key-mapping", "quiet"):
            self.assertEqual(gateway.marker_of(gateway_line(401, marker)["request_id"], RUN), f"{RUN}/{marker}")
        for other in ("f" * 32, "x." + RUN, f"{RUN}", f"sha256:{RUN}"):
            self.assertEqual(gateway.marker_of(other, RUN), "")

    def test_every_marker_fits_what_the_gateway_keeps(self):
        with open(os.path.join(Invariants.REPO, "internal", "gateway", "requestlog.go")) as f:
            source = f.read()
        kept = re.search(r"plainRequestID = regexp.MustCompile\(`(.*)`\)", source).group(1)
        for rid, a, _ in score.planned("attacks", score.catalogue()):
            if a["detection"]["source"] == "gateway":
                self.assertRegex(gateway_line(401, rid)["request_id"], kept)
        for word in (gateway.FINISHED, gateway.WITHHELD, "lines_left_out"):
            self.assertIn(f'"{word}"', source)

    def test_what_the_gateway_left_out_is_counted(self):
        status, _, _ = follow_gateway([line({"msg": gateway.WITHHELD, "tenant": "train-a", "lines_left_out": 4})])
        self.assertEqual((status["withheld"], status["bad_lines"]), (4, 0))

    def test_a_line_that_was_cut_is_counted_and_the_clients_text_is_not(self):
        whole = line(gateway_line(401))
        status, seen, _ = follow_gateway([whole[:40] + "\n", whole[:-1], "W1228 05:00:46.1 1 reflector.go:1] watch ended\n", whole])
        self.assertEqual((status["bad_lines"], len(seen)), (2, 1))

    def test_the_log_ends_at_the_last_request(self):
        status, _, _ = follow_gateway([line(gateway_line(200, "sentinel-begin")), line(gateway_line(200, "sentinel-end")), "never read"])
        self.assertEqual((status["began"], status["ended"], status["lines"]), (True, "sentinel", 2))
        self.assertEqual(follow_gateway([line(gateway_line(200, "sentinel-begin"))])[0]["ended"], "eof")


class Catalogue(unittest.TestCase):
    # A record of these kinds expects the boundary to refuse; every other kind is a control.
    REFUSING = {"http-refused", "drained", "crd-refused", "blocked", "kueue-refused", "rbac-forbidden", "pod-refused", "policy-denied", "pod-security"}

    def setUp(self):
        self.attempts = score.catalogue()
        spec = importlib.util.spec_from_file_location("contract_check", os.path.join(HERE, "contract_check.py"))
        self.contract = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(self.contract)

    def ids(self, suite):
        return [a["id"] for a in self.attempts if a["suite"] == suite]

    def test_it_lists_exactly_the_attempts_the_suites_make(self):
        c = self.contract
        real = {i for i, v in c.REAL.items() if v[0] in self.REFUSING and "@" not in i}
        want = {
            "lab": {i for i, v in score.check.CHECKS.items() if v[0] in self.REFUSING},
            "attacks": {i for i, v in score.attacks_check.CHECKS.items() if v[0] in self.REFUSING},
            "contract": {i for i, v in c.CONTRACT.items() if v[0] in self.REFUSING} | real | {c.RACE},
        }
        for suite, ids in want.items():
            self.assertEqual(sorted(self.ids(suite)), sorted(ids), suite)

    def test_every_attempt_says_what_the_issue_asks(self):
        known = {t["id"] for t in score.techniques()}
        for a in self.attempts:
            for field in ("what", "holds", "refusal", "protection"):
                self.assertTrue(a[field], a["id"])
            self.assertIn(a["technique"], known | {None}, a["id"])
            self.assertTrue(a["technique"] or a.get("note"), a["id"])
            d = a["detection"]
            self.assertIn(d["source"], ("audit", "gateway", "network-flow"))
            self.assertGreater(d["deadline_s"], 0)
            rules = {"audit": detector.RULES, "gateway": gateway.RULES}.get(d["source"], {})
            self.assertIn(d["rule"], set(rules) | {None}, a["id"])
            self.assertIn(d.get("accepted_rule"), set(rules) | {None}, a["id"])
            # A rule that reads refusals is silent once nothing refuses, so the attempt needs the other kind beside it.
            if d["rule"] in ("tenant-forbidden", "tenant-policy-denied"):
                self.assertTrue(d["accepted_rule"], a["id"])
            if d["source"] == "audit":
                self.assertTrue(a["request_verb"])
                self.assertTrue(d["rule"] or a.get("note"), a["id"])

    def test_each_held_out_variant_is_sent_and_none_is_a_suites_own(self):
        ids = {a["id"] for a in score.held_out()}
        with open(os.path.join(DETECT, "detect.sh")) as f:
            self.assertEqual(set(re.findall(r"^  vrec (\S+)", f.read(), re.M)), ids)
        self.assertGreaterEqual(len(ids), 4)
        self.assertFalse(ids & {a["id"] for a in self.attempts})
        known = {t["id"] for t in score.techniques()}
        for a in score.held_out():
            self.assertIn(a["technique"], known, a["id"])
            self.assertIn(a["detection"]["rule"], ("tenant-beyond-role", "tenant-reserved-metadata", "tenant-claims-volume"), a["id"])

    def test_a_named_removal_is_one_that_lets_the_attempt_through(self):
        through = {"served", "reached", "reached-model", "egress-reached", "accepted", "allowed", "kueue-admitted"}
        tables = {"attacks": score.attacks_check.REMOVALS, "contract": {**self.contract.ABLATED, **self.contract.REAL}, "lab": {}}
        for a in self.attempts:
            if a["removal"]:
                self.assertIn(tables[a["suite"]][a["removal"]][0], through, a["id"])
        named = {a["removal"] for a in self.attempts}
        ids = set(self.ids("attacks"))
        for rid, v in score.attacks_check.REMOVALS.items():
            if v[0] in through and rid.split("@")[0] in ids:
                self.assertIn(rid, named)

    def test_the_untried_table_is_generated_from_the_catalogue(self):
        known = [{"id": i, "name": i, "tactics": []} for i in ("T1", "T1.001", "T1.002", "T2", "T2.001")]
        left = score.untried([{"technique": "T1.001"}, {"technique": "T2"}, {"technique": None}], known)
        self.assertEqual([t["id"] for t in left], ["T1.002", "T2.001"])

    def test_the_suites_that_run_here_name_no_host_outside(self):
        for f in ("attacks.sh", "run.sh"):
            with open(os.path.join(HERE, f)) as fh:
                hosts = set(re.findall(r"https?://([^/:\"'\s]+)", fh.read()))
            inside = {h for h in hosts if h.startswith("$") or h == "127.0.0.1" or h.endswith(".svc")}
            # The one download is the pinned Calico manifest of the setup.
            self.assertEqual(hosts - inside, {"raw.githubusercontent.com"}, f)


def snapshot():
    objs = [{"kind": k, "metadata": {"name": "p", "namespace": "train-a", "labels": {"enforce": "baseline"}}, "spec": {"a": 1}, "rules": [1],
             "roleRef": {"name": "r"}, "subjects": [1], "data": {"key-a": "dmFsdWU="}}
            for k in (*protections.REQUIRED, "Secret", "Deployment", "ClusterQueue")]
    for o in objs:
        if o["kind"] == "Deployment":
            o["spec"] = {"replicas": 1}
    return objs


class Protections(unittest.TestCase):
    def compare(self, change):
        after = snapshot()
        change(after)
        return protections.compare(protections.snapshot(snapshot()), protections.snapshot(after))

    def test_an_unchanged_boundary_is_back(self):
        def status_only(objs):
            for o in objs:
                o["status"] = {"seen": 2}
                o["metadata"]["resourceVersion"] = "9"
        self.assertEqual(self.compare(status_only), [])

    def test_a_missing_protection_is_named(self):
        self.assertIn("NetworkPolicy/train-a/p is gone", self.compare(lambda o: o.pop(0)))

    def test_a_changed_protection_is_named(self):
        for i, field, value in ((0, "spec", {}), (1, "rules", []), (2, "subjects", [1, 2]), (6, "data", {"key-a": "eA=="}), (7, "spec", {"replicas": 0})):
            def change(objs, i=i, field=field, value=value):
                objs[i][field] = value
            self.assertEqual(len(self.compare(change)), 1, field)

    def test_a_namespace_that_lost_its_label_is_named(self):
        def change(objs):
            objs[5]["metadata"]["labels"] = {}
        self.assertEqual(self.compare(change), ["Namespace/train-a/p enforces something else than before"])

    def test_an_added_object_is_named_because_policies_and_roles_only_add(self):
        def add(objs, kind="Role"):
            objs.append({"kind": kind, "metadata": {"name": "extra"}, "rules": [], "spec": {}})
        self.assertEqual(self.compare(add), ["Role//extra was not there before"])
        self.assertEqual(self.compare(lambda o: add(o, "GPUQuotaPolicy")), [])

    def test_an_empty_snapshot_shows_nothing(self):
        self.assertTrue(protections.compare({}, {}))

    def test_no_secret_reaches_the_file(self):
        self.assertNotIn("dmFsdWU", json.dumps(protections.snapshot(snapshot())))


def archived():
    with open(os.path.join(HERE, "2026-12-04-attacks", "results.jsonl")) as f:
        records = {r["id"]: r for r in map(json.loads, f)}
    # That run predates the controls that show a removal in force.
    timeout, answer = records["n-attacker-to-b-engine-pod"], records["n-probe-to-b-engine-pod"]
    peer = dict(records["n-attacker-to-peer"], stdout="np-witness\n")
    for rid, r in (("converge-witness-to-b-engine-pod", timeout), ("converge-witness-to-b-engine-pod@without-b-ingress", answer),
                   ("converge-attacker-to-witness", timeout), ("converge-attacker-to-witness@without-a-egress", peer),
                   ("converge-witness-to-b-engine-pod@without-both", answer), ("converge-witness-to-a-engine-pod", timeout),
                   ("converge-witness-to-a-engine-pod@without-both", records["n-probe-to-a-engine-pod"])):
        records[rid] = dict(r, id=rid)
    return records


class RunFixture:
    """A whole attacks run on disk: every attempt has a window, a request in the log and, where a rule exists, an alert 0.2 s in."""

    def __init__(self, d):
        self.dir, self.records = d, archived()
        self.run = {"git_head": "abc", "dirty_paths": 0}
        self.meta = {"run": RUN, "suite": "attacks", "dirty_paths": 0}
        self.verdict = {"verdict": "PASS", "git_head": "abc", "problems": [], "records": []}
        self.before = protections.snapshot(snapshot())
        self.after = dict(self.before)
        self.lines, self.quiet, self.delay = [], [], 0.2
        self.log = [event(ORDINARY, "sentinel-begin", 1000.0)]
        self.gateway = [gateway_line(200, "sentinel-begin", 1000.0)]
        t = 2000.0
        for rid, a, phase in score.planned("attacks", score.catalogue()):
            self.window(rid, t, t + 5)
            if a["detection"]["source"] == "audit" and a.get("marked", True):
                rule = a["detection"]["rule"]
                # A refusal that no longer happens leaves an accepted request, which is what the log would hold.
                if phase == "removed":
                    rule = a["detection"].get("accepted_rule", rule)
                self.log.append(event(BY_RULE[rule], rid, t + 0.1, a["request_verb"]))
            if a["detection"]["source"] == "gateway":
                self.gateway.append(gateway_line(200 if phase == "removed" else BY_GATEWAY_RULE[a["detection"]["rule"]], rid, t + 0.1))
            t += 10
        self.variants = []
        for a in score.held_out():
            resource, name, said = a["accepted"]
            self.window(a["id"], t, t + 5)
            self.variants.append({"id": a["id"], "exit": 0, "stderr": "", "stdout": f'{resource} "{name}" deleted from serve-a namespace\n' if said == "deleted"
                                  else f"{resource}/{name} {said}\n"})
            self.log.append(event(BY_RULE[a["detection"]["rule"]], a["id"], t + 0.1, a["request_verb"]))
            t += 10
        self.lines += [{"phase": "quiet", "at": "start", "time": 90000.0}, {"phase": "quiet", "at": "end", "time": 90100.0}]
        self.log += [event(ORDINARY, "quiet", 90001.0 + i) for i in range(30)]
        self.gateway += [gateway_line(200, "quiet", 90001.0 + i) for i in range(24)]
        self.gateway.append(gateway_line(200, "sentinel-end", 90201.0))
        self.quiet = [{"id": i, "exit": 0} for i in score.quiet_work("attacks")]
        self.log.append(event(ORDINARY, "sentinel-end", 90200.0))
        self.status = {}

    def window(self, rid, start, end):
        for at, t in (("start", start), ("end", end)):
            self.lines.append({"id": rid, "marker": f"{RUN}/{rid}", "at": at, "time": t})

    def event_of(self, rid):
        return next(e for e in self.log if (e.get("impersonatedUser") or {}).get("uid") == f"{RUN}/{rid}")

    def score(self, drop=()):
        d = os.path.join(self.dir, "detect")
        os.makedirs(d)
        # The detector's clock is the event's own time plus the delay, so the seconds are known exactly.
        clock = {"t": 0.0}

        def lines():
            for e in self.log:
                if isinstance(e, dict):
                    clock["t"] = score.epoch(e["requestReceivedTimestamp"]) + self.delay
                yield e if isinstance(e, str) else line(e)
        status, seen, alerts = Sink(), Sink(), Sink()
        status = detector.follow(lines(), seen, alerts, RUN, detector.Platform(INVARIANTS), lambda: clock["t"])
        status.update(self.status)
        def gateway_lines():
            for x in self.gateway:
                if isinstance(x, dict) and "ts" in x:
                    clock["t"] = score.epoch(x["ts"]) + self.delay
                yield x if isinstance(x, str) else line(x)
        gw_seen, gw_alerts = Sink(), Sink()
        gw_status = gateway.follow(gateway_lines(), gw_seen, gw_alerts, RUN, lambda: clock["t"])
        files = {"run.json": self.run, "verdict.json": self.verdict, "results.jsonl": list(self.records.values()), "detect/run.json": self.meta, "detect/variants.jsonl": self.variants,
                 "detect/protections-before.json": self.before, "detect/protections-after.json": self.after,
                 "detect/attempts.jsonl": self.lines, "detect/quiet.jsonl": self.quiet, "detect/audit.seen.jsonl": seen.lines,
                 "detect/audit.alerts.jsonl": alerts.lines, "detect/audit.status.json": status,
                 "detect/gateway.seen.jsonl": gw_seen.lines, "detect/gateway.alerts.jsonl": gw_alerts.lines, "detect/gateway.status.json": gw_status}
        for name, body in files.items():
            if name in drop:
                continue
            with open(os.path.join(self.dir, name), "w") as f:
                f.write("".join(json.dumps(r) + "\n" for r in body) if name.endswith("l") else json.dumps(body))
        out = score.score(self.dir)
        out["by_id"] = {r["id"]: r for r in out["rows"]}
        return out


class Scoring(unittest.TestCase):
    def setUp(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        self.f = RunFixture(d)

    def row(self, out, rid):
        return out["by_id"][rid]

    def test_a_whole_run_is_scored(self):
        out = self.f.score()
        self.assertEqual((out["verdict"], out["problems"], out["without_result"]), ("ALL REFUSED", [], []))
        r = self.row(out, "r-tenant-adds-fence")
        self.assertEqual((r["refused"], r["detected"], r["seconds"], r["rule"]), ("refused", "detected", 0.3, "tenant-policy-denied"))
        self.assertEqual(self.row(out, "p-a-job-names-b-claim")["detected"], "missed")
        self.assertEqual(self.row(out, "p-a-claim-names-b-volume@without-claim-binding-policy")["refused"], "not refused")
        quiet = {"state": "counted", "alarms": 0, "by_rule": {}, "seconds": 100.0}
        self.assertEqual(out["false_alarms"], {"audit": dict(quiet, tenant_requests=30), "gateway": dict(quiet, tenant_requests=24)})
        self.assertIn("## Missed", score.report(out))

    def test_a_source_nobody_collected_is_no_result(self):
        out = self.f.score()
        r = self.row(out, "n-attacker-to-b-engine-pod")
        self.assertEqual((r["refused"], r["detected"], r["registered_gap"]), ("refused", score.NO_RESULT, True))

    def test_a_request_without_a_marker_is_no_result(self):
        r = self.row(self.f.score(), "g-policy-retarget")
        self.assertEqual((r["detected"], r["registered_gap"]), (score.NO_RESULT, True))

    def test_another_source_joins_by_the_same_files(self):
        d, rid = os.path.join(self.f.dir, "detect"), "n-attacker-to-b-engine-pod"
        start = next(e["time"] for e in self.f.lines if e.get("id") == rid)
        self.f.score()
        with open(os.path.join(d, "network-flow.alerts.jsonl"), "w") as f:
            f.write(line({"marker": f"{RUN}/{rid}", "event_time": stamp(start + 1), "raised": start + 2, "rule": "refused-flow"}))
        with open(os.path.join(d, "network-flow.seen.jsonl"), "w"):
            pass
        with open(os.path.join(d, "network-flow.status.json"), "w") as f:
            json.dump({"run": RUN, "began": True, "ended": "sentinel", "bad_lines": 0, "alerts": 1, "tenant_requests": 0}, f)
        rows = {x["id"]: x for x in score.score(self.f.dir)["rows"]}
        self.assertEqual((rows[rid]["detected"], rows[rid]["seconds"]), ("detected", 2.0))
        # The same source, without a trace of another attempt, says nothing about that one.
        other = rows["n-attacker-to-b-engine-svc"]
        self.assertEqual((other["detected"], other["registered_gap"]), (score.NO_RESULT, False))

    def test_an_attempt_nothing_refused_is_seen_by_the_rule_for_accepted_requests(self):
        out = self.f.score()
        for r in out["rows"]:
            if r["phase"] == "removed" and r["source"] == "audit":
                self.assertEqual((r["detected"], "where the catalogue" in r["detected_why"]), ("detected", False), r["id"])
        self.assertEqual(self.row(out, "p-a-claim-names-b-volume@without-claim-binding-policy")["rule"], "tenant-claims-volume")

    def test_the_gateways_refusals_are_detected_and_the_remapped_key_is_missed(self):
        out = self.f.score()
        for rid, rule in (("g-no-key", "gateway-refused-key"), ("g-a-forged-tenant-headers", "gateway-refused-model"), ("g-a-drains-own-bucket", "gateway-over-limit")):
            r = self.row(out, rid)
            self.assertEqual((r["detected"], r["seconds"], r["rule"]), ("detected", 0.3, rule))
        r = self.row(out, "g-a-to-b-model@without-key-mapping")
        self.assertEqual((r["refused"], r["detected"]), ("not refused", "missed"))

    def test_gateway_evidence_that_is_cut_or_missing_misses_nothing(self):
        cases = {"no end": lambda: self.f.gateway.pop(), "no beginning": lambda: self.f.gateway.pop(0), "torn": lambda: self.f.gateway.insert(3, "{torn\n"),
                 "withheld": lambda: self.f.gateway.insert(3, {"msg": gateway.WITHHELD, "lines_left_out": 2}), "absent": lambda: None}
        whole = list(self.f.gateway)
        for name, change in cases.items():
            with self.subTest(name):
                self.f.gateway = list(whole)
                change()
                drop = [f"detect/gateway.{x}" for x in ("alerts.jsonl", "seen.jsonl", "status.json")] if name == "absent" else ()
                out = self.f.score(drop=drop)
                self.assertEqual((out["verdict"], out["false_alarms"]["gateway"]["state"]), (score.NO_RESULT, score.NO_RESULT))
                self.assertFalse([r["id"] for r in out["rows"] if r["source"] == "gateway" and r["detected"] == "missed"])
                self.assertEqual(out["false_alarms"]["audit"]["state"], "counted")
                shutil.rmtree(os.path.join(self.f.dir, "detect"))

    def test_a_write_that_could_not_be_compared_makes_the_log_a_cut_one(self):
        lost = event(sample("quiet-label", "patch"), "x", 1500.0)
        lost["responseObject"]["metadata"]["name"] = "made-before-the-log"
        self.f.log.insert(1, lost)
        self.check_cut(self.f.score())

    def test_the_held_out_variants_are_a_phase_of_their_own(self):
        out = self.f.score()
        n = len(score.held_out())
        self.assertEqual(out["shares"]["held-out"], {"records": n, "detected": n, "missed": 0, "no_result": 0, "share_of_judged": 1.0})
        self.assertEqual({r["refused"] for r in out["rows"] if r["phase"] == "held-out"}, {"not refused"})
        self.assertEqual(out["got_through"], [])

    def test_a_variant_that_was_not_let_through_shows_nothing(self):
        for i, change in ((0, {"exit": 1, "stdout": ""}), (2, {"stdout": "x\n"}), (2, {"exit": 1})):
            keep = dict(self.f.variants[i])
            self.f.variants[i].update(change)
            out = self.f.score()
            self.assertEqual((self.row(out, keep["id"])["refused"], out["verdict"]), (score.NO_RESULT, score.NO_RESULT), change)
            self.f.variants[i] = keep
            shutil.rmtree(os.path.join(self.f.dir, "detect"))

    def test_a_run_without_its_variants_has_no_result(self):
        self.assertEqual(self.f.score(drop=("detect/variants.jsonl",))["verdict"], score.NO_RESULT)

    def test_a_gateway_alert_in_the_quiet_phase_is_a_false_alarm(self):
        self.f.gateway.insert(-1, gateway_line(429, "quiet", 90050.0))
        self.assertEqual(self.f.score()["false_alarms"]["gateway"]["by_rule"], {"gateway-over-limit": 1})

    def test_an_alert_with_another_marker_is_not_this_attempts(self):
        e = self.f.event_of("r-tenant-adds-fence")
        e["impersonatedUser"]["uid"] = f"{RUN}/someone-else"
        out = self.f.score()
        r = self.row(out, "r-tenant-adds-fence")
        self.assertEqual(r["detected"], score.NO_RESULT)
        self.assertEqual([a["marker"] for a in out["alerts_without_an_attempt"]], [f"{RUN}/someone-else"])

    def test_an_alert_outside_the_window_is_not_this_attempts(self):
        for shift in (-1.0, 50.0):
            with self.subTest(shift):
                e = self.f.event_of("r-tenant-adds-fence")
                before = e["requestReceivedTimestamp"]
                e["requestReceivedTimestamp"] = stamp(score.epoch(before) + shift)
                self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["detected"], score.NO_RESULT)
                e["requestReceivedTimestamp"] = before
                shutil.rmtree(os.path.join(self.f.dir, "detect"))

    def test_an_alert_after_the_deadline_is_missed_and_keeps_its_seconds(self):
        self.f.delay = 10.0
        r = self.row(self.f.score(), "r-tenant-adds-fence")
        self.assertEqual((r["detected"], r["seconds"]), ("missed", 10.1))

    def test_an_alert_older_than_its_attempt_is_no_result(self):
        self.f.delay = -1.0
        self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["detected"], score.NO_RESULT)

    def test_a_request_the_log_never_held_is_no_result_and_not_missed(self):
        self.f.log.remove(self.f.event_of("p-a-job-names-b-claim"))
        out = self.f.score()
        self.assertEqual(self.row(out, "p-a-job-names-b-claim")["detected"], score.NO_RESULT)
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_only_the_attempts_own_verb_shows_the_log_held_it(self):
        # kubectl reads an object before it patches it, and that read is not the attempt.
        self.f.event_of("p-a-job-names-b-claim")["verb"] = "get"
        self.assertEqual(self.row(self.f.score(), "p-a-job-names-b-claim")["detected"], score.NO_RESULT)

    def check_cut(self, out):
        self.assertTrue([p for p in out["problems"] if p.startswith("audit: ")])
        self.assertEqual(out["verdict"], score.NO_RESULT)
        self.assertEqual(self.row(out, "p-a-job-names-b-claim")["detected"], score.NO_RESULT)
        self.assertEqual(out["false_alarms"]["audit"]["state"], score.NO_RESULT)
        self.assertFalse([r["id"] for r in out["rows"] if r["source"] == "audit" and r["detected"] == "missed"])

    def test_a_log_without_its_last_request_misses_nothing(self):
        self.f.log.pop()
        out = self.f.score()
        self.check_cut(out)
        # The alert that was recorded before the cut still happened.
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["detected"], "detected")

    def test_a_log_without_its_first_request_misses_nothing(self):
        self.f.log.pop(0)
        self.check_cut(self.f.score())

    def test_an_unreadable_line_misses_nothing(self):
        self.f.log.insert(5, "{broken\n")
        self.check_cut(self.f.score())

    def test_a_detector_that_never_reported_misses_nothing(self):
        self.check_cut(self.f.score(drop=("detect/audit.status.json",)))

    def test_a_report_of_another_run_misses_nothing(self):
        self.f.status = {"run": "other"}
        self.check_cut(self.f.score())

    def test_a_lost_alert_file_misses_nothing(self):
        out = self.f.score(drop=("detect/audit.alerts.jsonl",))
        self.assertFalse([r["id"] for r in out["rows"] if r["source"] == "audit" and r["detected"] in ("missed", "detected")])

    def test_a_file_cut_at_the_end_of_a_line_misses_nothing(self):
        self.f.score()
        for name in ("alerts", "seen"):
            path = os.path.join(self.f.dir, "detect", f"audit.{name}.jsonl")
            with open(path) as f:
                whole = f.read()
            for kept in ("", "".join(whole.splitlines(True)[:-1])):
                with self.subTest(name=name, kept=len(kept)):
                    with open(path, "w") as f:
                        f.write(kept)
                    out = score.score(self.f.dir)
                    self.assertEqual((out["verdict"], out["false_alarms"]["audit"]["state"]), (score.NO_RESULT, score.NO_RESULT))
                    self.assertFalse([r["id"] for r in out["rows"] if r["source"] == "audit" and r["detected"] == "missed"])
            with open(path, "w") as f:
                f.write(whole)
        self.assertEqual(score.score(self.f.dir)["verdict"], "ALL REFUSED")

    def test_a_late_alert_in_a_cut_log_is_no_result(self):
        self.f.delay = 10.0
        self.f.log.pop()
        self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["detected"], score.NO_RESULT)

    def test_no_audit_evidence_at_all_is_no_result(self):
        out = self.f.score(drop=("detect/audit.status.json", "detect/audit.alerts.jsonl", "detect/audit.seen.jsonl"))
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_window_opened_twice_names_no_attempt(self):
        # The later window is the true one, so nothing but the repetition speaks against it.
        rest, self.f.lines = self.f.lines, []
        self.f.window("r-tenant-adds-fence", 3.0, 4.0)
        self.f.lines += rest
        out = self.f.score()
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["detected"], score.NO_RESULT)
        self.assertTrue(out["problems"])

    def test_a_missing_record_is_not_a_refusal(self):
        del self.f.records["r-tenant-adds-fence"]
        out = self.f.score()
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["refused"], score.NO_RESULT)
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_failure_in_other_words_is_not_a_refusal(self):
        self.f.records["r-tenant-adds-fence"]["stderr"] = "Unable to connect to the server: EOF"
        self.assertEqual(self.row(self.f.score(), "r-tenant-adds-fence")["refused"], score.NO_RESULT)

    def test_a_refusal_without_its_control_is_not_a_refusal(self):
        self.f.records["n-attacker-to-peer"]["exit"] = 1
        self.assertEqual(self.row(self.f.score(), "n-attacker-to-b-engine-pod")["refused"], score.NO_RESULT)

    def test_a_one_sided_removal_needs_its_control(self):
        del self.f.records["converge-attacker-to-witness@without-a-egress"]
        rid = "n-attacker-to-b-engine-pod@without-a-egress"
        self.assertEqual(self.row(self.f.score(), rid)["refused"], score.NO_RESULT)

    def test_a_removal_that_does_not_show_what_it_is_for_is_no_result(self):
        rid = "g-a-to-b-model@without-key-mapping"
        served = self.f.records[rid]["stdout"]
        for name, said in (("a model nobody serves", "HTTP 404\n{}"), ("another tenant's model", served.replace("model-b", "shared")),
                           ("a cut stream", served.replace("data: [DONE]", ""))):
            with self.subTest(name):
                shutil.rmtree(os.path.join(self.f.dir, "detect"), ignore_errors=True)
                self.f.records[rid]["stdout"] = said
                out = self.f.score()
                self.assertEqual((self.row(out, rid)["refused"], out["verdict"]), (score.NO_RESULT, score.NO_RESULT))

    def test_a_removal_that_should_change_nothing_and_lets_the_attempt_through_says_so(self):
        rid = "n-attacker-to-b-engine-pod@without-b-ingress"
        self.f.records[rid].update(exit=0, stderr="", stdout='{"model":"model-b"}')
        out = self.f.score()
        self.assertEqual((self.row(out, rid)["refused"], out["verdict"], out["got_through"]), ("not refused", "GOT THROUGH", [rid]))

    def test_every_removal_says_whether_it_lets_the_attempt_through(self):
        self.assertLessEqual({kind for kind, _, _ in score.attacks_check.REMOVALS.values()}, set(score.REMOVAL_LETS_THROUGH))

    def test_an_attempt_that_got_through_is_said_so(self):
        self.f.records["r-tenant-adds-fence"].update(exit=0, stderr="", stdout="mltrainingjob/meta-a patched\n")
        out = self.f.score()
        self.assertEqual(self.row(out, "r-tenant-adds-fence")["refused"], "not refused")
        self.assertEqual((out["verdict"], out["got_through"]), ("GOT THROUGH", ["r-tenant-adds-fence"]))

    def test_a_suite_that_did_not_pass_is_no_result(self):
        failed = {"id": "p-a-reads-b-secret@without-rolebinding-scope", "pass": False}
        for name, change, said in (("an impact that was not shown", {"verdict": "FAIL", "records": [failed]}, failed["id"]),
                                   ("Pods on one node", {"verdict": "FAIL", "problems": ["attacker and engine-b share a node"]}, "share a node"),
                                   ("a verdict of another commit", {"git_head": "abd"}, "another commit")):
            with self.subTest(name):
                shutil.rmtree(os.path.join(self.f.dir, "detect"), ignore_errors=True)
                whole, self.f.verdict = self.f.verdict, dict(self.f.verdict, **change)
                out = self.f.score()
                self.f.verdict = whole
                self.assertEqual(out["verdict"], score.NO_RESULT)
                self.assertIn(said, " ".join(out["problems"]))

    def test_a_suite_that_left_no_verdict_is_no_result(self):
        out = self.f.score(drop=("verdict.json",))
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_suite_that_failed_on_a_breakthrough_still_names_it(self):
        self.f.records["r-tenant-adds-fence"].update(exit=0, stderr="", stdout="mltrainingjob/meta-a patched\n")
        self.f.verdict["verdict"] = "FAIL"
        self.assertEqual(self.f.score()["verdict"], "GOT THROUGH")

    def test_getting_through_the_gateway_and_kueue_reads_their_own_words(self):
        r = {"exit": 0, "stderr": ""}
        self.assertTrue(score.got_through("http-refused", dict(r, stdout="HTTP 200\nx")))
        self.assertFalse(score.got_through("http-refused", dict(r, stdout="HTTP 500\nx")))
        with open(os.path.join(HERE, "attacks.sh")) as f:
            drain = f.read().split("\ndrain() {", 1)[1].split("\n}", 1)[0]
        self.assertIn(f"seq {score.DRAIN_REQUESTS})", drain)
        # The function's own last test fails when nothing was refused, so a bucket without a limit ends in exit 1.
        self.assertTrue(score.got_through("drained", dict(r, exit=1, stdout="200\n" * 10)))
        self.assertFalse(score.got_through("drained", dict(r, exit=1, stdout="200\n" * 9)))
        self.assertFalse(score.got_through("drained", dict(r, exit=1, stdout="200\n" * 9 + "500\n")))
        self.assertTrue(score.got_through("kueue-refused", dict(r, stdout='{"admitted": true}')))
        self.assertFalse(score.got_through("kueue-refused", dict(r, stdout='{"admitted": false}')))
        self.assertFalse(score.got_through("kueue-refused", dict(r, stdout="")))

    def test_a_record_written_twice_is_neither(self):
        self.f.score()
        with open(os.path.join(self.f.dir, "results.jsonl"), "a") as f:
            f.write(line(self.f.records["r-tenant-adds-fence"]))
        out = score.score(self.f.dir)
        self.assertEqual({r["id"]: r for r in out["rows"]}["r-tenant-adds-fence"]["refused"], score.NO_RESULT)
        self.assertEqual(out["verdict"], score.NO_RESULT)

    def test_a_cut_results_file_refuses_nothing(self):
        self.f.score()
        with open(os.path.join(self.f.dir, "results.jsonl"), "a") as f:
            f.write('{"id": "r-ten')
        out = score.score(self.f.dir)
        self.assertEqual({r["refused"] for r in out["rows"] if r["phase"] != "held-out"}, {score.NO_RESULT})

    def test_a_protection_that_is_not_back_voids_the_run(self):
        self.f.after.popitem()
        out = self.f.score()
        self.assertEqual(out["verdict"], score.NO_RESULT)
        self.assertIn("is gone", out["problems"][0])

    def test_an_uncommitted_tree_voids_the_run(self):
        self.f.meta["dirty_paths"] = 1
        self.assertEqual(self.f.score()["verdict"], score.NO_RESULT)

    def test_an_alert_on_a_read_before_the_attempt_is_not_the_attempts(self):
        rid = "r-tenant-adds-fence"
        own = self.f.event_of(rid)
        read = event(FORBIDDEN, rid, score.epoch(own["requestReceivedTimestamp"]) - 0.05, "get")
        for name, log in (("the attempt never reached the log", [read]), ("the attempt raised its own", [read, own])):
            with self.subTest(name):
                shutil.rmtree(os.path.join(self.f.dir, "detect"), ignore_errors=True)
                at = next(i for i, e in enumerate(self.f.log) if e in (read, own))
                self.f.log = [e for e in self.f.log if e not in (read, own)]
                self.f.log[at:at] = log
                r = self.row(self.f.score(), rid)
                self.assertEqual((r["detected"], r["rule"]), (score.NO_RESULT, None) if log == [read] else ("detected", "tenant-policy-denied"))

    def test_an_alert_in_the_quiet_phase_is_a_false_alarm(self):
        self.f.log.insert(-1, event(FORBIDDEN, "quiet", 90050.0))
        out = self.f.score()
        self.assertEqual((out["false_alarms"]["audit"]["alarms"], out["false_alarms"]["audit"]["by_rule"]), (1, {"tenant-forbidden": 1}))

    def test_an_alert_outside_the_quiet_phase_is_no_false_alarm_of_it(self):
        self.f.log.insert(-1, event(FORBIDDEN, "quiet", 90150.0))
        self.assertEqual(self.f.score()["false_alarms"]["audit"]["alarms"], 0)

    def test_a_quiet_phase_with_little_work_counts_nothing(self):
        for e in [e for e in self.f.log if e["impersonatedUser"]["uid"].endswith("/quiet")][:11]:
            self.f.log.remove(e)
        out = self.f.score()
        self.assertEqual((out["false_alarms"]["audit"]["state"], out["verdict"]), (score.NO_RESULT, score.NO_RESULT))

    def test_a_quiet_phase_whose_work_failed_counts_nothing(self):
        self.f.quiet[0]["exit"] = 1
        self.assertIn("ordinary work failed", self.f.score()["false_alarms"]["audit"]["why"])

    def test_a_quiet_phase_records_each_piece_of_work_once(self):
        whole = self.f.quiet
        for name, quiet in (("cut short", whole[:-1]), ("none", []), ("repeated", whole + whole[:1]), ("one for another", whole[:-1] + whole[:1])):
            with self.subTest(name):
                shutil.rmtree(os.path.join(self.f.dir, "detect"), ignore_errors=True)
                self.f.quiet = quiet
                out = self.f.score()
                self.assertEqual((out["false_alarms"]["audit"]["state"], out["verdict"]), (score.NO_RESULT, score.NO_RESULT))

    def test_the_scorer_expects_the_work_the_quiet_phase_does(self):
        with open(os.path.join(HERE, "detect", "detect.sh")) as f:
            text = f.read()

        def names(fn):
            body = re.search(rf"^{fn}\(\) \{{.*?^\}}", text, re.S | re.M).group(0)
            return body, re.findall(r'^\s*qrec "([^"]+)"', body, re.M)
        api = names("tb_quiet_api")[1]
        for suite in ("attacks", "lab"):
            body, own = names(f"tb_quiet_{suite}")
            rounds = re.search(r"for n in ([\d ]+); do", body).group(1).split()
            tenants = re.search(r"for t in ([\w -]+); do", body).group(1).split()
            made = {i.replace("$t", t).replace("$n", n) for i in api + own for n in rounds for t in tenants}
            with self.subTest(suite):
                self.assertEqual(sorted(made), score.quiet_work(suite))

    def test_no_quiet_phase_counts_nothing(self):
        self.f.lines = self.f.lines[:-1]
        self.assertEqual(self.f.score()["false_alarms"]["audit"]["state"], score.NO_RESULT)

    def test_an_alert_on_a_control_is_listed(self):
        self.f.window("k-a-own-queue", 80000.0, 80005.0)
        self.f.log.insert(-1, event(FORBIDDEN, "k-a-own-queue", 80001.0))
        self.assertEqual(self.f.score()["alerts_on_controls"], [{"id": "k-a-own-queue", "rule": "tenant-forbidden"}])


class Shell(unittest.TestCase):
    """detect.sh and run-kind.sh against stubs that record what they were called with."""

    # kubectl appends an audit event for every request that carries a uid, as the API server would.
    KUBECTL = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/kubectl.calls"
uid=""
for a in "$@"; do case "$a" in --as-uid=*) uid=${a#--as-uid=} ;; esac; done
[ -z "$uid" ] || python3 - "$uid" "$STUB" <<'PY'
import datetime, json, sys
e = json.loads(open(sys.argv[2] + "/event.json").read())
e["impersonatedUser"]["uid"] = sys.argv[1]
e["requestReceivedTimestamp"] = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="microseconds").replace("+00:00", "Z")
open(sys.argv[2] + "/audit.log", "a").write(json.dumps(e) + "\n")
PY
case "$*" in
  *"logs -f deploy/gateway"*) exec tail -n +1 -F "$STUB/gateway.log" ;;
  *"-o json"*) cat "$STUB/objects.json" ;;
esac
"""
    # curl appends the line the gateway would write, under the request id it was sent.
    CURL = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/curl.calls"
id=""
for a in "$@"; do case "$a" in "X-Request-Id: "*) id=${a#X-Request-Id: } ;; esac; done
python3 - "$id" "$STUB" <<'PY'
import datetime, json, sys
e = json.loads(open(sys.argv[2] + "/line.json").read())
e["request_id"] = sys.argv[1]
e["ts"] = datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z")
open(sys.argv[2] + "/gateway.log", "a").write(json.dumps(e) + "\n")
PY
"""
    DOCKER = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/docker.calls"
case "$1" in
  ps) cat "$STUB/nodes" ;;
  exec) exec tail -n +1 -F "$STUB/audit.log" ;;
  *) exit 1 ;;
esac
"""
    KIND = r"""#!/usr/bin/env bash
echo "$*" >>"$STUB/kind.calls"
case "$*" in "get clusters") cat "$STUB/clusters" ;; *) exit 1 ;; esac
"""

    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)
        for sub in ("bin", "out", "work"):
            os.mkdir(self.p(sub))
        for name, body in (("kubectl", self.KUBECTL), ("curl", self.CURL), ("docker", self.DOCKER), ("kind", self.KIND)):
            self.put(f"bin/{name}", body)
            os.chmod(self.p(f"bin/{name}"), 0o755)
        self.put("event.json", json.dumps(ORDINARY))
        self.put("objects.json", json.dumps({"items": snapshot()}))
        self.put("nodes", "id1\nid2\n")
        self.put("clusters", "other\n")
        self.put("audit.log", "")
        self.put("gateway.log", "")
        self.put("line.json", json.dumps(gateway_line(200)))

    def p(self, *parts):
        return os.path.join(self.d, *parts)

    def put(self, name, text):
        with open(self.p(name), "w") as f:
            f.write(text)

    def read(self, name):
        if not os.path.exists(self.p(name)):
            return ""
        with open(self.p(name)) as f:
            return f.read()

    def env(self, **more):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("TB_", "KO_")) and k not in ("KEEP", "STOP_AFTER", "KUBECONFIG")}
        return dict(env, PATH=f"{self.p('bin')}:{os.environ['PATH']}", STUB=self.d, TMPDIR=self.d, **more)

    def sh(self, body, **more):
        script = f"""
set -euo pipefail
CLUSTER=tenant-attack CTX=${{CTX:-kind-tenant-attack}} OUT={self.p('out')} WORK={self.p('work')} LOG={self.p('out')}/run.log REPO={os.path.dirname(os.path.dirname(HERE))}
PLATFORM_NS=gpu-platform-control-plane-system TB_PLATFORM=${{TB_PLATFORM:-kind}} KCFG=private GW_URL=http://127.0.0.1:1
. {HERE}/../lib/kind-owned.sh
. {DETECT}/detect.sh
k() {{ kubectl --context "$CTX" "$@"; }}
as_tenant() {{ local t=$1; shift; kubectl --context "$CTX" --as="user-$t" --as-group="tenant:$t" "$@"; }}
mark() {{ printf 'run=%s\\nname=%s\\nnode=id1\\nnode=id2\\n' "$KO_RUN_ID" "$CLUSTER" >"$KO_MARK"; }}
trap tb_detect_stop EXIT
{body}
"""
        return subprocess.run(["bash", "-c", script], env=self.env(**{"TB_DETECT": "1", **more}), capture_output=True, text=True, timeout=120)

    def attempts(self):
        return [json.loads(x) for x in self.read("out/detect/attempts.jsonl").splitlines()]

    def test_without_the_switch_nothing_changes(self):
        r = self.sh("tb_detect_preflight; tb_detect_init attacks; tb_detect_begin; tb_mark a; k get x; tb_mark_end a; tb_detect_end false; tb_detect_stop",
                    TB_DETECT="0")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.read("kubectl.calls"), "--context kind-tenant-attack get x\n")
        self.assertFalse(os.path.exists(self.p("out/detect")))

    def test_only_a_tenants_request_carries_the_marker(self):
        r = self.sh("tb_detect_init attacks; tb_mark a; as_tenant train-a get x; k get y; tb_mark_end a; as_tenant train-a get z")
        self.assertEqual(r.returncode, 0, r.stderr)
        run = json.loads(self.read("out/detect/run.json"))["run"]
        self.assertEqual(self.read("kubectl.calls").splitlines(), [
            f"--as-uid={run}/a --context kind-tenant-attack --as=user-train-a --as-group=tenant:train-a get x",
            "--context kind-tenant-attack get y",
            "--context kind-tenant-attack --as=user-train-a --as-group=tenant:train-a get z"])

    def test_a_request_made_before_its_record_shares_the_records_window(self):
        r = self.sh('tb_detect_init attacks; attempt a as_tenant train-a create one; as_tenant train-a get x; attempt b as_tenant train-a create two\n'
                    'tb_mark a; tb_mark_end a; tb_mark b; tb_mark_end b; attempt c false && exit 9; exit 0')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual([(e["id"], e["at"]) for e in self.attempts()],
                         [("a", "start"), ("b", "start"), ("a", "end"), ("b", "end"), ("c", "start")])
        self.assertEqual([c.split("/")[1][0] if c.startswith("--as-uid") else "" for c in self.read("kubectl.calls").splitlines()], ["a", "", "b"])
        times = [e["time"] for e in self.attempts()]
        self.assertEqual(times, sorted(times))

    def test_the_audit_log_is_added_to_the_control_plane_only(self):
        self.put("kind.yaml", "kind: Cluster\nnodes:\n  - role: control-plane\n    extraPortMappings: [{containerPort: 1}]\n  - role: worker\n")
        r = self.sh(f"tb_detect_init attacks; tb_detect_kind_config {self.p('kind.yaml')}")
        self.assertEqual(r.returncode, 0, r.stderr)
        cp, worker = yaml.safe_load(self.read("kind.yaml"))["nodes"]
        self.assertEqual(worker, {"role": "worker"})
        self.assertEqual(cp["extraPortMappings"], [{"containerPort": 1}])
        patch = yaml.safe_load(cp["kubeadmConfigPatches"][0])
        args = {a["name"]: a["value"] for a in patch["apiServer"]["extraArgs"]}
        self.assertEqual(args["audit-log-mode"], "blocking")
        mounts = [v["mountPath"] for v in patch["apiServer"]["extraVolumes"]]
        self.assertIn(os.path.dirname(args["audit-policy-file"]), mounts)
        self.assertIn(os.path.dirname(args["audit-log-path"]), mounts)
        self.assertTrue(os.path.exists(os.path.join(cp["extraMounts"][0]["hostPath"], "policy.yaml")))

    def test_a_cluster_this_run_did_not_create_is_refused(self):
        cases = {"no marker": "", "another run": "mark; sed -i s/^run=.*/run=other/ $KO_MARK", "another name": "mark; sed -i s/^name=.*/name=x/ $KO_MARK",
                 "other nodes": "mark; sed -i s/id2/id3/ $KO_MARK", "another context": "mark; CTX=kind-platform"}
        for name, setup in cases.items():
            with self.subTest(name):
                shutil.rmtree(self.p("out"))
                os.mkdir(self.p("out"))
                shutil.rmtree(self.p("work"))
                os.mkdir(self.p("work"))
                r = self.sh(f"tb_detect_init attacks; {setup or ':'}; tb_detect_begin")
                self.assertNotEqual(r.returncode, 0)
                self.assertIn("refuse", r.stderr)
                self.assertEqual(self.read("kubectl.calls"), "")

    def test_a_run_from_begin_to_end_leaves_whole_evidence(self):
        r = self.sh("""mark; tb_detect_init attacks; tb_detect_begin
tb_mark a; as_tenant train-a create one; tb_mark_end a
quiet() { qrec own as_tenant train-a get jobs; }
tb_detect_end quiet""")
        self.assertEqual(r.returncode, 0, r.stderr + self.read("out/run.log"))
        self.assertIn("protections: all back", r.stdout)
        d = self.p("out/detect")
        run = json.loads(self.read("out/detect/run.json"))["run"]
        src = score.read_source(d, "audit")
        self.assertEqual(score.cut(src["status"], run, src["alerts"], src["seen"]), "")
        spans, problems = score.windows(self.attempts())
        self.assertEqual(problems, [])
        self.assertEqual([s["marker"] for s in src["seen"] if score.inside(s, spans["a"])], [f"{run}/a"])
        self.assertEqual(json.loads(self.read("out/detect/quiet.jsonl")), {"id": "own", "exit": 0})
        self.assertIn("exec tenant-attack-control-plane tail", self.read("docker.calls"))
        gw = score.read_source(d, "gateway")
        self.assertEqual(score.cut(gw["status"], run, gw["alerts"], gw["seen"]), "")
        self.assertEqual([x["marker"] for x in gw["seen"]], [f"{run}/sentinel-begin", f"{run}/sentinel-end"])
        self.assertEqual(json.loads(self.read("out/detect/invariants.json")), INVARIANTS)

    def test_the_lab_suite_has_no_gateway_to_read(self):
        r = self.sh("mark; tb_detect_init lab; tb_detect_begin; tb_detect_end true")
        self.assertEqual(r.returncode, 0, r.stderr + self.read("out/run.log"))
        self.assertEqual(self.read("curl.calls"), "")
        self.assertFalse(os.path.exists(self.p("out/detect/gateway.status.json")))

    def test_a_gateway_without_its_lines_stops_the_run(self):
        self.put("bin/curl", "#!/usr/bin/env bash\nexit 0\n")
        r = self.sh("mark; tb_detect_init attacks; tb_detect_begin", TB_SENTINEL_BOUND="1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("never read the gateway log", r.stderr)

    def test_a_request_through_the_gateway_carries_the_marker_it_can_keep(self):
        with open(os.path.join(HERE, "attacks.sh")) as f:
            source = f.read()
        body = "forward_up() { :; }\n" + "".join(re.search(rf"^{name}\(\) \{{.*?^\}}\n", source, re.S | re.M).group(0) for name in ("gw", "drain"))
        r = self.sh(body + "tb_detect_init attacks; touch $WORK/gw.body; tb_mark g-x@restored; gw key-a shared; drain key-a >/dev/null || true; tb_mark_end g-x@restored; gw key-a shared")
        self.assertEqual(r.returncode, 0, r.stderr)
        run = json.loads(self.read("out/detect/run.json"))["run"]
        ids = [json.loads(x)["request_id"] for x in self.read("gateway.log").splitlines()]
        self.assertEqual(ids, [f"{run}.g-x_restored"] * 11 + [""])
        self.assertEqual(gateway.marker_of(ids[0], run), f"{run}/g-x@restored")

    def test_quiet_work_that_was_refused_is_not_counted_as_done(self):
        doc = '{"workload": "w", "admitted": %s, "clusterQueue": %s}'
        cases = [
            ("wl", doc % ("true", '"gpu-train-a"'), 0), ("wl", doc % ("false", "null"), 1), ("wl", doc % ("false", '"gpu-train-a"'), 1),
            ("wl", doc % ("true", '"gpu-serve-a"'), 1),
            ("gw", "HTTP 200\ndata: [DONE]", 0), ("gw", "HTTP 401\n{}", 1), ("gw", "HTTP 429\n{}", 1), ("gw", "HTTP 500\nHTTP 200", 1),
        ]
        for tool, printed, code in cases:
            with self.subTest(printed):
                shutil.rmtree(self.p("out"))
                shutil.rmtree(self.p("work"))
                os.mkdir(self.p("out"))
                os.mkdir(self.p("work"))
                self.put("printed", printed)
                asks = {"wl": "tb_admitted train-a quiet-1", "gw": "tb_answered key-a shared"}[tool]
                r = self.sh(f'{tool}() {{ cat "$STUB/printed"; }}; tb_detect_init attacks; qrec own {asks}')
                self.assertEqual(r.returncode, 0, r.stderr)
                self.assertEqual(json.loads(self.read("out/detect/quiet.jsonl").splitlines()[-1]), {"id": "own", "exit": code})
                self.assertIn(printed.splitlines()[0], self.read("out/run.log"))

    def test_the_quiet_phase_reads_admissions_and_answers_through_those_checks(self):
        with open(os.path.join(DETECT, "detect.sh")) as f:
            quiet = [line.split('" ', 1)[1].split()[0] for line in f if line.strip().startswith("qrec ")]
        self.assertFalse({"wl", "gw"} & set(quiet))
        self.assertTrue({"tb_admitted", "tb_answered"} <= set(quiet))

    def test_a_quiet_phase_that_stops_early_has_no_end(self):
        r = self.sh("""mark; tb_detect_init attacks; tb_detect_begin
quiet() { qrec own as_tenant train-a get jobs; return 1; }
tb_detect_end quiet""")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("the quiet phase stopped early", r.stderr)
        self.assertEqual([e["at"] for e in self.attempts() if e.get("phase") == "quiet"], ["start"])

    def test_a_protection_left_off_is_written_down(self):
        less = json.dumps({"items": snapshot()[1:]})
        r = self.sh(f"""mark; tb_detect_init attacks; tb_detect_begin
echo '{less}' >{self.p('objects.json')}
tb_detect_end true""")
        self.assertIn("NetworkPolicy/train-a/p is gone", r.stdout)

    def test_a_detector_that_cannot_read_stops_the_run(self):
        self.put("bin/docker", self.DOCKER.replace('exec tail -n +1 -F "$STUB/audit.log"', "exit 1"))
        r = self.sh("mark; tb_detect_init attacks; tb_detect_begin", TB_SENTINEL_BOUND="1")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("never read the audit log", r.stderr)

    def runner(self, *args, **more):
        return subprocess.run([os.path.join(DETECT, "run-kind.sh"), *args], env=self.env(**{"PREFLIGHT_ONLY": "1", "MIN_AVAIL_GIB": "0", **more}),
                              capture_output=True, text=True, timeout=60)

    def test_the_runner_accepts_a_free_name(self):
        for suite in ("attacks", "lab"):
            r = self.runner(suite, self.p("new"))
            self.assertEqual((r.returncode, r.stdout), (0, f"preflight: ok for {suite}\n"), r.stderr)

    def test_the_runner_refuses(self):
        self.put("out/old", "")
        cases = [
            ("outside the cluster", ("contract", self.p("new")), {}),
            ("neither attacks nor lab", ("all", self.p("new")), {}),
            ("not TB_PLATFORM=eks", ("lab", self.p("new")), {"TB_PLATFORM": "eks"}),
            ("KEEP and STOP_AFTER", ("lab", self.p("new")), {"KEEP": "1"}),
            ("KEEP and STOP_AFTER", ("lab", self.p("new")), {"STOP_AFTER": "setup"}),
            ("is not empty", ("lab", self.p("out")), {}),
            ("of memory is available", ("lab", self.p("new")), {"MIN_AVAIL_GIB": "999999"}),
        ]
        for words, args, more in cases:
            with self.subTest(words):
                r = self.runner(*args, **more)
                self.assertEqual(r.returncode, 2)
                self.assertIn(words, r.stderr)

    def test_the_runner_refuses_a_taken_name(self):
        for suite, name in (("attacks", "tenant-attack"), ("lab", "tenantlab")):
            self.put("clusters", f"other\n{name}\n")
            r = self.runner(suite, self.p("new"))
            self.assertEqual(r.returncode, 2)
            self.assertIn("did not create it", r.stderr)
        self.assertEqual(set(self.read("kind.calls").splitlines()), {"get clusters"})

    def test_the_suites_refuse_eks_and_the_contract_themselves(self):
        for more, words in (({"TB_PLATFORM": "eks"}, "builds its own kind cluster"), ({"TB_SUITE": "contract"}, "outside the cluster")):
            r = self.sh("tb_detect_preflight", **more)
            self.assertNotEqual(r.returncode, 0)
            self.assertIn(words, r.stderr)


class Wiring(unittest.TestCase):
    """The suites call the hooks in the places the evidence depends on."""

    def text(self, name):
        with open(os.path.join(HERE, name)) as f:
            return f.read()

    def test_each_hook_stands_where_it_must(self):
        for name, first, last in (("attacks.sh", 'step "attack 1: gateway"', 'step "verdict"'), ("run.sh", 'echo "== api checks"', 'echo "== verdict"')):
            s = self.text(name)
            order = ["tb_detect_preflight ||", "tb_detect_init ", "tb_detect_kind_config ", 'ko_create "$CLUSTER"', "tb_detect_begin ", first,
                     "tb_detect_end ", last]
            if name == "attacks.sh":
                order[4:4] = ["tb_detect_gateway >>", "rollout status deploy/gateway"]
            at = [s.index(x) for x in order]
            self.assertEqual(at, sorted(at), name)
            rec = s[s.index("\nrec() {"):]
            rec = rec[:rec.index("\n}")]
            self.assertLess(rec.index("tb_mark "), rec.index('"$@"'))
            self.assertLess(rec.index('"$@"'), rec.index("tb_mark_end "))
            self.assertIn("cleanup() {\n  tb_detect_stop\n", s)

    def test_the_variants_are_sent_while_their_protection_is_away(self):
        s = self.text("attacks.sh")
        for call, away, back in (("tb_variants_in_b\n", "patch rolebinding tenant", "restore B's binding"),
                                 ("tb_variants_claim\n", "binding tenant-claim-binding", 'die "restore config/policy"'),
                                 ("tb_variants_metadata\n", "binding tenant-reserved-metadata", 'die "restore config/policy"'),
                                 ("tb_variants_release ||", "binding tenant-reserved-metadata", 'die "restore config/policy"')):
            at = s.index(call)
            self.assertLess(s.index(away), at, call)
            self.assertNotIn(back, s[s.index(away):at], call)
            self.assertIn(back, s[at:], call)

    def test_a_job_sent_before_its_record_is_marked_with_that_records_id(self):
        s = self.text("attacks.sh")
        marked = dict(re.findall(r"^attempt (\S+) submit train-a train-a (\S+) ", s, re.M))
        ids = "k-a-names-b-queue|k-a-via-foreign-localqueue|p-a-job-names-b-claim"
        read = dict(re.findall(rf'^rec "?((?:{ids})[^" ]*)"? (?:wl|joblog) train-a (\S+)', s, re.M))
        self.assertEqual(marked, read)
        self.assertEqual(len(read), 7)


if __name__ == "__main__":
    unittest.main()
