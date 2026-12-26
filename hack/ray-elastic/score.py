"""Judges the repetitions run.sh recorded, by the rules registered in 2026-12-25-preempt-readmit/README.md.

Usage:
  score.py OUT_DIR [--write]   every repetition and the study's verdict; --write also saves result.json and result.md
  score.py --valid REP_DIR     exit 0 when the repetition is valid, 1 when it is not

Every figure comes from the recorded rows; a repetition whose rows cannot support one is refused with the reason.
"""

import glob
import gzip
import json
import os
import re
import statistics
import sys

WATCHES = {"workloads", "clusterqueues", "rayjobs", "rayclusters", "pods", "events", "jobs"}
WORKERS = "workers"
SPEC_WORKERS = 3
MIN_WORKERS = 1
MIN_VALID = 5
REPLACES = "kueue.x-k8s.io/workload-slice-replacement-for"
TASKS = 152
AUTOSCALER = "python-requests"


def millis(q):
    """A Kubernetes CPU quantity in millicores."""
    m = re.fullmatch(r"(\d+(?:\.\d+)?)(m?)", str(q))
    if not m:
        raise ValueError(f"not a CPU quantity: {q!r}")
    return round(float(m[1]) * (1 if m[2] else 1000))


def rows_of(path):
    for p, op in ((path, open), (path + ".gz", gzip.open)):
        if os.path.exists(p):
            with op(p, "rt") as f:
                return [json.loads(line) for line in f if line.strip()]
    return []


def progress_of(path):
    """The driver's rows; a line cut by the head's death is not JSON and is the one thing skipped."""
    out = []
    if os.path.exists(path):
        with open(path) as f:
            for line in f:
                try:
                    out.append(json.loads(line))
                except ValueError:
                    continue
    return out


def true(obj, cond):
    return next((c for c in obj.get("conditions") or [] if c["type"] == cond and c["status"] == "True"), None)


def is_ray(wl):
    return any(o.startswith("RayJob/") for o in wl.get("owners") or [])


def granted(wl, name=WORKERS):
    for a in (wl.get("admission") or {}).get("podSetAssignments") or []:
        if a["name"] == name:
            return a.get("count")
    return None


def asked(wl, name=WORKERS):
    return next((p["count"] for p in wl.get("podSets") or [] if p["name"] == name), None)


def pod_cpu(requests):
    return sum(millis(r.get("cpu", "0")) for r in requests)


def held_cpu(wl):
    """The CPU a slice holds: a scale-down lowers the spec's count in place and leaves the admitted count as it was."""
    if not wl.get("admission") or true(wl, "Finished"):
        return 0
    return sum(min(p["count"], granted(wl, p["name"]) or 0) * pod_cpu(p["requests"]) for p in wl["podSets"])


def quota_held(state, ns):
    """The sum over workloads, counting a slice and its admitted replacement once, as Kueue's own accounting does."""
    live = [w for w in state.values() if held_cpu(w)]
    replaced = {w.get("annotations", {}).get(REPLACES) for w in live}
    return sum(held_cpu(w) for w in live if f"{ns}/{w['name']}" not in replaced)


def replay(rows, kind):
    """(time, state after the event, the object) for each event of one kind; a deleted object leaves the state."""
    state = {}
    for r in rows:
        if r["kind"] != kind or "obj" not in r:
            continue
        o = r["obj"]
        if r["type"] == "DELETED":
            state.pop(o["uid"], None)
        else:
            state[o["uid"]] = o
        yield r["t"], state, o


def first(it):
    return next(iter(it), None)


def diff(a, b):
    return None if a is None or b is None else round(b - a, 1)


def score_rep(meta, rows, marks, progress, left):
    """One repetition as a flat dict: `invalid` lists why it cannot be judged, and the rest are its measurements."""
    bad = []
    arm, ns = meta["arm"], f"re-{meta['arm']}-{meta['n']}"
    out = {"arm": arm, "n": meta["n"], "invalid": bad}
    if meta.get("image") != f"ray-elastic/kueue:{arm}":
        bad.append("the running Kueue image is not this arm's")
    if {r["kind"] for r in rows if r["type"] == "WATCHING"} != WATCHES:
        bad.append("not every watch started")
    if any(r["type"] == "GAP" for r in rows):
        bad.append("a watch has a gap")
    at = {m["mark"]: m["t"] for m in marks}
    if "quota-freed" not in at:
        bad.append(f"the sequence stopped after {marks[-1]['mark'] if marks else 'nothing'}")
        return out
    freed = at["quota-freed"]
    # Without its rows nothing below can be read, and an exception here would lose the other repetitions' report.
    silent = [k for k in ("workloads", "clusterqueues", "rayjobs", "rayclusters", "pods") if not any(r["kind"] == k and "obj" in r for r in rows)]
    if silent:
        bad.append(f"no {', '.join(silent)} were recorded")
        return out

    # The mark is written when the runner asks for the first preemptor's deletion; the quota is free when Kueue lets it go.
    released = first(r["t"] for r in rows if r["kind"] == "workloads" and "obj" in r and r["t"] >= freed and "Job/keep" in r["obj"].get("owners", [])
                     and (r["type"] == "DELETED" or not r["obj"].get("admission") or true(r["obj"], "Finished")))
    if released is None:
        bad.append("the first preemptor's quota was never seen to be freed")
        return out
    freed = released

    # Setup: the autoscaler, and not this harness, lowers the first RayCluster to one worker.
    clusters = [(t, r["type"], r["obj"]) for r in rows if r["kind"] == "rayclusters" and "obj" in r for t in [r["t"]]]
    uids = list(dict.fromkeys(o["uid"] for _, _, o in clusters))
    early = [o for t, _, o in clusters if o["uid"] == uids[0] and t < at.get("keep-admitted", 0)]
    before = [o["workerGroups"][0]["replicas"] for o in early]
    # The autoscaler is the only client that writes the RayCluster over plain HTTP, and its writes carry that manager.
    autoscaled = any(AUTOSCALER in (o.get("managers") or []) for o in early)
    if not before or before[0] != SPEC_WORKERS or before[-1] != MIN_WORKERS or not autoscaled:
        bad.append("the autoscaler did not scale the first RayCluster from 3 to 1 before the other Jobs came")

    slices = [(t, o) for t, _, o in replay(rows, "workloads") if is_ray(o)]
    evicted = first(t for t, o in slices if true(o, "Evicted"))
    if evicted is None or not any(true(o, "Preempted") for _, o in slices):
        bad.append("the RayJob was not evicted by preemption")
        return out
    first_name = clusters[0][2]["name"]
    gone = first(t for t, kind, o in clusters if o["uid"] == uids[0] and kind == "DELETED")
    if gone is None:
        bad.append("the first RayCluster was not deleted")
        return out
    # Readmission: a slice with an admission and no eviction, once the first RayCluster is gone.
    back = first((t, o) for t, o in slices if t > gone and o.get("admission") and not true(o, "Evicted") and not true(o, "Finished"))
    if back is None or back[0] > freed:
        bad.append("the RayJob was not readmitted while quota was short")
        return out
    readmitted, slice_ = back
    out["granted"], out["asked"] = granted(slice_), asked(slice_)
    if (out["granted"], out["asked"]) != (MIN_WORKERS, SPEC_WORKERS):
        bad.append(f"readmitted with {out['granted']} of {out['asked']} workers, not {MIN_WORKERS} of {SPEC_WORKERS}")

    # Primary: does the RayJob run on the readmitted slice while quota is short?
    jobs = [(t, o) for t, _, o in replay(rows, "rayjobs")]
    # A watch that went quiet would leave the job unsuspended for ever and read as a job that held quota for nothing.
    if not any(t > evicted and o["suspend"] for t, o in jobs):
        bad.append("the RayJob was not seen suspended after its eviction")
    unsuspended = first(t for t, o in jobs if t > evicted and not o["suspend"] and any(s for u, s in jobs if evicted < u < t and s["suspend"]))
    second = first(t for t, kind, o in clusters if o["uid"] != uids[0] and kind == "ADDED")
    fresh = [r for r in progress if r["attempt"] > 1]
    # The registered rule names the second attempt; a later one that does the work means the second did not.
    advanced = first(r["t"] for r in fresh if r["ev"] == "task" and r["attempt"] == 2)
    probe = first(t for t, o in slices if readmitted <= t < freed and o.get("annotations", {}).get(REPLACES) == f"{ns}/{slice_['name']}")
    out["probe_pending_in_hold"] = probe is not None
    out["unsuspended_in_hold"] = unsuspended is not None and unsuspended < freed
    out["runs_on_readmitted_slice"] = advanced is not None and advanced < freed
    out["hold_s"] = diff(readmitted, freed)
    out["evicted_to_readmitted_s"] = diff(evicted, readmitted)
    out["readmitted_to_unsuspended_s"] = diff(readmitted, unsuspended)
    out["readmitted_to_new_cluster_s"] = diff(readmitted, second)
    out["readmitted_to_progress_s"] = diff(readmitted, advanced)
    out["evicted_to_progress_s"] = diff(evicted, advanced)
    # Why progress waits: when the driver starts, and which running workers the autoscaler removed before that.
    restarted = first(r["t"] for r in fresh if r["ev"] == "start")
    pods = [(t, e, o) for t, e, o in ((r["t"], r["type"], r["obj"]) for r in rows if r["kind"] == "pods" and "obj" in r)]
    out["readmitted_to_driver_start_s"] = diff(readmitted, restarted)
    # A worker deleted while it was still starting was never a running one.
    ran = {o["uid"] for _, _, o in pods if o["phase"] == "Running"}
    out["workers_removed_before_driver"] = sum(
        e == "DELETED" and o["bound"] and o["uid"] in ran and o["rayType"] == "worker" and o.get("owners") != [f"RayCluster/{first_name}"] and t < min(restarted or freed, freed) and t > readmitted
        for t, e, o in pods
    )
    # Quota goes back when KubeRay reports Suspended; the Pods of the deleted RayCluster may still run.
    released = first(t for t, o in slices if t >= evicted and not o.get("admission"))
    old = [t for t, e, o in pods if e == "DELETED" and o.get("rayType") and o.get("owners") == [f"RayCluster/{first_name}"]]
    out["old_pods_outlive_quota_s"] = diff(released, max(old, default=None))
    # The cost of a stuck job: quota reserved with nothing running, counted only while quota was short.
    out["held_while_suspended_s"] = diff(readmitted, min(unsuspended or freed, freed))
    out["tasks_in_hold"] = sum(r["ev"] == "task" and r["t"] < freed for r in fresh)

    # After the quota is freed: the probe slice, and three workers that compute.
    probe_in = first(t for t, o in slices if t > freed and o.get("annotations", {}).get(REPLACES) and granted(o) == SPEC_WORKERS)
    out["freed_to_probe_admitted_s"] = diff(freed, probe_in)
    late = [r for r in fresh if r["ev"] == "task" and r["t0"] > freed]
    # Workers that follow each other are three nodes and never three workers, so three tasks must have run at one moment.
    at_once = max((len({o["node"] for o in late if o["t0"] <= r["t0"] < o["t1"]}) for r in late), default=0)
    seen, wide = set(), None
    for r in late if at_once >= SPEC_WORKERS else []:
        seen.add(r["node"])
        if len(seen) == SPEC_WORKERS:
            wide = r["t"]
            break
    out["freed_to_three_workers_computing_s"] = diff(freed, wide)
    out["scaled_up"] = probe_in is not None and wide is not None

    # Work: resumed or restarted, nothing lost, nothing counted twice.
    tasks = [r["i"] for r in progress if r["ev"] == "task"]
    starts = [r for r in progress if r["ev"] == "start"]
    end = first(r for r in progress if r["ev"] == "end")
    out["attempts"] = len(starts)
    out["done_before_restart"] = starts[1]["done_before"] if len(starts) > 1 else None
    out["tasks_repeated"] = len(tasks) - len(set(tasks))
    out["answer_correct"] = bool(end and end["total"] == end["want"] and end["tasks"] == TASKS)
    out["ended"] = jobs[-1][1]["status"]["jobDeploymentStatus"]

    # Quota, three ways: what the workloads hold, what the ClusterQueue reports, and what bound Pods request.
    queues = [(t, o) for t, _, o in replay(rows, "clusterqueues")]
    out["nominal_m"] = millis(queues[-1][1]["nominal"]["cpu"])
    out["max_held_m"] = max(quota_held(s, ns) for _, s, _ in replay(rows, "workloads"))
    out["max_reported_m"] = max(millis(o["reserved"].get("cpu", "0")) for _, o in queues)
    out["max_pods_m"] = max(
        sum(pod_cpu(p["requests"]) for p in s.values() if p["bound"] and p["phase"] not in ("Succeeded", "Failed")) for _, s, _ in replay(rows, "pods")
    )
    out["quota_ok"] = max(out["max_held_m"], out["max_reported_m"]) <= out["nominal_m"]
    out["leaks"] = leaks(left)
    return out


def leaks(left):
    """What should be gone and is not: first while the finished RayJob still exists, then after it is deleted."""
    found = []
    by = {r["when"]: r["left"] for r in left}
    for o in by.get("after-end", []):
        ray_pod = o["kind"] == "Pod" and o.get("ray")
        if o["kind"] == "RayCluster" or ray_pod or (o["kind"] == "Workload" and not o["finished"] and "RayJob" in o["owners"]):
            found.append(f"after the end: {o['kind']}/{o['name']}")
    found += [f"after deletion: {o['kind']}/{o['name']}" for o in by.get("after-delete", [])]
    missing = {"after-end", "after-delete"} - set(by)
    return found + [f"no snapshot {m}" for m in sorted(missing)]


def load(d):
    with open(os.path.join(d, "meta.json")) as f:
        meta = json.load(f)
    return meta, rows_of(f"{d}/watch.jsonl"), rows_of(f"{d}/marks.jsonl"), progress_of(f"{d}/progress.jsonl"), rows_of(f"{d}/left.jsonl")


def verdict(reps):
    """The registered rule over valid repetitions; fewer than five in an arm decides nothing."""
    ok = {a: [r for r in reps if r["arm"] == a and not r["invalid"]] for a in ("fix", "revert")}
    runs = {a: sum(r["runs_on_readmitted_slice"] for r in v) for a, v in ok.items()}
    if min(len(v) for v in ok.values()) < MIN_VALID:
        return "INCOMPLETE"
    if runs["fix"] == len(ok["fix"]) and runs["revert"] == 0:
        return "MATTERS"
    if runs["revert"] == len(ok["revert"]):
        return "NOT SHOWN"
    return "MIXED"


def spread(values):
    v = [x for x in values if x is not None]
    return f"{statistics.median(v)} ({min(v)} to {max(v)}, n={len(v)})" if v else "none"


def report(reps):
    lines = [f"Verdict: **{verdict(reps)}**", "", "| | fix | revert |", "|---|---|---|"]
    arms = {a: [r for r in reps if r["arm"] == a] for a in ("fix", "revert")}
    good = {a: [r for r in v if not r["invalid"]] for a, v in arms.items()}

    def line(name, f):
        lines.append(f"| {name} | {f(good['fix'])} | {f(good['revert'])} |")

    def count(key):
        return lambda v: f"{sum(bool(r.get(key)) for r in v)} of {len(v)}"

    lines.append("| repetitions valid / run | " + " | ".join(f"{len(good[a])} / {len(arms[a])}" for a in arms) + " |")
    line("**made progress on the readmitted slice while quota was short**", count("runs_on_readmitted_slice"))
    line("unsuspended while quota was short", count("unsuspended_in_hold"))
    line("a scale-up probe was pending in that time", count("probe_pending_in_hold"))
    line("scaled to three computing workers after the quota was freed", count("scaled_up"))
    line("ended with the right answer", count("answer_correct"))
    line("never above nominal quota", count("quota_ok"))
    line("nothing left behind", lambda v: f"{sum(not r['leaks'] for r in v)} of {len(v)}")
    for key, name in (
        ("evicted_to_readmitted_s", "eviction to readmission, s"),
        ("readmitted_to_unsuspended_s", "readmission to unsuspended, s"),
        ("evicted_to_progress_s", "eviction to first new progress, s"),
        ("readmitted_to_progress_s", "readmission to first new progress, s"),
        ("readmitted_to_driver_start_s", "readmission to the driver's start, s"),
        ("workers_removed_before_driver", "running workers the autoscaler removed before that"),
        ("old_pods_outlive_quota_s", "old Ray Pods still there after their quota was given away, s"),
        ("held_while_suspended_s", "quota held by a suspended RayJob, s"),
        ("tasks_in_hold", "tasks finished while quota was short"),
        ("freed_to_probe_admitted_s", "quota freed to a 3-worker slice admitted, s"),
        ("freed_to_three_workers_computing_s", "quota freed to three workers computing, s"),
        ("done_before_restart", "tasks already done when the driver restarted"),
        ("tasks_repeated", "tasks recorded twice"),
        ("max_held_m", "highest CPU held by workloads, m"),
        ("max_reported_m", "highest CPU reserved in the ClusterQueue status, m"),
        ("max_pods_m", "highest CPU requested by bound Pods, m"),
    ):
        line(name, lambda v, key=key: spread(r.get(key) for r in v))
    lines += ["", "Median (lowest to highest). Each repetition is in `result.json`."]
    for r in reps:
        if r["invalid"]:
            lines.append(f"- {r['arm']}-{r['n']} is invalid: {'; '.join(r['invalid'])}.")
        elif r["leaks"]:
            lines.append(f"- {r['arm']}-{r['n']} left: {'; '.join(r['leaks'])}.")
    return "\n".join(lines) + "\n"


def main(argv):
    if argv[:1] == ["--valid"]:
        r = score_rep(*load(argv[1]))
        print("; ".join(r["invalid"]) or "valid")
        return 1 if r["invalid"] else 0
    dirs = sorted((os.path.dirname(p) for p in glob.glob(f"{argv[0]}/*/meta.json")), key=lambda d: (d.rsplit("-", 1)[0], int(d.rsplit("-", 1)[1])))
    if not dirs:
        print(f"no repetition under {argv[0]}", file=sys.stderr)
        return 2
    reps = [score_rep(*load(d)) for d in dirs]
    text = report(reps)
    print(text)
    if "--write" in argv:
        with open(f"{argv[0]}/result.json", "w") as f:
            json.dump({"verdict": verdict(reps), "repetitions": reps}, f, indent=1)
            f.write("\n")
        with open(f"{argv[0]}/result.md", "w") as f:
            f.write(text)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
