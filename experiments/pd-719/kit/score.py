"""Score the #719 main run: R1 to R4 over the three seeds' session records, and the registration from a pilot.

  python score.py registration PILOT_DIR > registration.json     the amendment's values, from the pilot's record
  python score.py rules REGISTRATION RUN_DIR_SEED1 RUN_DIR_SEED2 RUN_DIR_SEED3 [--price 2a=3.39,...]
Every per-seed value is printed beside the word it gives, as the design requires.
"""

import glob
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import analysis as A  # noqa: E402


def registration(pilot_dir):
    rec = json.load(open(os.path.join(pilot_dir, "pilot.json")))
    go = rec["go"]
    blocks = {}
    for b in ("A", "B"):
        k = go[b]["knee"]
        blocks[b] = {"go": go[b]["go"], "why_not": go[b]["why_not"], "r": k[0] if k else None, "r_fail": k[1] if k else None}
    return {"from_pilot": os.path.abspath(pilot_dir), "slo": rec["slo"], "reference_token_ids": rec["reference_token_ids"],
            "transport": rec["transport"], "blocks": blocks}


def cells_of(run_dir):
    out = {}
    for p in glob.glob(os.path.join(run_dir, "cells", "*.json")):
        c = json.load(open(p))
        out[(c["arm"], c["rate"])] = c
    return out


def rules(reg, run_dirs, price=None):
    seeds = [cells_of(d) for d in run_dirs]
    records = [json.load(open(os.path.join(d, "main.json"))) for d in run_dirs]
    report = {"per_seed_sessions": run_dirs, "blocks": {}}
    for b, pd_arm, agg_arm in (("A", "PD11", "AGG2"), ("B", "PD31", "AGG4")):
        v = reg["blocks"][b]
        if not v["go"]:
            report["blocks"][b] = {"not run": v["why_not"]}
            continue
        rates = sorted([round(0.75 * v["r"], 3), v["r"], v["r_fail"]])
        r1, r3, hashes = {}, {}, {}
        for rate in rates:
            pairs = []
            for s in seeds:
                pd, agg = s.get((pd_arm, rate)), s.get((agg_arm, rate))
                if pd and agg and pd["schedule_hash"] != agg["schedule_hash"]:
                    hashes[rate] = "schedule hashes differ"
                if price is not None:
                    for c in (pd, agg):
                        if c:
                            c["summary"] = A.summarize_cell(c, slo=reg["slo"], price_per_h=price)
                pairs.append((pd["summary"] if pd else None, agg["summary"] if agg else None))
            # A missing or failed cell is a seed that is not comparable, never a reason to drop the whole rate.
            r1[rate] = A.r1_at_rate(pairs)
            r3[rate] = A.r3_at_rate(pairs)
        per_seed_r4 = []
        for s in seeds:
            def passes(arm):
                return [(rate, bool(s.get((arm, rate)) and s[(arm, rate)]["summary"]["stable"]
                                    and s[(arm, rate)]["summary"]["valid"])) for rate in rates]
            per_seed_r4.append(A.r4_seed(passes(pd_arm), passes(agg_arm)))
        report["blocks"][b] = {
            "rates": rates,
            "R1": {str(k): {"word": w, "ratios": rs} for k, (w, rs) in r1.items()}, "R1 block": A.block_word(r1),
            "R3": {str(k): {"word": w, "ratios": rs} for k, (w, rs) in r3.items()}, "R3 block": A.block_word(r3),
            "R4": {"word": A.r4(per_seed_r4), "per_seed": per_seed_r4},
            "schedule_hash_problems": hashes,
            "cells": {f"{arm}@{rate}": [s[(arm, rate)]["summary"] if (arm, rate) in s else None for s in seeds]
                      for arm in (pd_arm, agg_arm) for rate in rates}}
    diffs = []
    for r in records:
        pa, pp = r.get("probe_agg"), r.get("probe_pd11")
        diffs.append(pp["ttft_p50_s"] - pa["ttft_p50_s"] if pa and pp and pa["ttft_p50_s"] is not None
                     and pp["ttft_p50_s"] is not None else None)
    report["R2"] = {"word": A.r2(diffs), "per_session_s": diffs}
    return report


def main():
    if sys.argv[1] == "registration":
        json.dump(registration(sys.argv[2]), sys.stdout, indent=1)
    elif sys.argv[1] == "rules":
        reg = json.load(open(sys.argv[2]))
        dirs = [a for a in sys.argv[3:] if not a.startswith("--price")]
        price = None
        for a in sys.argv[3:]:
            if a.startswith("--price="):
                price = float(a.split("=", 1)[1])
        json.dump(rules(reg, dirs, price), sys.stdout, indent=1, default=str)
    else:
        sys.exit("usage: score.py registration PILOT_DIR | rules REGISTRATION DIR1 DIR2 DIR3 [--price=USD_PER_H]")


if __name__ == "__main__":
    main()
