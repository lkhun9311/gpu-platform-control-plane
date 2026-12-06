"""Recompute the #719 main-run score from the raw request rows.

This file shares no code with experiments/pd-719/kit.
It reads only the per-request rows of each cell and the registered SLO.
It recomputes every cell figure and the R1, R3 and R4 words from the design's rules and compares them with the committed score JSON.
Usage: python -I recompute.py <repo root>
Exit status 0 means every compared value matched, 1 means at least one did not.
"""

import json
import math
import os
import sys

SEEDS = {
    "1": "hack/gpu-kit-runs/2026-12-02-pd-719-main-s1/run/results/cells",
    "2": "hack/gpu-kit-runs/2026-12-03-pd-719-main-s2-r2/run/results/cells",
    "3": "hack/gpu-kit-runs/2026-12-03-pd-719-main-s3/run/results/cells",
}
SCORE = "hack/gpu-kit-runs/2026-12-03-pd-719-main-score.json"
REGISTRATION = "experiments/pd-719/kit/registration.json"
BLOCKS = {
    "A": {"pd": "PD11", "agg": "AGG2", "rates": ["0.844", "1.125", "1.688"]},
    "B": {"pd": "PD31", "agg": "AGG4", "rates": ["2.531", "3.375", "5.062"]},
}
TOL = 1e-9


def nearest_rank(values, q):
    # Nearest-rank percentile: the ceil(q * n)-th smallest value.
    s = sorted(values)
    return s[max(1, math.ceil(q * len(s))) - 1]


def median_low(values):
    # The same nearest-rank rule at q = 0.5.
    return nearest_rank(values, 0.5)


def cell_figures(cell, slo_ttft, slo_tpot):
    rows = [r for r in cell["rows"] if r["population"] == "eval"]
    sent = [r for r in rows if r.get("sent_abs") is not None]
    done = [r for r in sent if r["done"]]
    # A completed row must also meet the token contract, or the cell is reported as broken.
    broken = [r["rid"] for r in done if r["status"] != 200 or r["error"] or r["finish_reason"] != "length"
              or r["usage"] != {"prompt_tokens": 4096, "completion_tokens": 256}]
    failed = [r for r in sent if not r["done"]]
    rejected = [r for r in failed if r["status"] != 200]
    out = {
        "planned": len(rows),
        "unsent": len(rows) - len(sent),
        "sent": len(sent),
        "completed": len(done),
        "rejected": len(rejected),
        "failed": len(failed) - len(rejected),
    }
    out["contract_broken"] = len(broken)
    out["completion"] = len(done) / len(sent) if sent else 0.0
    ttft = [r["first_frame_t"] - r["sent_abs"] for r in done]
    gaps = [r["worst_gap_s"] for r in done]
    tpot = [
        (r["last_frame_t"] - r["first_frame_t"]) / (r["usage"]["completion_tokens"] - 1)
        for r in done
    ]
    enough = len(done) >= 100
    out["ttft_p99"] = nearest_rank(ttft, 0.99) if enough else None
    out["ttft_p50"] = nearest_rank(ttft, 0.50) if done else None
    out["worst_gap_p99"] = nearest_rank(gaps, 0.99) if enough else None
    out["tpot_p50"] = nearest_rank(tpot, 0.50) if done else None
    good = sum(1 for a, b in zip(ttft, tpot) if a <= slo_ttft and b <= slo_tpot)
    out["goodput"] = good / cell["window_s"]
    out["output_tok_s"] = sum(r["usage"]["completion_tokens"] for r in done) / cell["window_s"]
    out["timeout_lb"] = [r["timeout_abs"] - r["last_frame_t"] for r in failed
                         if r["error_kind"] == "timeout" and r.get("last_frame_t") is not None]
    # S1, S2 and S3 of the A10G contract.
    out["S1"] = out["completion"] >= 0.99
    out["S2"] = out["ttft_p99"] is not None and out["ttft_p99"] <= 2.0
    # S3 takes the completed requests scheduled in the first and the last third of the measured window.
    start = cell["origin_abs"] + cell["warmup_s"]
    span = cell["window_s"] / 3
    first = [r["first_frame_t"] - r["sent_abs"] for r in done if r["sched_abs"] - start < span]
    last = [r["first_frame_t"] - r["sent_abs"] for r in done if r["sched_abs"] - start >= 2 * span]
    if first and last:
        out["S3"] = median_low(last) <= 2 * median_low(first) + 0.1
    else:
        out["S3"] = False
    out["stable"] = out["S1"] and out["S2"] and out["S3"] and out["unsent"] == 0
    out["comparable"] = out["completion"] >= 0.99 and len(done) >= 100 and out["unsent"] == 0
    return out


def ratio_word(ratios, win, loss, words):
    # The design's one ratio rule, with win and loss lines per rule.
    wins = sum(1 for r in ratios if win(r))
    losses = sum(1 for r in ratios if loss(r))
    inside = len(ratios) - wins - losses
    if not ratios:
        return "NOT COMPARABLE"
    if wins >= 2 and losses == 0:
        return words[0]
    if losses >= 2 and wins == 0:
        return words[1]
    if wins and losses:
        return "DIRECTIONS DISAGREE"
    if inside == len(ratios):
        return "WITHIN THE BAND"
    return "INSUFFICIENT EVIDENCE"


def r4_word(per_seed):
    seen = [s for s in per_seed if s in ("higher", "lower", "same")]
    for word, key in (("PD HIGHER", "higher"), ("PD LOWER", "lower"), ("NO DIFFERENCE AT THIS GRID", "same")):
        if sum(1 for s in seen if s == key) >= 2:
            return word
    return "NOT DECIDED"


def last_pass(flags):
    # flags is the stable flag per rate in ascending order.
    # The result is the index of the last passing rate before the first failure, or -1.
    idx = -1
    for i, ok in enumerate(flags):
        if not ok:
            break
        idx = i
    return idx


def non_monotone(flags):
    return any(not flags[i] and flags[j] for i in range(len(flags)) for j in range(i + 1, len(flags)))


def main(root):
    reg = json.load(open(os.path.join(root, REGISTRATION)))
    slo_ttft, slo_tpot = reg["slo"]["ttft_s"], reg["slo"]["tpot_s"]
    score = json.load(open(os.path.join(root, SCORE)))
    mismatches = []
    mine = {}

    def check(where, got, want):
        nonfinite = [x for x in (got, want) if isinstance(x, float) and not math.isfinite(x)]
        if nonfinite:
            if got != want:
                mismatches.append((where, got, want))
            return
        if isinstance(want, float) or isinstance(got, float):
            same = want is not None and got is not None and abs(got - want) <= TOL * max(1.0, abs(want))
            same = same or (got is None and want is None)
        else:
            same = got == want
        if not same:
            mismatches.append((where, got, want))

    for b, spec in BLOCKS.items():
        for arm in (spec["pd"], spec["agg"]):
            for rate in spec["rates"]:
                for seed, d in SEEDS.items():
                    path = os.path.join(root, d, "%s-r%s-s%s.json" % (arm, rate, seed))
                    cell = json.load(open(path))
                    fig = cell_figures(cell, slo_ttft, slo_tpot)
                    mine[(b, arm, rate, seed)] = fig
                    want = score["blocks"][b]["cells"]["%s@%s" % (arm, rate)][seed]
                    for k in ("planned", "unsent", "sent", "completed", "rejected", "failed", "contract_broken", "completion",
                              "ttft_p99", "ttft_p50", "worst_gap_p99", "tpot_p50", "goodput",
                              "output_tok_s", "S1", "S2", "S3", "stable"):
                        check("%s %s@%s s%s %s" % (b, arm, rate, seed, k), fig[k], want[k])
                    check("%s %s@%s s%s timeout lower bounds" % (b, arm, rate, seed),
                          sorted(round(x, 9) for x in fig["timeout_lb"]),
                          sorted(round(x, 9) for x in want["timeout_gap_lower_bounds"]))

        result = {"R1": {}, "R3": {}}
        for rate in spec["rates"]:
            r1, r3, r1_print, r3_print = [], [], [], []
            for seed in SEEDS:
                pd = mine[(b, spec["pd"], rate, seed)]
                agg = mine[(b, spec["agg"], rate, seed)]
                if pd["comparable"] and agg["comparable"]:
                    x = pd["worst_gap_p99"] / agg["worst_gap_p99"]
                    r1.append(x)
                    r1_print.append(x)
                else:
                    r1_print.append(None)
                if agg["goodput"] == 0 and pd["goodput"] == 0:
                    y = 1.0
                elif agg["goodput"] == 0:
                    y = math.inf
                else:
                    y = pd["goodput"] / agg["goodput"]
                r3.append(y)
                r3_print.append(y)
            w1 = ratio_word(r1, lambda r: r <= 0.80, lambda r: r >= 1.25,
                            ("P/D SHORTENS DECODE STALLS", "P/D LENGTHENS DECODE STALLS"))
            w3 = ratio_word(r3, lambda r: r >= 1.10, lambda r: r <= 0.90,
                            ("P/D RAISES GOODPUT AT THIS SLO", "P/D LOWERS GOODPUT AT THIS SLO"))
            result["R1"][rate] = (w1, r1_print)
            result["R3"][rate] = (w3, r3_print)
            want1 = score["blocks"][b]["R1"][rate]
            want3 = score["blocks"][b]["R3"][rate]
            check("%s R1@%s word" % (b, rate), w1, want1["word"])
            check("%s R3@%s word" % (b, rate), w3, want3["word"])
            for i, seed in enumerate(SEEDS):
                check("%s R1@%s s%s ratio" % (b, rate, seed), r1_print[i], want1["ratios"][i])
                w = want3["ratios"][i]
                w = math.inf if w == "+Inf" else w
                check("%s R3@%s s%s ratio" % (b, rate, seed), r3_print[i], w)
            # TIMEOUT-SENSITIVE: any timed-out lower bound above the other arm's completed p99.
            for seed in SEEDS:
                pd = mine[(b, spec["pd"], rate, seed)]
                agg = mine[(b, spec["agg"], rate, seed)]
                for one, other, name in ((pd, agg, "PD"), (agg, pd, "AGG")):
                    if one["timeout_lb"] and other["worst_gap_p99"] is not None:
                        top = max(one["timeout_lb"])
                        if top > other["worst_gap_p99"]:
                            print("note: %s %s s%s %s timeout lower bound %.4f > other arm's gap p99 %.4f"
                                  % (b, rate, seed, name, top, other["worst_gap_p99"]))

        # A block word holds only if one word holds at every comparable rate and at least two rates are comparable.
        for rule in ("R1", "R3"):
            words = [w for w, _ in result[rule].values() if w != "NOT COMPARABLE"]
            block = words[0] if len(words) >= 2 and len(set(words)) == 1 else None
            check("%s %s block word" % (b, rule), block, score["blocks"][b][rule + " block"])
        per_seed = []
        for seed in SEEDS:
            pdf = [mine[(b, spec["pd"], r, seed)]["stable"] for r in spec["rates"]]
            agf = [mine[(b, spec["agg"], r, seed)]["stable"] for r in spec["rates"]]
            if non_monotone(pdf) or non_monotone(agf):
                per_seed.append("non-monotone")
            elif all(pdf) and all(agf):
                per_seed.append("not decided")
            elif not pdf[0] and not agf[0]:
                per_seed.append("not decided")
            else:
                p, a = last_pass(pdf), last_pass(agf)
                per_seed.append("higher" if p > a else "lower" if p < a else "same")
        w4 = r4_word(per_seed)
        check("%s R4 word" % b, w4, score["blocks"][b]["R4"]["word"])
        check("%s R4 per seed" % b, per_seed, score["blocks"][b]["R4"]["per_seed"])
        print("block %s" % b)
        for rate in spec["rates"]:
            w1, r1 = result["R1"][rate]
            w3, r3 = result["R3"][rate]
            fmt = lambda xs: ", ".join("-" if x is None else ("inf" if x == math.inf else "%.3f" % x) for x in xs)
            print("  %s/s  R1 %-28s [%s]  R3 %-32s [%s]" % (rate, w1, fmt(r1), w3, fmt(r3)))
        print("  R4 %s %s" % (w4, per_seed))

    print("cells")
    for (b, arm, rate, seed), f in sorted(mine.items()):
        print("  %s %-4s %s s%s  %3d/%3d  ttft p99 %s  gap p99 %s  goodput %.3f  stable %s" % (
            b, arm, rate, seed, f["completed"], f["sent"],
            "-" if f["ttft_p99"] is None else "%.3f" % f["ttft_p99"],
            "-" if f["worst_gap_p99"] is None else "%.4f" % f["worst_gap_p99"],
            f["goodput"], f["stable"]))
    if mismatches:
        print("MISMATCHES: %d" % len(mismatches))
        for m in mismatches:
            print("  %s: recomputed %r, score %r" % m)
        return 1
    print("all compared values match the score JSON")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] if len(sys.argv) > 1 else "."))
