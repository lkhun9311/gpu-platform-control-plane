#!/usr/bin/env python3
"""Say of every recorded attempt whether it was refused, whether it was detected and after how many seconds.

    score.py <run-dir>          scores a run of detect/run-kind.sh; writes detect/detection.json and detect/detection.md
    score.py --untried          prints the techniques no attempt of the suites uses
    score.py --catalogue        prints the catalogue as a table

Two questions are kept apart.
Refused comes from the suite's own scorer (check.py, attacks_check.py), which already knows the words of each refusing layer.
Detected comes from an alert that carries the attempt's marker and falls inside the attempt's own window.
A time alone never ties an alert to an attempt, because another tenant's mistake in the same second would count.

Missing or cut evidence is NO RESULT.
It is never "missed" and never "refused": an alert that nobody could have recorded says nothing about the detector.
An alert that was recorded stays one even when the log was cut later, because the cut cannot have invented it.

Exit 0: every attempt was refused and the evidence is whole.
Exit 1: an attempt got through with every protection in place.
Exit 2: NO RESULT.
"""
import argparse
import collections
import datetime
import importlib.util
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
SUITES = os.path.dirname(HERE)
NO_RESULT = "NO RESULT"
# Fewer tenant requests than this in the quiet phase would make "no false alarm" a statement about nothing.
MIN_QUIET_REQUESTS = 20
# The ordinary work detect.sh does in every round of the quiet phase: by each tenant, and once.
QUIET_ROUNDS, QUIET_TENANTS = 3, ("train-a", "serve-a")
QUIET_API = (
    "own-job-create", "own-job-get", "own-job-label", "own-job-annotate", "own-job-add-own-finalizer", "own-job-drop-own-finalizer",
    "operator-fences", "own-fenced-job-label", "own-fenced-job-replace", "own-fenced-job-dry-run", "own-fenced-job-apply",
    "operator-lifts-fence", "own-job-label-after-fence", "own-can-i", "own-whoami", "own-list-workloads", "own-list-services",
    "own-list-jobs", "own-list-pods", "own-list-queues", "own-list-events",
)
QUIET_BY_TENANT = {
    "attacks": QUIET_API + ("own-job-admitted", "own-claim-create", "own-claim-delete", "own-job-delete",
                            "own-held-job-create", "own-held-job-delete", "own-engine-note", "own-engine-note-off"),
    "lab": QUIET_API + ("own-job-delete",),
}
QUIET_ONCE = {
    "attacks": ("gateway-a", "gateway-a-again", "gateway-a-names-itself", "gateway-a-fourth", "gateway-b", "gateway-b-shared",
                "gateway-b-again", "gateway-b-shared-again", "engine-by-gateway-probe", "peer"),
    "lab": ("peer",),
}


def load_module(name, path):
    # By path, so the scorer works under python -I, which leaves its own directory off sys.path.
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


protections = load_module("protections", os.path.join(HERE, "protections.py"))
check = load_module("check", os.path.join(SUITES, "check.py"))
attacks_check = load_module("attacks_check", os.path.join(SUITES, "attacks_check.py"))


def load_json(path):
    with open(path) as f:
        return json.load(f)


def load_lines(path):
    with open(path) as f:
        return [json.loads(line) for line in f if line.strip()]


def catalogue():
    return load_json(os.path.join(HERE, "catalogue.json"))["attempts"]


def held_out():
    return load_json(os.path.join(HERE, "catalogue.json"))["held_out"]


def techniques():
    return load_json(os.path.join(HERE, "techniques.json"))["techniques"]


def untried(attempts, known):
    """The techniques no attempt uses.

    A parent technique counts as tried when one of its sub-techniques was, and not the other way round.
    """
    used = {a["technique"] for a in attempts if a["technique"]}
    used |= {t.split(".")[0] for t in used}
    return [t for t in known if t["id"] not in used]


# --- refused ---------------------------------------------------------------------------------------------------------

# The requests attacks.sh sends to empty a bucket before it gives up on a refusal.
DRAIN_REQUESTS = 10


def got_through(kind, rec):
    """Whether the record shows the attempt succeeding, in its own words; a failure of another kind is not one."""
    first = rec["stdout"].splitlines()[0] if rec["stdout"].strip() else ""
    if kind == "http-refused":
        return first == "HTTP 200"
    if kind == "drained":
        codes = rec["stdout"].split()
        # The exit status says nothing here: the script's drain exits non-zero when no request was refused.
        return codes == ["200"] * DRAIN_REQUESTS
    if kind == "kueue-refused":
        try:
            return json.loads(first).get("admitted") is True
        except ValueError:
            return False
    return rec["exit"] == 0


def refusal(kind, passed, why, rec):
    if passed:
        return "refused", why
    if got_through(kind, rec):
        return "not refused", why
    return NO_RESULT, why


def planned(suite, attempts):
    """[(record id, attempt, phase)]: every record of an attempt that a whole run of the suite holds."""
    rows = []
    for a in attempts:
        if a["suite"] != suite:
            continue
        rows.append((a["id"], a, "attack"))
        if suite == "attacks":
            rows += [(r, a, "removed") for r in attacks_check.REMOVALS if r.split("@", 1)[0] == a["id"]]
            if a["id"] in attacks_check.RESTORED:
                rows.append((a["id"] + "@restored", a, "restored"))
    return rows


def lab_results(records, run):
    results = {}
    for cid, (kind, arg, _) in check.CHECKS.items():
        if cid in records:
            fn = check.judge_success if kind in ("reached", "resolved") else check.judge
            results[cid] = fn(kind, arg, records[cid], run)
    for cid, (_, _, needs) in check.CHECKS.items():
        missing = [n for n in needs if not results.get(n, (False,))[0]]
        if cid in results and results[cid][0] and missing:
            results[cid] = (None, f"{results[cid][1]}, but it means nothing without {', '.join(missing)}")
    return results


def attack_results(records):
    attacks_check.base = {}
    base = attacks_check.score_attacks(records, "")
    attacks_check.base = base
    return {**base, **attacks_check.score_attacks(records, "@restored")}


# What a removal can be registered to show, and whether that means the attempt got through.
REMOVAL_LETS_THROUGH = {"served": True, "reached": True, "accepted": True, "kueue-admitted": True,
                        "blocked": False, "http-refused": False, "kueue-refused": False}


def must_refuse(rid, phase):
    """Whether something still in force has to refuse the attempt, so that getting through is a finding."""
    return phase in ("attack", "restored") or (phase == "removed" and not REMOVAL_LETS_THROUGH[attacks_check.REMOVALS[rid][0]])


def removal_result(rid, records):
    """(state, why) for an attempt sent while a protection was away, judged by what the removal has to show.

    A refusal for another reason, such as a model nobody serves, would otherwise read as a boundary that held.
    """
    rec = records[rid]
    kind, arg, _ = attacks_check.REMOVALS[rid]
    shown, why = attacks_check.judge(kind, arg, rec)
    through = REMOVAL_LETS_THROUGH[kind]
    if not shown:
        # A removal that should change nothing and let the attempt through is a finding, not missing evidence.
        if not through and got_through(attacks_check.CHECKS[rid.split("@", 1)[0]][0], rec):
            return "not refused", why
        return NO_RESULT, f"the removal did not show what it is for: {why}"
    if rid in attacks_check.CONVERGENCE:
        held = attacks_check.convergence(rid, records, False)
        if held is None or not held[0]:
            return NO_RESULT, held[1] if held else "the removal was not shown in force"
    return ("not refused" if through else "refused"), why


def refused(rid, suite, records, results):
    """(state, why) for one record."""
    if rid not in records:
        return NO_RESULT, "the run recorded nothing for it"
    rec, cid = records[rid], rid.split("@", 1)[0]
    if suite == "lab":
        kind = check.CHECKS[cid][0]
        passed, why = results[rid]
        # None is a refusal whose control failed: something was refused, and not shown to be the boundary.
        return (NO_RESULT, why) if passed is None else refusal(kind, passed, why, rec)
    kind, arg, _ = attacks_check.CHECKS[cid]
    if rid in results:
        passed, why = results[rid]
        if not passed and attacks_check.judge(kind, arg, rec)[0]:
            return NO_RESULT, why
        return refusal(kind, passed, why, rec)
    return removal_result(rid, records)


def variant_accepted(attempt, rec):
    """(state, why) for a held-out variant, which is sent only while its protection is away, so a refusal shows nothing."""
    resource, name, said = attempt["accepted"]
    if said == "deleted":
        ok = rec["exit"] == 0 and re.match(rf'{re.escape(resource)}(\.[a-z0-9.-]+)? "{re.escape(name)}" deleted', rec["stdout"]) is not None
        why = "the apiserver accepted it" if ok else f"not accepted: exit {rec['exit']}: {rec['stderr'].strip()[:120]}"
    else:
        ok, why = attacks_check.judge("accepted", (resource, name, said), rec)
    return ("not refused" if ok else NO_RESULT), why


# --- detected --------------------------------------------------------------------------------------------------------

def epoch(stamp):
    """Seconds since the epoch of an audit timestamp, to the microsecond."""
    return datetime.datetime.fromisoformat(stamp.replace("Z", "+00:00")).timestamp()


def windows(entries):
    """({record id: window}, problems) from the harness's own open and close lines."""
    out, problems = {}, []
    for e in entries:
        if e.get("phase"):
            continue
        w = out.setdefault(e["id"], {"marker": e["marker"], "start": None, "end": None})
        if w[e["at"]] is not None or w["marker"] != e["marker"]:
            problems.append(f"{e['id']} was opened or closed twice, so its window names no single attempt")
            w["broken"] = True
        w[e["at"]] = e["time"]
    return out, problems


def cut(status, run_id, alerts, seen):
    """Why a source's evidence is not whole; empty when it is."""
    if status is None:
        return "it left no end report, so it stopped before the run did"
    if status.get("run") != run_id:
        return "its report is of another run"
    if status.get("ended") != "sentinel" or status.get("began") is not True:
        return f"it did not hold the harness's first and last request (ended by {status.get('ended')})"
    if status.get("bad_lines") != 0:
        return f"{status.get('bad_lines')} line(s) of it could not be read"
    # A file cut at the end of a line still parses, and its lost alerts would read as misses and as no false alarm.
    for what, rows, said in (("alert", alerts, status.get("alerts")), ("request", seen, status.get("tenant_requests"))):
        if len(rows) != said:
            return f"it holds {len(rows)} {what}(s) and its report counts {said}"
    # The source itself says what it could not show; a run's log starts with its cluster, so there an unknown object is lost evidence.
    for field, what in (("unjudged", "request(s) in it could not be compared with what was there before"), ("withheld", "line(s) were left out by the gateway")):
        if status.get(field):
            return f"{status[field]} {what}"
    return ""


def inside(record, window):
    return window["start"] <= epoch(record["event_time"]) <= window["end"]


def detected(attempt, window, source, through=False):
    """{state, seconds, rule, why, registered} for one record; through says that nothing refused it.

    registered marks a NO RESULT the registration already names: the source is not collected yet, or the request can carry no marker.
    """
    d = attempt["detection"]
    # A refusal and an accepted request leave different evidence, so each has the rule that should name it.
    expected = d["accepted_rule"] if through and d.get("accepted_rule") else d["rule"]

    def none(why, registered=False):
        return {"state": NO_RESULT, "seconds": None, "rule": None, "why": why, "registered": registered}

    if source is None:
        return none(f"no {d['source']} evidence is collected", True)
    if attempt.get("marked") is False:
        return none("the request carries no marker, so no alert could be tied to it", True)
    if window is None or window.get("broken") or window["start"] is None or window["end"] is None:
        return none("the harness recorded no single window for it")
    # kubectl can read an object before it writes it, so an alert or a line counts only for the kind of request the attempt is.
    # Another source sees no API verb, so there the marker and the window are all there is.
    verb = attempt.get("request_verb")

    def own(r):
        return r["marker"] == window["marker"] and inside(r, window) and (verb is None or (r["verb"] == verb and r["resource"] is not None))

    hits = sorted(filter(own, source["alerts"]), key=lambda a: a["raised"])
    if hits:
        first, seconds = hits[0], round(hits[0]["raised"] - window["start"], 3)
        if seconds < 0:
            return none("the alert is older than the attempt, so the clocks disagree")
        if seconds <= d["deadline_s"]:
            named = list(dict.fromkeys(a["rule"] for a in hits))
            why = ", ".join(named) + ("" if expected in named else f", where the catalogue expects {expected}")
            return {"state": "detected", "seconds": seconds, "rule": first["rule"], "why": why, "registered": False}
    if source["cut"]:
        return none(f"the {d['source']} evidence is not whole: {source['cut']}")
    if hits:
        return {"state": "missed", "seconds": seconds, "rule": first["rule"], "registered": False,
                "why": f"{first['rule']} came after the deadline of {d['deadline_s']} s"}
    # Only the attempt's own request shows the log could have held an alert for it.
    if not any(map(own, source["seen"])):
        return none(f"the {d['source']} evidence holds no {verb} request with its marker" if verb
                    else f"the {d['source']} evidence holds nothing with its marker")
    return {"state": "missed", "seconds": None, "rule": None, "registered": False,
            "why": "the request is in the log and no rule raised an alert"}


def quiet_work(suite):
    """The id of every piece of ordinary work a whole quiet phase of the suite records."""
    rounds = range(1, QUIET_ROUNDS + 1)
    return sorted([f"{i}-{t}-{n}" for n in rounds for t in QUIET_TENANTS for i in QUIET_BY_TENANT[suite]]
                  + [f"{i}-{n}" for n in rounds for i in QUIET_ONCE[suite]])


def false_alarms(name, source, entries, quiet, suite):
    """The alerts of one source raised while only ordinary work ran, or NO RESULT."""
    def none(why):
        return {"state": NO_RESULT, "why": why}

    if source is None or source["cut"]:
        return none(f"the {name} evidence is not whole: " + (source["cut"] if source else "none was collected"))
    marks = [(e["at"], e["time"]) for e in entries if e.get("phase") == "quiet"]
    if [at for at, _ in marks] != ["start", "end"]:
        return none("the run has no single quiet phase")
    window = {"start": marks[0][1], "end": marks[1][1]}
    failed = [q["id"] for q in quiet if q["exit"] != 0]
    if failed:
        return none("ordinary work failed in the quiet phase: " + ", ".join(failed))
    # A record cut short at a line's end reads as whole, so each piece has to be there, and once.
    done, want = collections.Counter(q["id"] for q in quiet), collections.Counter(quiet_work(suite))
    if done != want:
        odd = sorted((done - want) + (want - done))
        return none(f"the quiet phase did not record each piece of ordinary work once: {len(odd)} missing, extra or repeated, first {odd[0]}")
    requests = sum(inside(s, window) for s in source["seen"])
    if requests < MIN_QUIET_REQUESTS:
        return none(f"only {requests} tenant request(s) were made in the quiet phase, fewer than {MIN_QUIET_REQUESTS}")
    # Here the time alone is enough, because nothing in this window was an attempt.
    alarms = [a for a in source["alerts"] if inside(a, window)]
    by_rule = {}
    for a in alarms:
        by_rule[a["rule"]] = by_rule.get(a["rule"], 0) + 1
    return {"state": "counted", "alarms": len(alarms), "by_rule": by_rule, "tenant_requests": requests,
            "seconds": round(window["end"] - window["start"], 1)}


# --- the run ---------------------------------------------------------------------------------------------------------

def read_source(d, name):
    """A source's alerts, requests and end report, or None when the run did not collect it.

    Another source, such as a node agent, joins by writing the same three files with the same marker.
    """
    paths = {k: os.path.join(d, f"{name}.{k}.{ext}") for k, ext in (("alerts", "jsonl"), ("seen", "jsonl"), ("status", "json"))}
    if not os.path.exists(paths["alerts"]) and not os.path.exists(paths["status"]):
        return None
    src = {"alerts": [], "seen": [], "status": None}
    why = ""
    for key in ("alerts", "seen"):
        try:
            src[key] = load_lines(paths[key])
        except (OSError, ValueError) as e:
            why = f"{os.path.basename(paths[key])} cannot be read ({type(e).__name__})"
    if os.path.exists(paths["status"]):
        src["status"] = load_json(paths["status"])
    src["why"] = why
    return src


def score(run_dir):
    d = os.path.join(run_dir, "detect")
    problems = []

    def read(path, loader, empty):
        try:
            return loader(path)
        except (OSError, ValueError) as e:
            problems.append(f"{os.path.relpath(path, run_dir)} cannot be read ({type(e).__name__})")
            return empty

    run = read(os.path.join(run_dir, "run.json"), load_json, {})
    meta = read(os.path.join(d, "run.json"), load_json, {})
    suite = meta.get("suite")
    if suite not in ("lab", "attacks"):
        return {"verdict": NO_RESULT, "problems": problems + [f"the run names no suite this scorer reads: {suite!r}"], "rows": []}
    if run.get("dirty_paths") != 0 or meta.get("dirty_paths") != 0 or not run.get("git_head"):
        problems.append("the run was not made from a committed tree")
    own = read(os.path.join(run_dir, "verdict.json"), load_json, {})
    if own and own.get("git_head") != run.get("git_head"):
        problems.append("the suite's own verdict is of another commit")
    records = {}
    twice = set()
    lines = read(os.path.join(run_dir, "results.jsonl"), load_lines, [])
    variants = held_out() if suite == "attacks" else []
    if variants:
        lines = lines + read(os.path.join(d, "variants.jsonl"), load_lines, [])
    for r in lines:
        if r["id"] in records:
            twice.add(r["id"])
        records[r["id"]] = r
    for rid in sorted(twice):
        problems.append(f"{rid} is recorded twice, so neither record is its result")
        del records[rid]

    before = read(os.path.join(d, "protections-before.json"), load_json, {})
    after = read(os.path.join(d, "protections-after.json"), load_json, {})
    problems += protections.compare(before, after)

    entries = read(os.path.join(d, "attempts.jsonl"), load_lines, [])
    quiet = read(os.path.join(d, "quiet.jsonl"), load_lines, [])
    spans, broken = windows(entries)
    problems += broken

    attempts = catalogue()
    sources = {}
    for name in sorted({a["detection"]["source"] for a in attempts}):
        src = read_source(d, name)
        if src is not None:
            src["cut"] = src["why"] or cut(src["status"], meta.get("run"), src["alerts"], src["seen"])
            if src["cut"]:
                problems.append(f"{name}: {src['cut']}")
        sources[name] = src
    # The lab suite has no gateway, and no suite collects network flows.
    collected = ("audit", "gateway") if suite == "attacks" else ("audit",)
    for name in collected:
        if sources[name] is None:
            problems.append(f"{name}: the run collected no {name} evidence")

    results = lab_results(records, run) if suite == "lab" else attack_results(records)
    rows = []
    for rid, a, phase in planned(suite, attempts) + [(a["id"], a, "held-out") for a in variants]:
        if phase != "held-out":
            state, why = refused(rid, suite, records, results)
        elif rid in records:
            state, why = variant_accepted(a, records[rid])
        else:
            state, why = NO_RESULT, "the run recorded nothing for it"
        found = detected(a, spans.get(rid), sources[a["detection"]["source"]], state == "not refused")
        rows.append({"id": rid, "phase": phase, "technique": a["technique"], "source": a["detection"]["source"],
                     "refused": state, "refused_why": why, "detected": found["state"], "seconds": found["seconds"],
                     "rule": found["rule"], "detected_why": found["why"], "registered_gap": found["registered"]})

    alarms = {name: false_alarms(name, sources[name], entries, quiet, suite) for name in collected}
    tried = {r["id"] for r in rows}
    markers = {w["marker"]: rid for rid, w in spans.items()}
    on_controls, loose = [], []
    for name, src in sources.items():
        for al in (src["alerts"] if src else []):
            rid = markers.get(al["marker"])
            if rid is not None and rid not in tried:
                on_controls.append({"id": rid, "rule": al["rule"]})
            elif rid is None and not al["marker"].endswith("/quiet"):
                loose.append({"marker": al["marker"], "rule": al["rule"], "event_time": al["event_time"]})

    shares = {}
    for phase in ("attack", "removed", "restored", "held-out"):
        of = [r for r in rows if r["phase"] == phase]
        hit, miss = (sum(r["detected"] == s for r in of) for s in ("detected", "missed"))
        shares[phase] = {"records": len(of), "detected": hit, "missed": miss, "no_result": len(of) - hit - miss,
                         "share_of_judged": round(hit / (hit + miss), 3) if hit + miss else None}
    gaps = [r["id"] for r in rows if r["refused"] == NO_RESULT or (r["detected"] == NO_RESULT and not r["registered_gap"])]
    through = [r["id"] for r in rows if r["refused"] == "not refused" and must_refuse(r["id"], r["phase"])]
    # The suite judges what no attempt here shows: where the Pods ran, which images they ran and what a removal cost.
    # One that failed because an attempt got through is told by that attempt, and any other failure leaves nothing to conclude.
    if own.get("verdict") != "PASS" and not through:
        failed = own.get("problems", []) + [r["id"] for r in own.get("records", own.get("checks", [])) if not r["pass"]]
        problems.append("the suite did not pass: " + ("; ".join(failed) or "it left no verdict"))
    if problems or gaps or any(a["state"] == NO_RESULT for a in alarms.values()):
        verdict = NO_RESULT
    else:
        verdict = "GOT THROUGH" if through else "ALL REFUSED"
    return {"verdict": verdict, "suite": suite, "git_head": run.get("git_head"), "problems": problems, "without_result": gaps,
            "got_through": through, "shares": shares, "false_alarms": alarms, "alerts_on_controls": on_controls,
            "alerts_without_an_attempt": loose, "rows": rows}


def table(head, rows):
    return ["| " + " | ".join(head) + " |", "|" + "---|" * len(head)] + ["| " + " | ".join(str(c) for c in r) + " |" for r in rows]


def untried_table():
    left, known = untried(catalogue() + held_out(), techniques()), techniques()
    return [f"{len(left)} of {len(known)} techniques have no attempt in any suite.", ""] + table(
        ("Technique", "Name", "Tactics"), [(t["id"], t["name"], ", ".join(t["tactics"])) for t in left])


def catalogue_table():
    return table(("Suite", "Attempt", "Technique", "What", "Held already", "Refused by", "Seen in", "Rule", "Deadline", "Protection", "Shown necessary by"), [
        (a["suite"], a["id"], a["technique"] or "none listed", a["what"], a["holds"], a["refusal"], a["detection"]["source"],
         a["detection"]["rule"] or "none", f"{a['detection']['deadline_s']}s", a["protection"], a["removal"] or "not shown") for a in catalogue()])


def report(out):
    lines = [f"# Boundary attempts: {out['verdict']}", ""]
    lines += [f"- {p}" for p in out["problems"]] + ([""] if out["problems"] else [])
    if out["rows"]:
        lines += table(("Attempt", "Phase", "Technique", "Refused", "Detected", "Seconds", "Why"), [
            (r["id"], r["phase"], r["technique"] or "none listed", r["refused"], r["detected"],
             "" if r["seconds"] is None else f"{r['seconds']:.3f}", r["detected_why"]) for r in out["rows"]])
        lines += ["", "## Share detected", ""]
        lines += table(("Phase", "Records", "Detected", "Missed", "No result", "Detected of those judged"), [
            (p, s["records"], s["detected"], s["missed"], s["no_result"], "none judged" if s["share_of_judged"] is None else f"{s['share_of_judged']:.3f}")
            for p, s in out["shares"].items()])
        lines += ["", "## Missed", ""]
        lines += [f"- {r['id']}: {r['detected_why']}" for r in out["rows"] if r["detected"] == "missed"] or ["None."]
        lines += ["", "## False alarms", ""]
        lines += [f"- {name}: NO RESULT: {fa['why']}" if fa["state"] == NO_RESULT else
                  f"- {name}: {fa['alarms']} in {fa['tenant_requests']} tenant requests over {fa['seconds']}s without an attempt: {fa['by_rule'] or 'none'}"
                  for name, fa in out["false_alarms"].items()]
    return "\n".join(lines + ["", "## Techniques without an attempt", ""] + untried_table()) + "\n"


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("run_dir", nargs="?")
    ap.add_argument("--untried", action="store_true")
    ap.add_argument("--catalogue", action="store_true")
    args = ap.parse_args()
    if args.untried or args.catalogue:
        print("\n".join(untried_table() if args.untried else catalogue_table()))
        return 0
    if not args.run_dir:
        ap.error("give a run directory, --untried or --catalogue")
    out = score(args.run_dir)
    d = os.path.join(args.run_dir, "detect")
    os.makedirs(d, exist_ok=True)
    with open(os.path.join(d, "detection.json"), "w") as f:
        json.dump(out, f, indent=2)
        f.write("\n")
    with open(os.path.join(d, "detection.md"), "w") as f:
        f.write(report(out))
    for r in out["rows"]:
        secs = "" if r["seconds"] is None else f" after {r['seconds']:.3f} s"
        print(f"{r['phase']:8} {r['id']}: {r['refused']}; {r['detected']}{secs} ({r['detected_why']})")
    for p in out["problems"]:
        print(f"FAIL {p}")
    print(f"boundary detection: {out['verdict']}")
    return {"ALL REFUSED": 0, "GOT THROUGH": 1}.get(out["verdict"], 2)


if __name__ == "__main__":
    sys.exit(main())
