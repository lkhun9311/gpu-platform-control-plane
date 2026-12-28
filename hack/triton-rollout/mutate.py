#!/usr/bin/env python3
"""Takes one rule of judge.py away at a time and fails unless test_judge.py goes red for each.

A judgement that passes what it should not is the one fault the rehearsal cannot show by itself.
Every mutant runs in a copy, so the tree is never changed.
"""
import pathlib
import subprocess
import sys
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
# The text to replace, which must be there exactly once, and what replaces it.
MUTANTS = [
    ("not got or not all(", "not all("),
    ('if end not in ("", WATCHED):', "if False:"),
    ('if any(m.get("targetGeneration") != generation for m in statuses):', "if False:"),
    ("if len(got) != count:", "if False:"),
    ("    if end:\n", "    if False:\n"),
    ('if statuses[-1]["state"] != READY:', "if False:"),
    ('not r.get("matches") or r.get("modelRevision") != revision:', 'not r.get("matches"):'),
    ('if not r.get("matches") or ', "if "),
    ('if any(m["state"] == READY for m in statuses):', "if False:"),
    ("    if not end:\n", "    if False:\n"),
    ("if odd not in asked:", "if False:"),
    ('if last["state"] != state:', "if False:"),
    ('if [p for p, r in asked.items() if not r.get("matches")] != [odd] or', "if"),
    (' or f"{odd}: " not in last["served"].get("reason", "")', ""),
    ('if any(r.get("modelRevision") != revision for p', "if any(False for p"),
    ('if not r.get("differs") or r.get("modelRevision") != wrong:', 'if r.get("modelRevision") != wrong:'),
    (' or r.get("modelRevision") != wrong:', ":"),
    ('if case["before"] not in log or', "if"),
    (' or case["released"] in log:', ":"),
    ('if r.get("differs") or EDITED', "if EDITED"),
    (' or EDITED not in r.get("reason", "")', ""),
    ('if release["current"].get("modelRevision") != revision:', "if False:"),
    ('"no result", "why": str(e)', '"pass", "why": str(e)'),
    ('    reaches_ready(d / "rollback-ready.jsonl", generation, case["before"], case["replicas"])\n', ""),
    ('    mismatch(d / "rollback-mismatch.jsonl", generation, case["before"], case["replicas"] + 1, case["wrong"], case["released"])\n', ""),
]


def green(source):
    with tempfile.TemporaryDirectory() as d:
        (pathlib.Path(d) / "judge.py").write_text(source)
        (pathlib.Path(d) / "test_judge.py").write_text((HERE / "test_judge.py").read_text())
        return subprocess.run([sys.executable, "-I", "-B", str(pathlib.Path(d) / "test_judge.py")], capture_output=True).returncode == 0


def main():
    source = (HERE / "judge.py").read_text()
    # A suite that is red before any change would call every mutant caught.
    if not green(source):
        print("STALE the tests fail without a mutant")
        return 1
    bad = 0
    for old, new in MUTANTS:
        if source.count(old) != 1:
            print(f"STALE {source.count(old)} places hold: {old.strip()}")
            bad += 1
        elif green(source.replace(old, new)):
            print(f"SURVIVED {old.strip()}")
            bad += 1
    print(f"{len(MUTANTS) - bad} of {len(MUTANTS)} mutants caught")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
