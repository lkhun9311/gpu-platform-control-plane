#!/usr/bin/env python3
"""Judges the linger phase: the shutdown linger against no linger, one rollout restart per unit, under real streams.

    python3 -I hack/eks-integration/judge_linger.py <phase-dir>

The first line printed is PASS, FAIL or INCONCLUSIVE; linger-report.json beside the inputs holds every unit.

A unit is one fresh arm and one rollout restart of the same image, with two clients running through it: long streams to
the engine (<unit>.chat) and a keep-alive probe of the gateway's /readyz (<unit>.probe).
A unit failed when any request of either client scheduled at or after the restart did not complete.
The outcome is the unit, not the request, because one rollout's failures come together: counting requests would treat
a cluster of failures from one closed connection pool as many independent trials.

A unit is void, and counts for neither arm, when:
  V1  its health gate is missing or did not pass;
  V2  either client's rows are not all there, or the client was interrupted;
  V3  its restart or old_pods_gone event is missing or not known to have taken effect, or another event says something
      did not take effect;
  V4  the restart event does not name the linger the arm should have run with;
  V5  a request scheduled before the restart failed, so the arm was failing before the event;
  V6  the restart came less than MIN_BASELINE_S after the clients started, or the clients ended less than
      MIN_TAIL_S after every old Pod was gone, so failures could fall outside what was recorded;
  V7  no probe request after the restart went out on a reused connection, so the race the control exists to show was not
      reachable.

The verdict, in this order:
  FAIL          a scored unit of the linger arm (tobe) failed: the claim is that the linger leaves no failure.
  INCONCLUSIVE  any unit was void, a missing one included, or the no-rollout baseline failed a request or is missing.
  PASS          no scored tobe unit failed, and the one-sided Fisher exact test of failed units, control (tobe0)
                against tobe, has p <= ALPHA.
  INCONCLUSIVE  otherwise: the control did not fail often enough for the test to tell the arms apart.
"""
import json
import os
import sys
from math import comb

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "gateway-ha"))
import score  # noqa: E402

ALPHA = 0.05
MIN_BASELINE_S = 20
MIN_TAIL_S = 10
ZERO_LINGER = "--shutdown-linger=0s"


class Void(Exception):
    pass


def fisher_one_sided(f_control, n_control, f_treated, n_treated):
    """P(control failures >= f_control) under the hypergeometric law the margins fix, the arms being alike."""
    m, n = f_control + f_treated, n_control + n_treated
    if m == 0:
        return 1.0
    hi = min(n_control, m)
    return sum(comb(n_control, x) * comb(n_treated, m - x) for x in range(f_control, hi + 1)) / comb(n, m)


def client_rows(d, name):
    rows = score.read_jsonl(os.path.join(d, "runs", name + ".jsonl"))
    meta = score.read_json(os.path.join(d, "runs", name + ".meta.json"))
    if meta.get("interrupted"):
        raise Void("V2: %s was interrupted" % name)
    if meta.get("rows_written") != len(rows) or meta.get("rows_expected") != len(rows) or not rows:
        raise Void("V2: %s holds %d rows, its metadata %s written of %s scheduled"
                   % (name, len(rows), meta.get("rows_written"), meta.get("rows_expected")))
    return rows, meta


def score_unit(d, unit, arm, tobe_linger, rollout=True):
    try:
        score.load_gate(d, unit)
    except score.Refused as e:
        raise Void("V1: %s" % e) from e
    chat, chat_meta = client_rows(d, unit + ".chat")
    probe, probe_meta = client_rows(d, unit + ".probe")
    start = min(chat_meta["start_unix_ms"], probe_meta["start_unix_ms"])
    end = min(chat_meta["start_unix_ms"] + chat_meta["step_s"] * 1000,
              probe_meta["start_unix_ms"] + probe_meta["step_s"] * 1000)
    res = {"arm": arm, "chat_n": len(chat), "probe_n": len(probe)}
    if rollout:
        ev = {}
        path = os.path.join(d, "runs", unit + ".events.jsonl")
        events = score.read_jsonl(path) if os.path.isfile(path) else []
        for e in events:
            if e.get("ok") is not True:
                raise Void("V3: %s: the %s event did not take effect (%s)" % (unit, e.get("event"), e.get("detail")))
            ev[e.get("event")] = e
        for want in ("restart", "old_pods_gone"):
            if want not in ev:
                raise Void("V3: %s: no %s event" % (unit, want))
        want = tobe_linger if arm == "tobe" else ZERO_LINGER
        # The detail is "<arm> <the distinct lingers the live Pods carried>", so a Pod on another linger shows as a
        # comma-joined list and fails the equality.
        ran = ev["restart"].get("detail", "").split(" ", 1)[-1]
        if ran != want:
            raise Void("V4: %s: the Pods restarted ran %r, not %r" % (unit, ran, want))
        t0 = ev["restart"]["before_ms"]
        gone = ev["old_pods_gone"]["after_ms"]
        if t0 - start < MIN_BASELINE_S * 1000:
            raise Void("V6: %s: the restart came %.1f s after the clients started" % (unit, (t0 - start) / 1000))
        if end - gone < MIN_TAIL_S * 1000:
            raise Void("V6: %s: the clients ended %.1f s after the old Pods were gone" % (unit, (end - gone) / 1000))
        res["old_pods_gone_s"] = round((gone - t0) / 1000, 3)
    else:
        t0 = start + MIN_BASELINE_S * 1000
    before = [r for r in chat + probe if r["sched_unix_ms"] < t0 and r["outcome"] != "completed"]
    if rollout and before:
        raise Void("V5: %s: %d request(s) failed before the restart" % (unit, len(before)))
    failed_chat = [r for r in chat if r["sched_unix_ms"] >= t0 and r["outcome"] != "completed"]
    failed = failed_chat + [r for r in probe if r["sched_unix_ms"] >= t0 and r["outcome"] != "completed"]
    if not rollout:
        failed += before
    reused = sum(1 for r in probe if r["sched_unix_ms"] >= t0 and r.get("reused") is True)
    if rollout and reused == 0:
        raise Void("V7: %s: no probe request after the restart reused a connection" % unit)
    classes = {}
    for r in failed:
        k = "%s/%s%s" % (r["outcome"], r.get("err_phase") or "-", "/reused" if r.get("reused") else "")
        classes[k] = classes.get(k, 0) + 1
    res.update({"failed_requests": len(failed), "failed_chat": len(failed_chat) + sum(1 for r in before if r in chat and not rollout),
                "failed_by_class": classes, "probe_reused_after": reused, "failed": bool(failed)})
    return res


def judge(d):
    with open(os.path.join(d, "settings.json")) as f:
        settings = json.load(f)
    pairs, tobe_linger = settings.get("pairs"), settings.get("tobe_linger")
    if not isinstance(pairs, int) or pairs <= 0 or not tobe_linger or tobe_linger == ZERO_LINGER:
        raise SystemExit("settings.json names no pairs or no non-zero tobe_linger")
    order = []
    with open(os.path.join(d, "order.tsv")) as f:
        for line in f.read().splitlines()[1:]:
            p, first, second = line.split("\t")
            if sorted((first, second)) != ["tobe", "tobe0"]:
                raise SystemExit("order.tsv pair %s is %s, %s" % (p, first, second))
            order.append(int(p))
    if order != list(range(1, pairs + 1)):
        raise SystemExit("order.tsv holds pairs %s, settings.json %d" % (order, pairs))
    units, voids, reasons = {}, [], []
    try:
        base = score_unit(d, "baseline", "tobe", tobe_linger, rollout=False)
        units["baseline"] = base
        if base["failed"]:
            reasons.append("the no-rollout baseline failed %d request(s) %s, so a failure under a rollout cannot be "
                           "told from what the engine does unprovoked" % (base["failed_requests"], base["failed_by_class"]))
    except (Void, score.Refused, OSError, ValueError, KeyError) as e:
        units["baseline"] = {"void": str(e)}
        reasons.append("baseline: %s" % e)
    for p in order:
        for arm in ("tobe", "tobe0"):
            unit = "p%d-%s" % (p, arm)
            try:
                units[unit] = score_unit(d, unit, arm, tobe_linger)
            except (Void, score.Refused, OSError, ValueError, KeyError) as e:
                units[unit] = {"arm": arm, "void": str(e)}
                voids.append(unit)
    scored = {arm: [u for k, u in sorted(units.items()) if k != "baseline" and u.get("arm") == arm and "void" not in u]
              for arm in ("tobe", "tobe0")}
    f1 = sum(1 for u in scored["tobe"] if u["failed"])
    f0 = sum(1 for u in scored["tobe0"] if u["failed"])
    n1, n0 = len(scored["tobe"]), len(scored["tobe0"])
    p = fisher_one_sided(f0, n0, f1, n1) if n0 and n1 else None
    if f1:
        verdict = "FAIL"
        reasons.insert(0, "%d of %d tobe unit(s) failed a request under the rollout" % (f1, n1))
    elif voids or reasons:
        verdict = "INCONCLUSIVE"
        if voids:
            reasons.append("%d unit(s) void: %s" % (len(voids), "; ".join(units[u]["void"] for u in voids)))
    elif p is not None and p <= ALPHA:
        verdict = "PASS"
    else:
        verdict = "INCONCLUSIVE"
        reasons.append("the control failed %d of %d units, Fisher p %.4f > %s, so the test cannot tell the arms apart"
                       % (f0, n0, p if p is not None else float("nan"), ALPHA))
    report = {"verdict": verdict, "reasons": reasons, "pairs": pairs, "tobe_linger": tobe_linger,
              "failed_units": {"tobe": f1, "tobe0": f0}, "scored_units": {"tobe": n1, "tobe0": n0},
              "fisher_one_sided_p": p, "alpha": ALPHA, "units": units, "engine": settings.get("engine")}
    with open(os.path.join(d, "linger-report.json"), "w") as f:
        json.dump(report, f, indent=1, sort_keys=True)
    return report


def main():
    if len(sys.argv) != 2:
        print("usage: judge_linger.py <phase-dir>", file=sys.stderr)
        return 2
    r = judge(sys.argv[1])
    print(r["verdict"] + ("" if r["verdict"] == "PASS" else ": " + "; ".join(r["reasons"])))
    print("failed units: tobe %d of %d, tobe0 %d of %d; one-sided Fisher p %s"
          % (r["failed_units"]["tobe"], r["scored_units"]["tobe"], r["failed_units"]["tobe0"],
             r["scored_units"]["tobe0"], r["fisher_one_sided_p"]))
    return 0 if r["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
