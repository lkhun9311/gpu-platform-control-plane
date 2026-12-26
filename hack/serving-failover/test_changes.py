"""Tests for changes.py against a fake kubectl that keeps its objects in a file."""

import json
import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))

# STORE maps kind/ns/name to an object, and FAULT makes one verb misbehave.
FAKE_KUBECTL = r"""#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
path, fault = os.environ["STORE"], os.environ.get("FAULT", "")
store = json.load(open(path))
def save(): json.dump(store, open(path, "w"))
del args[:3]
ns = "-"
if args[0] == "-n":
    ns = args[1]; del args[:2]
verb = args[0]
if verb == "exec":
    o = store.get("Pod/s/eng")
    print(" ".join(args), file=open(path + ".exec", "a"))
    if fault == "exec+gone": store.pop("Pod/s/eng", None); save()
    if fault.startswith("exec"): sys.exit('{"done": false}')
    print('{"done": true}'); sys.exit()
def version(o): o["metadata"]["resourceVersion"] = str(int(o["metadata"].get("resourceVersion", 0)) + 1)
if verb == fault.split("+")[0] and fault.endswith("+refuse"):
    sys.exit("Error from server: " + verb)
def key(o): return "/".join([o["kind"], o["metadata"].get("namespace") or "-", o["metadata"]["name"]])
if verb == "create" and "--dry-run=client" in args:
    print(sys.stdin.read())
elif verb == "create":
    o = json.load(sys.stdin)
    if key(o) in store:
        sys.exit("Error from server (AlreadyExists)")
    o["metadata"]["uid"] = "u%d" % len(store)
    store[key(o)] = o; save()
    if fault == "create+lost": sys.exit("Unable to connect to the server: timeout")
elif verb == "get":
    o = store.get("/".join([args[1], ns, args[2]]))
    if o: print(json.dumps(o))
elif verb == "patch":
    o = store["/".join([args[1], ns, args[2]])]
    if fault == "patch+swap": o["metadata"]["uid"] = "u-swapped"
    if fault == "patch+theirs" and "n" not in o.get("spec", {}): o["spec"]["n"] = "theirs"; version(o); save()
    if fault == "patch+status" and not o.get("moved"): o["moved"] = True; version(o); save()
    for op in json.load(sys.stdin):
        *up, last = op["path"].split("/")[1:]
        at = o
        for p in up: at = at[int(p)] if isinstance(at, list) else at[p]
        if op["op"] == "test":
            if at.get(last) != op["value"]: sys.exit("the server rejected our request: test failed")
        elif op["op"] == "remove": del at[last]
        else: at[last] = op["value"]
    version(o); save()
    if fault == "patch+lost": sys.exit("Unable to connect to the server: timeout")
elif verb == "delete":
    kinds = {"namespaces": "Namespace", "configmaps": "ConfigMap"}
    parts = args[2].strip("/").split("/")
    k = "/".join([kinds[parts[-2]], parts[3] if len(parts) == 6 else "-", parts[-1]])
    if store[k]["metadata"]["uid"] != json.load(sys.stdin)["preconditions"]["uid"]:
        sys.exit("Error from server (Conflict)")
    if fault != "delete+stuck": del store[k]
    save()
"""


def obj(kind, name, ns=None, **more):
    return {"kind": kind, "metadata": {"name": name, **({"namespace": ns} if ns else {})}, **more}


class Changes(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name
        path = os.path.join(self.tmp, "kubectl")
        with open(path, "w") as f:
            f.write(FAKE_KUBECTL)
        os.chmod(path, 0o755)
        self.saved = os.path.join(self.tmp, "saved")
        os.makedirs(self.saved)
        self.put({})

    def put(self, store):
        with open(os.path.join(self.tmp, "store"), "w") as f:
            json.dump(store, f)

    def store(self):
        with open(os.path.join(self.tmp, "store")) as f:
            return json.load(f)

    def run_it(self, *args, stdin="", fault="", run="run-1"):
        env = {**os.environ, "PATH": self.tmp + os.pathsep + os.environ["PATH"], "STORE": os.path.join(self.tmp, "store"), "FAULT": fault}
        return subprocess.run([sys.executable, "-I", os.path.join(HERE, "changes.py"), "--context", "c", "--dir", self.saved,
                               "--run", run, *args], input=stdin, env=env, capture_output=True, text=True, timeout=60)

    def ok(self, *args, **kw):
        r = self.run_it(*args, **kw)
        self.assertEqual(r.returncode, 0, r.stderr)
        return r

    def refused(self, want, *args, **kw):
        r = self.run_it(*args, **kw)
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn(want, r.stderr)

    DEP = {"Deployment/s/op": obj("Deployment", "op", "s", spec={"n": 1})}

    def dep(self, n=1, uid="u-dep"):
        d = json.loads(json.dumps(self.DEP))
        d["Deployment/s/op"]["metadata"].update(uid=uid, resourceVersion="1")
        d["Deployment/s/op"]["spec"] = {} if n is None else {"n": n}
        return d

    def n(self):
        return self.store()["Deployment/s/op"]["spec"].get("n")

    SET = ("set", "op", "Deployment", "s", "op", "/spec/n")

    def test_what_was_created_is_labelled_and_removed_again(self):
        self.ok("create", "ns", stdin=json.dumps(obj("Namespace", "a")) + json.dumps(obj("ConfigMap", "b", "a")))
        self.assertEqual({o["metadata"]["labels"]["failover-run"] for o in self.store().values()}, {"run-1"})
        self.ok("undo", "ns")
        self.assertEqual((self.store(), os.listdir(self.saved)), ({}, []))

    def test_an_object_that_was_there_is_refused_and_survives_the_undo(self):
        theirs = {"ConfigMap/a/b": obj("ConfigMap", "b", "a", data={"x": "theirs"})}
        theirs["ConfigMap/a/b"]["metadata"]["uid"] = "u-theirs"
        self.put(theirs)
        # The first object is made before the second is refused, so only the first is this run's to remove.
        self.refused("ConfigMap b was not created", "create", "x", stdin=json.dumps(obj("Namespace", "a")) + json.dumps(obj("ConfigMap", "b", "a")))
        self.assertEqual(len(self.store()), 2)
        self.ok("undo", "x")
        self.assertEqual(self.store(), theirs)

    def test_a_create_whose_answer_was_lost_is_still_this_runs(self):
        self.ok("create", "ns", stdin=json.dumps(obj("Namespace", "a")), fault="create+lost")
        self.ok("undo", "ns")
        self.assertEqual(self.store(), {})

    def test_another_object_under_the_same_name_is_left_alone(self):
        self.ok("create", "ns", stdin=json.dumps(obj("Namespace", "a")))
        s = self.store()
        s["Namespace/-/a"]["metadata"].update(uid="u-later", labels={"failover-run": "run-2"})
        self.put(s)
        self.ok("undo", "ns")
        self.assertEqual(self.store(), s)

    def test_a_delete_that_failed_or_never_finished_stays_in_the_journal(self):
        self.ok("create", "ns", stdin=json.dumps(obj("Namespace", "a")))
        self.refused("was not deleted", "undo", "ns", "--wait", "1", fault="delete+refuse")
        self.refused("still there", "undo", "ns", "--wait", "1", fault="delete+stuck")
        self.assertEqual(self.ok("tags").stdout.split(), ["ns"])

    def test_a_read_that_failed_is_not_an_absence(self):
        self.ok("create", "ns", stdin=json.dumps(obj("Namespace", "a")))
        self.refused("could not read", "undo", "ns", fault="get+refuse")
        self.assertEqual(self.ok("tags").stdout.split(), ["ns"])

    def test_a_value_set_twice_goes_back_to_the_first_one(self):
        self.put(self.dep(1))
        self.ok(*self.SET, "2")
        self.ok(*self.SET, "3")
        self.assertEqual(self.n(), 3)
        self.ok("undo", "op")
        self.assertEqual((self.n(), os.listdir(self.saved)), (1, []))

    def test_an_absent_value_comes_and_goes(self):
        self.put(self.dep(None))
        self.ok(*self.SET, '"key"')
        self.ok("undo", "op")
        self.assertIsNone(self.n())
        self.put(self.dep(1))
        self.ok(*self.SET, "absent")
        self.assertIsNone(self.n())
        self.ok("undo", "op")
        self.assertEqual(self.n(), 1)

    def test_a_value_that_needs_no_change_is_not_journalled(self):
        self.put(self.dep(2))
        self.ok(*self.SET, "2")
        self.assertEqual(os.listdir(self.saved), [])

    def test_a_patch_whose_answer_was_lost_is_undone_too(self):
        self.put(self.dep(1))
        self.ok(*self.SET, "2", fault="patch+lost")
        self.ok("undo", "op")
        self.assertEqual(self.n(), 1)

    def test_a_patch_that_was_refused_changes_nothing_and_undoes_to_nothing(self):
        self.put(self.dep(1))
        self.refused("was not patched", *self.SET, "2", fault="patch+refuse")
        self.ok("undo", "op")
        self.assertEqual(self.n(), 1)

    def test_a_value_someone_else_wrote_since_is_reported_and_kept(self):
        self.put(self.dep(1))
        self.ok(*self.SET, "2")
        self.put(self.dep(7))
        self.refused("changed by someone else", *self.SET, "3")
        self.refused("changed by someone else", "undo", "op")
        self.assertEqual((self.n(), self.ok("tags").stdout.split()), (7, ["op"]))

    def test_a_replaced_object_is_not_the_one_that_was_changed(self):
        self.put(self.dep(1))
        self.ok(*self.SET, "2")
        self.put(self.dep(2, uid="u-new"))
        self.ok("undo", "op")
        self.assertEqual(self.n(), 2)

    def test_an_object_replaced_between_the_read_and_the_patch_is_not_patched(self):
        self.put(self.dep(1))
        self.refused("was not patched", *self.SET, "2", fault="patch+swap")
        self.assertEqual(self.n(), 1)

    def test_a_value_that_appears_while_an_absent_one_is_being_set_is_kept(self):
        self.put(self.dep(1))
        self.ok(*self.SET, "absent")
        self.refused("was not patched", "undo", "op", fault="patch+theirs")
        self.assertEqual((self.n(), self.ok("tags").stdout.split()), ("theirs", ["op"]))

    def test_a_value_whose_parent_went_with_it_comes_back(self):
        self.put(self.dep(1))
        self.ok(*self.SET, "absent")
        s = self.store()
        del s["Deployment/s/op"]["spec"]
        self.put(s)
        self.ok("undo", "op")
        self.assertEqual(self.n(), 1)

    def test_an_object_whose_status_moved_on_is_read_again(self):
        self.put(self.dep(None))
        self.ok(*self.SET, "2", fault="patch+status")
        self.assertEqual(self.n(), 2)

    def test_a_journal_that_cannot_be_written_changes_nothing(self):
        self.put(self.dep(1))
        os.rmdir(self.saved)
        self.refused("", *self.SET, "2")
        self.refused("", "create", "ns", stdin=json.dumps(obj("Namespace", "a")))
        self.assertEqual(self.store(), self.dep(1))

    CID = "ab" * 32
    FREEZE = ("freeze", "freeze", "s", "eng", "c", "stopper-0")

    def engine(self, uid="u-1", cid=CID):
        self.put({"Pod/s/eng": {"kind": "Pod", "metadata": {"name": "eng", "namespace": "s", "uid": uid},
                                "status": {"containerStatuses": [{"containerID": "containerd://" + cid}] if cid else []}}})

    def execs(self):
        path = os.path.join(self.tmp, "store.exec")
        if not os.path.exists(path):
            return []
        with open(path) as f:
            return [x.split()[-2] for x in f]

    def test_a_frozen_engine_is_thawed_by_its_container(self):
        self.engine()
        self.assertEqual(json.loads(self.ok(*self.FREEZE).stdout), {"done": True})
        self.ok("undo", "freeze")
        self.assertEqual((self.execs(), os.listdir(self.saved)), (["freeze", "thaw"], []))

    def test_a_container_that_is_not_the_frozen_one_is_not_signalled(self):
        for over in ({"cid": "cd" * 32}, {"uid": "u-2"}):
            self.engine()
            self.ok(*self.FREEZE)
            self.engine(**over)
            n = len(self.execs())
            self.ok("undo", "freeze")
            self.assertEqual((len(self.execs()), os.listdir(self.saved)), (n, []))

    def test_a_freeze_that_failed_is_in_the_journal_and_so_is_a_thaw_that_did(self):
        self.engine()
        self.refused("did not finish", *self.FREEZE, fault="exec+refuse")
        self.assertEqual(self.ok("tags").stdout.split(), ["freeze"])
        self.refused("did not finish", "undo", "freeze", fault="exec+refuse")
        self.assertEqual(self.ok("tags").stdout.split(), ["freeze"])
        # One that ends under the signal has nothing left to thaw.
        self.ok("undo", "freeze", fault="exec+gone")
        self.assertEqual(self.ok("tags").stdout.split(), [])

    def test_a_pod_without_one_running_container_is_not_frozen(self):
        self.engine(cid="")
        self.refused("no one running container", *self.FREEZE)
        self.assertEqual((self.execs(), os.listdir(self.saved)), ([], []))

    def test_changes_are_undone_newest_first(self):
        self.put(self.dep(1))
        self.ok("create", "first", stdin=json.dumps(obj("Namespace", "a")))
        self.ok(*self.SET, "2")
        self.ok("create", "third", stdin=json.dumps(obj("Namespace", "b")))
        self.assertEqual(self.ok("tags").stdout.split(), ["third", "op", "first"])

    def test_the_journal_of_a_key_is_readable_by_its_owner_only(self):
        self.put(self.dep(None))
        self.ok(*self.SET, '"key"')
        self.assertEqual(os.stat(os.path.join(self.saved, "change-op.json")).st_mode & 0o777, 0o600)


if __name__ == "__main__":
    unittest.main()
