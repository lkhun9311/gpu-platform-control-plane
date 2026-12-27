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
EVID, DECIDE, REPS, HARNESS = "evidence.py", "decide.py", "summarize_reps.py", os.path.join("..", "billing-e2e-kind.sh")
PY = ("test_score_cells", "test_expect_class")
SH = ("test_real_engine",)
SUM = ("test_summarize_reps", "test_repeat")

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
    (SCORE, PY, "streams that outran the gateway's kill accepted", '        outran(at, fault.get("streams_in_flight_at_fault"), settings, harness, end="done")\n', ""),
    (SCORE, PY, "an aborted stream accepted at the gateway's kill", 'settings, harness, end="done")', "settings, harness)"),
    (EVID, PY, "an empty body of a whole answer", '(size is None or size == 0 and ended.get(i) == ["0"])', "size is None"),
    (SCORE, PY, "a missing line taken for a lost record", 'rows = collections.Counter(r["request_id"] for r in f["ctl"])', 'rows = collections.Counter(r["request_id"] for r in f["ctl"] if r["entry_id"] in {ln["entry_id"] for ln in f["lines"]})'),
    (SCORE, PY, "a record without a line accepted at the kill", '            if unbilled:\n                reasons.append("%d usage records have no invoice line" % unbilled)\n            if lost < 1:\n                unexercised', '            if lost < 1:\n                unexercised'),
    (REAL, SH, "a run that outlasts its allowance", 'timeout -k 60 "$need" bash', "bash"),
    (SCORE, PY, "a line of another class than its row", 'if (l.get("outcome"), l.get("accuracy")) != (r.get("outcome"), r.get("accuracy")):', "if False:"),
    (SCORE, PY, "an error without [DONE] recorded as anything", 'if r["outcome"] != "failed" and not (', "if False and not ("),
    (COMPARE, PY, "an unknown request without a record in any cell", '(("unknown", "missing") if name in PROBED else ("unknown",))', '("unknown", "missing")'),
    (EXPECT, PY, "a running total taken for the final one", 'if not obj.get("choices") and isinstance(u, dict)', "if isinstance(u, dict)"),
    (SCORE, PY, "a second delivery not required", "delivered_twice(d, settings, at, fault) and again >= end", "True"),
    (SCORE, PY, "a rewind inside the cell's records", "back < min(seqs) and ", ""),
    (SCORE, PY, "records the cursor had not passed before the rewind", "max(seqs) <= min(had, again)", "max(seqs) <= again"),
    (SCORE, PY, "a line billed before its record arrived", "    if early:\n        reasons.append(\"the first launch", "    if False:\n        reasons.append(\"the first launch"),
    (SCORE, PY, "another file's records taken as a second delivery", 'fault.get("ledger_before") == fault.get("ledger_after")', "True"),
    (SCORE, PY, "conflicts ignored", 'if fault.get("conflicts_after") != fault.get("conflicts_before") or', "if"),
    (SCORE, PY, "records that were not late", '    if early:\n        unexercised', "    if False:\n        unexercised"),
    (SCORE, PY, "an early launch that finalized", 'and inv.get("final") is not True and last_outcome', "and last_outcome"),
    (SCORE, PY, "an open invoice not asked for", 'return inv.get("status") == "OPEN" and', "return"),
    (SCORE, PY, "an open invoice without its reconciliation", ' and last_outcome(d) == "INCOMPLETE"', ""),
    (SCORE, PY, "an open invoice of a Job that did not fail", ' and job.get("failed") == 1', ""),
    (SCORE, PY, "a first launch before ingestion caught up not asked for its invoice", '        if not held_open(first):\n            reasons.append("the launch before the control', '        if False:\n            reasons.append("the launch before the control'),
    (SCORE, PY, "a first launch before late records not asked for its invoice", '    if not held_open(first):\n        reasons.append("the launch before the records', '    if False:\n        reasons.append("the launch before the records'),
    (SCORE, PY, "an uncounted cut without an open invoice", "        if not held_open(d):\n            reasons.append(\"%d cut rows", "        if False:\n            reasons.append(\"%d cut rows"),
    (COMPARE, PY, "unknown requests on no open invoice", 'if (unknown or lost) and invoice.get("status") != "OPEN":', "if False:"),
    (SCORE, PY, "a late cut given a count", 'if name == "cut" and (', "if False and ("),
    (SCORE, PY, "a late finished request billed another count", 'if name == "finished" and (', "if False and ("),
    (SCORE, PY, "a charged refusal", 'if name == "refused" and (', "if False and ("),
    (SCORE, PY, "an uncounted late window final", 'if cut and not held_open(d)', "if False and not held_open(d)"),
    (SCORE, PY, "missing evidence scored", "    if missing:\n        return {", "    if False:\n        return {"),
    (SCORE, PY, "a paid run judged as an older one", "judge_cell(sys.argv[2], paid=True)", "judge_cell(sys.argv[2])"),
    (SCORE, PY, "a wait that could not read the cursor taken as lateness", ' or (mark and score.ts(mark) >= score.ts(settings["window_to"]))', ""),
    (SCORE, PY, "a kept body without the content its stream had", "if isinstance(live, int) and served < live:", "if False:"),
    (SCORE, PY, "silent late streams accepted", "if not isinstance(grew, int) or grew < n_cut:", "if False:"),
    # What a cell's record must hold.
    (EVID, PY, "an absent file", '        out.append("%s: %s" % (name, "missing" if isinstance(e, FileNotFoundError) else e))\n', ""),
    (EVID, PY, "an empty file", '        out.append("%s: empty" % name)\n', ""),
    (EVID, PY, "a file cut short", '        out.append("%s: not whole JSON (%s)" % (name, e))\n', ""),
    (EVID, PY, "null taken as a list", 'if v is None and name.endswith("invoice.json"):', "if v is None:"),
    (EVID, PY, "an object taken as a list", "if not isinstance(v, shape):", "if False:"),
    (EVID, PY, "a row without its fields", "        if lacks:\n", "        if False:\n"),
    (EVID, PY, "a Job with no end", 'job["succeeded"] + job["failed"] > 0', "True"),
    (EVID, PY, "no price", "    if prices == []:\n", "    if False:\n"),
    (EVID, PY, "a hole in the gateway's records", 'if seqs != list(range(head["maxSeq"] - len(seqs) + 1, head["maxSeq"] + 1)) or', "if"),
    (EVID, PY, "no gateway record", ' or (head["maxSeq"] and not seqs)', ""),
    (EVID, PY, "a gateway record without its fields", "[[r[k] for k in RECORD][0]", '[r["seq"]'),
    (EVID, PY, "a request that never ended", 'if len(ended.get(i, [])) != 1]', "if False]"),
    (EVID, PY, "a request never sent", 'if sent.get(i) != ["%s-%d"', 'if False and sent.get(i) != ["%s-%d"'),
    (EVID, PY, "a line cut short", '                    out.append("client-raw/out/%s: a line that is not whole" % os.path.basename(f))\n', ""),
    (EVID, PY, "no headers file", '            lacks.setdefault("<i>.hdr", []).append(i)\n            continue\n', "            continue\n"),
    (EVID, PY, "headers lost from a whole answer", 'if ended.get(i) == ["0"] and not codes:', "if False:"),
    (EVID, PY, "no body of a served answer", '(size is None or size == 0 and ended.get(i) == ["0"])', '(size == 0 and ended.get(i) == ["0"])'),
    (EVID, PY, "no client files at all", '        out.append("client-raw/out: missing")\n', ""),
    (EVID, PY, "one snapshot of two", 'if cell in FIRST else None', "if False else None"),
    (EVID, PY, "the batch tables", 'if cell == "batch-kill" else {}', "if False else {}"),
    (EVID, PY, "the replaced file's records", 'if cell == "gw-replaced" else ()', "if False else ()"),
    (EVID, PY, "a snapshot of another window", "        if other:\n", "        if False:\n"),
    (EVID, PY, "a record of another cell", 'if settings["cell"] != cell:', "if False:"),
    (EVID, PY, "no number of requests", 'if not is_a(settings["n"], int) or settings["n"] < 1:', "if False:"),
    (EVID, PY, "a flag taken as a count", "return type(v) in kinds", "return isinstance(v, kinds)"),
    (EVID, PY, "a fact not recorded", '        out.append("fault.json: %s is %s"', '        str("fault.json: %s is %s"'),
    (EVID, PY, "a fact an older harness recorded wrong", "key in LATER_FACTS and key not in fault:", "key in LATER_FACTS:"),
    (EVID, PY, "an older record's gap taken for any fact", "if older and not paid and key in LATER_FACTS", "if older and not paid"),
    (EVID, PY, "an older record bought", "    if older and paid:\n", "    if False:\n"),
    (EVID, PY, "an unknown cell", "    if cell not in FACTS:\n        return [", "    if cell not in FACTS:\n        return [] and ["),
    # The one rule, and every place that takes a verdict from it.
    (DECIDE, PY, "a failure outranks no result", "in (NO_RESULT, FAIL, PASS) if", "in (FAIL, NO_RESULT, PASS) if"),
    (DECIDE, PY, "a pass outranks a failure", "in (NO_RESULT, FAIL, PASS) if", "in (NO_RESULT, PASS, FAIL) if"),
    (DECIDE, PY, "an unknown word taken as a failure", "MEANS.get(f, NO_RESULT)", "MEANS.get(f, FAIL)"),
    (DECIDE, PY, "nothing found taken as a pass", "or {NO_RESULT}", "or {PASS}"),
    (DECIDE, PY, "a program that died taken as a failure", "if v != NO_RESULT and argv[1] == str(EXIT[v]) else", "if argv[1] in ('0', '1') else"),
    (DECIDE, PY, "a verdict its program did not exit with", " and argv[1] == str(EXIT[v])", ""),
    (DECIDE, PY, "a short set judged as a whole one", "found if len(found) == int(argv[1]) else found + [None]", "found"),
    (SCORE, PY, "a cell judged by the scorer alone", '        findings.append(other["verdict"])\n', ""),
    (SCORE, PY, "a paid stop judged by the scorer alone", "one = judge_cell(", "one = score_cell("),
    (SCORE, PY, "a run judged by the scorer alone", "docs = [judge_cell(", "docs = [score_cell("),
    (SCORE, PY, "a missed fault under a failure", '"HARNESS_ERROR" if harness else "NOT_EXERCISED" if unexercised else "FAIL" if reasons', '"FAIL" if reasons else "HARNESS_ERROR" if harness else "NOT_EXERCISED" if unexercised'),
    (HARNESS, SH, "a paid run that goes on after no result", 'if ! python3 hack/billing-e2e-kind/decide.py --result "$vrc"', 'if false "$vrc"'),
    (HARNESS, SH, "a paid stop that trusts the exit code", 'if ! python3 hack/billing-e2e-kind/decide.py --result "$vrc" "$CD/cell-verdict.json" >>"$LOG" 2>&1; then', 'if [ "$vrc" = 3 ]; then'),
    (REPS, SUM, "an absent run", "            found.append(runs[name])\n            continue\n", "            continue\n"),
    (REPS, SUM, "a cut cell not scored", '                found.append("ABSENT")\n', ""),
    (REPS, SUM, "a cell's own record ignored", "            found.append(verdict)\n", ""),
    (SCORE, PY, "a charged refusal with no price", 'if (l.get("input_tokens"), l.get("output_tokens")) != (0, 0) or l.get("input_usd") is None', 'if l.get("input_usd") is None'),
    # The independent expectation.
    (EXPECT, PY, "an error status with tokens called refused", 'status >= 400 and s["content"] == 0', "status >= 400"),
    (EXPECT, PY, "a count with no end taken as final", 's["usage"] is not None and s["done"] and', 's["usage"] is not None and'),
    (EXPECT, PY, "a count beside an error taken as final", ' and not s["error"]:\n', ":\n"),
    (EXPECT, PY, "a running count taken as final", "content, usage = content + 1, None", "content = content + 1"),
    (EXPECT, PY, "a count after the end taken as final", "            done = True\n            break\n", "            done = True\n            continue\n"),
    (EXPECT, PY, "a boolean count", " and not isinstance(v, bool)", ""),
    (EXPECT, PY, "half an event read", "for part in parts[:-1]:", "for part in parts:"),
    (EXPECT, PY, "an unanswered request dropped", " | set(sent) | ended)", " | ended)"),
    (EXPECT, PY, "a request that only ended dropped", " | set(sent) | ended)", " | set(sent))"),
    (EXPECT, PY, "a request its client did not finish", "        if i not in ended:\n", "        if False:\n"),
    (EXPECT, PY, "a lost headers file", 'if "%d.hdr" % i not in names:', "if False:"),
    (EXPECT, PY, "a lost body", 'if status == 200 and "%d.body" % i not in names:', "if False:"),
    (EXPECT, PY, "an answer to another request accepted", "if i in sent and sent[i] != rid:", "if False:"),
    (EXPECT, PY, "no request accepted", "    if not index:\n", "    if False:\n"),
    (EXPECT, PY, "a silent log read as a silent engine", "return seen or None", "return seen"),
    # The comparison.
    (COMPARE, PY, "a doubled row or line", "if len(left) > len(qs) or len(billed) > len(qs):", "if False:"),
    (COMPARE, PY, "a charged unknown", 'if got not in (("unknown", "missing") if name in PROBED else ("unknown",)) or any(any(c) for c in charged) \\', 'if got not in (("unknown", "missing") if name in PROBED else ("unknown",)) \\'),
    (COMPARE, PY, "an unknown made free", 'if got not in (("unknown", "missing") if name in PROBED else ("unknown",)) or', "if"),
    (COMPARE, PY, "a wrong charge", 'or charged != [(*tokens, *cost)] \\', "\\"),
    (COMPARE, PY, "a wrong count in the row", '(row["input_tokens"], row["output_tokens"]) != tokens or', ""),
    (COMPARE, PY, "a line of another model", 'or mine[0]["model"] != row["model"]:', "or False:"),
    (COMPARE, PY, "tokens on an unknown row", 'or (row and (row["input_tokens"] or row["output_tokens"])):', "or False:"),
    (COMPARE, PY, "a charged refusal", 'elif got not in ("refused", "free") or any(any(c) for c in charged):', "elif False:"),
    (COMPARE, PY, "an unknown on a final invoice", "if final and (unknown or lost):", "if False:"),
    (COMPARE, PY, "a wrong total", '(billed_usd is None or D(billed_usd) != amount):', "False:"),
    (COMPARE, PY, "a final invoice with no amount", "billed_usd is None or D(billed_usd) != amount", "billed_usd is not None and D(billed_usd) != amount"),
    (COMPARE, PY, "a proven window left open", "if not final and not unknown and not lost and not over:", "if False:"),
    (COMPARE, PY, "a proven count lost anywhere", "if lost and name not in MAY_LOSE:", "if False:"),
    (COMPARE, PY, "a request with no expectation", 'if len(want["requests"]) != n:', "if False:"),
    (COMPARE, PY, "a cell left out of the verdict", '            found.append(doc["verdict"])\n', ""),
    (COMPARE, PY, "a line of no request the client sent", 'problems.append("A7 line', 'str("A7 line'),
    (COMPARE, PY, "a probe's line accepted in every cell", "if name not in PROBED or not own", "if not own"),
    (COMPARE, PY, "a probe's line at any charge", "not own or own != [", "not own or [] == ["),
    (COMPARE, PY, "a run with no cell", '            print("%s holds no cell" % run)\n            found.append(decide.NO_RESULT)\n', ""),
    (COMPARE, PY, "a missing record compared", "evidence.missing(cell), None", "[], None"),
    (COMPARE, PY, "files the other program refuses", "        raise NoResult(p.stderr.strip())\n", "        return {}\n"),
    (COMPARE, PY, "an exit code that is not the verdict's", "return decide.EXIT[verdict]", "return 0"),
    # The plan and what its Pods run.
    (REAL, SH, "the plan goes on after no result", 'if ! python3 hack/billing-e2e-kind/decide.py --result "$rc" "$d/verdict.json"', "if ! true"),
    (REAL, SH, "a run believed by its exit code alone", 'if ! python3 hack/billing-e2e-kind/decide.py --result "$rc" "$d/verdict.json"', 'if [ "$rc" = 3 ]'),
    (REAL, SH, "a set not held to its plan", "--all $((REPS + 1))", "--all $((${#verdicts[@]} + 1))"),
    (REAL, SH, "a run started with no time left", 'if [ "$left" -lt "$need" ]; then', "if false; then"),
    (REAL, SH, "the comparison ignored", '--all $((REPS + 1)) "$BASE/classes.json"', "--all $REPS"),
    (REAL, SH, "a failed run ignored", '|| src=$?', "|| src=3"),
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
        for modules in (PY, SH, SUM):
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
