"""Applies the stage 1 pass/fail rule to a returned results directory, offline.

Spec: storage commit 3b7c85c4, open-source/contributions/sglang/unified-memory-host-sync/2026-12-07-stage1-a10g-spec.md.
Usage: python3 analyze.py RESULTS_DIR [--json OUT.json]
RESULTS_DIR holds <model>/<arm>/c<C>/rep<K>.json (bench JSONL), pyspy.txt (py-spy raw) and, for arm B at C=64, trace.sqlite.

The rule, as this script reads it, for each site (one function in python/sglang/srt/mem_cache/kv/):
  1. In arm B, the site is on the stack of at least 3% of the scheduler's py-spy samples in some capture,
     or its synchronizing CUDA calls block for at least 3% of the nsys capture's wall time.
  2. The py-spy share is at least 3% in both arm-B captures of that model (C=1 and C=64), not just one.
  3. At a C where (1) held in py-spy, arm B's mean ITL (mean of its reps' mean_itl_ms) exceeds arm A's
     by more than the spread (max - min) of A's 3 reps' mean_itl_ms.
PASS needs 1, 2 and 3 for one site; 1 and 2 without 3 is "visible but not costly"; anything else FAIL.
A model whose inputs are missing (no py-spy capture, fewer than 3 A reps) is INCOMPLETE rather than FAIL.
nsys alone can satisfy (1) but never (2), since there is one nsys capture per model.
"""

import argparse
import glob
import json
import os
import re
import sqlite3
import statistics
import sys

KV = "sglang/srt/mem_cache/kv/"
THRESHOLD = 0.03
FRAME_RE = re.compile(r"^(?P<func>.*) \((?P<file>[^()]*?)(?::(?P<line>\d+))?\)$")


def frame_key(frame):
    """A frame without its line number: 'func (file)'."""
    m = FRAME_RE.match(frame.strip())
    if not m:
        return frame.strip(), ""
    return f"{m.group('func')} ({m.group('file')})", m.group("file")


def parse_pyspy(path):
    """py-spy --format raw: one collapsed stack per line, frames joined by ';', then a space and the sample count."""
    total = 0
    site = {}
    leaf = {}
    deepest_kv = {}
    any_kv = 0
    with open(path, errors="replace") as f:
        for line in f:
            line = line.rstrip("\n")
            if not line.strip():
                continue
            stack, _, count = line.rpartition(" ")
            if not count.isdigit():
                continue
            n = int(count)
            total += n
            frames = [frame_key(fr) for fr in stack.split(";") if fr]
            kv = [k for k, file in frames if KV in file]
            if kv:
                any_kv += n
                for k in set(kv):
                    site[k] = site.get(k, 0) + n
                deepest_kv[kv[-1]] = deepest_kv.get(kv[-1], 0) + n
            if frames and KV in frames[-1][1]:
                leaf[frames[-1][0]] = leaf.get(frames[-1][0], 0) + n
    share = lambda d: {k: v / total for k, v in sorted(d.items(), key=lambda kv: -kv[1])} if total else {}
    return {
        "samples": total,
        "any_kv_share": any_kv / total if total else 0.0,
        "site_share": share(site),
        "leaf_share": share(leaf),
        "deepest_kv_share": share(deepest_kv),
    }


def read_bench(path):
    """The bench's --output-file is JSONL; the last line is this run's."""
    last = None
    with open(path) as f:
        for line in f:
            if line.strip():
                last = json.loads(line)
    return last


SYNC_NAMES = ("cudaStreamSynchronize", "cudaEventSynchronize", "cudaDeviceSynchronize")


def parse_nsys(path):
    """Blocking time of synchronizing CUDA runtime calls, grouped by API and, where the trace has one, by the issuing Python frame."""
    con = sqlite3.connect(path)
    cur = con.cursor()
    tables = {r[0] for r in cur.execute("select name from sqlite_master where type='table'")}
    out = {"tables": sorted(tables), "by_api": {}, "by_frame": {}, "frame_source": None}
    if "CUPTI_ACTIVITY_KIND_RUNTIME" not in tables or "StringIds" not in tables:
        out["error"] = "no CUPTI_ACTIVITY_KIND_RUNTIME or StringIds table"
        return out
    cols = {r[1] for r in cur.execute("pragma table_info(CUPTI_ACTIVITY_KIND_RUNTIME)")}
    strings = dict(cur.execute("select id, value from StringIds"))
    d2h = set()
    if "CUPTI_ACTIVITY_KIND_MEMCPY" in tables:
        mcols = {r[1] for r in cur.execute("pragma table_info(CUPTI_ACTIVITY_KIND_MEMCPY)")}
        if {"correlationId", "copyKind"} <= mcols:
            # copyKind 2 is device to host.
            d2h = {r[0] for r in cur.execute("select correlationId from CUPTI_ACTIVITY_KIND_MEMCPY where copyKind = 2")}
    cc = "callchainId" if "callchainId" in cols else None
    rows = cur.execute(
        f"select start, end, nameId, correlationId{', ' + cc if cc else ''} from CUPTI_ACTIVITY_KIND_RUNTIME"
    ).fetchall()
    if not rows:
        out["error"] = "no runtime rows"
        return out
    span = max(r[1] for r in rows) - min(r[0] for r in rows)
    out["span_ns"] = span
    # Python frames: any *CALLCHAIN* table with id, stackDepth and a string-id symbol; the shallowest-in-stack sglang .py frame wins.
    chains = {}
    for t in sorted(tables):
        if "CALLCHAIN" not in t.upper():
            continue
        tcols = {r[1] for r in cur.execute(f"pragma table_info({t})")}
        if not {"id", "stackDepth", "symbol"} <= tcols:
            continue
        for cid, depth, sym in cur.execute(f"select id, stackDepth, symbol from {t} order by id, stackDepth"):
            text = strings.get(sym, str(sym))
            chains.setdefault(cid, []).append((depth, text))
        out["frame_source"] = (out["frame_source"] or "") + t + " "
    for r in rows:
        start, end, name_id, corr = r[:4]
        name = strings.get(name_id, str(name_id)).split("_v")[0]
        sync = name.startswith(SYNC_NAMES) or (name.startswith("cudaMemcpy") and corr in d2h and "Async" not in name)
        if not sync:
            continue
        dur = end - start
        api = out["by_api"].setdefault(name, {"calls": 0, "ns": 0})
        api["calls"] += 1
        api["ns"] += dur
        frame = "(no callchain)"
        if cc and r[4] in chains:
            pyframes = [t for _, t in sorted(chains[r[4]]) if ".py" in t]
            sg = [t for t in pyframes if "sglang" in t]
            frame = (sg or pyframes or ["(no python frame)"])[0]
        f = out["by_frame"].setdefault(frame, {"calls": 0, "ns": 0})
        f["calls"] += 1
        f["ns"] += dur
    for v in list(out["by_api"].values()) + list(out["by_frame"].values()):
        v["share_of_span"] = v["ns"] / span if span else 0.0
    return out


def itl(results, model, arm, c):
    vals = []
    for p in sorted(glob.glob(os.path.join(results, model, arm, f"c{c}", "rep*.json"))):
        try:
            r = read_bench(p)
        except (OSError, ValueError):
            continue
        if r and isinstance(r.get("mean_itl_ms"), (int, float)):
            vals.append(r["mean_itl_ms"])
    return vals


def judge(results, model):
    rep = {"model": model, "pyspy": {}, "itl": {}, "nsys": None, "sites": {}}
    for arm, c in (("B", 1), ("B", 64), ("A", 64)):
        p = os.path.join(results, model, arm, f"c{c}", "pyspy.txt")
        if os.path.exists(p) and os.path.getsize(p) > 0:
            rep["pyspy"][f"{arm}c{c}"] = parse_pyspy(p)
    for arm in ("A", "B"):
        for c in (1, 16, 64):
            v = itl(results, model, arm, c)
            if v:
                rep["itl"][f"{arm}c{c}"] = v
    sq = os.path.join(results, model, "B", "c64", "trace.sqlite")
    if os.path.exists(sq) and os.path.getsize(sq) > 0:
        try:
            rep["nsys"] = parse_nsys(sq)
        except sqlite3.DatabaseError as e:
            rep["nsys"] = {"error": str(e)}

    b1, b64 = rep["pyspy"].get("Bc1"), rep["pyspy"].get("Bc64")
    sites = set()
    for cap in (b1, b64):
        if cap:
            sites |= set(cap["site_share"])
    nsys_frames = (rep["nsys"] or {}).get("by_frame", {})
    for fr, v in nsys_frames.items():
        if KV in fr and v["share_of_span"] >= THRESHOLD:
            sites.add("nsys:" + fr)
    best = "FAIL"
    for s in sorted(sites):
        sh = {c: (cap["site_share"].get(s, 0.0) if cap else None) for c, cap in ((1, b1), (64, b64))}
        c1_cs = [c for c, v in sh.items() if v is not None and v >= THRESHOLD]
        crit1 = bool(c1_cs) or s.startswith("nsys:")
        crit2 = all(v is not None and v >= THRESHOLD for v in sh.values())
        crit3 = {}
        for c in c1_cs:
            a, b = rep["itl"].get(f"Ac{c}", []), rep["itl"].get(f"Bc{c}", [])
            if len(a) < 3 or not b:
                crit3[c] = {"ok": None, "why": f"A has {len(a)} reps, B has {len(b)}"}
                continue
            spread = max(a) - min(a)
            delta = statistics.mean(b) - statistics.mean(a)
            crit3[c] = {"ok": delta > spread, "a_mean": statistics.mean(a), "b_mean": statistics.mean(b),
                        "delta": delta, "a_spread": spread, "a_reps": len(a), "b_reps": len(b)}
        c3 = any(v["ok"] for v in crit3.values() if v["ok"] is not None)
        c3_unknown = any(v["ok"] is None for v in crit3.values())
        verdict = "PASS" if crit1 and crit2 and c3 else (
            "VISIBLE-NOT-COSTLY" if crit1 and crit2 and not c3 and not c3_unknown else (
                "INCOMPLETE" if crit1 and crit2 and c3_unknown else "FAIL"))
        rep["sites"][s] = {"share": sh, "crit1": crit1, "crit2": crit2, "crit3": crit3, "verdict": verdict}
        order = ["FAIL", "INCOMPLETE", "VISIBLE-NOT-COSTLY", "PASS"]
        if order.index(verdict) > order.index(best):
            best = verdict
    if best == "FAIL" and (b1 is None or b64 is None):
        best = "INCOMPLETE"
    rep["verdict"] = best
    return rep


def fmt_pct(x):
    return "n/a" if x is None else f"{100 * x:.2f}%"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("results")
    ap.add_argument("--json")
    a = ap.parse_args()
    models = sorted(d for d in os.listdir(a.results) if os.path.isdir(os.path.join(a.results, d)) and d != "env")
    reports = [judge(a.results, m) for m in models]
    for r in reports:
        print(f"## {r['model']}: {r['verdict']}")
        for k, cap in r["pyspy"].items():
            top = list(cap["site_share"].items())[:5]
            print(f"  py-spy {k}: {cap['samples']} samples, any kv frame {fmt_pct(cap['any_kv_share'])}; top sites: "
                  + "; ".join(f"{s} {fmt_pct(v)}" for s, v in top))
            print("    top kv leaves: " + "; ".join(f"{s} {fmt_pct(v)}" for s, v in list(cap["leaf_share"].items())[:5]))
        for k, v in r["itl"].items():
            print(f"  mean ITL {k}: " + ", ".join(f"{x:.3f}" for x in v) + f" ms (n={len(v)})")
        if r["nsys"]:
            n = r["nsys"]
            if "error" in n:
                print(f"  nsys: {n['error']}")
            else:
                print(f"  nsys span {n['span_ns'] / 1e9:.1f}s, frames from {n['frame_source'] or 'no callchain table'}")
                for api, v in sorted(n["by_api"].items(), key=lambda kv: -kv[1]["ns"])[:6]:
                    print(f"    {api}: {v['calls']} calls, {v['ns'] / 1e6:.1f} ms, {fmt_pct(v['share_of_span'])} of span")
                for fr, v in sorted(n["by_frame"].items(), key=lambda kv: -kv[1]["ns"])[:8]:
                    print(f"    frame {fr}: {v['ns'] / 1e6:.1f} ms, {fmt_pct(v['share_of_span'])}")
        for s, v in r["sites"].items():
            if v["crit1"]:
                print(f"  site {s}: C=1 {fmt_pct(v['share'][1])}, C=64 {fmt_pct(v['share'][64])}; "
                      f"1={v['crit1']} 2={v['crit2']} 3={v['crit3']} -> {v['verdict']}")
    if a.json:
        with open(a.json, "w") as f:
            json.dump(reports, f, indent=1, default=str)
    overall = "PASS" if any(r["verdict"] == "PASS" for r in reports) else "no PASS"
    print(f"stage 1: {overall} ({', '.join(r['model'] + '=' + r['verdict'] for r in reports)})")


if __name__ == "__main__":
    sys.exit(main())
