"""Mutation check of the A10G capacity analysis: each mutant breaks one contract rule, and test_kit must fail on every one.

    python3 mutate.py

A mutant whose text is no longer in analysis.py is STALE, one that does not compile INVALID, one that stops the suite before every test runs BROKEN,
and one the tests pass on SURVIVED; any of them fails the run, and so does an unmutated copy that does not pass.
"""

import os
import re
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
    ("overload label ignores the plan", 'over = "overload" if established else', 'over = "overload" if True else'),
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
    ("X5 pooled over the whole replay", "            lg = lag_check(w, contract)", "            lg = lag_check(rows, contract)"),
    ("X5 counts exactly 100 ms as late", '["intendedNanos"] > bound_ns]', '["intendedNanos"] >= bound_ns]'),
    ("X3 trusts the length the meta declares", 'bad = [r["index"] for r in rows if breaks_token_contract(r, contract, out_tokens)]',
     'bad = [r["index"] for r in rows if breaks_token_contract(r, contract, meta["outputTokens"])]'),
    ("declared length unchecked", 'if meta.get("outputTokens") != want:', "if False:"),
    ("usage flag unchecked", '        row.get("engineUsageReported") is not False\n        and ', "        "),
    ("missing instant read as on time", '        absent = [field for field in need if not is_instant(c.get(field))]', '        absent = []'),
    ("missing clock read as on time", '        if not isinstance(c, dict):\n            out.append((r["index"], "no clock"))\n            continue\n', ""),
    ("probe trusts its stored ok", 'return bool((looks_completed or p.get("ok")) and not recorded_ok)', 'return bool(looks_completed and not p.get("ok"))'),
    ("stored plan read back unchecked", "check[\"stored_plan_differs\"] = sorted(k for k in set(stored) | set(plan) if stored.get(k) != plan.get(k))",
     'check["stored_plan_differs"] = []'),
    ("report overwrites the original", "                if os.path.exists(os.path.join(argv[3], n)):", "                if False:"),
    ("rescore writes into the results", "if os.path.commonpath([res, out]) == res:", "if False:"),
    # The corrections of the first adversarial review of #704.
    ("X2 not applied", '    if not rung_dirs and not (outcome and evidence != "returned"):', "    if False:"),
    ("trace unchecked", 'if (t.get("tenant"), t.get("offsetMs")) != (r["tenant"], r["scheduledOffsetMs"]):', "if False:"),
    ("a missing TTFT instant hides X5", "        no_lag = {i for i, what in missing if what in LAG_PROBLEMS}", '        no_lag = {r["index"] for r in rows} if missing else set()'),
    ("restart window copied from the record", "        elif (outcome, window_s) != stored:", "        elif False:"),
    ("overload label ignores the run rates", 'and rep.get("plan_check", {}).get("cycle_matches_plan")', "and True"),
    ("request timeout unchecked", '* 1_000_000_000\n', '* 1_000_000_000 * 1000\n'),
    ("rescore writes into the deployed kit", "        if os.path.commonpath([kit, out]) == kit:", "        if False:"),
    # The corrections of the second adversarial review of #704.
    ("a missing trace accepted", "    if not os.path.exists(trace_path):\n        raise", "    if False:\n        raise"),
    ("intended instant not held to the trace", "if is_instant(intended) and intended != t[\"offsetMs\"] * 1_000_000:", "if False:"),
    ("probe timeout unchecked", '0 <= sent <= end and end - sent <= timeout_ms', '0 <= sent <= end'),
    ("X1 not applied", "    if outcome and evidence != \"returned\":\n        rep[\"exclusions\"]", "    if False:\n        rep[\"exclusions\"]"),
    ("stage lengths unchecked", '        out += declared_shape(d, meta, contract)', '        pass'),
    ("an unrebuilt plan passes", "    if rung_dirs and plan is None:", "    if False:"),
    ("a drain stop read as budget exhausted", "        if stopped:\n", "        if False:\n"),
    ("a proven X5 lost to a missing instant", "if sent and known / sent > max_frac:", "if False:"),
    # The corrections of the third adversarial review of #704.
    ("clock order unchecked", "            if order != sorted(order):", "            if False:"),
    ("a repeated trace row accepted", "if len(listed) != len(trace) or sorted(trace) != indices:", "if sorted(trace) != indices:"),
    ("rows without meta skipped", "if any(os.path.isfile(os.path.join(results_dir, d, n)) for n in (\"meta.json\", \"raw.jsonl\", \"trace.jsonl\"))]",
     "if os.path.isfile(os.path.join(results_dir, d, \"meta.json\"))]"),
    ("rescore without the outcome passes", "    if offline and not outcome:", "    if False:"),
    ("a cycle off the plan still scored", "    if \"cycle_rates_run\" in check and check.get(\"cycle_matches_plan\") is not True:", "    if False:"),
    ("contract id unchecked", "    if meta.get(\"contract\") != contract[\"contract\"]:", "    if False:"),
    ("seed unchecked", "        if meta.get(\"seed\") != seed:", "        if False:"),
    ("timeout declaration unchecked", "    if meta.get(\"timeoutS\") != contract[\"workload\"][\"request_timeout_s\"]:", "    if False:"),
    ("probe x3 on a stored ok alone", "return bool((looks_completed or p.get(\"ok\")) and not recorded_ok)", "return bool((looks_completed and not p.get(\"ok\")) or (p.get(\"ok\") and not recorded_ok))"),
    ("a backwards probe accepted", "in_time = isinstance(sent, (int, float)) and 0 <= sent <= end and end - sent <= timeout_ms", "in_time = end - (sent or 0) <= timeout_ms"),
    ("stored verdict numbers uncompared", "            if differs(s, json.loads(json.dumps(v))):", "            if any(s.get(k) != v[k] for k in (\"stable\", \"rate_rps\", \"reasons\")):"),
    ("the stop status unhashed", 'names = ["engine-samples.jsonl", "gpu-samples.csv", "status.txt"]', 'names = ["engine-samples.jsonl", "gpu-samples.csv"]'),
    # The outage a restart window needs (#1061).
    ("a window without an outage", "            if not outage:\n", "            if False:\n"),
    ("a refusal read as an outage", 'outage = outage or not p.get("httpStatus")', 'outage = outage or not p.get("ok")'),
]


def run_tests(source):
    """test_kit on a copy of the kit whose analysis.py is source; returns the exit status, the tests run and the summary line."""
    tmp = tempfile.mkdtemp(prefix="a10g-mutant-")
    kit = os.path.join(tmp, "kit")
    shutil.copytree(KIT, kit)
    with open(os.path.join(kit, "analysis.py"), "w") as f:
        f.write(source)
    env = dict(os.environ, A10G_KIT=kit, PYTHONDONTWRITEBYTECODE="1")
    p = subprocess.run([sys.executable, "-m", "unittest", "-q", "test_kit"], cwd=HERE, env=env, capture_output=True, text=True)
    shutil.rmtree(tmp)
    ran = re.search(r"^Ran (\d+) tests?", p.stderr, re.M)
    last = p.stderr.strip().splitlines()[-1] if p.stderr.strip() else ""
    return p.returncode, int(ran.group(1)) if ran else 0, last


def main():
    src = os.path.join(KIT, "analysis.py")
    with open(src) as f:
        original = f.read()
    bad = 0
    # An empty list would report every mutant killed.
    if not MUTANTS:
        print("no mutants")
        return 1
    # The unmutated scorer must pass on the same copied path, so a kill below is the tests' and not the copy's doing.
    rc, want_ran, last = run_tests(original)
    if rc != 0 or want_ran == 0:
        print(f"the unmutated copy does not pass ({last}), so no mutant result means anything")
        return 1
    for name, old, new in MUTANTS:
        if original.count(old) != 1:
            print(f"STALE    {name}: the text occurs {original.count(old)} times")
            bad += 1
            continue
        mutant = original.replace(old, new)
        # A mutant that does not compile fails every test for a reason no rule gives, so it proves nothing and fails the run.
        try:
            compile(mutant, "analysis.py", "exec")
        except SyntaxError as e:
            print(f"INVALID  {name}: {e}")
            bad += 1
            continue
        rc, ran, last = run_tests(mutant)
        if rc == 0:
            print(f"SURVIVED {name}")
            bad += 1
        elif ran != want_ran or not last.startswith("FAILED (failures="):
            # A mutant that stops the suite before every test runs, or fails it only by exceptions and never by an assertion,
            # shows how the code broke rather than that a test caught the rule.
            print(f"BROKEN   {name}: ran {ran} of {want_ran} tests, {last}")
            bad += 1
        else:
            print(f"killed   {name}")
    print(f"{len(MUTANTS) - bad} of {len(MUTANTS)} mutants killed")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
