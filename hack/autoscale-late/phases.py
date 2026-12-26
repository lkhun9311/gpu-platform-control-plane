#!/usr/bin/env python3
"""Splits the time from the start of a burst to the first correct token of the new engine into phases, from recorded events (issue 1125).

Every phase is an interval with two recorded ends, and phases may overlap: the weights are downloaded inside the model's load, and the
engine answers before the kubelet's next probe says that it is Ready.
So phases are never added up.
The whole time is cut wherever a phase begins or ends, each piece names every phase that was running in it, and only the pieces add up.
A piece in which no phase ran is printed as unexplained.
"""
import datetime
import re

ORDER = ["trigger", "node", "image", "process", "download", "load", "warm-up", "probe"]
# Kubernetes writes whole seconds, so an interval may look this much older than the one before it.
STAMP_S = 1.0


class Unreadable(Exception):
    pass


def stamp(s):
    """An RFC 3339 time as seconds, its nanoseconds cut to what a float keeps."""
    m = re.fullmatch(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|\+00:00)", s or "")
    if not m:
        raise Unreadable(f"{s!r} is not a UTC time")
    whole = datetime.datetime.fromisoformat(m[1] + "+00:00").timestamp()
    return whole + float(m[2] or 0)


# What vLLM v0.27.1 writes when each step ends; every line is looked for once, and the first one counts.
MARKS = {
    "engine": "Initializing a V1 LLM engine",
    "load_begin": "Loading model from scratch",
    "download": "Time spent downloading weights",
    "loaded": "Model loading took",
    "serving": "Application startup complete",
}


def engine_marks(log):
    """The marks of an engine's log as {name: seconds}, from the time the container runtime put before each line."""
    out = {}
    # Split at line ends alone, because a progress bar puts carriage returns inside a line.
    for line in log.split("\n"):
        at, _, text = line.partition(" ")
        for name, words in MARKS.items():
            if name not in out and words in text:
                out[name] = stamp(at)
                if name == "download":
                    took = re.search(r": ([0-9.]+) seconds", text)
                    if not took:
                        raise Unreadable(f"no duration in {text[:120]!r}")
                    out["download_s"] = float(took[1])
    return out


def pod_marks(pod, events, image):
    """The marks Kubernetes recorded for the Pod: its creation, its placement, its image, its container and its readiness."""
    cond = {c["type"]: c for c in pod.get("status", {}).get("conditions", []) if c["status"] == "True"}
    running = [c["state"]["running"]["startedAt"] for c in pod["status"].get("containerStatuses", []) if "running" in c.get("state", {})]
    if "PodScheduled" not in cond or "Ready" not in cond or not running:
        raise Unreadable(f"Pod {pod['metadata']['name']} was not placed, started and Ready when it was recorded")
    out = {"created": stamp(pod["metadata"]["creationTimestamp"]), "scheduled": stamp(cond["PodScheduled"]["lastTransitionTime"]),
           "started": stamp(running[0]), "ready": stamp(cond["Ready"]["lastTransitionTime"])}
    for e in events:
        about = e.get("involvedObject", {})
        if about.get("uid") != pod["metadata"]["uid"] or image not in e.get("message", ""):
            continue
        at = e.get("eventTime") or e.get("firstTimestamp")
        if e["reason"] == "Pulling":
            out["pulling"] = min(out.get("pulling", 1e18), stamp(at))
        elif e["reason"] == "Pulled":
            out["pulled"], out["present"] = stamp(at), "already present on machine" in e["message"]
    if "pulled" not in out:
        raise Unreadable(f"no event says how Pod {pod['metadata']['name']} got its image")
    return out


def intervals(burst, pod, engine, token):
    """The phases as {name: (begin, end)}, for a stand-in engine without the phases that only a real engine's log shows."""
    out = {"trigger": (burst, pod["created"]), "node": (pod["created"], pod["scheduled"])}
    if not pod["present"]:
        if "pulling" not in pod:
            raise Unreadable("the image was pulled and no event says since when")
        out["image"] = (pod["pulling"], pod["pulled"])
    if engine:
        missing = [m for m in ("engine", "load_begin", "loaded", "serving") if m not in engine]
        if missing:
            raise Unreadable(f"the engine's log does not show {', '.join(missing)}")
        out["process"] = (pod["started"], engine["engine"])
        if "download" in engine:
            out["download"] = (engine["download"] - engine["download_s"], engine["download"])
        out["load"] = (engine["load_begin"], engine["loaded"])
        out["warm-up"] = (engine["loaded"], engine["serving"])
        # The Service sends nothing to an engine before its probe has passed, however early it could have answered.
        out["probe"] = (engine["serving"], pod["ready"])
    for name, (a, b) in out.items():
        if b < a - STAMP_S:
            raise Unreadable(f"{name} ends {a - b:.1f} s before it begins")
    end = max(token, pod["ready"])
    return {n: (max(a, burst), min(max(a, b), end)) for n, (a, b) in out.items()}, end


def pieces(spans, begin, end):
    """The time from begin to end cut at every phase's ends: [(begin, end, [the phases running])], which add up to the whole."""
    cuts = sorted({begin, end} | {x for s in spans.values() for x in s if begin < x < end})
    out = []
    for a, b in zip(cuts, cuts[1:]):
        on = [n for n in ORDER if n in spans and spans[n][0] <= a and spans[n][1] >= b]
        out.append((a, b, on))
    return out


def kind(pod, engine, node_created):
    """What the start really was, from what happened and not from what was prepared."""
    if node_created > pod["created"] - STAMP_S:
        return "node"
    if not pod["present"]:
        return "image"
    # vLLM asks the hub for the file list even when it has the files, which takes a moment and is no download.
    return "download" if engine.get("download_s", 0) > 5 else "disk"


def split(burst, pod, events, log, image, token, node_created, stand_in=False):
    p = pod_marks(pod, events, image)
    e = engine_marks(log)
    if not e and not stand_in:
        raise Unreadable("the engine's log shows none of its steps")
    spans, end = intervals(burst, p, e, token)
    cut = pieces(spans, burst, end)
    return {"kind": kind(p, e, node_created), "start_s": end - burst, "first_token_s": token - burst, "ready_s": p["ready"] - burst,
            "phases": {n: [round(a - burst, 1), round(b - burst, 1)] for n, (a, b) in spans.items()},
            "pieces": [[round(a - burst, 1), round(b - burst, 1), on] for a, b, on in cut],
            "overlap_s": round(sum(b - a for a, b, on in cut if len(on) > 1), 1),
            "unexplained_s": round(sum(b - a for a, b, on in cut if not on), 1)}


def show(s):
    out = [f"{s['kind']}: able to serve {s['start_s']:.1f} s after the burst began (first correct token {s['first_token_s']:.1f} s, Ready {s['ready_s']:.1f} s)"]
    for a, b, on in s["pieces"]:
        out.append(f"   {a:7.1f} to {b:7.1f} s  {b - a:6.1f} s  {' with '.join(on) or 'unexplained'}")
    out.append(f"   {s['overlap_s']:.1f} s with more than one phase running, {s['unexplained_s']:.1f} s with none")
    return "\n".join(out)
