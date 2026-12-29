#!/usr/bin/env python3
"""Writes a run's results page from the files the run recorded, so that no figure on the page was typed by hand.

Every row names the file and the field its value was read from.
A figure the run did not record is printed as "not recorded", never as a zero.
"""
import argparse
import json
import os


def pct(share):
    return "not recorded" if share is None else "%.1f%%" % (100 * share)


def get(d, *path):
    for p in path:
        if not isinstance(d, dict) or p not in d:
            return None
        d = d[p]
    return d


def page(run):
    with open(os.path.join(run, "summary.json")) as f:
        summary = json.load(f)
    name = os.path.basename(os.path.normpath(run))
    out = ["# weighted release rehearsal on kind, %s (result: %s)" % (name, summary["result"]), "",
           "Run by `hack/weighted-release/rehearse-kind.sh` at commit `%s` with %d uncommitted files (`summary.json` `.commit`, `.dirtyFiles`)."
           % (summary["commit"], summary["dirtyFiles"]),
           "Each step was observed for %d seconds, and the client sent %d requests a second through the gateway (`summary.json` `.stepSeconds`, `.requestsPerSecond`)."
           % (summary["stepSeconds"], summary["requestsPerSecond"]),
           "A cluster administrator's edit of the weight was %s by the admission policy (`admission.txt`)." % summary["adminWeightEdit"], "",
           "## Result", "", "| scenario | result | checks that held | source |", "|---|---|---|---|"]
    figures = []
    for s in summary["scenarios"]:
        n = s["scenario"]
        path = os.path.join(run, n, "checks.json")
        held = total = None
        if os.path.exists(path):
            with open(path) as f:
                checks = json.load(f)["checks"]
            held, total = sum(1 for c in checks if c["ok"]), len(checks)
        out.append("| %s | %s | %s | `%s/checks.json` |" % (n, s["result"], "not recorded" if total is None else "%d of %d" % (held, total), n))
        f = s.get("figures", {})
        src = "`%s/checks.json` `.figures" % n
        figures.append(("%s: requests the client sent" % n, f.get("requests", "not recorded"), "%s.requests`; lines of `%s/rows.jsonl`" % (src, n)))
        for sh in f.get("candidateShareByStep") or []:
            figures.append(("%s: candidate's share of the client's answers at weight %d" % (n, sh["weight"]),
                            "%s of %d" % (pct(sh["share"]), sh["of"]), src + ".candidateShareByStep`"))
        if "failedRequests" in f:
            figures.append(("%s: requests that failed" % n, f["failedRequests"], src + ".failedRequests`"))
        if get(f, "failedShareBeforeRollback") is not None:
            b = f["failedShareBeforeRollback"]
            figures.append(("%s: failed answers between the start and the rollback" % n,
                            "%d of %d (%s) in %s s" % (b["failed"], b["of"], pct(b["share"]), b["seconds"]), src + ".failedShareBeforeRollback`"))
            figures.append(("%s: failed answers the first weight allows in that time" % n, f.get("failedAllowedBeforeRollback", "not recorded"),
                            src + ".failedAllowedBeforeRollback`"))
            figures.append(("%s: seconds from the first failed answer to weight 0" % n, f.get("secondsFromFirstFailureToRollback", "not recorded"),
                            src + ".secondsFromFirstFailureToRollback`"))
            a = f["requestsNotStableAfterRollback"]
            figures.append(("%s: answers not from the old revision, from 3 s after the rollback" % n, "%s of %d" % (pct(a["share"]), a["of"]),
                            src + ".requestsNotStableAfterRollback`"))
            figures.append(("%s: failed answers at the client, and requests the record calls touched" % n,
                            "%s and %s" % (f.get("clientFailures"), f.get("recordAffected")), src + ".clientFailures`, `.recordAffected`"))
        if "driverKilled" in f:
            k = f["driverKilled"]
            figures.append(("%s: the driver was killed in step %s, phase %s" % (n, k.get("stepAtKill"), k.get("phaseAtKill")),
                            "%s then %s" % (k.get("podBefore"), k.get("podAfter")), "`%s/kill.json`" % n))
            figures.append(("%s: decisions written, over both processes" % n, ", ".join(f.get("decisionsWritten", [])), src + ".decisionsWritten`"))
        if "frozen" in f:
            figures.append(("%s: the record after a gateway replica was replaced" % n, json.dumps(f["frozen"]), "`%s/status-frozen.json`" % n))
        if "blocked" in f:
            figures.append(("%s: the record while the old revision could not serve" % n, json.dumps(f["blocked"]), "`%s/status-blocked.json`" % n))
    out += ["", "## Figures", "", "| figure | value | source |", "|---|---|---|"]
    out += ["| %s | %s | %s |" % row for row in figures]
    return "\n".join(out) + "\n"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("run")
    a = ap.parse_args()
    print(page(a.run), end="")


if __name__ == "__main__":
    main()
