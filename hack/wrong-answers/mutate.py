"""Takes the scorer's rules away one at a time; the run fails unless the tests catch every one.

A rule that nothing catches would let missing evidence, or a wrong model, read as a pass.
"""

import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
MUTANTS = (
    ("no result no longer comes first", '    if problems:\n        return "no result"\n', ""),
    ("a refutation is not said", 'return "refuted" if refuted else "holds"', 'return "holds"'),
    ("an empty file is accepted", "    if not rows:\n        raise NoResult(f\"{os.path.basename(path)} is empty\")\n", ""),
    ("a load that did not finish is accepted", "if len(counts) != 1:", "if False:"),
    ("a lost request is accepted", "if sorted(r[\"i\"] for r in rows) != list(range(counts[0])):", "if False:"),
    ("any clock is accepted", "if bound > CLOCK_S:", "if False:"),
    ("a gap in the readings is accepted", "if gap > GAP_S:", "if False:"),
    ("a load that sent too little is accepted", "if len(got) < 0.95 * owed:", "if False:"),
    ("a failed request counts as an answer", 'if row.get("status") != 200 or row.get("error") or not row.get("done"):', "if False:"),
    ("unknown answers are accepted", "if unknown > UNKNOWN_SHARE * len(got):", "if False:"),
    ("prompts that do not separate are kept", "len(a) == len(b) == 1 and a != b", "True"),
    ("an unfinished answer is learned", "if None in a or None in b or not a or not b:", "if False:"),
    ("too few prompts are accepted", "if len(out) < MIN_PROMPTS:", "if False:"),
    ("Ready of another generation counts", 'and o["generation"] == o["observed"] == c["generation"]', ""),
    ("the canary never flags", "if bad / len(block) > CANARY_ERROR_RATE:", "if False:"),
    ("a silent control API is a missed detection", '    if not said:\n        raise NoResult("the control API said nothing about this release")\n', ""),
    ("messages of another generation count", 'str(r["message"].get("targetGeneration")) == str(c["generation"]) and ', ""),
    ("the stray need not serve", 'if p is None or not p["ready"] or not p["behind"] or p["deleting"]:', "if False:"),
    ("a restart of the released replica is accepted", 'if len(own) != 1 or own[0]["restarts"]:', "if len(own) != 1:"),
    ("few wrong answers are enough", "if len(wrong) < WRONG_SHARE * len(got):", "if False:"),
    ("a canary that flagged still let it through", "if accepted is None or flagged is not None:", "if False:"),
    ("READY beside a wrong replica is accepted", '    if ready is not None:\n        refuted.append("the check called the release READY with', '    if False:\n        refuted.append("the check called the release READY with'),
    ("a mismatch that never came is accepted", "    if mismatch is None:\n", "    if False:\n"),
    ("any replica may be named", 'elif c.get("stray_pod") not in names or set(names) - {c["stray_pod"]} - leaving(seen, mismatch["t"]):', "elif False:"),
    ("a healthy replica named beside it", ' or set(names) - {c["stray_pod"]} - leaving(seen, mismatch["t"]):', ":"),
    ("a replica on its way out held against the check", 'for p in o["pods"] if p["deleting"]}', 'for p in o["pods"] if False}'),
    ("a late detection is accepted", 'elif arms["check"]["detected_s"] > DETECT_S or', "elif False and"),
    ("a stray still there counts as gone", 'if any(p["uid"] == c["stray_uid"] for o in seen for p in o["pods"]):', "if False:"),
    ("wrong answers after the stray are accepted", '    if wrong:\n        refuted.append(f"{wrong} answers', '    if False:\n        refuted.append(f"{wrong} answers'),
    ("a check that only refuses is accepted", 'if ready is None or ready["t"] - gone > CLEAR_S:', "if ready is None and False:"),
    ("a candidate that never failed is accepted", 'if not any(p["failed"] for p in tried):', "if False:"),
    ("a candidate that started is accepted", 'if any(p["ready"] for p in tried):', "if False:"),
    ("an old replica that went away is accepted", 'if any(not any(p["uid"] == old and p["ready"] for p in o["pods"]) for o in seen):', "if False:"),
    ("the controller's Ready for a dead candidate is accepted", "if controller_ready(c, seen) is not None:", "if False:"),
    ("the check's READY for a dead candidate is accepted", 'if first(messages, "READY") is not None:', "if False:"),
    ("a lost stream is accepted", "if len(rows) != cells.CUT_STREAMS:", "if False:"),
    ("a stream without an id is accepted", 'if not r["ids"]:', "if False:"),
    ("no cut stream is accepted", 'if not cut or any(r["ended"] < ended for r in cut):', "if False:"),
    ("two completions in one stream are accepted", 'if any(len(r["ids"]) != 1 for r in rows):', "if False:"),
    ("a cut stream told as finished is accepted", 'if any(r["done"] or r["finish"] for r in cut):', "if False:"),
    ("a cut on the other replica is accepted", 'if any(not r["done"] for r in rows if r["model"] != c["stray"]):', "if False:"),
)


def main():
    with open(os.path.join(HERE, "score.py"), encoding="utf-8") as f:
        source = f.read()
    left = 0
    for name, old, new in MUTANTS:
        if source.count(old) != 1:
            print(f"STALE    {name}: its text is in score.py {source.count(old)} times")
            left += 1
            continue
        with tempfile.TemporaryDirectory() as d:
            for f in ("cells.py", "client.py", "observe.py", "run.sh", "test_wrong.py"):
                shutil.copy(os.path.join(HERE, f), d)
            with open(os.path.join(d, "score.py"), "w", encoding="utf-8") as f:
                f.write(source.replace(old, new))
            r = subprocess.run([sys.executable, "-B", "-m", "unittest", "test_wrong"], cwd=d, capture_output=True, text=True, timeout=120, check=False)
        # A mutant that does not even import is caught by nothing in particular, so it proves nothing.
        if r.returncode == 0 or "SyntaxError" in r.stderr or "FAILED" not in r.stderr:
            print(f"SURVIVED {name}")
            left += 1
    print(f"{len(MUTANTS) - left} of {len(MUTANTS)} mutants caught")
    return 1 if left else 0


if __name__ == "__main__":
    sys.exit(main())
