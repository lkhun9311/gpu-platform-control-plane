"""Takes the replicas a release's check found wrong out of the Service, while the release is followed.

  releaseCli ... stream <namespace> <name> <generation> | contain.py --context C --namespace NS --name NAME --generation G [--act] [--as USER]

It reads StreamRollout's messages as ReleaseCli prints them, and prints one JSON line for each replica it decided about.
Without --act it changes nothing and says what it would do.
With --act it takes app.kubernetes.io/instance off the Pod, which the Service selects by.
The Pod keeps running for a diagnosis, and its GPU stays taken until somebody deletes it.

Only a replica with `differs` is ever touched: one that matches, or that nobody could judge, is left alone.
Nothing is taken out while no replica of the release answers, because clients would then get no answer in place of a wrong one.
A connection that is already open stays with the Pod, so the gateway needs --retire-left-endpoints for this to end the wrong answers.
READY afterwards says that every replica behind the Service is right, and not that no client is still on such a connection.

The rights are in config/release-containment, which nothing installs by itself.
Exit status: 0 when every wrong replica that was named was taken out or had left, 1 when one was not or the check could not be followed, and 2 for a wrong call.
A 0 does not say that the release is right; READY in the stream does.
"""

import argparse
import json
import subprocess
import sys
import time

INSTANCE = "app.kubernetes.io/instance"
MARK = "platform.lkhun9311.github.io/taken-out-of"
CALL_S = 10


def targets(message, generation):
    """The replicas this message found to serve something else, and why nothing is done when that is not enough to act on."""
    if message.get("state") != "ROLLOUT_STATE_SERVED_MISMATCH":
        return [], None
    # A message about another release says nothing about which replica is wrong for this one.
    if {str(message.get(k)) for k in ("targetGeneration", "generation", "observedGeneration")} != {str(generation)}:
        return [], "the check is not about this generation"
    replicas = (message.get("served") or {}).get("replicas") or []
    wrong = [r for r in replicas if r.get("differs") is True and r.get("matches") is not True and r.get("pod") and r.get("podUid")]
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
    def __init__(self, context, namespace, user):
        self.base = ["kubectl", "--context", context, "-n", namespace, f"--request-timeout={CALL_S}s"] + (["--as", user] if user else [])

    def _run(self, *args):
        out = subprocess.run([*self.base, *args], capture_output=True, text=True, timeout=CALL_S + 5, check=False)
        if out.returncode != 0:
            raise RuntimeError(out.stderr.strip()[-200:] or f"kubectl exited {out.returncode}")
        return out.stdout

    def get(self, pod):
        return json.loads(self._run("get", "pod", pod, "-o", "json", "--ignore-not-found") or "{}")

    def patch(self, pod, ops):
        self._run("patch", "pod", pod, "--type=json", "-p", json.dumps(ops))


def contain(kube, replica, name, act):
    """What was done about one wrong replica: removed, would-remove, leaving, gone or failed."""
    try:
        # The kubelet writes the Pod's status meanwhile, which the patch's own test refuses, so it is read again.
        for attempt in range(3):
            pod = kube.get(replica["pod"])
            if not pod:
                return "gone", "it does not exist any more"
            no = refusal(pod, replica["podUid"], name)
            if no:
                return no
            if not act:
                return "would-remove", replica.get("reason", "")
            try:
                kube.patch(replica["pod"], patch(pod, name))
                return "removed", replica.get("reason", "")
            except RuntimeError:
                if attempt == 2:
                    raise
        raise AssertionError("unreachable")
    except (RuntimeError, OSError, ValueError, subprocess.TimeoutExpired) as e:
        return "failed", f"{type(e).__name__}: {e}"


def follow(lines, kube, name, generation, act, say):
    """Acts on each message as it arrives; what is still wrong at the end is what the last word on each replica says."""
    last = {"nothing": "failed"}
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
        wrong, why = targets(message, generation)
        for r in wrong:
            uid = r["podUid"]
            if last.get(uid) in ("removed", "would-remove"):
                continue
            action, reason = ("left", why) if why else contain(kube, r, name, act)
            # The stream repeats itself while nothing changes, and one line for each change is enough.
            if last.get(uid) != action:
                say({"action": action, "pod": r["pod"], "podUid": uid, "reason": reason})
            last[uid] = action
    return 1 if any(a in ("failed", "left", "would-remove") for a in last.values()) else 0


def main(argv):
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    for flag in ("--context", "--namespace", "--name"):
        p.add_argument(flag, required=True)
    p.add_argument("--generation", required=True, type=int)
    p.add_argument("--act", action="store_true")
    p.add_argument("--as", dest="user", default="")
    a = p.parse_args(argv)
    return follow(iter(sys.stdin.readline, ""), Kubectl(a.context, a.namespace, a.user), a.name, a.generation, a.act,
                  lambda row: print(json.dumps({"t": time.time(), **row}), flush=True))


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
