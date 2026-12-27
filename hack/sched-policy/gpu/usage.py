"""What the GPU exporter's readings say about the time Pods held their devices (issue 1011).

Three quantities stay apart here.
Allocated is the time a Pod held a GPU, which Kubernetes says; used is the share of the read time in which a kernel ran, which the device says;
and useful is the training that survived, which only the job's own steps say and this file does not know.
DCGM_FI_DEV_GPU_UTIL is the device's figure, and it is a Pod's because the plugin hands out whole GPUs.

A reading holds until the next one of its device, and for MAX_GAP at most.
Time no reading covers is a gap: it is counted, it is never taken for an idle GPU, and too much of it leaves the use unmeasured.
"""
import json
import math
import re

UTIL, MEMORY = "DCGM_FI_DEV_GPU_UTIL", "DCGM_FI_DEV_FB_USED"
LINE = re.compile(r"^([A-Za-z_:][A-Za-z0-9_:]*)\{(.*)\}\s+(\S+)(?:\s+\d+)?$")
LABEL = re.compile(r'([A-Za-z_][A-Za-z0-9_]*)="((?:[^"\\]|\\.)*)"')
MAX_GAP = 3.0  # the exporter collects each second, so three lost readings are a hole and one is not
MAX_MISSING = 0.10  # of the allocated time
FREE_MIB = 64  # an idle device reports a few MiB, and the smallest CUDA process a few hundred


class Unreadable(Exception):
    pass


def number(text):
    try:
        v = float(text)
    except ValueError:
        return math.nan
    return v


def parse(text):
    """{device: {"pod": (namespace, name) or None, "util": 0..100 or None, "mib": number or None}} of one scrape."""
    out = {}
    for line in text.splitlines():
        m = LINE.match(line.strip())
        if not m or m.group(1) not in (UTIL, MEMORY):
            continue
        labels = dict(LABEL.findall(m.group(2)))
        if not labels.get("UUID"):
            raise Unreadable(f"a reading names no device: {line[:120]}")
        d = out.setdefault(labels["UUID"], {"pod": None, "util": None, "mib": None, "model": labels.get("modelName")})
        key = "util" if m.group(1) == UTIL else "mib"
        if d[key] is not None:
            raise Unreadable(f"{labels['UUID']} is read twice in one scrape, so the device is shared or served twice")
        if labels.get("pod"):
            d["pod"] = (labels.get("namespace"), labels["pod"])
        v = number(m.group(3))
        # DCGM says "blank" with a huge number, which is no reading rather than a high one.
        d[key] = v if 0 <= v <= (100 if key == "util" else 1e6) else None
    return out


def load(path):
    """{device: [(time, reading), ...]} in order, and how many scrapes failed."""
    series, failed = {}, 0
    with open(path, encoding="utf-8") as f:
        for line in f:
            e = json.loads(line)
            if "error" in e:
                failed += 1
                continue
            for device, reading in parse(e["text"]).items():
                series.setdefault(device, []).append((e["t"], reading))
    for readings in series.values():
        readings.sort(key=lambda r: r[0])
    return series, failed


def pods_seen(path):
    return {r["pod"][1] for readings in load(path)[0].values() for _, r in readings if r["pod"]}


def spans(readings):
    """(from, to, reading) for each reading of one device, without the time after it that nothing covers."""
    for i, (t, r) in enumerate(readings):
        after = readings[i + 1][0] if i + 1 < len(readings) else t + MAX_GAP
        yield t, min(after, t + MAX_GAP), r


def used(series, pod, lo, hi, cards=1):
    """The use of the GPUs `pod` held from lo to hi, all in GPU-seconds.

    A reading that names another Pod or none lies outside this Pod's coverage, since the exporter learns of a new Pod late.
    """
    allocated = (hi - lo) * cards
    covered = busy = 0.0
    devices = set()
    for device, readings in series.items():
        for a, b, r in spans(readings):
            if r["pod"] != pod or r["util"] is None:
                continue
            both = min(b, hi) - max(a, lo)
            if both > 0:
                devices.add(device)
                covered += both
                busy += both * r["util"] / 100
    if len(devices) > cards:
        raise Unreadable(f"{pod[1]} is named by {len(devices)} devices and asked for {cards}")
    gap = allocated - covered
    measured = allocated > 0 and gap <= MAX_MISSING * allocated
    return {"allocated": allocated, "covered": covered, "busy": busy, "gap": gap, "devices": sorted(devices),
            # Only over the time that was read, because the gap says nothing either way.
            "ratio": busy / covered if measured else None}


def free_after(series, pod, at):
    """When every device `pod` held at `at` was free again, as (last reading that still held it, first that did not), or None when the readings do not say.

    A device is free once its reading no longer names the Pod and its memory is empty, or names the next Pod.
    """
    held = [d for d, readings in series.items() if any(r["pod"] == pod and t <= at + MAX_GAP for t, r in readings)]
    if not held:
        return None
    last = first = at
    for d in held:
        before = None
        for t, r in series[d]:
            if r["pod"] == pod:
                before = t
            elif t > at and before is not None and (r["pod"] or (r["mib"] is not None and r["mib"] < FREE_MIB)):
                break
            elif before is not None and t > at and r["mib"] is not None:
                # Unnamed but not empty: the Pod is gone from the kubelet's list and its memory is not.
                # A reading without its memory says neither, so it leaves a gap that the check below counts.
                before = t
        else:
            return None
        if t - before > MAX_GAP:
            return None
        last, first = max(last, before), max(first, t)
    return last, first
