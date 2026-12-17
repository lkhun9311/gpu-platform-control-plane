#!/usr/bin/env python3
"""Judges the redis phase: tests D and F of the gateway HA study, run against the real engine.

    python3 -I hack/eks-integration/judge_redis.py <phase-dir>

Each repetition is scored by hack/gateway-ha/score.py's own score_drill under the study's names, so the gate, row,
event, window, exposure and safety rules are the registered study's, unchanged; only the offered rate is this phase's,
read from settings.json.
The first line printed is PASS, FAIL or INCONCLUSIVE; redis-report.json beside the inputs holds every repetition.

Per test, rediskill and redisfreeze for the rate limit and rediskillcap and redisfreezecap for the in-flight cap:
  R1  safety: no request was admitted while Redis was certainly down or frozen, nor, for the cap, inside the lease hold
      that follows Redis coming back empty.
  R2  exposure: the gate refused at least the registered share of the requests in the fault window.
  R3  availability: the arm recovered inside the load's window and completed requests after the fault.
The verdict:
  FAIL          any scored repetition broke R1, whatever its exposure, because a gate that failed open refuses less and
                would otherwise hide as not exercised; or a conclusive repetition broke R3.
  INCONCLUSIVE  any repetition was refused or not exercised, held an unresolved request in a fault window (neither
                refused by the gate nor answered 200), or fewer than REPS repetitions of a test were scored.
  PASS          every repetition of all four tests was exposed, safe and available.
"""
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "gateway-ha"))
import score  # noqa: E402

TESTS = ("rediskill", "rediskillcap", "redisfreeze", "redisfreezecap")


def judge(d):
    with open(os.path.join(d, "settings.json")) as f:
        settings = json.load(f)
    rate, reps_n = settings.get("drill_rate"), settings.get("reps")
    if not isinstance(rate, int) or rate <= 0 or not isinstance(reps_n, int) or reps_n <= 0:
        raise SystemExit("settings.json names no drill_rate or reps")
    for test in TESTS:
        score.OFFERED[test] = rate
    reps, violations, unavailable, open_ = {}, [], [], []
    for test in TESTS:
        for rep in range(1, reps_n + 1):
            name = "%s-tobe-r%d" % (test, rep)
            try:
                v = score.score_drill(d, test, "tobe", rep)
            except (score.Refused, OSError, ValueError, KeyError) as e:
                v = {"refused": str(e)}
            reps[name] = v
            if v.get("safety_violation"):
                violations.append("%s admitted %s" % (name, {k: v[k] for k in v if k.startswith("admitted_")}))
            elif "refused" in v or "inconclusive" in v:
                open_.append("%s: %s" % (name, v.get("refused") or v.get("inconclusive")))
            elif not v["availability"]:
                unavailable.append(name)
    reasons = []
    if violations or unavailable:
        verdict = "FAIL"
        if violations:
            reasons.append("R1: a request was admitted inside the fault window: %s" % "; ".join(violations))
        if unavailable:
            reasons.append("R3: did not recover inside the window: %s" % unavailable)
    elif open_:
        verdict = "INCONCLUSIVE"
        reasons.append("%d repetition(s) not conclusive: %s" % (len(open_), "; ".join(open_)))
    else:
        verdict = "PASS"
    summary = {name: {k: v.get(k) for k in ("outage_s", "admitted_while_down", "admitted_in_hold", "admitted_while_frozen",
                                             "recovery_s", "failed")} for name, v in reps.items() if "refused" not in v}
    report = {"verdict": verdict, "reasons": reasons, "drill_rate": rate, "reps": reps, "summary": summary,
              "engine": settings.get("engine"), "redis_down_s": settings.get("redis_down_s")}
    with open(os.path.join(d, "redis-report.json"), "w") as f:
        json.dump(report, f, indent=1, sort_keys=True)
    return report


def main():
    if len(sys.argv) != 2:
        print("usage: judge_redis.py <phase-dir>", file=sys.stderr)
        return 2
    r = judge(sys.argv[1])
    print(r["verdict"] + ("" if r["verdict"] == "PASS" else ": " + "; ".join(r["reasons"])))
    for name, s in sorted(r["summary"].items()):
        print("%s: %s" % (name, {k: v for k, v in s.items() if v is not None}))
    return 0 if r["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
