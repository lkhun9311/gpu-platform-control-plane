"""Takes the rules of the lost log line scorer away one at a time; the run fails unless the tests catch every one.

A rule that nothing catches would let missing evidence, or a loss that nobody was told of, read as a pass.
"""

import concurrent.futures
import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
MUTANTS = (
    ("a time to the millisecond is as wide as a second", "step = max(1e-6, *(10.0 ** -len(t.partition(\".\")[2].rstrip(\"Z\")) for t in times))", "step = 1"),
    ("a cut time is exact", "step = max(1e-6, *(10.0 ** -len(t.partition(\".\")[2].rstrip(\"Z\")) for t in times))", "step = 1e-6"),
    ("an answer may have no usable counts", 'count(w["held"]), count(w["old"])', "pass"),
    ("an answer may count more old lines than lines", ' or any(n > w["held"][t] for t, n in w["old"].items()):', ":"),
    ("an answer may count the old lines of other tenants", 'if w["held"].keys() != w["old"].keys() or any(', "if any("),
    ("an answer may have no usable time", 'if not all(finite(w[k]) for k in ("t", "cutoff", "until") if k in w) or', "if"),
    ("an answer may end before its question", 'or w.get("until", w["t"]) < w["t"]', ""),
    ("an answer may count lines from after its question", ' or w.get("cutoff", w["t"]) > w["t"]:', ":"),
    ("the questions may be in any order", 'if any(b["t"] < a["t"] for a, b in zip(watch, watch[1:])):', "if False:"),
    ("the count may be of another Prometheus", 'if of[0] != of[1] or', "if"),
    ("the evaluations may name no Prometheus", ' or not of[0].get("instance"):', ":"),
    ("an evaluation from before the cell goes back to its start", 'min((t for t in ran if t >= meta["begin"]), default=math.inf)', "min(ran)"),
    ("a report may be asked about any request", 'of_the_loss(report, meta["pod"], sent, sure, lines)', '[g for g in report.gaps if g.pod == meta["pod"]]'),
    ("a gap before the loss names it", "g.since <= until and since < g.until", "g.since <= until"),
    ("a gap after the loss names it", "g.since <= until and since < g.until", "since < g.until"),
    ("a report may be asked about another time", "if apart > COVERS_S:", "if False:"),
    ("cut times tell two gaps apart", "if held and not any(g.surely_meets", "if False and not any(g.surely_meets"),
    ("a gap that can begin after the loss holds it", "self.since + self.step <= until", "self.since <= until"),
    ("a gap that can end before the loss holds it", "since < self.until - self.step", "since < self.until"),
    ("a question may have neither an answer nor an error", '("held" in w) == ("error" in w) or ', ""),
    ("a failed question may have parts of an answer", '("old" in w or "cutoff" in w or not isinstance', '(not isinstance'),
    ("a report may be asked without a time", "    if report.since is None:\n        raise NoResult(", "    if report.since is None:\n        return []\n        raise NoResult("),
    ("a report looks around the client's end of its request", "max(until - report.until, report.since - since)", 'max(until - sent[whole(os.path.join(d, "report.json"))["id"]]["ended"], 0)'),
    ("a report that got no answer looked", 'if state not in ("answered", "empty"):', "if False:"),
    ("a report may show other than it says", 'if (state == "answered") != bool(at):', "if False:"),
    ("a report may be about another request", 'said["requestId"] != r["id"] or ', ""),
    ("a report may be about a stranger's request", ' or r["id"] not in sent:', ":"),
    ("a sentence that is no gap is left out", "tuple(gap(x) for x in said[\"leftOut\"] or []))", "tuple(gap(x) for x in said[\"leftOut\"] or [] if any(g.fullmatch(x) for g in GAPS)))"),
    ("a sentence may go on as it likes", "g.fullmatch(text)", "g.match(text)"),
    ("nobody is told that a report had no time", '"report_had_a_time": report.since is not None', '"report_had_a_time": True'),
    ("an alert from before the fault counts", 'if cell["fault"] and (early :=', "if False and (early :="),
    ("an alert without a sample fired", "sorted(name for name, at in fired.items() if at)", "sorted(fired)"),
    ("lines may be missing of what the store counted", 'if have < count(held[-1]["held"]):', "if False:"),
    ("the last count may be of any time", ' or held[-1]["t"] < meta["end"] - WATCH_GAP_S:', ":"),
    ("a flood's lines are counted once", 'len(lines) if cell.get("flood") else ', ""),
    ("the store may start again in a cell that leaves it alone", 'if kind != "store" and meta["store_started"] + 1 > meta["begin"]:', "if False:"),
    ("the lines may be of another Pod", 'if r["pod"] != meta["pod"]:', "if False:"),
    ("the gateway may start again", 'if len({r["log_writer"] for r in out}) > 1:', "if False:"),
    ("a failed question may name no failure", ' or not isinstance(w["error"], str) or not w["error"].strip()', ""),
    ("a failed question may name a blank", ' or not w["error"].strip()', ""),
    ("the evaluations may be of several processes", 'if any(len(series[name]) != 1 for name in ("evaluated", "failed")):', "if False:"),
    ("the failures may be of several processes", 'for name in ("evaluated", "failed")):', 'for name in ("evaluated",)):'),
    ("an evaluation before the first one seen may be lost", 'default=math.inf) > meta["begin"] + EVERY_S:', 'default=math.inf) > math.inf:'),
    ("the count may be of another process than the evaluations", "if read[0] != {t for t in read[1] if t <= max(read[0], default=0)}:", "if False:"),
    ("a scrape of the count alone is no sign of another process", "if read[0] != {t for t in read[1] if t <= max(read[0], default=0)}:", "if read[0] - read[1]:"),
    ("a scrape of the evaluations alone is no sign of another process", "if read[0] != {t for t in read[1] if t <= max(read[0], default=0)}:", "if {t for t in read[1] if t <= max(read[0], default=0)} - read[0]:"),
    ("a refused request of the ledger owes its lines", 'if refused := [r for r in ledger if r.get("id") in unseen and r["status"] != 200]:', "if False:"),
    ("a record of another shape stops the scorer", "except (KeyError, TypeError, ", "except (TypeError, "),
    ("a count may be missing", "if not isinstance(value, dict) or not all(", "if value is not None and not all("),
    ("a count may be a word", "if not isinstance(value, dict) or not all(finite(n) and n >= 0 for n in value.values()):", "if not isinstance(value, dict):"),
    ("an answer may have lost its old lines", '{"old", "cutoff", "until"} <= w.keys()', '{"cutoff", "until"} <= w.keys()'),
    ("an answer may have lost its cutoff", '{"old", "cutoff", "until"} <= w.keys()', '{"old", "until"} <= w.keys()'),
    ("an answer may have lost its end", '{"old", "cutoff", "until"} <= w.keys()', '{"old", "cutoff"} <= w.keys()'),
    ("a cut file is accepted", 'if not out or out[-1] != {"closed": len(out) - 1}:', "if not out:"),
    ("the last record of a cut file is dropped unseen", '{"closed": len(out) - 1}', 'out[-1]'),
    ("a request without an end is accepted", 'if any("sent" not in r or "ended" not in r for r in out.values()):', "if False:"),
    ("refused requests are accepted", "    if refused:", "    if False:"),
    ("a load that sent too little is accepted", "if n < 0.95 * owed:", "if False:"),
    ("the ledger may hold strangers", "if held - sent.keys():", "if False:"),
    ("the ledger proves nothing", "unseen = held - done\n", "unseen = set()\n"),
    ("the last second of a killed gateway is expected", 'if t <= meta["fault"] - EDGE_S}', "}"),
    ("an answer without a row is accepted", "if done - held:", "if False:"),
    ("many unsettled requests are accepted", "if len(unsettled) > UNSETTLED_SHARE * len(sent):", "if False:"),
    ("the store may hold strangers", 'if r["request_id"] not in sent:', "if False:"),
    ("a line without a number is accepted", 'if r["service"] != "gateway" or not r["log_writer"] or not r["line_no"]:', "if False:"),
    ("a store that answered was down", 'if kind == "store" and any("held" in w for w in inside):', "if False:"),
    ("a lost node's ledger need not be read to the end", 'if read < meta["fault"] - READ_S:', "if False:"),
    ("an answer without a row is fine where the node is lost", "        if absent:\n", "        if False:\n"),
    ("any number may be silent before the kill", "if len(silent) > UNSETTLED_SHARE * len(before):", "if False:"),
    ("a failed reading counts as one", 'for r in ledger if r.get("ok")', 'for r in ledger if "pull" in r'),
    ("a rotation counts whenever it was", "return [t for t in at if since <= t and t + 1 <= until]", "return at"),
    ("a fault-free gateway may be lost after the load", 'if meta["cell"] == "healthy" else', 'if not cell["fault"] else'),
    ("one scrape is enough", "any(b - a > SCRAPE_GAP_S for a, b in zip(seen, seen[1:]))", "False"),
    ("rules that were not evaluated are quiet", "any(b - a > EVAL_GAP_S for a, b in zip(seen, seen[1:]))", "False"),
    ("a rule that failed is quiet", "any(float(v) != 0 for _, v in failed) or", ""),
    ("a failure that was not recorded is none", 'any(t >= meta["end"] for t, _ in failed)', 'failed'),
    ("what was sent after the kill is not counted", "unsettled = sent.keys() - sure\n    else:", "unsettled = before - sure\n    else:"),
    ("a fault may end early", "if restored - fault < FAULT_S:", "if False:"),
    ("the fault need not be watched", 'if unwatched(fault, [w for w in inside if kind == "store" or "held" in w], restored) > WATCH_GAP_S:', "if False:"),
    ("the end of the fault need not be watched", 'if kind == "store" or "held" in w], restored)', 'if kind == "store" or "held" in w], 0)'),
    ("the start of the fault need not be watched", "unwatched(fault, ", "unwatched(restored, "),
    ("the first seconds of the fault are left out", 'if fault <= w["t"] and', 'if fault + 10 <= w["t"] and'),
    ("a failed question takes no time", 'after = [*(w["t"] for w in watch[1:]), float("inf")]', 'after = [w["t"] for w in watch]'),
    ("a failed question says that nothing arrived", 'if kind == "store" or "held" in w], restored)', "], restored)"),
    ("a collector that read on was stopped", "if len(counts) != 1:", "if False:"),
    ("a collector that lived was killed", 'if kind == "collector-kill" and meta["collector_restarts"] < 1:', "if False:"),
    ("a gateway that went on was lost", 'if kind == "node" and any(', "if False and any("),
    ("a file that was not rotated was", 'if "rotations" in cell and (n := len(rotations(meta, cell))) < cell["rotations"]:', "if False:"),
    ("the store need not be asked", 'if unwatched(meta["restored"], looks, meta["end"]) > WATCH_GAP_S:', "if False:"),
    ("a watch is held to its questions and not to its answers", 'ends = [*(w["until"] for w in looks), until]', 'ends = [*(w["t"] for w in looks), until]'),
    ("two answers are apart from end to end", 'starts = [since, *(w["t"] for w in looks)]', 'starts = [since, *(w["until"] for w in looks)]'),
    ("the first answer is the catch-up", "if held < final:", "if False:"),
    ("a match stands though lines came later", "            caught = None\n        elif", "            pass\n        elif"),
    ("an answer counts from when it was asked", 'w["until"] - meta["restored"]', 'w["t"] - meta["restored"]'),
    ("the catch-up is compared as it is printed", 'caught = w["until"] - meta["restored"]', 'caught = round(w["until"] - meta["restored"], 1)'),
    ("nobody need read the silent gauge", ', ("silent", meta["end"])', ""),
    ("a new line stands for an old one", 'held, final = count(w["old"])', 'held, final = count(w["held"])'),
    ("nobody need read when the logs were checked", ', ("checked", meta["end"])', ""),
    ("the last answer is the catch-up", "elif caught is None:", "else:"),
    ("a store that lost lines had caught up", "if held > final:", "if False:"),
    ("old numbers of the check count", 'if checked < meta["end"] - CHECKED_S:', "if False:"),
    ("numbers from before the catch-up count", 'if catch is not None and checked < meta["restored"] + catch + SETTLE_S:', "if False:"),
    ("the check may have left the recovery out", '+ catch + SETTLE_S:', '+ catch:'),
    ("the number may be of another check", 'for v in s["values"] if v[0] == read), default=0)', 'for v in s["values"]), default=0)'),
    ("the store may have started again", 'if any("held" in w and w["t"] < meta["store_started"] + 1 for w in asked):', "if False:"),
    ("the store started at the beginning of its second", 'meta["store_started"] + 1 for', 'meta["store_started"] for'),
    ("the client says when a request of the ledger ended", 'seconds(r.get("ended_at", ""))', 'sent[r["id"]]["ended"]'),
    ("the check may have left the last lines out", 'if checked < max(sure.values()) + SETTLE_S:', "if False:"),
    ("a series may begin whenever it likes", "if not inside or any(", "if inside and any("),
    ("the first minute must be scraped too", 'since = meta["begin"] + FOUND_S', 'since = meta["begin"]'),
    ("a scrape from before the end of the first minute counts", 'since = meta["begin"] + FOUND_S', 'since = min(meta["begin"] + FOUND_S, until - SCRAPE_GAP_S)'),
    ("a store that does not answer is asked for its lines", 'if i < first or "held" in w]', "]"),
    ("a question that failed after the first answer watched", 'if i < first or "held" in w]', 'if i < first or "held" in w or w["t"] < asked[first]["t"] + 60]'),
    ("a store that is starting must answer", 'if i < first or "held" in w]', 'if "held" in w]\n    first = 0'),
    ("an answer that came after the restoration counts as one during the fault", ' and w["until"] <= restored]', ' and w["t"] <= restored]'),
    ("the cutoff may be earlier", 'abs(w["cutoff"] - (w["t"] - FRESH_S)) > 0.001', 'w["cutoff"] - (w["t"] - FRESH_S) > 0.001'),
    ("the cutoff may be later", 'abs(w["cutoff"] - (w["t"] - FRESH_S)) > 0.001', '(w["t"] - FRESH_S) - w["cutoff"] > 0.001'),
    ("the cutoff may be off by a little", 'abs(w["cutoff"] - (w["t"] - FRESH_S)) > 0.001', 'abs(w["cutoff"] - (w["t"] - FRESH_S)) > 0.003'),
    ("two questions may overlap", 'if any(w.get("until", w["t"]) > after["t"] for', 'if any(False for'),
    ("Prometheus need not answer", 'if answer.get("status") != "success":', 'if False:'),
    ("another gateway's alert counts", '(s["metric"].get("pod") == pod or name == "GatewayLogNotChecked")', "True"),
    ("another gateway's gap counts", "for g in report.gaps if g.pod == pod]", "for g in report.gaps]"),
    ("a failed report is a quiet one", '    if r["exit"] != 0:\n        raise NoResult(f"the report failed: {r[\'stderr\']}")\n', '    if r["exit"] != 0:\n        return Report(None, None, ())\n'),
    ("the flooder's loss is the other's", "if not (cell.get(\"flood\") and name == FLOODER))", ")"),
    ("a loss where none may be is fine", 'if cell["loses"] == "none" and others:', "if False:"),
    ("no loss where one must be is fine", 'if cell["loses"] == "some" and not lost:', "if False:"),
    ("a kill may cost anything", 'if cell["loses"] == "little" and lost >', "if False and lost >"),
    ("a loss without an alert is fine", 'if lost and not set(alerts) - {"GatewayLogNotChecked"}:', "if False:"),
    ("an alert about the store is one about a loss", ' - {"GatewayLogNotChecked"}:', ":"),
    ("a loss the report hides is fine", "if lost and not named:", "if False:"),
    ("the alert of the fault need not fire", 'if cell["alert"] and cell["alert"] not in alerts:', "if False:"),
    ("a false alert is fine", 'if not lost and not cell["fault"] and alerts:', "if False:"),
    ("a false gap is fine", 'if not lost and not cell["fault"] and named:', "if False:"),
    ("the numbers may show less", "        if missing < lost:", "        if False:"),
    ("the numbers may show more", "if missing > lost + 3 * unsettled + length_s / MARK_S + 1:", "if False:"),
    ("the silent gap must have a number", '    if cell["fault"] != "node":\n        if missing', "    if True:\n        if missing"),
    ("a line stored twice is one more", '"twice": records[t] - len(distinct[t])', '"twice": 0'),
    ("another cell's record is accepted", 'if meta["cell"] != name:', "if False:"),
    ("a cell without a result is left out", '                open_.append(f"{key}: {e}")', "                pass"),
    ("a small store has a cost", "if lines < 10000 or size <= 0:", "if False:"),
    ("a refutation is hidden by a missing cell", 'return 1 if refuted else 2 if open_ else 0', 'return 2 if open_ else 1 if refuted else 0'),
    ("a rehearsal is a result", "if a.reps < REPS else", "if False else"),
)
# The report is asked about one request, and one from before the loss would say that a named loss was not named.
CLIENT_MUTANTS = (
    ("a failed question has no end", 'out.write({"t": t, "until": time.time(), "error"', 'out.write({"t": t, "error"'),
    ("a request that ended with its node is a loss", " and not (a.killed and t > a.killed - EDGE_S)", ""),
    ("a loss is asked about at a time before it", "min(sent[i] for i in lost) if lost else a.at + 5", "a.at + 5"),
    ("the request may be long before the loss", "(not lost or before - max(earlier)[0] <= NEAR_S)", "True"),
    ("the request may have no stored line", "{i: t for i, t in ended.items() if i in have} or ended", "ended"),
    ("a ledger page is as late as its end", 'out.write({"pull": pulled, "ok": True})', 'out.write({"pull": time.time(), "ok": True})'),
    ("a request that only the ledger proves is left out", "{i: seconds(t) for i, t in proven.items() if i in sent} | ended", "ended"),
    ("a cell without a proven request stops the runner", "} or ended or sent", "} or ended"),
)


def tested(source, of, old, new):
    """The run of the tests against the sources with one text of one file replaced."""
    with tempfile.TemporaryDirectory() as d:
        for f in ("cells.py", "test_loss.py"):
            shutil.copy(os.path.join(HERE, f), d)
        for name, text in source.items():
            with open(os.path.join(d, name), "w", encoding="utf-8") as f:
                f.write(text.replace(old, new) if old and name == of else text)
        return subprocess.run([sys.executable, "-B", "-m", "unittest", "-f", "test_loss"], cwd=d, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600, check=False)


def main():
    source = {}
    for name in ("score.py", "client.py"):
        with open(os.path.join(HERE, name), encoding="utf-8") as f:
            source[name] = f.read()
    # First without a mutant: tests that already fail would catch every one of them and show nothing.
    if (r := tested(source, "score.py", "", "")).returncode != 0:
        print(f"BROKEN   test_loss fails without a mutant: {r.stderr[-300:]}")
        return 1
    mutants = [*(("score.py", *m) for m in MUTANTS), *(("client.py", *m) for m in CLIENT_MUTANTS)]
    # A shard "1/2" takes every second one, because all of them together can take longer than a job in CI may.
    shard, of_all = map(int, sys.argv[1].split("/")) if len(sys.argv) > 1 else (1, 1)
    if not 1 <= shard <= of_all:
        print(f"BROKEN   there is no shard {shard} of {of_all}")
        return 1
    mutants = mutants[shard - 1 :: of_all]
    left = 0
    # One after the other they take longer than the job in CI may.
    with concurrent.futures.ThreadPoolExecutor(min(os.cpu_count() or 1, 8)) as pool:
        runs = [source[of].count(old) == 1 and pool.submit(tested, source, of, old, new) for of, _, old, new in mutants]
        for (of, name, old, _), run in zip(mutants, runs):
            if not run:
                print(f"STALE    {name}: its text is in {of} {source[of].count(old)} times")
                left += 1
                continue
            r = run.result()
            # A mutant that does not even import is caught by nothing in particular, so it proves nothing.
            if r.returncode == 0 or "SyntaxError" in r.stderr or "FAILED" not in r.stderr:
                print(f"SURVIVED {name}")
                left += 1
    print(f"{len(mutants) - left} of {len(mutants)} mutants caught")
    return 1 if left else 0


if __name__ == "__main__":
    sys.exit(main())
