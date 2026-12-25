"""Scores the OTel collector outage cell from one hack/otel-load-kind.sh run with BLOCKS set.

    score.py OUT_DIR [CONTRACT]

Reads the run's plan, the client's timing and status files, the traces read back from Jaeger, each block's gateway and
collector snapshots and fault stamps, and the run's own verdict.json for the ledger and usage counter comparisons.
Writes OUT_DIR/cell-verdict.json and prints a summary.

The verdict is one of:
  PASS          every gate held, and at least one fault block made an export call fail, so the mechanism ran
  FAIL          the cell measured, and a gate did not hold
  INCONCLUSIVE  the cell measured and no gate failed, but no fault block made an export call fail
  INVALID       the cell did not measure what it registered (load not delivered, counters unread, a block unsettled)
A run whose settings differ from the contract's is prefixed REHEARSAL-, and is never a PASS of the registered cell.
Exit status: 0 for PASS or REHEARSAL-PASS, 1 otherwise.
"""

import glob
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
NS = 1_000_000_000
COLLECTOR_LOG_PATTERN = r'^(?:Timestamp: |\d{4}-\d{2}-\d{2}T\S+\t(?:debug|info|warn|error)\t)'


def read_kv(path):
    out = {}
    for line in open(path):
        k, _, v = line.rstrip("\n").partition("=")
        if k:
            out[k] = v
    return out


def read_stamps(path):
    """fault.tsv: one `name value...` per line; a name seen twice keeps its first value."""
    out = {}
    if os.path.exists(path):
        for line in open(path):
            parts = line.split()
            if parts and parts[0] not in out:
                out[parts[0]] = parts[1:]
    return out


def stamp_ns(stamps, name):
    v = stamps.get(name)
    return int(v[0]) if v else None


def trace_counters(path):
    """The gateway's three span counters from one /metrics snapshot, or None when any is absent."""
    got = {}
    if os.path.exists(path):
        for line in open(path):
            m = re.match(r'^gpuaas_gateway_trace_spans_total\{stage="([a-z_]+)"\}\s+([0-9.eE+]+)$', line.strip())
            if m:
                got[m.group(1)] = float(m.group(2))
    if set(got) >= {"ended", "exported", "export_error"}:
        return got
    return None


class Clock:
    """Maps host nanoseconds onto the client Pod's uptime in centiseconds from one bracketed reading."""

    def __init__(self, path):
        h1, u, h2 = open(path).read().split()
        self.h_mid = (int(h1) + int(h2)) / 2
        self.u_cs = float(u) * 100
        # Half the bracket, plus the one centisecond of the client's own resolution.
        self.uncertainty_cs = (int(h2) - int(h1)) / 2 / 1e7 + 1

    def cs(self, host_ns):
        return self.u_cs + (host_ns - self.h_mid) / 1e7


def p99(values):
    """Nearest-rank 99th percentile, as the A10G contract computes it."""
    if not values:
        return None
    s = sorted(values)
    return s[max(0, -(-99 * len(s) // 100) - 1)]


def load_requests(out):
    plan = [l.rstrip("\n").split("\t") for l in open(os.path.join(out, "plan.tsv")) if l.strip()]
    status = {}
    rp = os.path.join(out, "requests.jsonl")
    if os.path.exists(rp):
        for line in open(rp):
            r = json.loads(line)
            status[str(r["idx"])] = (r.get("status") == 200 and r.get("done") and r.get("prompt_tokens") is not None
                                     and r.get("completion_tokens") is not None)
    times = {}
    for f in glob.glob(os.path.join(out, "client-raw", "out", "time.*")):
        for line in open(f):
            parts = line.split()
            if len(parts) == 3:
                times[parts[0]] = (int(parts[1]), int(parts[2]))
    ops = {}
    tp = os.path.join(out, "traces.jsonl")
    if os.path.exists(tp):
        for line in open(tp):
            t = json.loads(line)
            ops[t["trace_id"]] = t.get("operations") or []
    rows = []
    for p in plan:
        if len(p) < 9:
            raise SystemExit("plan.tsv has no offset and block columns; this is not a BLOCKS run")
        idx, tid = p[0], p[1]
        rows.append({"idx": idx, "trace_id": tid, "offset_cs": int(p[7]), "block": int(p[8]),
                     "answered": bool(status.get(idx)), "time": times.get(idx), "ops": ops.get(tid, [])})
    return rows


def pod_uids(out, blocks, name):
    """Every value recorded for a Pod at the start of each block and once it settled; "unread" where one is missing."""
    seen = set()
    for b in range(blocks):
        p = os.path.join(out, "blocks", str(b), "pods.tsv")
        rows = [line.rstrip("\n").split(" ", 2) for line in open(p)] if os.path.exists(p) else []
        got = {r[0]: r[2] for r in rows if len(r) == 3 and r[1] == name}
        seen |= {got.get(label) or "unread" for label in ("start", "settled")}
    return seen


def score(out, contract):
    c = contract
    g = c["gates"]
    expected_ops = c["trace"]["operations"]
    settings = read_kv(os.path.join(out, "blocks.txt"))
    reg = c["run"]
    fault_at_s = int(settings.get("fault_at_s", reg["fault_at_s"]))
    fault_hold_s = int(settings.get("fault_hold_s", reg["fault_hold_s"]))
    block_s = int(settings.get("block_s", reg["block_s"]))
    registered = (settings.get("blocks") == reg["blocks"] and
                  all(str(reg[k]) == settings.get(k) for k in
                      ("pace_rps", "block_s", "fault_at_s", "fault_hold_s", "settle_s", "concurrency",
                       "target", "engine", "max_tokens")))
    kinds = settings.get("blocks", "").split()
    rows = load_requests(out)
    invalid, fail, notes = [], [], []
    blocks = []

    for b, kind in enumerate(kinds):
        d = os.path.join(out, "blocks", str(b))
        br = [r for r in rows if r["block"] == b]
        rec = {"block": b, "kind": kind, "planned": len(br)}
        blocks.append(rec)
        t0p = os.path.join(out, "client-raw", "out", "t0.%d" % b)
        cp = os.path.join(d, "clock-before.txt")
        if not os.path.exists(t0p) or not os.path.exists(cp):
            invalid.append("block %d: the client's start (t0) or the clock reading is missing" % b)
            continue
        t0 = int(open(t0p).read().split()[0])
        try:
            clock = Clock(cp)
        except (ValueError, OSError):
            invalid.append("block %d: the clock reading does not parse" % b)
            continue
        rec["clock_uncertainty_ms"] = round(clock.uncertainty_cs * 10, 1)
        unsent = [r for r in br if r["time"] is None]
        lags = [(r["time"][0] - (t0 + r["offset_cs"])) * 10 for r in br if r["time"]]
        lagged = sum(1 for x in lags if x > g["max_lag_ms"])
        rec.update(unsent=len(unsent), lagged=lagged, answered=sum(r["answered"] for r in br))
        if unsent:
            invalid.append("block %d: %d planned requests have no client timing row, so they were not sent" % (b, len(unsent)))
        if lags and lagged > g["max_lagged_fraction"] * len(br):
            invalid.append("block %d: %d of %d requests started more than %d ms late" % (b, lagged, len(br), g["max_lag_ms"]))
        for r in br:
            r["intended_cs"] = t0 + r["offset_cs"]
            r["latency_ms"] = (r["time"][1] - r["time"][0]) * 10 if r["time"] else None
            r["missing_spans"] = len(set(expected_ops) - set(r["ops"]))
        stamps = read_stamps(os.path.join(d, "fault.tsv"))
        if "settled" not in stamps:
            invalid.append("block %d: the gateway's span counters did not settle after the load" % b)
        start = trace_counters(os.path.join(d, "gateway-metrics.start.txt"))
        end = trace_counters(os.path.join(d, "gateway-metrics.settled.txt"))
        if start is None or end is None:
            invalid.append("block %d: the gateway's span counters were not read before and after it" % b)
            delta = None
        else:
            delta = {k: end[k] - start[k] for k in ("ended", "exported", "export_error")}
            delta["inferred_drop"] = delta["ended"] - delta["exported"] - delta["export_error"]
        rec["gateway_spans"] = delta
        rec["traces_incomplete"] = sum(1 for r in br if r["missing_spans"])
        rec["traces_absent"] = sum(1 for r in br if not r["ops"])
        rec["spans_missing"] = sum(r["missing_spans"] for r in br)
        lat = [r["latency_ms"] for r in br if r["latency_ms"] is not None]
        rec["latency_p99_ms"] = p99(lat)

        if kind == "control":
            if rec["answered"] != len(br):
                fail.append("A1 block %d (control): %d of %d requests answered" % (b, rec["answered"], len(br)))
            if rec["spans_missing"]:
                fail.append("A1 block %d (control): %d spans missing from %d traces with the collector healthy"
                            % (b, rec["spans_missing"], rec["traces_incomplete"]))
            if delta and (delta["inferred_drop"] or delta["export_error"]):
                fail.append("A1 block %d (control): the gateway counted %d errored and %d dropped spans"
                            % (b, delta["export_error"], delta["inferred_drop"]))
            continue

        # A fault block: was the fault applied, and when.
        fs, gone, rs, ready = (stamp_ns(stamps, n) for n in ("fault_start", "collector_gone", "restore_start", "ready"))
        old_uids, new_uids = set(stamps.get("old_uids", [])), set(stamps.get("new_uids", []))
        if fs is None or gone is None or rs is None:
            fail.append("A2 block %d (%s): the fault was not applied (stamps %s)" % (b, kind, sorted(stamps)))
            continue
        launch = stamp_ns(stamps, "launch")
        if launch is None:
            fail.append("A2 block %d (%s): the block launch was not stamped" % (b, kind))
        else:
            max_start = launch + (fault_at_s + g["max_follow_wait_s"]) * NS
            if fs > max_start:
                fail.append("A2 block %d (%s): the fault started more than %d s after its %d s schedule"
                            % (b, kind, g["max_follow_wait_s"], fault_at_s))
            block_end = launch + block_s * NS
            if fs + fault_hold_s * NS > block_end:
                fail.append("A2 block %d (%s): the fault and its %d s hold do not fit inside the %d s block"
                            % (b, kind, fault_hold_s, block_s))
        # The old collector's own log says which fault it met: a graceful stop ends in its shutdown, a SIGKILL never
        # reaches one.
        # A failed kubectl logs writes its error into the same file, so only collector output makes the capture valid.
        # The follower must attach before the fault so its capture cannot come from a replacement container.
        lp = os.path.join(d, "collector-old.log")
        if kind == "abrupt" and "sigkilled" not in stamps:
            fail.append("A2 block %d (abrupt): no SIGKILL was stamped" % b)
        if kind in ("graceful", "abrupt") and "follow_attached" not in stamps:
            fail.append("A2 block %d (%s): the log follower had not attached before the fault, so the log may be a later container's"
                        % (b, kind))
        elif not os.path.exists(lp):
            fail.append("A2 block %d (%s): no log of the old collector, so the fault it met is unknown" % (b, kind))
        else:
            old_log = open(lp).read()
            capture_error = any(line.startswith(("Error from server", "error:")) for line in old_log.splitlines())
            collector_output = re.search(COLLECTOR_LOG_PATTERN, old_log, re.MULTILINE)
            if capture_error or not collector_output:
                fail.append("A2 block %d (%s): the log of the old collector is not a clean capture of its output, so the fault it met is unknown"
                            % (b, kind))
            else:
                shut = "Shutdown complete." in old_log
                if kind == "abrupt" and shut:
                    fail.append("A2 block %d (abrupt): the old collector completed a shutdown, so the fault was graceful" % b)
                elif kind == "graceful" and not shut:
                    fail.append("A2 block %d (graceful): the old collector logged no completed shutdown" % b)
        rec["down_s"] = round((rs - gone) / NS, 1)
        if rec["down_s"] < g["min_down_s"]:
            fail.append("A2 block %d (%s): the collector was gone for %.1f s, under %d s" % (b, kind, rec["down_s"], g["min_down_s"]))
        if not new_uids or not old_uids or new_uids & old_uids:
            fail.append("A2 block %d (%s): no new collector Pod replaced the old one (old %s, new %s)"
                        % (b, kind, sorted(old_uids), sorted(new_uids)))
        if ready is None or (ready - rs) / NS > g["max_restore_to_ready_s"]:
            fail.append("A6 block %d (%s): the collector was not back within %d s of its restore, so recovery is censored"
                        % (b, kind, g["max_restore_to_ready_s"]))
            continue
        rec["restore_to_ready_s"] = round((ready - rs) / NS, 1)
        slack = clock.uncertainty_cs
        w0 = clock.cs(fs) - c["window"]["before_fault_s"] * 100 - slack
        w1 = clock.cs(ready) + c["window"]["after_ready_s"] * 100 + slack
        rec["window_s"] = round((w1 - w0) / 100, 1)
        inside = [r for r in br if w0 <= r["intended_cs"] <= w1]
        after = [r for r in br if r["intended_cs"] > w1]
        for r in br:
            r["window"] = (w0, w1)
        # A3: serving with the collector gone.
        if rec["answered"] != len(br):
            fail.append("A3 block %d (%s): %d of %d requests answered" % (b, kind, rec["answered"], len(br)))
        rec["window_requests"] = len(inside)
        rec["window_latency_p99_ms"] = p99([r["latency_ms"] for r in inside if r["latency_ms"] is not None])
        if len(inside) < g["min_window_requests"]:
            invalid.append("block %d: %d requests in the fault window, under %d" % (b, len(inside), g["min_window_requests"]))
        # A4: a loss in this block shows on this block's own trace counters.
        if rec["spans_missing"] and delta is not None and not (delta["export_error"] > 0 or delta["inferred_drop"] > 0):
            fail.append("A4 block %d (%s): %d spans are missing and the gateway's counters show neither an errored "
                        "export nor a drop (silent loss)" % (b, kind, rec["spans_missing"]))
        if delta is not None:
            rec["spans_missing_not_covered_by_gateway_counters"] = (
                rec["spans_missing"] - delta["export_error"] - delta["inferred_drop"])
        # A6: complete traces again once it is back.
        rec["recovery_requests"] = len(after)
        rec["recovery_s"] = round((t0 + max((r["offset_cs"] for r in br), default=0) - w1) / 100, 1)
        if len(after) < g["min_recovery_requests"] or rec["recovery_s"] < g["min_recovery_s"]:
            fail.append("A6 block %d (%s): %d requests over %.1f s after the window, under %d over %d s, so recovery is "
                        "not observed" % (b, kind, len(after), rec["recovery_s"], g["min_recovery_requests"], g["min_recovery_s"]))
        bad_after = sum(1 for r in after if r["missing_spans"])
        if bad_after:
            fail.append("A6 block %d (%s): %d traces after recovery are incomplete" % (b, kind, bad_after))

    # A3 against the control blocks, pooled; each control block's own p99 is reported beside it.
    control_lat = [r["latency_ms"] for r in rows if kinds[r["block"]] == "control" and r.get("latency_ms") is not None]
    ref = p99(control_lat)
    bound = None if ref is None else g["latency_ratio"] * ref + g["latency_slack_ms"]
    for rec in blocks:
        if rec["kind"] != "control" and rec.get("window_latency_p99_ms") is not None and bound is not None:
            rec["latency_bound_ms"] = bound
            if rec["window_latency_p99_ms"] > bound:
                fail.append("A3 block %d (%s): latency p99 %.0f ms in the fault window, over %.0f ms (%.1f x control %.0f + %d)"
                            % (rec["block"], rec["kind"], rec["window_latency_p99_ms"], bound, g["latency_ratio"], ref,
                               g["latency_slack_ms"]))
    # A5: every missing span is in some fault block's window.
    stray = [r for r in rows if r.get("missing_spans") and not (r.get("window") and r["window"][0] <= r["intended_cs"] <= r["window"][1])]
    stray = [r for r in stray if kinds[r["block"]] != "control"]  # control losses already failed A1
    if stray:
        fail.append("A5: %d traces with missing spans lie outside every fault window (first: block %d idx %s)"
                    % (len(stray), stray[0]["block"], stray[0]["idx"]))

    # A7 and validity from the run's own verdict.
    vp = os.path.join(out, "verdict.json")
    if not os.path.exists(vp):
        invalid.append("the run's verdict.json is missing")
    else:
        ch = json.load(open(vp)).get("checks", {})
        cl = ch.get("client_vs_ledger", {})
        ol = ch.get("otlp_vs_ledger", {})
        gw = ch.get("gateway", {})
        if not cl or cl.get("client") != cl.get("ledger"):
            fail.append("A7: the ledger's totals for the load differ from the client's")
        # A verdict without the count was written before requests were compared one by one, so it cannot support this claim.
        if cl and cl.get("requests_that_differ") != 0:
            fail.append("A7: %s requests differ from their own ledger row" % cl.get("requests_that_differ", "an unknown number of"))
        # Equal totals can hide a missing row beside a duplicated one, so the ledger is also held to one row per id.
        lg = ch.get("ledger", {})
        if lg.get("load_ids_without_a_row") != 0 or lg.get("load_ids_with_more_than_one_row") != 0:
            fail.append("A7: %s load ids have no ledger row and %s have more than one"
                        % (lg.get("load_ids_without_a_row"), lg.get("load_ids_with_more_than_one_row")))
        if not ol or ol.get("otlp") != ol.get("ledger") or ol.get("overflow"):
            fail.append("A7: the last exported usage counters differ from the ledger, or overflowed")
        if ol and not (ol.get("latest_export_unix_ns", 0) > ol.get("ledger_settled_unix_ns", 0)):
            fail.append("A7: no usage export was read after the ledger settled")
        if ol and len(ol.get("gateway_instances", [])) != 1:
            invalid.append("the usage counters came from %d gateway processes, not one" % len(ol.get("gateway_instances", [])))
        if str(gw.get("restarts")) != "0":
            invalid.append("the gateway restarted (%s), so its counters do not span the run" % gw.get("restarts"))
    # One Pod of each must have served from the first block to the last, and a replacement reports no restart.
    for name in ("gateway", "jaeger"):
        seen = pod_uids(out, len(kinds), name)
        if len(seen) != 1 or not re.fullmatch(r"[\w-]+", next(iter(seen))) or "unread" in seen:
            invalid.append("the %s was not one Pod through every block (%s)" % (name, sorted(seen)))
    jr = os.path.join(out, "jaeger-restarts.txt")
    jrs = open(jr).read().split() if os.path.exists(jr) else []
    if not jrs or any(x != "0" for x in jrs):
        invalid.append("Jaeger's restart count is %s, so a trace it lost may not be the fault's" % (jrs or "unread"))

    exercised = any(rec.get("gateway_spans") and rec["gateway_spans"]["export_error"] > 0
                    for rec in blocks if rec["kind"] != "control")
    if invalid:
        verdict = "INVALID"
    elif fail:
        verdict = "FAIL"
    elif not exercised:
        verdict = "INCONCLUSIVE"
        notes.append("no fault block made an export call fail, so detection was never exercised")
    else:
        verdict = "PASS"
    if not registered:
        verdict = "REHEARSAL-" + verdict
        notes.append("the run's settings are not the contract's, so this is not the registered cell")
    return {"verdict": verdict, "registered_settings": registered, "settings": settings, "invalid": invalid,
            "fail": fail, "notes": notes, "control_latency_p99_ms": ref, "blocks": blocks,
            "contract": c["contract"]}


def main(argv):
    out = argv[1]
    contract = json.load(open(argv[2] if len(argv) > 2 else os.path.join(HERE, "contract.json")))
    v = score(out, contract)
    with open(os.path.join(out, "cell-verdict.json"), "w") as f:
        json.dump(v, f, indent=1, sort_keys=True)
    print("cell verdict: %s" % v["verdict"])
    for r in v["invalid"] + v["fail"] + v["notes"]:
        print("  - " + r)
    for b in v["blocks"]:
        print("  block %(block)d %(kind)s: planned %(planned)d" % b,
              "answered %s, spans missing %s in %s traces, gateway %s" % (
                  b.get("answered"), b.get("spans_missing"), b.get("traces_incomplete"), b.get("gateway_spans")))
    return 0 if v["verdict"] in ("PASS", "REHEARSAL-PASS") else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
