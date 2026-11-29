"""Mutation check of the A10G capacity analysis: each mutant breaks one contract rule, and test_kit must fail on every one.

    python3 mutate.py

A mutant whose text is no longer in analysis.py is reported STALE, and one the tests pass on is SURVIVED; either fails the run.
"""

import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
KIT = os.path.join(HERE, "..", "kit")

MUTANTS = [
    ("S1 completion bound ignored", 'if frac < st["min_completed_fraction"]:', "if frac < 0:"),
    ("S2 p99 bound ignored", 'elif q["p99"] > st["max_p99_ttft_ms"]:', "elif q[\"p99\"] > 1e12:"),
    ("S3 trend ignored", 'if m3 > st["trend_ratio"] * m1 + st["trend_slack_ms"]:', "if m3 > 1e12 * m1:"),
    ("p99 minimum ignored", '"p99": quantile(values, 0.99) if n >= min_p99 else None,', '"p99": quantile(values, 0.99) if n >= 0 else None,'),
    ("nearest rank off by one", "return v[max(math.ceil(q * len(v)) - 1, 0)]", "return v[min(int(q * len(v)), len(v) - 1)]"),
    ("recovery needs one window", 'need = rc["consecutive_windows"]', "need = 1"),
    ("recovery window minimum ignored", 'if led["sent"] < rc["min_window_sent"]:', "if led[\"sent\"] < 0:"),
    ("recovery ignores failures", 'elif led["completed"] == led["sent"] and p90 is not None and p90 <= limit:', "elif p90 is not None and p90 <= limit:"),
    ("recovery counts windows past the stage", "for k in range(len(windows) - need + 1):", "for k in range(len(windows)):"),
    ("recovery reference check dropped", 'if base["ttft"]["p90"] is None:', "if False:"),
    ("TPOT divides by the token count", "else (l - f) / 1e6 / (n - 1)", "else (l - f) / 1e6 / n"),
    ("overload label ignores the plan", 'over = "overload" if rep.get("plan", {}).get("overload_is_overload") else', 'over = "overload" if True else'),
    ("ledger row count unchecked", 'if planned != meta["rows"] or indices != list(range(planned)):', "if False:"),
    ("replay reconciliation unchecked", 'if meta.get("reconciled") is not True:', "if False:"),
    ("finish reason unchecked", '        and row.get("finishReason") == "length"\n', ""),
    ("rejections counted as failures", '        return "rejected", http, stream', '        return "failed", http, stream'),
    ("saturation takes the unstable rung", '"r_sat": verdicts[-2]["rate_rps"]', '"r_sat": verdicts[-1]["rate_rps"]'),
    ("overload factor moved", 'r_over = c["overload_factor"] * r_sat', "r_over = 2 * r_sat"),
    ("R_low ceiling ignored", 'if r_low > c["low_max_fraction_of_sat"] * r_sat:', "if False:"),
    ("pilot past an unstable rung accepted", '            raise Refused("the pilot continued past an unstable rung")', "            pass"),
    ("token contract exclusion dropped", "        if bad:\n", "        if False:\n"),
    ("dispatch lag exclusion dropped", '            if not lg["ok"]:', "            if False:"),
    ("dispatch lag bound loosened", 'return {"sent": len(sent), "lagged": len(lagged), "fraction": frac, "ok": frac <= m["max_lagged_fraction"]}', 'return {"sent": len(sent), "lagged": len(lagged), "fraction": frac, "ok": frac <= 0.5}'),
    # The corrections of #704: each mutant restores one behaviour the v1 sessions' scorer had.
    ("X5 pooled over the whole replay", 'return {s["name"]: lag_check(window(rows, s["startMs"], s["endMs"]), contract) for s in meta["segments"]}',
     'return {s["name"]: lag_check(rows, contract) for s in meta["segments"]}'),
    ("X5 counts exactly 100 ms as late", '["intendedNanos"] > bound_ns]', '["intendedNanos"] >= bound_ns]'),
    ("X3 trusts the length the meta declares", 'bad = [r["index"] for r in rows if classify(r, contract, out_tokens)[2] == "contract"]',
     'bad = [r["index"] for r in rows if classify(r, contract, meta["outputTokens"])[2] == "contract"]'),
    ("declared length unchecked", 'if meta.get("outputTokens") != want:', "if False:"),
    ("usage flag unchecked", '        row.get("engineUsageReported") is not False\n        and ', "        "),
    ("missing instant read as on time", "            if not is_instant(c.get(field)):", "            if False:"),
    ("missing clock read as on time", '        if not isinstance(c, dict):\n            out.append((r["index"], "no clock"))\n            continue\n', ""),
    ("probe trusts its stored ok", 'return bool((looks_completed and not p.get("ok")) or (p.get("ok") and not recorded_ok))',
     'return bool(looks_completed and not p.get("ok"))'),
    ("stored plan read back unchecked", "check[\"stored_plan_differs\"] = sorted(k for k in set(stored) | set(plan) if stored.get(k) != plan.get(k))",
     'check["stored_plan_differs"] = []'),
    ("report overwrites the original", "                if os.path.exists(os.path.join(argv[3], n)):", "                if False:"),
    ("rescore writes into the results", "if os.path.commonpath([res, out]) == res:", "if False:"),
]


def main():
    src = os.path.join(KIT, "analysis.py")
    with open(src) as f:
        original = f.read()
    bad = 0
    for name, old, new in MUTANTS:
        if original.count(old) != 1:
            print(f"STALE    {name}: the text occurs {original.count(old)} times")
            bad += 1
            continue
        tmp = tempfile.mkdtemp(prefix="a10g-mutant-")
        kit = os.path.join(tmp, "kit")
        shutil.copytree(KIT, kit)
        with open(os.path.join(kit, "analysis.py"), "w") as f:
            f.write(original.replace(old, new))
        env = dict(os.environ, A10G_KIT=kit, PYTHONDONTWRITEBYTECODE="1")
        p = subprocess.run([sys.executable, "-m", "unittest", "-q", "test_kit"], cwd=HERE, env=env, capture_output=True, text=True)
        shutil.rmtree(tmp)
        if p.returncode == 0:
            print(f"SURVIVED {name}")
            bad += 1
        else:
            print(f"killed   {name}")
    print(f"{len(MUTANTS) - bad} of {len(MUTANTS)} mutants killed")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
