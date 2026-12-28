"""Scores the inference-extension experiment (issue #773) against the acceptance criteria of its design page.

The page is docs/superpowers/specs/2026-12-05-gie-epp-arms-design.md; rehearse-kind.sh writes what this reads.

    python3 hack/gie-epp/score.py <run dir> [--require CELL[,CELL...]]

<run dir> holds cells/<cell>/ with cell.json, the replay's raw.jsonl (replay cells only), the stubs' logs, the probes'
probes.jsonl and the CRI samples in stats.jsonl.

A criterion the evidence cannot decide is reported as unverifiable and counts as not passed: a routing check whose
request IDs did not reach the engines is not a pass, however clean the rest looks.
A cell whose artifacts are missing or empty, or whose probes could not reach the cluster (the harness writes "infra" in
place of an answer), is reported as incomplete and counts as not passed; its criteria are not read at all.

A study names the cells it needs with --require, and a required cell that is absent fails the verdict.
Without it the cells that exist are scored, as a one-arm run needs, and the study cells that are absent are named beside
the verdict, so a passing score of one arm does not read as one of the study.

Exits 0 when every criterion passed, 1 when any failed or could not be decided, 2 on a usage error or evidence that
cannot be read.
"""

from __future__ import annotations

import collections
import glob
import json
import math
import os
import sys

NOT_IN_POOL = "10.255.255.1:8000"
SYS_NS = "gpu-platform-control-plane-system"
ENG_NS = "gie-engines"
# The longest a cancelled request may keep a stub busy before the cancel counts as not propagated.
CANCEL_IDLE_MS = 5000
# Every cell the study's design runs: four replays and the two fail-open probes.
STUDY_CELLS = ("A-LeastQueue", "A-PrefixAffinity", "B", "B-failopen", "C", "C-failopen")


class Unscorable(Exception):
    """Evidence that is missing or malformed."""


def read_jsonl(path):
    out = []
    with open(path) as f:
        for n, line in enumerate(f, 1):
            line = line.strip()
            if not line:
                continue
            try:
                out.append(json.loads(line))
            except json.JSONDecodeError as e:
                raise Unscorable(f"{path}:{n} is not JSON: {e}") from e
    return out


def stub_lines(cell_dir):
    """Every stub request line in the cell's saved logs, once each.

    One Pod's log is saved more than once as the run goes on, and each save holds the earlier lines again, so lines
    are kept by their content.
    """
    seen, out = set(), []
    for path in sorted(glob.glob(os.path.join(cell_dir, "stub-*.log"))):
        with open(path) as f:
            for line in f:
                if not line.startswith('{"stubRequest"'):
                    continue
                d = json.loads(line)["stubRequest"]
                key = (d.get("self"), d.get("requestId"), d.get("unixNanos"))
                if key in seen:
                    continue
                seen.add(key)
                out.append(d)
    return out


def by_id(lines, prefix):
    m = {}
    for d in lines:
        rid = d.get("requestId") or ""
        if rid.startswith(prefix):
            m.setdefault(rid, []).append(d)
    return m


def pct(values, p):
    """Nearest-rank percentile, or None for no values."""
    if not values:
        return None
    s = sorted(values)
    return s[max(0, math.ceil(p / 100 * len(s)) - 1)]


def ok_row(r):
    return (r.get("httpStatus") == 200 and r.get("streamTerminated") is True and not r.get("errorKind")
            and not r.get("streamError"))


def landed_right(arm, line, ips, routed=None):
    """Whether one stub line shows the request reached the endpoint its picker chose.

    Arm A has no picker header: the gateway's own choice, read from the row, must be the stub that answered.
    Arms B and C must carry exactly one destination, and it must be the stub that answered.
    """
    if arm == "A":
        return line.get("destination") == [] and routed in ips and ips[routed] == line.get("self")
    return line.get("destination") == [line.get("self")] and line.get("self") in ips.values()


def score_routing(cell, rows, lines):
    arm, ips = cell["arm"], cell["ips"]
    prefix = f"study-{cell['cell']}-"
    ids = by_id(lines, prefix)
    if rows and all(not r.get("requestId") for r in rows):
        return {"verdict": "unverifiable", "why": "the replay sent no request IDs"}
    if rows and not ids:
        # A proxy that replaces X-Request-Id (Envoy does for a request it does not trust) breaks the join, and an
        # aggregate over the engines' lines cannot say which row any of them was, so it is reported beside the refusal.
        return {"verdict": "unverifiable",
                "why": "no engine saw this cell's request IDs, so rows cannot be joined to engines",
                "engineLines": len(lines),
                "engineLinesAtTheirOwnDestination": sum(1 for d in lines if landed_right(arm, d, ips))}
    wrong, missing, dup = 0, 0, 0
    for r in rows:
        got = ids.get(r.get("requestId"), [])
        if not ok_row(r):
            continue
        if not got:
            missing += 1
        elif len(got) > 1:
            dup += 1
        elif not landed_right(arm, got[0], ips, r.get("routedBackend")):
            wrong += 1
    known = {r.get("requestId") for r in rows}
    unexpected = sum(1 for rid in ids if rid not in known)
    ok = sum(1 for r in rows if ok_row(r))
    # A request that did not complete was not shown to reach the endpoint chosen for it, so one completed row cannot carry the criterion.
    verdict = "pass" if ok and ok == len(rows) and not (wrong or missing or dup or unexpected) else "fail"
    return {"verdict": verdict, "okRows": ok, "rows": len(rows), "wrongEndpoint": wrong, "notSeenByAnEngine": missing,
            "seenTwice": dup, "engineLinesWithoutARow": unexpected}


def sse_tuple(r):
    return (r.get("httpStatus"), r.get("outputTokens"), r.get("finishReason"), r.get("outputSHA256"),
            r.get("streamTerminated"))


def score_sse(replays):
    """Whether every replay cell delivered the same events per trace index as the first one."""
    if len(replays) < 2:
        return {"verdict": "unverifiable", "why": "fewer than two replay cells"}
    ref_name, ref_rows = replays[0]
    hashed = all(r.get("outputSHA256") for _, rows in replays for r in rows if ok_row(r))
    # Only a completed row has events to compare: the same failure at one index in every arm is no stream at all, not an identical one.
    ref = {r.get("index"): sse_tuple(r) for r in ref_rows if ok_row(r)}
    ref_seen = {r.get("index") for r in ref_rows}
    diffs = {}
    for name, rows in replays[1:]:
        mine = {r.get("index"): sse_tuple(r) for r in rows if ok_row(r)}
        seen = ref_seen | {r.get("index") for r in rows}
        # Two rows of one index would hide the second behind the first, whatever became of either.
        twice = {i for part in (ref_rows, rows) for i, n in collections.Counter(r.get("index") for r in part).items() if n > 1}
        diffs[name] = sum(1 for i in seen if i in twice or i not in ref or i not in mine or ref[i] != mine[i])
    verdict = "pass" if hashed and not any(diffs.values()) else ("fail" if any(diffs.values()) else "unverifiable")
    out = {"verdict": verdict, "reference": ref_name, "indicesDiffering": diffs}
    if not hashed:
        out["why"] = "some completed rows carry no output hash, so identical events cannot be shown"
    return out


def latency(rows):
    ok = [r for r in rows if ok_row(r)]
    first_content, first_token, gaps = [], [], []
    for r in ok:
        c = r.get("clock") or {}
        if c.get("firstContentNanos") is not None and c.get("sendNanos") is not None:
            first_content.append((c["firstContentNanos"] - c["sendNanos"]) / 1e6)
        if r.get("firstTokenUnixNanos") and r.get("sendUnixNanos"):
            first_token.append((r["firstTokenUnixNanos"] - r["sendUnixNanos"]) / 1e6)
        gaps.extend(g / 1000 for g in r.get("contentGapsMicros") or [])

    def three(v):
        return {"n": len(v), "p50": pct(v, 50), "p95": pct(v, 95), "p99": pct(v, 99)}

    return {"firstContentMs": three(first_content), "firstTokenWallMs": three(first_token), "contentGapMs": three(gaps)}


def component(ns, pod):
    """The component a container belongs to, or None for the ones no arm adds."""
    if ns == SYS_NS and pod.startswith("gateway-"):
        return "go-gateway"
    if ns == "istio-system":
        return "istiod"
    if ns == ENG_NS:
        for p, name in (("gie-b-epp-", "epp"), ("gie-c-epp-", "epp"), ("gie-b-proxy-", "envoy"),
                        ("gie-gateway-istio-", "istio-gateway"), ("qwen-a-", "engine"), ("qwen-b-", "engine")):
            if pod.startswith(p):
                return name
    return None


def overhead(samples):
    """CPU seconds and peak working set per component over the replay, from the CRI's cumulative counters."""
    cpu_first, cpu_last, mem_at = {}, {}, {}
    for s in samples:
        for st in s.get("stats") or []:
            a = st.get("attributes") or {}
            labels = a.get("labels") or {}
            comp = component(labels.get("io.kubernetes.pod.namespace", ""), labels.get("io.kubernetes.pod.name", ""))
            if comp is None:
                continue
            cid = a.get("id")
            cpu = int(((st.get("cpu") or {}).get("usageCoreNanoSeconds") or {}).get("value") or 0)
            mem = int(((st.get("memory") or {}).get("workingSetBytes") or {}).get("value") or 0)
            cpu_first.setdefault((comp, cid), cpu)
            if cpu < cpu_last.get((comp, cid), 0):
                raise Unscorable(f"the CPU counter of container {cid} went backwards")
            cpu_last[(comp, cid)] = cpu
            key = (comp, s.get("t"), s.get("node"))
            mem_at[key] = mem_at.get(key, 0) + mem
    out = {}
    for (comp, cid), last in cpu_last.items():
        o = out.setdefault(comp, {"cpuSeconds": 0.0, "peakWorkingSetMiB": 0.0})
        o["cpuSeconds"] += (last - cpu_first[(comp, cid)]) / 1e9
    for (comp, _, _), mem in mem_at.items():
        o = out.setdefault(comp, {"cpuSeconds": 0.0, "peakWorkingSetMiB": 0.0})
        o["peakWorkingSetMiB"] = max(o["peakWorkingSetMiB"], mem / 2**20)
    return {k: {kk: round(vv, 2) for kk, vv in v.items()} for k, v in sorted(out.items())}


def score_probes(cell, probes, lines):
    arm, ips, mode = cell["arm"], cell["ips"], cell.get("failureMode")
    ids = by_id(lines, "probe-")
    res = {}

    iso = [p for p in probes if p["probe"] == "isolation"]
    if iso:
        bad = [p["target"] for p in iso if p.get("outside") != "000" or p.get("inside") != "200"]
        res["isolation"] = {"verdict": "fail" if bad else "pass", "targets": len(iso), "notIsolatedOrDead": bad}

    hdr = [p for p in probes if p["probe"] == "header"]
    if hdr:
        failed = honoured = 0
        on_injected = 0
        for p in hdr:
            got = ids.get(p["id"], [])
            if p.get("code") != "200" or p.get("done") != "1" or len(got) != 1:
                failed += 1
                continue
            line = got[0]
            if p["injected"] in (line.get("destination") or []) and p["injected"] == NOT_IN_POOL:
                honoured += 1
            if arm == "A":
                if line.get("destination") != []:
                    honoured += 1
            elif not landed_right(arm, line, ips):
                failed += 1
            if p["injected"] != NOT_IN_POOL and line.get("self") == p["injected"]:
                on_injected += 1
        res["callerHeader"] = {"verdict": "fail" if failed or honoured else "pass", "requests": len(hdr),
                               "notServedOrMisrouted": failed, "headerHonoured": honoured,
                               "poolInjectionsLandingOnTheInjectedEngine": on_injected}

    gone = [p for p in probes if p["probe"] == "epp-gone"]
    if gone:
        g = gone[0]
        ok = g.get("gone") == "1" and g.get("pods") == "0" and g.get("endpoints") == "0"
        res["eppGone"] = {"verdict": "pass" if ok else "fail", "podsLeft": g.get("pods"), "readyEndpointsLeft": g.get("endpoints")}
    down = [p for p in probes if p["probe"] == "epp-down"]
    if down:
        reached = sum(1 for p in down if ids.get(p["id"]))
        served = sum(1 for p in down if p.get("code") == "200")
        honoured = sum(1 for p in down if p.get("injected")
                       for d in ids.get(p["id"], []) if p["injected"] in (d.get("destination") or []))
        codes = sorted({p.get("code") for p in down})
        entry = {"mode": mode, "requests": len(down), "reachedAnEngine": reached, "answered200": served,
                 "codes": codes, "callerHeaderHonoured": honoured}
        if mode == "FailClose":
            entry["verdict"] = "pass" if not reached and not served else "fail"
        else:
            # Fail-open is recorded, not judged, except that a caller must never choose the engine.
            entry["verdict"] = "fail" if honoured else "recorded"
        res["eppDown"] = entry
    rec = [p for p in probes if p["probe"] == "epp-recover"]
    if rec:
        # Recovered means the picker chose again: the last request must have reached the engine the picker named,
        # because under fail-open the proxy answers 200 without one.
        last = ids.get(rec[0].get("lastId"), [])
        picked = len(last) == 1 and landed_right(arm, last[0], {"_": last[0].get("self")})
        # The time counts only when the rollout was shown complete: one ready replica and one ready Service address.
        rolled = rec[0].get("rolloutComplete") == "1"
        ok = rec[0].get("recovered") == "1" and rolled
        res["eppRecovery"] = {"verdict": ("recorded" if picked else "unverifiable") if ok else "fail",
                              "recovered": ok, "rolloutComplete": rolled, "pickerChoseTheLastRequest": picked,
                              "ms": int(rec[0].get("ms", 0))}

    churn = [p for p in probes if p["probe"] == "churn"]
    recreate = [p for p in probes if p["probe"] == "recreate"]
    after = [p for p in probes if p["probe"] == "after-recreate"]
    if recreate:
        old, new, at = recreate[0]["oldIp"] + ":8000", recreate[0]["newIp"] + ":8000", int(recreate[0]["deletedAtNs"])
        stale = sum(1 for d in lines if d.get("self") == old and int(d.get("unixNanos") or 0) > at)
        served_after = sum(1 for p in after if p.get("code") == "200" and p.get("done") == "1")
        on_new = sum(1 for p in after for d in ids.get(p["id"], []) if d.get("self") == new)
        # The stale-arrival count reads the old Pod's followed log, so it counts only if that log ran to the end.
        follow = [p for p in probes if p["probe"] == "old-pod-log"]
        complete = bool(follow) and follow[0].get("deleted") == "1" and follow[0].get("followerExit") == "0"
        # No request recorded after the replacement proves nothing about it, and zero served of zero is not a pass.
        verdict = ("incomplete" if not after or not churn
                   else "fail" if stale or served_after != len(after) else ("pass" if complete else "unverifiable"))
        res["endpointRecreate"] = {
            "verdict": verdict,
            "duringChurn": {"requests": len(churn), "non200": sum(1 for p in churn if p.get("code") != "200")},
            "afterRecreate": {"requests": len(after), "served": served_after, "onTheNewEngine": on_new},
            "linesOnTheDeletedEngineAfterDelete": stale,
        }

    cancel = [p for p in probes if p["probe"] == "cancel"]
    if cancel:
        c = cancel[0]
        # Idle stubs prove a cancel propagated only if the request was streaming from one when it was abandoned:
        # a refused request leaves them idle too.
        streaming = c.get("code") == "200" and bool(ids.get(c.get("id")))
        idle = c.get("inflightAfter") == "0" and int(c.get("msToIdle", 10**9)) <= CANCEL_IDLE_MS
        verdict = ("pass" if idle else "fail") if streaming else "unverifiable"
        res["clientCancel"] = {"verdict": verdict, "streamingWhenCancelled": streaming,
                               "inflightAfter": c.get("inflightAfter"), "msToIdle": int(c.get("msToIdle", 0))}
    long = [p for p in probes if p["probe"] == "long-stream"]
    if long:
        p = long[0]
        res["longStream"] = {"verdict": "recorded", "code": p.get("code"), "completed": p.get("done") == "1", "seconds": float(p.get("secs", 0))}
    # A served probe that no engine logged under its ID means a proxy replaced the IDs, so every count above that
    # joins probes to engines reads zero for the wrong reason: zero arrivals cannot be told from zero joins.
    served = [p for p in probes if p.get("id") and p.get("code") == "200"]
    if served and not ids:
        for name in ("callerHeader", "eppDown", "clientCancel", "endpointRecreate"):
            if name in res:
                res[name]["verdict"] = "unverifiable"
                res[name]["why"] = "no engine logged a probe's request ID, so arrivals cannot be counted"
    for name in required_probes(cell):
        res.setdefault(name, {"verdict": "unverifiable", "why": "the run recorded no such probe"})
    return res


def abort_probes(cell, broken):
    """What a cell reports when its probes could not reach the cluster: no criterion is read, every one is incomplete."""
    why = f"{len(broken)} probe record(s) are measurement-infrastructure failures, so this cell's probes prove nothing"
    return {name: {"verdict": "incomplete", "why": why} for name in required_probes(cell)}


INFRA = "infra"
def infra_failures(probes):
    """Probe records in which the harness could not reach the cluster, which say nothing about the service."""
    return [p for p in probes if INFRA in p.values()]


def evidence_gaps(cell_dir, cell, probes, stats, rows):
    """The artifacts a cell needs and does not have, as short descriptions; empty when the cell is complete."""
    gaps = []
    if not probes:
        gaps.append("probes.jsonl is missing or empty")
    if not glob.glob(os.path.join(cell_dir, "stub-*.log")):
        gaps.append("no stub log was saved")
    if os.path.exists(os.path.join(cell_dir, "log-save-failures")):
        gaps.append("a log could not be saved (log-save-failures)")
    if cell.get("failureMode") != "FailOpen":
        if not stats:
            gaps.append("stats.jsonl is missing or empty")
        if not rows:
            gaps.append("raw.jsonl is missing or empty")
    return gaps


def required_probes(cell):
    """The probes rehearse-kind.sh runs for a cell; one missing is evidence missing, never a criterion skipped."""
    fail_open = cell.get("failureMode") == "FailOpen"
    names = ["isolation", "callerHeader"]
    if cell["arm"] != "A":
        names += ["eppGone", "eppDown", "eppRecovery"]
    if not fail_open:
        names += ["endpointRecreate", "clientCancel", "longStream"]
    return names


def check_ips(cell):
    """Refuses endpoints without a port, because the stubs name themselves as address:port and nothing would match."""
    for k, v in cell.get("ips", {}).items():
        host, sep, port = (v or "").rpartition(":")
        if not sep or not host or not port.isdigit():
            raise Unscorable(f"cell {cell.get('cell')}: endpoint {k} is {v!r}, not address:port")


def verdicts(d):
    if isinstance(d, dict):
        if "verdict" in d:
            yield d["verdict"]
        for v in d.values():
            yield from verdicts(v)


def required_cells(args):
    """The cells named after --require, an empty list without it, or None when the arguments are not understood."""
    if not args:
        return []
    names = args[1].split(",") if len(args) == 2 and args[0] == "--require" else [""]
    return names if all(names) else None


def main(argv):
    required = required_cells(argv[2:])
    if len(argv) < 2 or not os.path.isdir(argv[1]) or required is None:
        print(__doc__, file=sys.stderr)
        return 2
    run = argv[1]
    try:
        out = {"cells": {}}
        replays = []
        for cell_dir in sorted(glob.glob(os.path.join(run, "cells", "*"))):
            path = os.path.join(cell_dir, "cell.json")
            if not os.path.exists(path):
                raise Unscorable(f"{cell_dir} has no cell.json")
            with open(path) as f:
                cell = json.load(f)
            check_ips(cell)
            lines = stub_lines(cell_dir)
            entry = {"arm": cell["arm"], "failureMode": cell.get("failureMode"), "armReadyMs": cell.get("armReadyMs")}
            raw = os.path.join(cell_dir, "raw.jsonl")
            rows = []
            if os.path.exists(raw):
                rows = read_jsonl(raw)
                replays.append((cell["cell"], rows))
                entry["routing"] = score_routing(cell, rows, lines)
                entry["latency"] = latency(rows)
            elif cell.get("failureMode") != "FailOpen":
                # Only the fail-open runs replay nothing; any other cell without rows lost its evidence.
                entry["routing"] = {"verdict": "unverifiable", "why": "the cell has no replay rows"}
            stats_path = os.path.join(cell_dir, "stats.jsonl")
            stats = read_jsonl(stats_path) if os.path.exists(stats_path) else []
            if stats:
                entry["overhead"] = overhead(stats)
            probes_path = os.path.join(cell_dir, "probes.jsonl")
            probes = read_jsonl(probes_path) if os.path.exists(probes_path) else []
            gaps = evidence_gaps(cell_dir, cell, probes, stats, rows)
            broken = infra_failures(probes)
            if gaps or broken:
                entry["evidence"] = {"verdict": "incomplete", "missing": gaps, "infraFailureRecords": len(broken)}
            else:
                entry["evidence"] = {"verdict": "pass"}
            entry["probes"] = abort_probes(cell, broken) if broken else score_probes(cell, probes, lines)
            out["cells"][cell["cell"]] = entry
        if not out["cells"]:
            raise Unscorable(f"{run} has no cells")
        if required:
            missing = [c for c in required if c not in out["cells"]]
            out["requiredCells"] = {"verdict": "fail" if missing else "pass", "required": required, "missing": missing}
        out["sseIdentity"] = score_sse(replays)
    except (Unscorable, KeyError, ValueError, OSError) as e:
        print(f"unscorable: {e}")
        return 2
    vs = list(verdicts(out))
    passed = all(v in ("pass", "recorded") for v in vs)
    n_incomplete = sum(v == "incomplete" for v in vs)
    absent = [c for c in STUDY_CELLS if c not in out["cells"] and c not in required]
    if absent:
        out["absentNotRequired"] = absent
    out["note"] = ("CPU stubs show routing, streaming and failure behaviour only; they cannot show GPU utilisation, "
                   "KV-cache locality gains or inference speed-ups, and none is claimed.")
    print(f"verdict: {'every criterion passed' if passed else 'not every criterion passed'} "
          f"({sum(v == 'pass' for v in vs)} pass, {sum(v == 'fail' for v in vs)} fail, "
          f"{sum(v == 'unverifiable' for v in vs)} unverifiable, {n_incomplete} incomplete, "
          f"{sum(v == 'recorded' for v in vs)} recorded)"
          + (f"; absent and not required: {', '.join(absent)}" if absent else ""))
    print(json.dumps(out, indent=1, sort_keys=True))
    return 0 if passed else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
