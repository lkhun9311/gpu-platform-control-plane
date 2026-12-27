"""Takes the replicas a release's check found wrong out of the Service, while the release is followed.

  releaseCli ... stream <namespace> <name> <generation> | contain.py --kubeconfig F --namespace NS --name NAME --generation G [--act --ledger L]
  contain.py --kubeconfig F --namespace NS --name NAME --check POD

It reads StreamRollout's messages as ReleaseCli prints them, and prints one JSON line for each replica it decided about.
Without --act it changes nothing and says what it would do.
With --act it takes app.kubernetes.io/instance off the Pod, which the Service selects by.
The Pod keeps running for a diagnosis, and its GPU stays taken until somebody deletes it.

Only a replica with `differs` is ever touched: one that matches, or that nobody could judge, is left alone.
The deployment must still be the object and the generation the check is about, and is read again before each removal.
Nothing is taken out while no replica of the release answers, because clients would then get no answer in place of a wrong one.
At least one of them must also be Ready and among the Service's endpoints at the moment of the removal, and not only in the message.
It stops after MOST replicas for each generation of the release, because more wrong ones than that are for a person to judge.
The ledger is where they are counted, so that a step that is started again goes on counting; one that cannot be read stops it.
Before each removal the API server is asked, as a dry run, for a change that the policy forbids, and nothing is done unless the policy refuses it.
--check asks the same about one engine Pod, and whether the removal would be allowed, and changes nothing.
A connection that is already open stays with the Pod, so the gateway needs --retire-left-endpoints for this to end the wrong answers.
READY afterwards says that every replica behind the Service is right, and not that no client is still on such a connection.

The rights are in config/release-containment; install-containment.sh installs them, and nothing else does.
They work only with a token that lasts 15 minutes at most, which the kubeconfig has to hold.
Exit status: 0 when every wrong replica that was named was taken out or had left, 1 when one was not or the check could not be followed, and 2 for a wrong call.
A 0 does not say that the release is right; READY in the stream does.
"""

import argparse
import fcntl
import json
import subprocess
import sys
import time

INSTANCE = "app.kubernetes.io/instance"
MARK = "platform.lkhun9311.github.io/taken-out-of"
PROBE = "platform.lkhun9311.github.io/containment-probe"
# How the API server names the policy that refused; a refusal by RBAC or by another policy says nothing about this one.
REFUSED_BY = "ValidatingAdmissionPolicy 'release-containment'"
MOST = 2
CALL_S = 10


def targets(message, generation, uid=None):
    """The replicas this message found to serve something else, and why nothing is done when that is not enough to act on."""
    if message.get("state") != "ROLLOUT_STATE_SERVED_MISMATCH":
        return [], None
    # A message about another release says nothing about which replica is wrong for this one.
    if {str(message.get(k)) for k in ("targetGeneration", "generation", "observedGeneration")} != {str(generation)}:
        return [], "the check is not about this generation"
    replicas = (message.get("served") or {}).get("replicas") or []
    wrong = [r for r in replicas if r.get("differs") is True and r.get("matches") is not True and r.get("pod") and r.get("podUid")]
    # One that was deleted and made again counts its generations from one, so the number alone can name either.
    if uid is not None and message.get("uid") != uid:
        return wrong, "the check does not say that it is about this deployment and not an earlier one of the name"
    if wrong and not any(r.get("matches") is True for r in replicas):
        return wrong, "no replica of the release answers"
    return wrong, None


def refusal(pod, uid, name):
    """Why this Pod must not be touched, or None."""
    meta = pod.get("metadata", {})
    if meta.get("uid") != uid:
        return "gone", "another Pod has this name now"
    if meta.get("deletionTimestamp"):
        return "leaving", "it is being deleted"
    if (meta.get("labels") or {}).get(INSTANCE) != name:
        return "gone", "it is not behind this deployment's Service"
    return None


def patch(pod, name):
    """Removes one label and records it, and only on the very object that was read."""
    def path(label):
        return "/metadata/labels/" + label.replace("~", "~0").replace("/", "~1")
    meta = pod["metadata"]
    return [{"op": "test", "path": "/metadata/uid", "value": meta["uid"]},
            {"op": "test", "path": "/metadata/resourceVersion", "value": meta["resourceVersion"]},
            {"op": "remove", "path": path(INSTANCE)},
            {"op": "add", "path": path(MARK), "value": name}]


class Kubectl:
    def __init__(self, access, namespace):
        self.base = ["kubectl", *access, "-n", namespace, f"--request-timeout={CALL_S}s"]

    def _run(self, *args):
        out = subprocess.run([*self.base, *args], capture_output=True, text=True, timeout=CALL_S + 5, check=False)
        if out.returncode != 0:
            raise RuntimeError(out.stderr.strip()[:600] or f"kubectl exited {out.returncode}")
        return out.stdout

    def get(self, pod):
        return json.loads(self._run("get", "pod", pod, "-o", "json", "--ignore-not-found") or "{}")

    def release(self, name):
        """The deployment as an object and a generation, so one that was made again under the name is another."""
        meta = json.loads(self._run("get", "inferencedeployments.platform.lkhun9311.github.io", name, "-o", "json"))["metadata"]
        return meta["uid"], meta["generation"]

    def behind(self, service):
        """The UIDs of the Pods the Service sends new connections to; an endpoint without a word on Ready is ready, as the API defines it."""
        slices = json.loads(self._run("get", "endpointslices.discovery.k8s.io", "-l", f"kubernetes.io/service-name={service}", "-o", "json"))["items"]
        return {e["targetRef"].get("uid") for s in slices for e in s.get("endpoints") or []
                if e.get("targetRef") and (e.get("conditions") or {}).get("ready") is not False}

    def patch(self, pod, ops, dry_run=False):
        self._run("patch", "pod", pod, "--type=json", "-p", json.dumps(ops), *(["--dry-run=server"] if dry_run else []))


class Ledger:
    """The replicas taken out for one generation of a release, kept in a file because this step is started again for every stream."""

    def __init__(self, path, namespace, name, generation):
        self.path, self.key = path, {"namespace": namespace, "name": name, "generation": generation}

    def reserve(self, uid):
        """Whether this replica may still be taken out, counted from now on if it may.

        The file is locked from the count to the new line, since a second step on the same release may ask at the same moment.
        """
        with open(self.path, "a+", encoding="utf-8") as f:
            fcntl.flock(f, fcntl.LOCK_EX)
            f.seek(0)
            rows = [json.loads(line) for line in f if line.strip()]
            taken = {r["podUid"] for r in rows if {k: r[k] for k in self.key} == self.key}
            if uid not in taken:
                if len(taken) >= MOST:
                    return False
                f.write(json.dumps({**self.key, "podUid": uid, "t": time.time()}) + "\n")
        return True


def unguarded(kube, pod):
    """Why the policy is not known to hold this identity to its one change, or None once it refused another one."""
    path = "/metadata/labels/" + PROBE.replace("/", "~1")
    try:
        kube.patch(pod, [{"op": "add", "path": path, "value": "refused"}], dry_run=True)
    except RuntimeError as e:
        return None if REFUSED_BY in str(e) else f"the policy did not refuse a forbidden change; the answer was: {e}"
    return "the policy is not in force: a forbidden change was allowed"


def check(kube, name_of_pod, name):
    """Why this step could not take out a replica, asked without changing one, or None."""
    try:
        why = unguarded(kube, name_of_pod)
        if why:
            return why
        kube.behind(name)
        kube.release(name)
        kube.patch(name_of_pod, patch(kube.get(name_of_pod), name), dry_run=True)
    except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as e:
        return f"{type(e).__name__}: {e}"
    return None


def serves(pod, uid, name):
    ready = any(c.get("type") == "Ready" and c.get("status") == "True" for c in pod.get("status", {}).get("conditions", []))
    return ready and refusal(pod, uid, name) is None


def contain(kube, replica, right, name, release, act, ledger):
    """What was done about one wrong replica: removed, would-remove, leaving, gone, stopped or failed."""
    uid = replica["podUid"]
    try:
        # The kubelet writes the Pod's status meanwhile, which the patch's own test refuses, so it is read again.
        for attempt in range(3):
            pod = kube.get(replica["pod"])
            if not pod:
                return "gone", "it does not exist any more"
            no = refusal(pod, uid, name)
            if no:
                return no
            if not act:
                return "would-remove", replica.get("reason", "")
            # The message is from before, and after a rollback the replica it calls wrong can be the right one.
            if kube.release(name) != release:
                return "stopped", "the deployment has moved on since the check began, so what was wrong for it may be right now"
            # The Pod can still say Ready when the Service has already dropped it, so both are asked.
            behind = kube.behind(name)
            if not any(r["podUid"] in behind and serves(kube.get(r["pod"]), r["podUid"], name) for r in right):
                return "stopped", "no replica of the release is Ready behind the Service now, and the last one that answers stays"
            why = unguarded(kube, replica["pod"])
            if why:
                return "failed", why
            # Counted before it is done, so a step that ends in between has counted one too many and never one too few.
            if not ledger.reserve(uid):
                return "stopped", f"{MOST} replicas were already taken out for this generation, and a person has to judge the rest"
            # A rollback may have gone through while the questions above were asked, so it is asked again as the last thing before the change.
            if kube.release(name) != release:
                return "stopped", "the deployment moved on while this replica was looked at, so what was wrong for it may be right now"
            try:
                kube.patch(replica["pod"], patch(pod, name))
                return "removed", replica.get("reason", "")
            except RuntimeError:
                if attempt == 2:
                    raise
        raise AssertionError("unreachable")
    except (RuntimeError, OSError, ValueError, KeyError, TypeError, subprocess.TimeoutExpired) as e:
        return "failed", f"{type(e).__name__}: {e}"


def follow(lines, kube, name, generation, act, say, ledger):
    """Acts on each message as it arrives; what is still wrong at the end is what the last word on each replica says."""
    last = {"nothing": "failed"}
    try:
        release = (kube.release(name)[0] if act else None, generation)
    except (RuntimeError, OSError, ValueError, KeyError, subprocess.TimeoutExpired) as e:
        say({"action": "unreadable", "reason": f"the deployment could not be read: {e}"})
        return 1
    for line in lines:
        if not line.strip():
            continue
        try:
            message = json.loads(line)
        except ValueError:
            message = None
        if not isinstance(message, dict):
            say({"action": "unreadable", "reason": "a line is not a message"})
            last["unreadable"] = "failed"
            continue
        last.pop("nothing", None)
        if "error" in message:
            say({"action": "unreadable", "reason": f"the control API ended the stream: {message['error']}"})
            last["unreadable"] = "failed"
        wrong, why = targets(message, generation, release[0])
        answers = (message.get("served") or {}).get("replicas") or []
        # A Pod is asked at each of its addresses, and one that is wrong at any of them is no replica to fall back on.
        differs = {r.get("podUid") for r in answers if r.get("differs") is True}
        right = [r for r in answers if r.get("matches") is True and r.get("pod") and r.get("podUid") and r["podUid"] not in differs]
        for r in wrong:
            uid = r["podUid"]
            if last.get(uid) in ("removed", "would-remove"):
                continue
            action, reason = ("left", why) if why else contain(kube, r, right, name, release, act, ledger)
            # The stream repeats itself while nothing changes, and one line for each change is enough.
            if last.get(uid) != action:
                say({"action": action, "pod": r["pod"], "podUid": uid, "reason": reason})
            last[uid] = action
    return 1 if any(a in ("failed", "left", "stopped", "would-remove") for a in last.values()) else 0


def main(argv):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    for flag in ("--namespace", "--name"):
        p.add_argument(flag, required=True)
    access = p.add_mutually_exclusive_group(required=True)
    access.add_argument("--kubeconfig")
    access.add_argument("--context")
    p.add_argument("--generation", type=int)
    p.add_argument("--act", action="store_true")
    p.add_argument("--ledger")
    p.add_argument("--check", metavar="POD")
    a = p.parse_args(argv)
    kube = Kubectl(["--kubeconfig", a.kubeconfig] if a.kubeconfig else ["--context", a.context], a.namespace)
    if a.check:
        why = check(kube, a.check, a.name)
        print(why or "the release step may take this replica out, and the policy refuses anything else")
        return 1 if why else 0
    if a.generation is None:
        p.error("--generation is required")
    if a.act and not a.ledger:
        p.error("--act needs --ledger, where it counts what it took out")
    return follow(iter(sys.stdin.readline, ""), kube, a.name, a.generation, a.act,
                  lambda row: print(json.dumps({"t": time.time(), **row}), flush=True), Ledger(a.ledger, a.namespace, a.name, a.generation))


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
