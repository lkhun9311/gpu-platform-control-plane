#!/usr/bin/env python3
"""Judges the HA phase: gateway Pod kill and rolling restart under steady load to the real engine.

    python3 -I hack/eks-integration/judge_ha.py <phase-dir>

Each drill is scored by hack/gateway-ha/score.py's own score_drill, so the gate, row, event and window rules are the
registered study's, unchanged; only the offered rate is this phase's, read from settings.json, because one A10G holds
far less than the CPU stub the study drove at 100/s.
The first line printed is PASS, FAIL or INCONCLUSIVE; ha-report.json beside the inputs holds every repetition.

Assertions, on the three-replica Redis-backed arm (tobe), three repetitions each:
  H1  every repetition was run and scored: its health gate passed, every scheduled row is there, its events took effect
      in order with the registered baseline, exposure and tail, and no error came before the event.
  H2  a rolling restart under load failed no request after the warm-up, in every repetition.
  H3  after a Pod kill the arm recovered inside the load's window, in every repetition.
The single-replica arm (asis) runs once each as contrast and is reported, never judged.
A repetition H1 refuses makes the phase INCONCLUSIVE rather than FAIL, because nothing was measured.
"""
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "gateway-ha"))
import score  # noqa: E402

TOBE_REPS = 3
ASIS_REPS = 1


def judge(d):
    with open(os.path.join(d, "settings.json")) as f:
        settings = json.load(f)
    rate = settings.get("drill_rate")
    if not isinstance(rate, int) or rate <= 0:
        raise SystemExit("settings.json names no drill_rate")
    for test in ("podkill", "rolling"):
        score.OFFERED[test] = rate
    reps, refused = {}, []
    for arm, n in (("tobe", TOBE_REPS), ("asis", ASIS_REPS)):
        for test in ("podkill", "rolling"):
            for rep in range(1, n + 1):
                name = "%s-%s-r%d" % (test, arm, rep)
                try:
                    reps[name] = score.score_drill(d, test, arm, rep)
                except (score.Refused, OSError, ValueError, KeyError) as e:
                    reps[name] = {"refused": str(e)}
                if arm == "tobe" and ("refused" in reps[name] or "inconclusive" in reps[name]):
                    refused.append("%s: %s" % (name, reps[name].get("refused") or reps[name].get("inconclusive")))
    tobe = {k: v for k, v in reps.items() if "-tobe-" in k and "refused" not in v and "inconclusive" not in v}
    rolling = [v["errors_after_warmup"] for k, v in sorted(tobe.items()) if k.startswith("rolling")]
    podkill = [v for k, v in sorted(tobe.items()) if k.startswith("podkill")]
    reasons = []
    if refused:
        verdict = "INCONCLUSIVE"
        reasons.append("H1: %d tobe repetition(s) not scored: %s" % (len(refused), "; ".join(refused)))
    else:
        if any(e != 0 for e in rolling):
            reasons.append("H2: the rolling restart failed requests after the warm-up: %s" % rolling)
        unrecovered = [i + 1 for i, v in enumerate(podkill) if not v["recovered_in_window"]]
        if unrecovered:
            reasons.append("H3: repetition(s) %s did not recover from the Pod kill inside the window" % unrecovered)
        verdict = "FAIL" if reasons else "PASS"
    report = {"verdict": verdict, "reasons": reasons, "drill_rate": rate, "engine": settings.get("engine"),
              "rolling_errors_after_warmup": rolling,
              "podkill_failed": [v["failed"] for v in podkill], "podkill_recovery_s": [v["recovery_s"] for v in podkill],
              "reps": reps}
    with open(os.path.join(d, "ha-report.json"), "w") as f:
        json.dump(report, f, indent=1, sort_keys=True)
    return report


def main():
    if len(sys.argv) != 2:
        print("usage: judge_ha.py <phase-dir>", file=sys.stderr)
        return 2
    r = judge(sys.argv[1])
    print(r["verdict"] + ("" if r["verdict"] == "PASS" else ": " + "; ".join(r["reasons"])))
    print("tobe rolling errors after warm-up: %s" % r["rolling_errors_after_warmup"])
    print("tobe pod kill failed: %s, recovery s: %s" % (r["podkill_failed"], r["podkill_recovery_s"]))
    for name in ("podkill-asis-r1", "rolling-asis-r1"):
        v = r["reps"].get(name, {})
        print("asis %s (contrast): %s" % (name, v.get("refused") or {k: v.get(k) for k in ("failed", "recovery_s", "errors_after_warmup")}))
    return 0 if r["verdict"] == "PASS" else 1


if __name__ == "__main__":
    sys.exit(main())
