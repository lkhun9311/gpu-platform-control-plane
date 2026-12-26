#!/usr/bin/env python3
"""Mutation check of the billing fault scorers and the paid plan's guards: each mutant removes one, and its tests must fail.

    python3 hack/billing-e2e-kind/mutate.py

A mutant whose text is not in its file exactly once is STALE, and one the tests pass on SURVIVED; either fails the run, and
so does an unmutated copy that does not pass, because a suite that is already red would catch every mutant.
"""
import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SCORE, EXPECT, COMPARE, REAL = "score_cells.py", "expect_class.py", "compare_class.py", "real-engine.sh"
PY = ("test_score_cells", "test_expect_class")
SH = ("test_real_engine",)

MUTANTS = [
    # The scorer: how a stream ended, what its row may say, and what a paid run stops at.
    (SCORE, PY, "[DONE] read as an end after an engine error", 'a["done"] and a["error"] is None and not a["aborted"]', 'a["done"] and not a["aborted"]'),
    (SCORE, PY, "[DONE] read as an end after an abort", 'a["done"] and a["error"] is None and not a["aborted"]', 'a["done"] and a["error"] is None'),
    (SCORE, PY, "an engine error recorded as anything", 'if r["outcome"] != "failed":\n', "if False:\n"),
    (SCORE, PY, "an abort recorded as completed by a new gateway", 'elif abort_outcome is None and r["outcome"] == "completed":', 'elif r["outcome"] == "completed":'),
    (SCORE, PY, "an engine's end accepted as the client's", 'elif cell != "engine-cut":', "elif False:"),
    (SCORE, PY, "a proven count lost", "            if proven:\n", "            if False:\n"),
    (SCORE, PY, "a claimed count not compared", 'elif r.get("accuracy") == "engine_final" and (\n                not proven or', 'elif False and (\n                not proven or'),
    (SCORE, PY, "counted cuts left open", 'elif targets and not problems and not f["over"] and not (', "elif False and not ("),
    (SCORE, PY, "silent streams accepted", 'if isinstance(grew, int) and grew < settings["n"]:', "if False:"),
    (SCORE, PY, "silent streams accepted at the gateway's kill", 'if isinstance(fault.get(key), int) and fault[key] < settings["n"]:', "if False:"),
    (SCORE, PY, "streams that ran to their end accepted", 'if whole and isinstance(live, int) and live == settings["n"]:', "if False:"),
    (SCORE, PY, "a second delivery not required", 'end - start >= settings["n"] and again >= end', "True"),
    (SCORE, PY, "another file's records taken as a second delivery", 'fault.get("ledger_before") == fault.get("ledger_after")', "True"),
    (SCORE, PY, "conflicts ignored", 'if fault.get("conflicts_after") != fault.get("conflicts_before") or', "if"),
    (SCORE, PY, "records that were not late", '    if early:\n', "    if False:\n"),
    (SCORE, PY, "an early launch that finalized", 'if fj.get("failed") != 1 or finv.get("status") != "OPEN" or', "if False and"),
    (SCORE, PY, "a late cut given a count", 'if name == "cut" and (', "if False and ("),
    (SCORE, PY, "a late finished request billed another count", 'if name == "finished" and (', "if False and ("),
    (SCORE, PY, "a charged refusal", 'if name == "refused" and (', "if False and ("),
    (SCORE, PY, "an uncounted late window final", 'if cut and (not held_open(f, d)', "if False and (not held_open(f, d)"),
    (SCORE, PY, "missing evidence taken as a result", ' or bool(doc["checks"].get("evidence_missing", True))', ""),
    (SCORE, PY, "a missed fault taken as a result", 'doc.get("harness_errors") or doc', "doc"),
    (SCORE, PY, "an unexercised fault taken as a result", ' or doc.get("not_exercised")', ""),
    (SCORE, PY, "a charged refusal with no price", 'if (l.get("input_tokens"), l.get("output_tokens")) != (0, 0) or l.get("input_usd") is None', 'if l.get("input_usd") is None'),
    # The independent expectation.
    (EXPECT, PY, "an error status with tokens called refused", 'status >= 400 and s["content"] == 0', "status >= 400"),
    (EXPECT, PY, "a count with no end taken as final", 's["usage"] is not None and s["done"] and', 's["usage"] is not None and'),
    (EXPECT, PY, "a count beside an error taken as final", ' and not s["error"]:\n', ":\n"),
    (EXPECT, PY, "a running count taken as final", "content, usage = content + 1, None", "content = content + 1"),
    (EXPECT, PY, "a count after the end taken as final", "            done = True\n            break\n", "            done = True\n            continue\n"),
    (EXPECT, PY, "a boolean count", " and not isinstance(v, bool)", ""),
    (EXPECT, PY, "half an event read", "for part in parts[:-1]:", "for part in parts:"),
    (EXPECT, PY, "an unanswered request dropped", " | set(sent))", ")"),
    (EXPECT, PY, "an answer to another request accepted", "if i in sent and sent[i] != rid:", "if False:"),
    (EXPECT, PY, "no request accepted", "    if not index:\n", "    if False:\n"),
    (EXPECT, PY, "a silent log read as a silent engine", "return seen or None", "return seen"),
    # The comparison.
    (COMPARE, PY, "a doubled row or line", "if len(left) > len(qs) or len(billed) > len(qs):", "if False:"),
    (COMPARE, PY, "a charged unknown", 'if got not in ("unknown", "missing") or any(any(c) for c in charged) \\', 'if got not in ("unknown", "missing") \\'),
    (COMPARE, PY, "an unknown made free", 'if got not in ("unknown", "missing") or', "if"),
    (COMPARE, PY, "a wrong charge", 'or charged != [(*tokens, *cost)] \\', "\\"),
    (COMPARE, PY, "a wrong count in the row", '(row["input_tokens"], row["output_tokens"]) != tokens or', ""),
    (COMPARE, PY, "a line of another model", 'or mine[0]["model"] != row["model"]:', "or False:"),
    (COMPARE, PY, "tokens on an unknown row", 'or (row and (row["input_tokens"] or row["output_tokens"])):', "or False:"),
    (COMPARE, PY, "a charged refusal", 'elif got not in ("refused", "free") or any(any(c) for c in charged):', "elif False:"),
    (COMPARE, PY, "an unknown on a final invoice", "if final and (unknown or lost):", "if False:"),
    (COMPARE, PY, "a wrong total", 'and D(invoice["amount_usd_exact"]) != amount:', "and False:"),
    (COMPARE, PY, "a proven window left open", "if not final and not unknown and not lost and not over:", "if False:"),
    (COMPARE, PY, "a proven count lost anywhere", "if lost and name not in MAY_LOSE:", "if False:"),
    (COMPARE, PY, "a request with no file", 'if len(want["requests"]) != settings["n"]:', "if False:"),
    (COMPARE, PY, "a disagreement that exits 0", 'bad += doc["verdict"] == "DISAGREES"', "pass"),
    (COMPARE, PY, "a run with no cell", '            print("%s holds no cell" % run)\n            bad += 1\n', ""),
    # The plan and what its Pods run.
    (REAL, SH, "the plan goes on after no result", 'if [ "$rc" = 3 ] ||', "if"),
    (REAL, SH, "the plan goes on after a run that died", ' || [ ! -s "$d/verdict.json" ]', ""),
    (REAL, SH, "a run started with no time left", 'if [ "$left" -lt "$need" ]; then', "if false; then"),
    (REAL, SH, "the comparison ignored", '>"$BASE/classes.txt" 2>&1 || brc=1', '>"$BASE/classes.txt" 2>&1'),
    (REAL, SH, "a failed cell ignored", '"$d/verdict.json" 2>/dev/null || brc=1', '"$d/verdict.json" 2>/dev/null'),
    ("streams-growing.sh", SH, "a stream that stood still", '-gt "${was:-0}"', '-ge "${was:-0}"'),
    ("kill-process.sh", SH, "two processes", "[ $# = 1 ] ||", "[ $# -ge 1 ] ||"),
    ("kill-process.sh", SH, "a container id too short", '[ "${#cid}" -ge 32 ] ||', "true ||"),
]


def suite(d, modules):
    return subprocess.run([sys.executable, "-B", "-W", "ignore", "-m", "unittest", "-f", *modules], cwd=d, capture_output=True, text=True)


def main():
    bad = 0
    with tempfile.TemporaryDirectory() as root:
        # The tests read the harness beside this directory, so the copy keeps the same shape.
        d = os.path.join(root, "hack", "billing-e2e-kind")
        shutil.copytree(HERE, d, ignore=shutil.ignore_patterns("runs", "__pycache__"))
        shutil.copy(os.path.join(os.path.dirname(HERE), "billing-e2e-kind.sh"), os.path.join(root, "hack"))
        for modules in (PY, SH):
            p = suite(d, modules)
            if p.returncode != 0:
                print("the unmutated copy fails %s:\n%s" % (" ".join(modules), p.stderr[-2000:]))
                return 1
        for name, modules, what, old, new in MUTANTS:
            path = os.path.join(d, name)
            with open(path) as fh:
                text = fh.read()
            if text.count(old) != 1:
                print("STALE    %s: %s (%d matches)" % (name, what, text.count(old)))
                bad += 1
                continue
            with open(path, "w") as fh:
                fh.write(text.replace(old, new))
            if suite(d, modules).returncode == 0:
                print("SURVIVED %s: %s" % (name, what))
                bad += 1
            with open(path, "w") as fh:
                fh.write(text)
    print("%d of %d mutants caught" % (len(MUTANTS) - bad, len(MUTANTS)))
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
