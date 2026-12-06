"""Mutation check of the end-to-end scorer: each mutant removes one fail-closed guard, and test_score must fail on every one.

    python3 hack/e2e-kind/mutate.py

A mutant whose text is no longer in score.py is STALE, one that does not compile INVALID, one that stops the suite before
every test runs BROKEN, and one the tests pass on SURVIVED; any of them fails the run, and so does an unmutated copy
that does not pass.
"""

import os
import re
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))

MUTANTS = [
    ("an empty jsonl accepted", '    if not rows:\n        raise Missing(f"{name}: no rows")\n', ""),
    ("a missing step ignored", "    if missing:\n        return False, f\"steps not recorded", "    if False:\n        return False, f\"steps not recorded"),
    ("a failed step ignored", "    if failed:\n", "    if False:\n"),
    ("a gitleaks finding accepted", '    if scan.get("gitleaksExit") != 0:\n', "    if False:\n"),
    ("a search that read nothing accepted", '    if not scan.get("scannedFiles"):\n', "    if False:\n"),
    ("a full hash in the record accepted", '    if scan.get("keyOrHashHits") != 0:\n', "    if False:\n"),
    ("a non-hash Secret entry accepted", "    if plain:\n", "    if False:\n"),
    ("the issued hash not looked for", '    if "sha256-" + want not in entries:\n', "    if False:\n"),
    ("an active key accepted", '    if rows[0].get("status") != "revoked":\n', "    if False:\n"),
    ("an empty dump scanned", '        if not s.get("bytes"):\n', "        if False:\n"),
    ("a plaintext hit ignored", '        if s.get("hits") != 0:\n', "        if False:\n"),
    ("a short serve run accepted", "    if len(rows) != planned:\n", "    if False:\n"),
    ("a stream without [DONE] accepted", 'r.get("httpStatus") != 200 or r.get("done") is not True]', 'r.get("httpStatus") != 200]'),
    ("a stream without usage accepted", "    if no_usage:\n", "    if False:\n"),
    ("a refused request's row outside the tenant accepted", "    if leaked:\n", "    if False:\n"),
    ("accept polls not searched for refused rows",
     '    refused = [p["requestId"] for p in ctx["revoke"]["polls"] + ctx["acceptMain"]["polls"] + ctx["acceptKill"]["polls"]\n',
     '    refused = [p["requestId"] for p in ctx["revoke"]["polls"]\n'),
    ("no workload rows accepted", "    if not gw or not pg:\n", "    if False:\n"),
    ("rows nobody sent accepted", "    if extra_gw or extra_pg:\n", "    if False:\n"),
    ("repeated entry ids accepted", "    if len(set(entry_ids)) != len(entry_ids) or None in entry_ids:\n", "    if None in entry_ids:\n"),
    ("a doubled or lost row accepted", "        if len(g) != 1 or len(p) != 1:\n", "        if not g or not p:\n"),
    ("entry ids not compared", '        if g.get("entryId") != p.get("entry_id"):\n', "        if False:\n"),
    ("the two ledgers not compared", "            if g.get(gk) != p.get(pk):\n", "            if False:\n"),
    ("a probe's outcome not checked", '        if kind == "probe" and p["outcome"] != "refused":\n', "        if False:\n"),
    ("a key never accepted passes",
     '        if ctx[name].get("accepted") is not True or not polls or polls[-1].get("status") in (None, 401):\n',
     "        if False:\n"),
    ("a completed stream's outcome not checked", '            if p["outcome"] != "completed":\n', "            if False:\n"),
    ("tokens not compared with engine usage",
     '            if (p["input_tokens"], p["output_tokens"]) != (u.get("promptTokens"), u.get("completionTokens")):\n',
     "            if False:\n"),
    ("the stub count not compared", "    if stub != served_fast:\n", "    if False:\n"),
    ("reconciliation not checked", '    if rec.get("matched") is not True or', '    if False and rec.get("matched") is not True or'),
    ("a replay that inserted accepted", '    if rp.get("inserted") != 0 or', '    if False or'),
    ("a partial replay accepted", ' or rp.get("duplicates") != len(ctx["gateway"]):', ' or not rp.get("duplicates"):'),
    ("a replay that read nothing accepted", ' or rp.get("duplicates") != len(ctx["gateway"]):', ":"),
    ("a failed revoke accepted", '    if rv.get("revokeStatus") != 200:\n', "    if False:\n"),
    ("a key refused before the revoke accepted", '    if rv.get("beforeStatus") in (None, 401):\n', "    if False:\n"),
    ("no 401 accepted", '    if rv.get("firstUnauthorizedMs") is None:\n', "    if False:\n"),
    ("fewer probes after the 401 accepted", "    if len(after) != planned or any(s != 401 for s in after):\n",
     "    if any(s != 401 for s in after):\n"),
    ("an accepted probe after the 401 ignored", "    if len(after) != planned or any(s != 401 for s in after):\n",
     "    if len(after) != planned:\n"),
    ("a revoked stream served accepted", '    if rv.get("revokedStreamStatus") != 401:\n', "    if False:\n"),
    ("fewer than 30 rounds accepted", "    if planned_rounds < MIN_PROPAGATION_ROUNDS:\n", "    if False:\n"),
    ("missing rounds accepted", "    if len(rounds) != planned_rounds or errors", "    if errors"),
    ("a timed-out round accepted", '    errors = [r for r in rounds if "error" in r or r.get("revokeToRefusedMs") is None]',
     '    errors = [r for r in rounds if "error" in r]'),
    ("a kill that did not run accepted", '    if kill.get("exit") != 0 or not kill.get("firedAtEvent"):\n', "    if False:\n"),
    ("a kill before the stream accepted", '    if req.get("httpStatus") != 200:\n', "    if False:\n"),
    ("[DONE] after the kill accepted", '    if req.get("done") is not False:\n', "    if False:\n"),
    ("a Pod not replaced accepted", '    if not pods.get("before") or not pods.get("after") or set(pods["before"]) & set(pods["after"]):\n',
     "    if False:\n"),
    ("the kill outcome not checked", '    if p["outcome"] != ctx["run"]["killOutcome"]:\n', "    if False:\n"),
    ("the kill events not compared", '    if p["content_events"] != req["contentEvents"] or p["content_events"] <= 0:\n', "    if False:\n"),
    ("no recovery accepted", '    if not rec or any(r.get("httpStatus") != 200 or r.get("done") is not True for r in rec):\n', "    if False:\n"),
    ("an unreadable field passes", '            ok, detail = False, f"unreadable: {type(e).__name__}: {e}"',
     '            ok, detail = True, f"unreadable: {type(e).__name__}: {e}"'),
]


def run_tests(source):
    """test_score on a copy whose score.py is source; returns the exit status, the tests run and the summary line."""
    tmp = tempfile.mkdtemp(prefix="e2e-mutant-")
    shutil.copy(os.path.join(HERE, "test_score.py"), tmp)
    with open(os.path.join(tmp, "score.py"), "w") as f:
        f.write(source)
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")
    p = subprocess.run([sys.executable, "-B", "-m", "unittest", "-q", "test_score"], cwd=tmp, env=env,
                       capture_output=True, text=True)
    shutil.rmtree(tmp)
    ran = re.search(r"^Ran (\d+) tests?", p.stderr, re.M)
    last = p.stderr.strip().splitlines()[-1] if p.stderr.strip() else ""
    return p.returncode, int(ran.group(1)) if ran else 0, last


def main():
    with open(os.path.join(HERE, "score.py")) as f:
        original = f.read()
    if not MUTANTS:
        print("no mutants")
        return 1
    # The unmutated scorer must pass on the same copied path, so a kill below is the tests' and not the copy's doing.
    rc, want_ran, last = run_tests(original)
    if rc != 0 or want_ran == 0:
        print(f"the unmutated copy does not pass ({last}), so no mutant result means anything")
        return 1
    bad = 0
    for name, old, new in MUTANTS:
        if original.count(old) != 1:
            print(f"STALE    {name}: the text occurs {original.count(old)} times")
            bad += 1
            continue
        mutant = original.replace(old, new)
        try:
            compile(mutant, "score.py", "exec")
        except SyntaxError as e:
            print(f"INVALID  {name}: {e}")
            bad += 1
            continue
        rc, ran, last = run_tests(mutant)
        if rc == 0:
            print(f"SURVIVED {name}")
            bad += 1
        elif ran != want_ran or not last.startswith("FAILED (failures="):
            print(f"BROKEN   {name}: ran {ran} of {want_ran} tests, {last}")
            bad += 1
        else:
            print(f"killed   {name}")
    print(f"{len(MUTANTS) - bad} of {len(MUTANTS)} mutants killed")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
