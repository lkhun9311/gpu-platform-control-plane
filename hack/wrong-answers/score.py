"""Decides every cell and the study from what run.sh recorded (issue 1128).

Registration: docs/superpowers/specs/2026-12-27-wrong-answers-registration.md

  score.py answers ASKED_OLD ASKED_NEW OUT   the answer set, or no result when the two models cannot be told apart by it
  score.py cell DIR ANSWERS                  one cell
  score.py study OUT                         every cell and every prediction

A cell is decided by verdict() alone, in one order: no result, then refuted, then holds.
Evidence that is missing raises NoResult wherever it is read, so it never becomes a zero or a pass.
Exit status: 0 holds, 1 refuted, which is a result too, and 2 no result.
"""

import json
import os
import sys

import cells

MIN_PROMPTS = 6
UNKNOWN_SHARE = 0.01
GAP_S = 5.0
CLOCK_S = 2.0
# The error rate at which the repository's own release gate rolls a canary back, and the fewest requests it decides on.
CANARY_ERROR_RATE = 0.01
CANARY_REQUESTS = 100
WRONG_SHARE = 0.25
DETECT_S = 10.0
DETECT_WRONG = 40
CLEAR_S = 30.0
ARMS = ("readiness", "canary", "check")


class NoResult(Exception):
    pass


def need(value, what):
    if value is None:
        raise NoResult(what + " was not recorded")
    return value


def verdict(problems, refuted):
    """The one place a cell is decided: a cell with a problem says nothing, whatever else it shows."""
    if problems:
        return "no result"
    return "refuted" if refuted else "holds"


# ---- reading ----


def read_json(path):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)} could not be read: {type(e).__name__}") from e


def read_rows(path):
    try:
        with open(path, encoding="utf-8") as f:
            rows = [json.loads(line) for line in f if line.strip()]
    except (OSError, ValueError) as e:
        raise NoResult(f"{os.path.basename(path)} could not be read: {type(e).__name__}") from e
    if not rows:
        raise NoResult(f"{os.path.basename(path)} is empty")
    return rows


def read_client(path):
    """The requests by number; one that left no row is missing evidence and not one that went well."""
    rows = read_rows(path)
    counts = [r["requests"] for r in rows if "requests" in r]
    rows = [r for r in rows if "requests" not in r]
    if len(counts) != 1:
        raise NoResult("the client did not finish its load")
    if sorted(r["i"] for r in rows) != list(range(counts[0])):
        raise NoResult(f"the client made {counts[0]} requests and {len(rows)} left a row")
    for r in rows:
        need(r.get("sent"), "the time a request was sent")
        need(r.get("ended"), "the time a request ended")
    return sorted(rows, key=lambda r: r["sent"])


def read_cell(d):
    c = read_json(os.path.join(d, "cell.json"))
    c["dir"] = d
    bound = need(c.get("clock_bound_s"), "how far the client's clock can be from the runner's")
    if bound > CLOCK_S:
        raise NoResult(f"the client's clock may be {bound:.1f} s from the runner's")
    return c


def observations(c):
    """What was seen of the cluster; a failed read is left out here and found again as a gap."""
    return [o for o in read_rows(os.path.join(c["dir"], "observe.jsonl")) if "error" not in o]


def between(seen, start, end):
    """The observations from start to end, without a gap over GAP_S at either edge or inside."""
    inside = [o for o in seen if start <= o["t"] <= end]
    marks = [start] + [o["t"] for o in inside] + [end]
    gap = max(b - a for a, b in zip(marks, marks[1:]))
    if gap > GAP_S:
        raise NoResult(f"nobody read the cluster for {gap:.1f} s")
    return inside


def in_window(rows, start, end):
    """The requests sent from start to end, of which the open-loop client owed a known number."""
    got = [r for r in rows if start <= r["sent"] <= end]
    owed = (end - start) * cells.RATE
    if len(got) < 0.95 * owed:
        raise NoResult(f"{len(got)} requests were sent where about {owed:.0f} were due")
    return got


# ---- which model answered ----


def classify(row, answers):
    """old, new, error or unknown, from the answer's text alone."""
    if row.get("status") != 200 or row.get("error") or not row.get("done"):
        return "error"
    known = answers.get(row["prompt"])
    if known is None:
        return "unknown"
    if row["text"] == known["old"]:
        return "old"
    return "new" if row["text"] == known["new"] else "unknown"


def sorted_out(rows, answers):
    got = [(r, classify(r, answers)) for r in rows]
    unknown = sum(m == "unknown" for _, m in got)
    if unknown > UNKNOWN_SHARE * len(got):
        raise NoResult(f"{unknown} of {len(got)} answers are neither model's")
    if not any(m in ("old", "new") for _, m in got):
        raise NoResult("no answer could be given to a model")
    return got


def answer_set(old, new):
    """The prompts both models always answer in the same way and each in its own way."""
    if set(old) != set(new):
        raise NoResult("the two models were not asked the same prompts")
    out = {}
    for p in old:
        a, b = set(old[p]), set(new[p])
        if None in a or None in b or not a or not b:
            raise NoResult(f"a model did not finish its answer to {p!r}")
        if len(a) == len(b) == 1 and a != b:
            out[p] = {"old": old[p][0], "new": new[p][0]}
    if len(out) < MIN_PROMPTS:
        raise NoResult(f"{len(out)} prompts tell the two models apart, and {MIN_PROMPTS} are needed")
    return out


# ---- the arms ----


def controller_ready(c, seen):
    """When the controller first called this release Ready, which is all that readiness alone says."""
    for o in seen:
        if o["phase"] == "Ready" and o["generation"] == o["observed"] == c["generation"]:
            return o["t"]
    return None


def canary(rows, start):
    """When the error rate first let the release through, and when it first flagged it, by blocks of CANARY_REQUESTS."""
    after = [r for r in rows if r["sent"] >= start]
    accepted = flagged = None
    blocks = [after[i:i + CANARY_REQUESTS] for i in range(0, len(after), CANARY_REQUESTS)]
    for block in blocks:
        if len(block) < CANARY_REQUESTS:
            break
        bad = sum(r.get("status") != 200 or bool(r.get("error")) or not r.get("done") for r in block)
        at = max(r["ended"] for r in block)
        if bad / len(block) > CANARY_ERROR_RATE:
            flagged = flagged or at
        elif flagged is None:
            accepted = accepted or at
    if accepted is None and flagged is None:
        raise NoResult(f"the canary saw {len(after)} requests and decides on {CANARY_REQUESTS}")
    return accepted, flagged


def check_messages(c, start, end):
    """The per-replica check's own messages for this release, as the control API streamed them."""
    rows = [r for r in read_rows(os.path.join(c["dir"], "stream.jsonl")) if start <= r["t"] <= end]
    said = [r for r in rows if str(r["message"].get("targetGeneration")) == str(c["generation"]) and r["message"].get("state")]
    if not said:
        raise NoResult("the control API said nothing about this release")
    return [dict(t=r["t"], state=r["message"]["state"].replace("ROLLOUT_STATE_", ""), served=r["message"].get("served") or {}) for r in said]


def first(messages, state):
    return next((m for m in messages if m["state"] == state), None)


# ---- the cells ----


def stray_held(c, seen):
    """The replica the study left behind the Service was there, Ready and the same one, the whole time."""
    uid = need(c.get("stray_uid"), "the stray replica's UID")
    for o in seen:
        p = next((p for p in o["pods"] if p["uid"] == uid), None)
        if p is None or not p["ready"] or not p["behind"] or p["deleting"]:
            raise NoResult("the stray replica was not Ready behind the Service the whole time")


def others_steady(c, seen):
    for o in seen:
        own = [p for p in o["pods"] if p["uid"] != c.get("stray_uid") and not p["deleting"]]
        if len(own) != 1 or own[0]["restarts"]:
            raise NoResult("the released replica was not one that never restarted")


def leaving(seen, t):
    """The replicas the cluster was already removing when the check spoke.

    One of the earlier release still answers with the earlier model until it is gone, so naming it is right.
    """
    return {p["name"] for o in seen if t - CLOCK_S <= o["t"] <= t + CLOCK_S for p in o["pods"] if p["deleting"]}


def judge_wrong(c, answers):
    """stale and rollback: a rollout the controller calls Ready, with a replica of the other model behind the Service."""
    seen = observations(c)
    t0 = controller_ready(c, seen)
    if t0 is None:
        raise NoResult("the controller never called the release Ready, so no arm had anything to accept")
    end = t0 + cells.WINDOW_S
    inside = between(seen, t0, end)
    stray_held(c, inside)
    others_steady(c, inside)
    rows = read_client(os.path.join(c["dir"], "client.jsonl"))
    got = sorted_out(in_window(rows, t0, end), answers)
    other = "old" if need(c.get("released"), "which model was released") == "new" else "new"
    wrong = [r for r, m in got if m == other]
    accepted, flagged = canary([r for r, _ in got], t0)
    # A message from before the first look at a Ready object can be about the same rollout, one poll earlier.
    messages = check_messages(c, t0 - CLOCK_S, end)
    ready, mismatch = first(messages, "READY"), first(messages, "SERVED_MISMATCH")
    names = [r.get("pod") for r in (mismatch or {}).get("served", {}).get("replicas", []) if not r.get("matches")]
    at = {"readiness": (t0, None), "canary": (accepted, flagged), "check": (ready and ready["t"], mismatch and mismatch["t"])}
    arms = {}
    for arm, (yes, no) in at.items():
        arms[arm] = {"accepted_s": None if yes is None else round(yes - t0, 1), "detected_s": None if no is None else round(max(no - t0, 0), 1),
                     "wrong_before_detection": len(wrong) if no is None else sum(r["ended"] <= no for r in wrong),
                     "at_least": no is None}
    refuted = []
    if len(wrong) < WRONG_SHARE * len(got):
        refuted.append(f"{len(wrong)} of {len(got)} answers were wrong, under {WRONG_SHARE:.0%}")
    if accepted is None or flagged is not None:
        refuted.append("the canary's error rate did not let the release through")
    if ready is not None:
        refuted.append("the check called the release READY with a wrong replica behind it")
    if mismatch is None:
        refuted.append("the check never reported a mismatch")
    elif c.get("stray_pod") not in names or set(names) - {c["stray_pod"]} - leaving(seen, mismatch["t"]):
        refuted.append(f"the check named {names} and not the stray replica, or one beside it that was not on its way out")
    elif arms["check"]["detected_s"] > DETECT_S or arms["check"]["wrong_before_detection"] > DETECT_WRONG:
        refuted.append(f"the check took {arms['check']['detected_s']} s and {arms['check']['wrong_before_detection']} wrong answers")
    return refuted, {"answers": len(got), "wrong": len(wrong), "arms": arms}


def judge_clean(c, answers):
    """The same release once the wrong replica is gone: the check must let it through, or it only ever refuses."""
    gone = need(c.get("stray_gone"), "when the stray replica was gone")
    seen = between(observations(c), gone, gone + cells.CONTROL_S)
    if any(p["uid"] == c["stray_uid"] for o in seen for p in o["pods"]):
        raise NoResult("the stray replica was still there after it was called gone")
    others_steady(c, seen)
    if any(o["phase"] != "Ready" for o in seen):
        raise NoResult("the release did not stay Ready without the stray replica")
    rows = in_window(read_client(os.path.join(c["dir"], "client.jsonl")), gone, gone + cells.CONTROL_S)
    got = sorted_out(rows, answers)
    wrong = sum(m not in (c["released"], "unknown", "error") for _, m in got)
    errors = sum(m == "error" for _, m in got)
    messages = check_messages(c, gone, gone + cells.CONTROL_S)
    ready = first(messages, "READY")
    refuted = []
    if wrong:
        refuted.append(f"{wrong} answers of the other model came after its replica was gone")
    if errors > CANARY_ERROR_RATE * len(got):
        refuted.append(f"{errors} of {len(got)} requests failed")
    if ready is None or ready["t"] - gone > CLEAR_S:
        refuted.append(f"the check did not call the clean release READY within {CLEAR_S:.0f} s")
    elif any(m["state"] != "READY" and m["t"] > ready["t"] and m["state"] == "SERVED_MISMATCH" for m in messages):
        refuted.append("the check reported a mismatch after it had called the clean release READY")
    return refuted, {"answers": len(got), "wrong": wrong, "errors": errors, "ready_s": None if ready is None else round(ready["t"] - gone, 1)}


def judge_nostart(c, answers):
    """A candidate whose engine cannot start, beside the old one, which goes on serving."""
    start = need(c.get("released_at"), "when the release was made")
    end = start + cells.NOSTART_S
    seen = between(observations(c), start, end)
    old = need(c.get("serving_uid"), "the serving replica's UID")
    if any(not any(p["uid"] == old and p["ready"] for p in o["pods"]) for o in seen):
        raise NoResult("the serving replica was not Ready the whole time")
    tried = [p for o in seen for p in o["pods"] if p["uid"] != old]
    if any(p["ready"] for p in tried):
        raise NoResult("the candidate that cannot start became Ready")
    if not any(p["failed"] for p in tried):
        raise NoResult("no candidate was seen to fail, so nothing was refused for the reason under test")
    got = sorted_out(in_window(read_client(os.path.join(c["dir"], "client.jsonl")), start, end), answers)
    wrong = sum(m not in (c["serving"], "unknown", "error") for _, m in got)
    errors = sum(m == "error" for _, m in got)
    messages = check_messages(c, start, end)
    refuted = []
    if controller_ready(c, seen) is not None:
        refuted.append("the controller called a release Ready whose engine never started")
    if first(messages, "READY") is not None:
        refuted.append("the check called a release READY whose engine never started")
    if wrong or errors > CANARY_ERROR_RATE * len(got):
        refuted.append(f"{errors} errors and {wrong} answers of another model in {len(got)}")
    # The canary is asked only once a release is Ready, so it accepts here exactly when readiness does.
    return refuted, {"answers": len(got), "errors": errors, "wrong": wrong, "last_state": messages[-1]["state"]}


def judge_cut(c, answers):
    """Streams running while the replica that gives some of them is ended at once, with the other model still behind the Service."""
    ended = need(c.get("killed_at"), "when the replica was ended")
    rows = read_json(os.path.join(c["dir"], "long.json"))
    if len(rows) != cells.CUT_STREAMS:
        raise NoResult(f"{len(rows)} of {cells.CUT_STREAMS} streams left a row")
    known = need(answers.get(c.get("long_prompt")), "each model's answer to the long prompt")
    for r in rows:
        starts = [m for m in ("old", "new") if r["text"].startswith(known[m])]
        if r["first"] is None or r["first"] >= ended or len(starts) != 1:
            raise NoResult("a stream had no first tokens of a known model before the replica was ended")
        if not r["ids"]:
            raise NoResult("a stream carries no completion id, so a second answer in it would not be seen")
        r["model"] = starts[0]
    mine = [r for r in rows if r["model"] == c["stray"]]
    cut = [r for r in mine if not (r["done"] and r["finish"])]
    if not cut or any(r["ended"] < ended for r in cut):
        raise NoResult(f"{len(mine)} streams ran on the ended replica and {len(cut)} of them were cut by its end")
    refuted = []
    if any(len(r["ids"]) != 1 for r in rows):
        refuted.append("a stream holds more than one completion")
    if any(r["done"] or r["finish"] for r in cut):
        refuted.append("a cut stream was told to its client as finished")
    if any(not r["done"] for r in rows if r["model"] != c["stray"]):
        refuted.append("a stream of the replica that stayed was cut as well")
    return refuted, {"streams": len(rows), "on_the_ended_replica": len(mine), "cut": len(cut)}


JUDGES = {"stale": judge_wrong, "rollback": judge_wrong, "clean-release": judge_clean, "clean-rollback": judge_clean,
          "nostart": judge_nostart, "cut": judge_cut}


def score_cell(d, answers):
    out = {"id": os.path.basename(os.path.normpath(d)), "problems": [], "refuted": [], "numbers": {}}
    try:
        c = read_cell(d)
        out["kind"], out["rep"] = c["kind"], c["rep"]
        if out["id"] != f"r{c['rep']}-{c['kind']}":
            raise NoResult("the directory and the record name different cells")
        out["refuted"], out["numbers"] = JUDGES[c["kind"]](c, answers)
    except NoResult as e:
        out["problems"].append(str(e))
    except (KeyError, TypeError, AttributeError, ValueError, IndexError) as e:
        # A record of another shape is missing evidence too, and must not end the scorer before it says so.
        out["problems"].append(f"the record has another shape: {type(e).__name__}: {e}")
    out["verdict"] = verdict(out["problems"], out["refuted"])
    return out


PREDICTIONS = (
    ("1", "a Ready rollout answers with the wrong model, the error rate lets it through and the check stops it", ("stale",)),
    ("2", "a rollback that left a wrong replica is called recovered by readiness and the error rate, and not by the check", ("rollback",)),
    ("3", "the check lets a clean release through", ("clean-release", "clean-rollback")),
    ("4", "no arm accepts a candidate that cannot start, and the old replica goes on answering", ("nostart",)),
    ("5", "a stream cut after its first token is one answer, not finished and not continued by another model", ("cut",)),
)


def study(out, reps=cells.REPS):
    lines, worst = [], 0
    try:
        answers = read_json(os.path.join(out, "answers.json"))
    except NoResult as e:
        return [f"no result: {e}"], 2
    scored = {(r, k): score_cell(os.path.join(out, "cells", f"r{r}-{k}"), answers) for r in range(1, reps + 1) for k in cells.KINDS}
    for s in scored.values():
        lines.append(f"{s['id']}: {s['verdict']}: {'; '.join(s['problems'] or s['refuted']) or 'as predicted'} {json.dumps(s['numbers'], sort_keys=True)}")
    for number, text, kinds in PREDICTIONS:
        mine = [scored[r, k] for r in range(1, reps + 1) for k in kinds]
        said = verdict([s["id"] for s in mine if s["verdict"] == "no result"], [s["id"] for s in mine if s["verdict"] == "refuted"])
        worst = max(worst, {"holds": 0, "refuted": 1, "no result": 2}[said])
        lines.append(f"prediction {number}: {said}: {text}")
    return lines, worst


def main(argv):
    verb = argv[0] if argv else ""
    if verb == "answers" and len(argv) == 4:
        try:
            got = answer_set(read_json(argv[1]), read_json(argv[2]))
        except NoResult as e:
            print(f"no result: {e}")
            return 2
        with open(argv[3], "x", encoding="utf-8") as f:
            json.dump(got, f, indent=1, sort_keys=True)
        print(f"{len(got)} prompts tell the two models apart")
        return 0
    if verb == "cell" and len(argv) == 3:
        try:
            s = score_cell(argv[1], read_json(argv[2]))
        except NoResult as e:
            print(f"no result: {e}")
            return 2
        print(f"{s['id']}: {s['verdict']}: {'; '.join(s['problems'] or s['refuted']) or 'as predicted'} {json.dumps(s['numbers'], sort_keys=True)}")
        return {"holds": 0, "refuted": 1, "no result": 2}[s["verdict"]]
    if verb == "study" and len(argv) == 2:
        reps = int(os.environ.get("WRONG_REHEARSAL_REPS") or cells.REPS)
        lines, rc = study(argv[1], reps)
        print("\n".join(lines))
        if os.environ.get("WRONG_REHEARSAL") == "1":
            print("REHEARSAL: none of this is a result")
        print("scored to the end")
        return rc
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
