#!/usr/bin/env python3
"""Judges the linger phase: the shutdown linger against no linger, one rollout restart per unit, under real streams.

    python3 -I hack/eks-integration/judge_linger.py <phase-dir>

The first line printed is PASS, FAIL or INCONCLUSIVE; linger-report.json beside the inputs holds every unit.

A unit is one fresh arm and one rollout restart of the same image, with two clients running through it: long streams to
the engine (<unit>.chat) and a keep-alive probe of the gateway's /readyz (<unit>.probe).
A unit failed when any request of either client that was still open at the restart, or sent after it, did not complete.
A request is placed by when it ended, its send time plus its latency, not by when it was scheduled, because a long
stream sent before the restart and cut by the drain is exactly the failure the linger is meant to prevent.
The outcome is the unit, not the request, because one rollout's failures come together: counting requests would treat
a cluster of failures from one closed connection pool as many independent trials.
The arms are compared pair by pair, because the order was randomized within each pair: the test is the exact one-sided
sign test on the discordant pairs (pairs where exactly one arm failed), which is McNemar's exact test.

A unit is void, and counts for neither arm, when:
  V1  its health gate is missing or did not pass;
  V2  either client's rows are not all there, or the client was interrupted;
  V3  its restart or old_pods_gone event is missing or not known to have taken effect, or another event says something
      did not take effect;
  V4  the restart event does not name the linger the arm should have run with;
  V5  a request ended in failure before the restart, so the arm was failing before the event;
  V6  the restart came less than MIN_BASELINE_S after the clients started, or the clients ended less than
      MIN_TAIL_S after every old Pod was gone, so failures could fall outside what was recorded;
  V7  no probe request sent between the restart and the old Pods being gone went out on a reused connection, so the race
      the control exists to show was not reachable while it could happen.
      This shows the race was reachable, not that it was met: which Pod a reused connection led to is not recorded.

The verdict, in this order:
  INCONCLUSIVE  the no-rollout baseline failed a request or is missing, because a failure under a rollout could then be
                the engine's own and not the rollout's.
  FAIL          a scored unit of the linger arm (tobe) failed: the claim is that the linger leaves no failure.
  INCONCLUSIVE  any unit was void, a missing one included.
  PASS          no scored tobe unit failed, and the exact sign test on the discordant pairs has p <= ALPHA; with 8 pairs
                that needs at least 5 pairs where only the control failed (p 1/32).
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


def sign_test_one_sided(control_only, treated_only):
    """P(at least control_only of the discordant pairs go the control's way) when each is a fair coin, the arms alike."""
    d = control_only + treated_only
    if d == 0:
        return 1.0
    return sum(comb(d, k) for k in range(control_only, d + 1)) / 2 ** d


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
    def ended(r):
        return r["sent_unix_ms"] + max(r["latency_ms"], 0)

    before = [r for r in chat + probe if r["outcome"] != "completed" and ended(r) < t0]
    if rollout and before:
        raise Void("V5: %s: %d request(s) failed before the restart" % (unit, len(before)))
    failed_chat = [r for r in chat if r["outcome"] != "completed" and (ended(r) >= t0 or not rollout)]
    failed = failed_chat + [r for r in probe if r["outcome"] != "completed" and (ended(r) >= t0 or not rollout)]
    hi = gone if rollout else end
    reused = sum(1 for r in probe if t0 <= r["sent_unix_ms"] <= hi and r.get("conn_reused") is True)
    if rollout and reused == 0:
        raise Void("V7: %s: no probe request between the restart and the old Pods going reused a connection" % unit)
    classes = {}
    for r in failed:
        k = "%s/%s%s" % (r["outcome"], r.get("err_phase") or "-", "/reused" if r.get("conn_reused") else "")
        classes[k] = classes.get(k, 0) + 1
    res.update({"failed_requests": len(failed), "failed_chat": len(failed_chat),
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
    units, voids, baseline_bad = {}, [], []
    try:
        base = score_unit(d, "baseline", "tobe", tobe_linger, rollout=False)
        units["baseline"] = base
        if base["failed"]:
            baseline_bad.append("the no-rollout baseline failed %d request(s) %s, so a failure under a rollout cannot "
                                "be told from what the engine does unprovoked"
                                % (base["failed_requests"], base["failed_by_class"]))
    except (Void, score.Refused, OSError, ValueError, KeyError) as e:
        units["baseline"] = {"void": str(e)}
        baseline_bad.append("baseline: %s" % e)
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
    # The pairs whose two units were both scored, and among them those where exactly one arm failed.
    whole = [p for p in order if "void" not in units["p%d-tobe" % p] and "void" not in units["p%d-tobe0" % p]]
    control_only = sum(1 for p in whole if units["p%d-tobe0" % p]["failed"] and not units["p%d-tobe" % p]["failed"])
    treated_only = sum(1 for p in whole if units["p%d-tobe" % p]["failed"] and not units["p%d-tobe0" % p]["failed"])
    p = sign_test_one_sided(control_only, treated_only)
    reasons = list(baseline_bad)
    if baseline_bad:
        verdict = "INCONCLUSIVE"
    elif f1:
        verdict = "FAIL"
        reasons.append("%d of %d tobe unit(s) failed a request under the rollout" % (f1, n1))
    elif voids:
        verdict = "INCONCLUSIVE"
        reasons.append("%d unit(s) void: %s" % (len(voids), "; ".join(units[u]["void"] for u in voids)))
    elif p <= ALPHA:
        verdict = "PASS"
    else:
        verdict = "INCONCLUSIVE"
        reasons.append("only the control failed in %d of %d pairs, sign test p %.4f > %s, so the test cannot tell the "
                       "arms apart" % (control_only, len(whole), p, ALPHA))
    report = {"verdict": verdict, "reasons": reasons, "pairs": pairs, "tobe_linger": tobe_linger,
              "failed_units": {"tobe": f1, "tobe0": f0}, "scored_units": {"tobe": n1, "tobe0": n0},
              "discordant_pairs": {"control_only": control_only, "tobe_only": treated_only},
              "sign_test_one_sided_p": p, "alpha": ALPHA, "units": units, "engine": settings.get("engine")}
    with open(os.path.join(d, "linger-report.json"), "w") as f:
        json.dump(report, f, indent=1, sort_keys=True)
    return report


def main():
    if len(sys.argv) != 2:
        print("usage: judge_linger.py <phase-dir>", file=sys.stderr)
        return 2
    rep = judge(sys.argv[1])
    print(rep["verdict"] + ("" if rep["verdict"] == "PASS" else ": " + "; ".join(rep["reasons"])))
    print("failed units: tobe %d of %d, tobe0 %d of %d; pairs where only the control failed %d, only tobe %d; "
          "one-sided sign test p %s" % (rep["failed_units"]["tobe"], rep["scored_units"]["tobe"], rep["failed_units"]["tobe0"],
                                         rep["scored_units"]["tobe0"], rep["discordant_pairs"]["control_only"],
                                         rep["discordant_pairs"]["tobe_only"], rep["sign_test_one_sided_p"]))
    return 0 if rep["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
