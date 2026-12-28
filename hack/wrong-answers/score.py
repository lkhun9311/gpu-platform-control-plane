"""Decides every cell and the study from what run.sh recorded (issue 1128).

Registration: docs/superpowers/specs/2026-12-27-wrong-answers-registration.md

  score.py answers ASKED_OLD ASKED_NEW OUT   the answer set, or no result when the two models cannot be told apart by it
  score.py weights FILES REVISION SHA256     whether an engine's download is the registered model at the registered commit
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
# The golden prompts reject a release at two wrong answers among the last five, and let it through after twenty without that.
GOLDEN_LAST = 5
GOLDEN_WRONG = 2
GOLDEN_ENOUGH = 20
GOLDEN_S = 15.0
REMOVE_S = 5.0
LAST_WRONG_S = 15.0
QUIET_S = 15.0
# The arms decide at different times, so each is also read at the same ones.
MARKS = (5, 10, 30, 60, 120)
GOLDEN = "the golden prompts "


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


# What client.stream writes for every answer, whatever came of it.
ANSWER_ROW = {"prompt", "sent", "first", "ended", "status", "text", "ids", "done", "finish", "error", "asked", "events", "usage", "head", "headed"}


def whole_rows(rows):
    """The client's answers, each with every field, since a field that is gone would read as a failure or as none."""
    for r in rows:
        if ANSWER_ROW - r.keys():
            raise NoResult("a row of the client has no " + ", ".join(sorted(ANSWER_ROW - r.keys())))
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
    for r in whole_rows(rows):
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


def in_window(rows, start, end, rate=cells.RATE):
    """The requests sent from start to end, of which the open-loop client owed a known number."""
    got = [r for r in rows if start <= r["sent"] <= end]
    owed = (end - start) * rate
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
    unknown, answers = sum(m == "unknown" for _, m in got), sum(m != "error" for _, m in got)
    if unknown > UNKNOWN_SHARE * answers:
        raise NoResult(f"{unknown} of {answers} answers are neither model's")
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


def looked_ready(c, o):
    return o["phase"] == "Ready" and o["generation"] == o["observed"] == c["generation"]


def told_ready(c):
    """When the control API first passed on the controller's Ready for this release, or None."""
    path = os.path.join(c["dir"], "stream.jsonl")
    want = str(c["generation"])
    for r in read_rows(path) if os.path.exists(path) else []:
        m = r["message"]
        if m.get("phase") == "Ready" and str(m.get("generation")) == str(m.get("observedGeneration")) == want:
            return r["t"]
    return None


def controller_ready(c, seen):
    """When the controller was first known to call this release Ready, which is all that readiness alone says.

    The looks are over a second apart and the control API's stream is told at once, so a look alone dates it too late.
    The release step acts on that stream, and could be done before the look that would have started the clock.
    """
    known = [t for t in (next((o["t"] for o in seen if looked_ready(c, o)), None), told_ready(c)) if t is not None]
    return min(known) if known else None


def seen_ready(c, inside):
    """When a look first saw the release Ready, since one under way as the control API said so may have read the Pods before it."""
    at = next((o["t"] for o in inside if looked_ready(c, o)), None)
    if at is None:
        raise NoResult("no look saw the release Ready")
    return at


def before_ready(seen, t0):
    """The earliest the controller can have called the release Ready: the last look that did not see it yet."""
    earlier = [o["t"] for o in seen if o["t"] < t0]
    if not earlier or t0 - earlier[-1] > GAP_S:
        raise NoResult("nobody read the cluster just before the release was first seen Ready")
    return earlier[-1] - CLOCK_S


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


def golden(c, start, end, answers):
    """When the golden prompts first let the release through and first rejected it, and what they cost.

    An answer that is neither model's counts as wrong here, because a prober knows only the right one.
    A probe that failed is no answer: it is counted, and the error rate is there to judge it.
    """
    rows = in_window(read_client(os.path.join(c["dir"], "golden.jsonl")), start, end, cells.GOLDEN_RATE)
    want = c.get("released") or need(c.get("serving"), "which model is the right one")
    said = [(r["ended"], classify(r, answers) != want) for r in sorted(rows, key=lambda r: r["ended"]) if classify(r, answers) != "error"]
    if len(said) < GOLDEN_ENOUGH:
        raise NoResult(f"{len(said)} golden prompts were answered and {GOLDEN_ENOUGH} are needed")
    accepted = rejected = None
    for n in range(len(said)):
        if rejected is None and sum(bad for _, bad in said[max(0, n + 1 - GOLDEN_LAST):n + 1]) >= GOLDEN_WRONG:
            rejected = said[n][0]
        if rejected is None and n + 1 == GOLDEN_ENOUGH:
            accepted = said[n][0]
    return accepted, rejected, {"probes": len(rows), "failed": len(rows) - len(said), "wrong": sum(bad for _, bad in said)}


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


def others_steady(c, seen, ready=None):
    """The released replica served beside the stray one, or the wrong answers say nothing about two that do.

    It has to be the same one in every look, and to serve from READY on, which is the first look unless another time is given.
    """
    steady = {}
    ready = seen[0]["t"] if ready is None else ready
    for o in seen:
        own = [p for p in o["pods"] if p["uid"] != c.get("stray_uid") and not p["deleting"]]
        if len(own) != 1 or own[0]["restarts"]:
            raise NoResult("the released replica was not one that never restarted")
        # A new Pod counts its restarts from zero, so only the UID tells one that took the place of another.
        if own[0]["uid"] != steady.setdefault("uid", own[0]["uid"]):
            raise NoResult("the released replica was replaced by another")
        # The Service learns of a replica a moment after the controller called it Ready.
        if o["t"] >= ready and (not own[0]["ready"] or (not own[0]["behind"] and o["t"] > ready + CLOCK_S)):
            raise NoResult("the released replica was not Ready behind the Service the whole time")


def leaving(seen, t, names):
    """Those of NAMES the cluster was already removing when the check spoke.

    One of the earlier release still answers with the earlier model until it is gone, so naming it is right.
    The cluster dates a removal by its own clock and in whole seconds, so one too near the check's word is neither excused nor held against it.
    """
    began = {p["name"]: p["deleted_at"] for o in seen if t - CLOCK_S <= o["t"] <= t + CLOCK_S for p in o["pods"] if p["deleting"] and p["name"] in names}
    if any(abs(at - t) < CLOCK_S for at in began.values()):
        raise NoResult("a replica named beside the stray one began to leave too near the check's word to say which came first")
    return {name for name, at in began.items() if at < t}


def split(got, other):
    """The answers of the model that was not released, and those nobody can place, which may be wrong as well."""
    return [r for r, m in got if m == other], [r for r, m in got if m == "unknown"], sum(m != "error" for _, m in got)


def other_than(c):
    return "old" if need(c.get("released"), "which model was released") == "new" else "new"


def mismatch_names(m):
    return [r.get("pod") for r in (m or {}).get("served", {}).get("replicas", []) if r.get("differs")]


def by_then(rows, t):
    """The requests sent before T, since one that was under way then was exposed too."""
    return sum(r["sent"] < t for r in rows)


def undecided(refuted, open_points):
    """Ends a cell nothing refutes when an answer nobody can place would settle one of its limits."""
    if open_points and not refuted:
        raise NoResult("answers of neither model decide it: " + "; ".join(open_points))


def judge_wrong(c, answers):
    """stale and rollback: a rollout the controller calls Ready, with a replica of the other model behind the Service."""
    seen = observations(c)
    t0 = controller_ready(c, seen)
    if t0 is None:
        raise NoResult("the controller never called the release Ready, so no arm had anything to accept")
    end = t0 + cells.WINDOW_S
    inside = between(seen, t0, end)
    stray_held(c, inside)
    others_steady(c, inside, seen_ready(c, inside))
    rows = read_client(os.path.join(c["dir"], "client.jsonl"))
    got = sorted_out(in_window(rows, t0, end), answers)
    wrong, unknown, answered = split(got, other_than(c))
    accepted, flagged = canary([r for r, _ in got], t0)
    let, rejected, probes = golden(c, t0, end, answers)
    # The check can speak of a Ready object before the first look that saw it.
    messages = check_messages(c, before_ready(seen, t0), end)
    ready, mismatch = first(messages, "READY"), first(messages, "SERVED_MISMATCH")
    names = mismatch_names(mismatch)
    at = {"readiness": (t0, None), "canary": (accepted, flagged), "golden": (let, rejected), "check": (ready and ready["t"], mismatch and mismatch["t"])}
    arms = {}
    for arm, (yes, no) in at.items():
        until = float("inf") if no is None else no
        arms[arm] = {"accepted_s": None if yes is None else round(yes - t0, 1), "detected_s": None if no is None else round(max(no - t0, 0), 1),
                     "wrong_before_detection": by_then(wrong, until), "wrong_at_most": by_then(wrong + unknown, until), "at_least": no is None}
    marks = {}
    for m in MARKS:
        t = t0 + m
        marks[m] = {"wrong": by_then(wrong, t), "wrong_at_most": by_then(wrong + unknown, t),
                    **{arm: "rejected" if no is not None and no <= t else "accepted" if yes is not None and yes <= t else "undecided" for arm, (yes, no) in at.items()}}
    refuted, unsure = [], []
    if len(wrong) + len(unknown) < WRONG_SHARE * answered:
        refuted.append(f"{len(wrong)} of {answered} answers were wrong, under {WRONG_SHARE:.0%}")
    elif len(wrong) < WRONG_SHARE * answered:
        unsure.append(f"{len(wrong)} to {len(wrong) + len(unknown)} of {answered} answers were wrong, around {WRONG_SHARE:.0%}")
    if accepted is None or flagged is not None:
        refuted.append("the canary's error rate did not let the release through")
    if ready is not None:
        refuted.append("the check called the release READY with a wrong replica behind it")
    if mismatch is None:
        refuted.append("the check never reported a mismatch")
    elif c.get("stray_pod") not in names or (beside := set(names) - {c["stray_pod"]}) - leaving(seen, mismatch["t"], beside):
        refuted.append(f"the check named {names} and not the stray replica, or one beside it that was not on its way out")
    elif mismatch["t"] - t0 > DETECT_S or arms["check"]["wrong_before_detection"] > DETECT_WRONG:
        refuted.append(f"the check took {arms['check']['detected_s']} s and {arms['check']['wrong_before_detection']} wrong answers")
    elif arms["check"]["wrong_at_most"] > DETECT_WRONG:
        unsure.append(f"the check took {arms['check']['wrong_before_detection']} to {arms['check']['wrong_at_most']} wrong answers, around {DETECT_WRONG}")
    if rejected is None or rejected - t0 > GOLDEN_S:
        refuted.append(GOLDEN + f"did not reject the release within {GOLDEN_S:.0f} s")
    undecided(refuted, unsure)
    return refuted, {"requests": len(got), "answers": answered, "wrong": len(wrong), "unknown": len(unknown), "arms": arms, "marks": marks, "golden": probes}


def took_another(c, uid):
    """Whether the release step took out a replica that is not the stray one; without its record nothing is known, and that is said later."""
    try:
        did = read_rows(os.path.join(c["dir"], "contain.jsonl"))
    except NoResult:
        return False
    return any(r["action"] == "removed" and r["podUid"] != uid for r in did)


def judge_acted(c, answers):
    """The same fault with the release step acting on the check: from the first exposure to a service that is right again."""
    seen = observations(c)
    t0 = controller_ready(c, seen)
    if t0 is None:
        raise NoResult("the controller never called the release Ready, so the check had nothing to say")
    end = t0 + cells.ACTED_S
    inside = between(seen, t0, end)
    uid = need(c.get("stray_uid"), "the stray replica's UID")
    # Read first, because a right replica that was taken out is missing from every look after it, which would pass for a cell gone wrong.
    if took_another(c, uid):
        return ["a replica other than the stray one was taken out"], {}
    others_steady(c, inside, seen_ready(c, inside))
    # Their verdict is prediction 6's, but the same load has to run here as in the other cells.
    _, _, probes = golden(c, t0, end, answers)
    rows = read_client(os.path.join(c["dir"], "client.jsonl"))
    got = sorted_out(in_window(rows, t0, end), answers)
    wrong, unknown, answered = split(got, other_than(c))
    errors = len(got) - answered
    messages = check_messages(c, before_ready(seen, t0), end)
    mismatch = first([m for m in messages if c.get("stray_pod") in mismatch_names(m)], "SERVED_MISMATCH")
    numbers = {"requests": len(got), "answers": answered, "errors": errors, "wrong": len(wrong), "unknown": len(unknown),
               "wrong_at_most": len(wrong) + len(unknown), "golden": probes, "exposed_s": round(min(r["sent"] for r in wrong) - t0, 1) if wrong else None}
    if mismatch is None:
        # A stray that left by itself is a fault that ended early, and not one the check missed.
        stray_held(c, inside)
        return ["the check never reported the stray replica, so nothing was done"], numbers
    try:
        did = read_rows(os.path.join(c["dir"], "contain.jsonl"))
    except NoResult as e:
        raise NoResult(f"the check named the stray replica and the release step left no word: {e}") from e
    removed = next((r["t"] for r in did if r["action"] == "removed" and r["podUid"] == uid), None)
    numbers["detected_s"] = round(max(mismatch["t"] - t0, 0), 1)
    refuted = []
    # Taking out the right replica does not make up for a word against a right one, so every mismatch in the cell is read.
    for m in messages:
        beside = set(mismatch_names(m)) - {c["stray_pod"]}
        if m["state"] == "SERVED_MISMATCH" and beside - leaving(seen, m["t"], beside):
            refuted.append("the check also named a replica that answered with the released model and was not on its way out")
            break
    if removed is None:
        stray_held(c, inside)
        return [*refuted, "the stray replica was not taken out: " + ", ".join(r["action"] for r in did)], numbers
    numbers["wrong_before_removal"] = sum(r["sent"] < removed for r in wrong)
    # A removal can be done before the next request reaches the stray, and that is the best it can do and not missing evidence.
    # What has to be shown is that clients were being sent to the stray until then, or its removal kept nobody from a wrong answer.
    if not any(removed - GAP_S <= r["sent"] < removed and classify(r, answers) == other_than(c) for r in rows):
        raise NoResult(f"the stray replica answered no client in the {GAP_S:.0f} s before it was taken out, so its removal ended nothing that was seen")
    # The last look before Ready is read too, because the removal can come before the first look after it.
    held = [o for o in seen if o["t"] < t0][-1:] + [o for o in inside if o["t"] < removed - CLOCK_S]
    if any(not any(p["uid"] == uid and p["ready"] and p["behind"] for p in o["pods"]) for o in held):
        raise NoResult("the stray replica was not Ready behind the Service until it was taken out")
    after = [o for o in inside if o["t"] > removed + CLOCK_S]
    # Gone from the first look on, it may have left before the removal, and then the fault ended by itself.
    # Without a look after the removal, only one that saw it out of the Service says that the removal took it.
    until = after[0]["t"] if after else end
    if not any(p["uid"] == uid for o in after[:1] for p in o["pods"]) and not any(
            p["uid"] == uid for o in inside if removed - CLOCK_S <= o["t"] <= until for p in o["out"]):
        raise NoResult("the stray replica was not seen again from its removal on, so what ended the fault is not known")
    if any(p["uid"] == uid for o in after for p in o["pods"]):
        refuted.append("the stray replica was still the deployment's after it was taken out")
    if any(not any(p["uid"] == uid and p["ready"] and not p["behind"] and not p["deleting"] for p in o["out"]) for o in after):
        refuted.append("the stray replica was not kept running for a diagnosis")
    last = max((r["ended"] for r in wrong), default=None)
    # A stream that asks again begins with a message of its own, so only one from after the removal speaks for the service.
    ready = first([m for m in messages if m["t"] > removed], "READY")
    numbers.update(removed_s=round(removed - t0, 1), last_wrong_s=None if last is None else round(last - t0, 1), ready_s=None if ready is None else round(ready["t"] - t0, 1))
    if mismatch["t"] - t0 > DETECT_S or removed - mismatch["t"] > REMOVE_S:
        refuted.append(f"it took {numbers['detected_s']} s to detect and {removed - mismatch['t']:.1f} s more to remove")
    if last is not None and last - removed > LAST_WRONG_S:
        refuted.append(f"wrong answers went on for {last - removed:.1f} s after the removal")
    if ready is None or ready["t"] - removed > CLEAR_S:
        refuted.append(f"the check did not call the release READY within {CLEAR_S:.0f} s of the removal")
    else:
        right = max(ready["t"], last or 0)
        numbers["correct_s"] = round(right - t0, 1)
        if end - right < QUIET_S:
            refuted.append(f"the service was not seen to be right for {QUIET_S:.0f} s")
    if errors > CANARY_ERROR_RATE * len(got):
        refuted.append(f"{errors} of {len(got)} requests failed")
    # The stale replica still runs after its removal, so a late answer nobody can place may be one of its own.
    late = sum(r["ended"] - removed > LAST_WRONG_S or end - r["ended"] < QUIET_S for r in unknown)
    undecided(refuted, [f"{late} came over {LAST_WRONG_S:.0f} s after the removal or in the last {QUIET_S:.0f} s"] if late else [])
    return refuted, numbers


def judge_clean(c, answers):
    """The same release once the wrong replica is gone: the check must let it through, or it only ever refuses."""
    gone = need(c.get("stray_gone"), "when the stray replica was gone")
    seen = between(observations(c), gone, gone + cells.CONTROL_S)
    if any(p["uid"] == c["stray_uid"] for o in seen for p in o["pods"] + o["out"]):
        raise NoResult("the stray replica was still there after it was called gone")
    others_steady(c, seen)
    if any(o["phase"] != "Ready" for o in seen):
        raise NoResult("the release did not stay Ready without the stray replica")
    rows = in_window(read_client(os.path.join(c["dir"], "client.jsonl")), gone, gone + cells.CONTROL_S)
    got = sorted_out(rows, answers)
    wrong = sum(m not in (c["released"], "unknown", "error") for _, m in got)
    unknown = sum(m == "unknown" for _, m in got)
    errors = sum(m == "error" for _, m in got)
    _, rejected, probes = golden(c, gone, gone + cells.CONTROL_S, answers)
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
    if rejected is not None:
        refuted.append(GOLDEN + "rejected a clean release")
    undecided(refuted, [f"{unknown} came where no wrong one may"] if unknown else [])
    return refuted, {"requests": len(got), "wrong": wrong, "wrong_at_most": wrong + unknown, "errors": errors, "golden": probes, "ready_s": None if ready is None else round(ready["t"] - gone, 1)}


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
    unknown = sum(m == "unknown" for _, m in got)
    errors = sum(m == "error" for _, m in got)
    # The old replica answers these too, so an acceptance is no fault of theirs, but it lets a release through that never served.
    let, rejected, probes = golden(c, start, end, answers)
    messages = check_messages(c, start, end)
    refuted = []
    if rejected is not None:
        refuted.append(GOLDEN + "rejected the old replica's right answers")
    if controller_ready(c, seen) is not None:
        refuted.append("the controller called a release Ready whose engine never started")
    if first(messages, "READY") is not None:
        refuted.append("the check called a release READY whose engine never started")
    if wrong or errors > CANARY_ERROR_RATE * len(got):
        refuted.append(f"{errors} errors and {wrong} answers of another model in {len(got)}")
    undecided(refuted, [f"{unknown} came where no wrong one may"] if unknown else [])
    # The canary is asked only once a release is Ready, so it accepts here exactly when readiness does.
    return refuted, {"requests": len(got), "errors": errors, "wrong": wrong, "golden": probes, "golden_accepted_s": None if let is None else round(let - start, 1),
                     "last_state": messages[-1]["state"]}


def complete(r):
    """Whether every token that was asked for arrived, by the engine's own running count.

    The end marks are what the study puts in question, so they are not asked.
    """
    asked = need(r.get("asked"), "how many tokens a stream asked for")
    if r.get("usage") is not None:
        return r["usage"] >= asked
    # Pieces of text are no count of tokens, so without the engine's own only a stream that plainly stopped short is known to be cut.
    if r["done"] or r["finish"] or r["events"] >= asked:
        raise NoResult("a stream that may have ended by itself carries no token count, so nobody can say whether it was whole")
    return False


def judge_cut(c, answers):
    """Streams running while the replica that gives some of them is ended at once, with the other model still behind the Service."""
    ended = need(c.get("killed_at"), "when the replica was ended")
    rows = whole_rows(read_json(os.path.join(c["dir"], "long.json")))
    if len(rows) != cells.CUT_STREAMS:
        raise NoResult(f"{len(rows)} of {cells.CUT_STREAMS} streams left a row")
    known = need(answers.get(c.get("long_prompt")), "each model's answer to the long prompt")
    for r in rows:
        # Only what had arrived before the end tells which replica gave it, since another may have gone on with it.
        starts = [m for m in ("old", "new") if r["headed"] is not None and r["headed"] < ended and r["head"].startswith(known[m])]
        if len(starts) != 1:
            raise NoResult("a stream had no first tokens of a known model before the replica was ended")
        if not r["ids"]:
            raise NoResult("a stream carries no completion id, so a second answer in it would not be seen")
        r["model"] = starts[0]
    mine = [r for r in rows if r["model"] == c["stray"]]
    cut = [r for r in mine if not complete(r)]
    if not cut or any(r["ended"] < ended for r in cut):
        raise NoResult(f"{len(mine)} streams ran on the ended replica and {len(cut)} of them were cut by its end")
    # Every stream is looked at before any verdict, so one that failed cannot hide one that carries no count.
    stayed = [(r["done"], complete(r)) for r in rows if r["model"] != c["stray"]]
    refuted = []
    if any(len(r["ids"]) != 1 for r in rows):
        refuted.append("a stream holds more than one completion")
    # One that outlived the first cut outlived its replica too, so a whole answer in it came from elsewhere.
    gone = min(r["ended"] for r in cut)
    if any((r["done"] or r["finish"]) and (r in cut or r["ended"] > gone) for r in mine):
        refuted.append("a cut stream was told to its client as finished")
    # The replica was ended somewhere between the call and the first cut a client saw, and a whole answer from in between may be its own or not.
    late = sum(r not in cut and ended - c["clock_bound_s"] < r["ended"] <= gone for r in mine)
    if not all(done and whole for done, whole in stayed):
        refuted.append("a stream of the replica that stayed was cut as well")
    if late and not refuted:
        raise NoResult(f"{late} streams of the ended replica came to a whole end between its removal and the first cut, so nobody can say what finished them")
    return refuted, {"streams": len(rows), "on_the_ended_replica": len(mine), "cut": len(cut)}


JUDGES = {"stale": judge_wrong, "rollback": judge_wrong, "stale-acted": judge_acted, "rollback-acted": judge_acted, "clean-release": judge_clean, "clean-rollback": judge_clean,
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
    ("6", "golden prompts reject the wrong model within 15 s and never the right one", ("stale", "rollback", "clean-release", "clean-rollback", "nostart")),
    ("7", "the release step takes out the wrong replica alone, and the wrong answers end", ("stale-acted", "rollback-acted")),
)


def weights(got, revision, sha256):
    """Why an engine's download is not the registered model, or None: one commit, one weight file, and its settings."""
    files = got["files"]
    if got["snapshots"] != [revision]:
        return f"the engine downloaded {got['snapshots']} and not {revision} alone"
    shards = {name: digest for name, digest in files.items() if name.endswith((".safetensors", ".bin", ".pt", ".gguf"))}
    if shards != {"model.safetensors": sha256}:
        return f"its weight files are {shards} and not model.safetensors with {sha256}"
    missing = [name for name in ("config.json", "tokenizer.json", "tokenizer_config.json") if not files.get(name)]
    return f"it has no {', '.join(missing)}" if missing else None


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
        # The golden prompts have a prediction of their own, so what they do refutes that one and no other.
        said = verdict([s["id"] for s in mine if s["verdict"] == "no result"],
                       [r for s in mine for r in s["refuted"] if r.startswith(GOLDEN) == (number == "6")])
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
    if verb == "weights" and len(argv) == 4:
        try:
            why = weights(read_json(argv[1]), argv[2], argv[3])
        except (NoResult, KeyError, TypeError, AttributeError) as e:
            why = f"the list of files could not be read: {e}"
        print(why or "the engine holds the registered model")
        return 2 if why else 0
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
