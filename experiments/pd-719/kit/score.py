"""Score the #719 main run: R1 to R4 over the three seeds' session records, and the registration from a pilot.

  python score.py registration PILOT_DIR > registration.json     the amendment's values, from the pilot's record
  python score.py rules REGISTRATION DIR1 DIR2 DIR3 --spot=1:3.39,2:3.34,3:3.39
Every per-seed value is printed beside the word it gives, as the design requires.
A seed counts once, only with the registration it was run under, and a pair whose schedules differ is never compared.
"""

import glob
import hashlib
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import analysis as A  # noqa: E402
import metrics  # noqa: E402

ON_DEMAND = 6.97442


def registration(pilot_dir):
    rec = json.load(open(os.path.join(pilot_dir, "pilot.json")))
    go = rec["go"]
    blocks = {}
    for b in ("A", "B"):
        k = go[b]["knee"]
        blocks[b] = {"go": go[b]["go"], "why_not": go[b]["why_not"], "r": k[0] if k else None, "r_fail": k[1] if k else None}
    return {"from_pilot": os.path.basename(os.path.abspath(pilot_dir)), "slo": rec["slo"],
            "reference_token_ids": rec["reference_token_ids"], "transport": rec["transport"], "blocks": blocks,
            "projected_main_s": go.get("projected_main_s")}


def canon(x):
    return hashlib.sha256(json.dumps(x, sort_keys=True).encode()).hexdigest()


def load_runs(reg, run_dirs):
    """Each run's record and cells, refused if a seed repeats, is not 1 to 3, or ran under another registration."""
    runs, seen = {}, set()
    for d in run_dirs:
        # A GPU session's runner writes outcome.txt two levels above run/results; evidence other than returned is X1.
        outcome = os.path.join(d, "..", "..", "outcome.txt")
        if os.path.exists(outcome):
            with open(outcome) as f:
                lines = f.read().split()
            if "evidence=returned" not in lines:
                raise SystemExit(f"{d}: the session's evidence did not come back whole ({outcome}); excluded under X1")
        rec = json.load(open(os.path.join(d, "main.json")))
        seed = rec.get("seed")
        if seed not in (1, 2, 3) or seed in seen:
            raise SystemExit(f"{d}: seed {seed} is not a new seed of 1, 2 or 3")
        if canon(rec.get("registration")) != canon(reg):
            raise SystemExit(f"{d}: ran under a different registration")
        seen.add(seed)
        cells = {}
        for p in glob.glob(os.path.join(d, "cells", "*.json")):
            c = json.load(open(p))
            if c["seed"] != seed:
                raise SystemExit(f"{p}: cell seed {c['seed']} in the seed-{seed} session")
            cells[(c["arm"], c["rate"])] = c
        runs[seed] = {"dir": d, "record": rec, "cells": cells}
    return runs


def rules(reg, run_dirs, spot):
    runs = load_runs(reg, run_dirs)
    seeds = sorted(runs)
    report = {"sessions": {s: runs[s]["dir"] for s in seeds}, "spot_usd_per_h": spot, "on_demand_usd_per_h": ON_DEMAND,
              "blocks": {}}
    for b, pd_arm, agg_arm in (("A", "PD11", "AGG2"), ("B", "PD31", "AGG4")):
        v = reg["blocks"][b]
        if not v["go"]:
            report["blocks"][b] = {"not run": v["why_not"]}
            continue
        rates = sorted([round(0.75 * v["r"], 3), v["r"], v["r_fail"]])
        sums, problems = {}, []
        for s in seeds:
            for arm in (pd_arm, agg_arm):
                for rate in rates:
                    c = runs[s]["cells"].get((arm, rate))
                    if c is None:
                        sums[(s, arm, rate)] = None
                        continue
                    price = spot.get(s)
                    c["summary"] = A.summarize_cell(c, slo=reg["slo"], price_per_h=price)
                    od = A.summarize_cell(c, slo=reg["slo"], price_per_h=ON_DEMAND)
                    for k in ("cost_node_per_1m", "cost_share_per_1m", "cost_slo_per_1m"):
                        c["summary"][k + "_on_demand"] = od.get(k)
                    sums[(s, arm, rate)] = c["summary"]
            for rate in rates:
                a, p = runs[s]["cells"].get((agg_arm, rate)), runs[s]["cells"].get((pd_arm, rate))
                if a and p and a["schedule_hash"] != p["schedule_hash"]:
                    problems.append(f"seed {s} rate {rate}: schedule hashes differ, pair not compared")
                    sums[(s, pd_arm, rate)] = sums[(s, agg_arm, rate)] = None
        r1, r3 = {}, {}
        for rate in rates:
            pairs = [(sums[(s, pd_arm, rate)], sums[(s, agg_arm, rate)]) for s in seeds]
            r1[rate] = A.r1_at_rate(pairs)
            r3[rate] = A.r3_at_rate(pairs)
        per_seed_r4 = []
        for s in seeds:
            def passes(arm):
                out = []
                for rate in rates:
                    x = sums[(s, arm, rate)]
                    out.append((rate, None if x is None or not x["valid"] else bool(x["stable"])))
                return out
            per_seed_r4.append(A.r4_seed(passes(pd_arm), passes(agg_arm)))
        report["blocks"][b] = {
            "rates": rates,
            "R1": {str(k): {"word": w, "ratios": rs} for k, (w, rs) in r1.items()}, "R1 block": A.block_word(r1),
            "R3": {str(k): {"word": w, "ratios": rs} for k, (w, rs) in r3.items()}, "R3 block": A.block_word(r3),
            "R4": {"word": A.r4(per_seed_r4), "per_seed": per_seed_r4},
            "problems": problems,
            "cells": {f"{arm}@{rate}": {str(s): sums[(s, arm, rate)] for s in seeds}
                      for arm in (pd_arm, agg_arm) for rate in rates}}
    diffs = []
    for s in seeds:
        r = runs[s]["record"]
        pa, pp = r.get("probe_agg"), r.get("probe_pd11")
        ok = pa and pp and pa.get("valid") and pp.get("valid")
        diffs.append(pp["ttft_p50_s"] - pa["ttft_p50_s"] if ok else None)
    report["R2"] = {"word": A.r2(diffs), "per_session_s": diffs}
    return report


def main():
    if len(sys.argv) > 2 and sys.argv[1] == "registration":
        json.dump(registration(sys.argv[2]), sys.stdout, indent=1, allow_nan=False)
    elif len(sys.argv) > 3 and sys.argv[1] == "rules":
        reg = json.load(open(sys.argv[2]))
        dirs = [a for a in sys.argv[3:] if not a.startswith("--")]
        spot = {}
        for a in sys.argv[3:]:
            if a.startswith("--spot="):
                for kv in a.split("=", 1)[1].split(","):
                    k, v = kv.split(":")
                    spot[int(k)] = float(v)
        json.dump(metrics.jsonable(rules(reg, dirs, spot)), sys.stdout, indent=1, allow_nan=False, default=str)
    else:
        sys.exit("usage: score.py registration PILOT_DIR | rules REGISTRATION DIR1 DIR2 DIR3 --spot=1:P,2:P,3:P")


if __name__ == "__main__":
    main()
