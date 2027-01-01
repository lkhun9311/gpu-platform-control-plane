"""Takes the rules of the scorer and of the release step away one at a time; the run fails unless the tests catch every one.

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
    ("unknown answers are accepted", "if unknown > UNKNOWN_SHARE * answers:", "if False:"),
    ("prompts that do not separate are kept", "len(a) == len(b) == 1 and a != b", "True"),
    ("an unfinished answer is learned", "if None in a or None in b or not a or not b:", "if False:"),
    ("too few prompts are accepted", "if len(out) < MIN_PROMPTS:", "if False:"),
    ("Ready of another generation counts", ' and o["generation"] == o["observed"] == c["generation"]', ""),
    ("the canary never flags", "if bad / len(block) > CANARY_ERROR_RATE:", "if False:"),
    ("a silent control API is a missed detection", '    if not said:\n        raise NoResult("the control API said nothing about this release")\n', ""),
    ("messages of another generation count", 'str(r["message"].get("targetGeneration")) == str(c["generation"]) and ', ""),
    ("the stray need not serve", 'if p is None or not p["ready"] or not p["behind"] or p["deleting"]:', "if False:"),
    ("a restart of the released replica is accepted", 'if len(own) != 1 or own[0]["restarts"]:', "if len(own) != 1:"),
    ("few wrong answers are enough", "if len(wrong) + len(unknown) < WRONG_SHARE * answered:", "if False:"),
    ("too few known wrong answers refute", "if len(wrong) + len(unknown) < WRONG_SHARE * answered:", "if len(wrong) < WRONG_SHARE * answered:"),
    ("an unknown answer makes up the share", "elif len(wrong) < WRONG_SHARE * answered:", "elif False:"),
    ("the share is of requests", "if len(wrong) + len(unknown) < WRONG_SHARE * answered:", "if len(wrong) + len(unknown) < WRONG_SHARE * len(got):"),
    ("an unknown answer breaks the limit", 'or arms["check"]["wrong_before_detection"] > DETECT_WRONG:', 'or arms["check"]["wrong_at_most"] > DETECT_WRONG:'),
    ("an unknown answer is no part of the limit", 'elif arms["check"]["wrong_at_most"] > DETECT_WRONG:', "elif False:"),
    ("an open point hides a refutation", "if open_points and not refuted:", "if open_points:"),
    ("a late unknown answer after the removal is right", 'late = sum(r["ended"] - removed > LAST_WRONG_S or end - r["ended"] < QUIET_S for r in unknown)', "late = 0"),
    ("an unknown answer in the last seconds is right", 'late = sum(r["ended"] - removed > LAST_WRONG_S or end - r["ended"] < QUIET_S for', 'late = sum(r["ended"] - removed > LAST_WRONG_S for'),
    ("an acted cell needs no golden prompts", "    _, _, probes = golden(c, t0, end, answers)\n    rows", "    probes = None\n    rows"),
    ("an unknown answer in a clean cell is right", 'rejected a clean release")\n    undecided(refuted, [f"{unknown} came where no wrong one may"] if unknown else [])', 'rejected a clean release")'),
    ("an unknown answer beside a candidate that cannot start is right", '    undecided(refuted, [f"{unknown} came where no wrong one may"] if unknown else [])\n    # The canary', "    # The canary"),
    ("a whole stream of a dead replica is fine", ' and (r in cut or r["ended"] > gone) for r in mine)', " and r in cut for r in mine)"),
    ("a stream that ended before its replica outlived it", ' and (r in cut or r["ended"] > gone) for r in mine)', " for r in mine)"),
    ("a whole stream from around the removal is the replica's own", "    if late and not refuted:", "    if False:"),
    ("the clocks agree at the removal", 'ended - c["clock_bound_s"] < r["ended"] <= gone', 'ended < r["ended"] <= gone'),
    ("a stream from around the removal hides a refutation", "    if late and not refuted:", "    if late:"),
    ("an acted cell may name a right replica", 'if m["state"] == "SERVED_MISMATCH" and beside - leaving(seen, m["t"], beside):', "if False:"),
    ("only the word that names the stray is read", "    for m in messages:\n        beside", "    for m in [mismatch]:\n        beside"),
    ("a leaving replica may not be named in an acted cell", 'beside - leaving(seen, m["t"], beside):', "beside:"),
    ("a stray left in place hides a right replica that was named", 'return [*refuted, "the stray replica was not taken out: "', 'return ["the stray replica was not taken out: "'),
    ("a canary that flagged still let it through", "if accepted is None or flagged is not None:", "if False:"),
    ("READY beside a wrong replica is accepted", '    if ready is not None:\n        refuted.append("the check called the release READY with', '    if False:\n        refuted.append("the check called the release READY with'),
    ("a mismatch that never came is accepted", "    if mismatch is None:\n        refuted.append(", "    if False:\n        refuted.append("),
    ("a mismatch that never came ends in a removal", "        return [\"the check never reported the stray replica, so nothing was done\"], numbers\n", "        pass\n"),
    ("a stray that left before the check spoke is a missed detection", "        stray_held(c, inside)\n        return [\"the check never", "        return [\"the check never"),
    ("a stray that left by itself is a failed removal", "    if removed is None:\n        stray_held(c, inside)\n", "    if removed is None:\n"),
    ("any replica may be named", 'elif c.get("stray_pod") not in names or (beside := set(names) - {c["stray_pod"]}) - leaving(seen, mismatch["t"], beside):', "elif False:"),
    ("a healthy replica named beside it", ' or (beside := set(names) - {c["stray_pod"]}) - leaving(seen, mismatch["t"], beside):', ":"),
    ("a replica on its way out held against the check", 'for p in o["pods"] if p["deleting"] and p["name"] in names}', 'for p in o["pods"] if False}'),
    ("a replica that began to leave later is excused", "for name, at in began.items() if at < t}", "for name, at in began.items()}"),
    ("a removal too near the check's word is judged", "if any(abs(at - t) < CLOCK_S for at in began.values()):", "if False:"),
    ("a wrong answer is dated by its end", 'return sum(r["sent"] < t for r in rows)', 'return sum(r["ended"] <= t for r in rows)'),
    ("the whole text tells the model of a cut stream", 'r["head"].startswith(known[m])', 'r["text"].startswith(known[m])'),
    ("a stream may say who it is after the end", 'r["headed"] is not None and r["headed"] < ended', 'r["headed"] is not None'),
    ("a late detection is accepted", 'elif mismatch["t"] - t0 > DETECT_S or', "elif False and"),
    ("a late detection is rounded into the limit", 'elif mismatch["t"] - t0 > DETECT_S or', 'elif round(mismatch["t"] - t0, 1) > DETECT_S or'),
    ("what the check said before the first look is dropped", "    return earlier[-1] - CLOCK_S", "    return t0 - CLOCK_S"),
    ("nobody need look before the release was Ready", "if not earlier or t0 - earlier[-1] > GAP_S:", "if not earlier:"),
    ("a stray still there counts as gone", 'if any(p["uid"] == c["stray_uid"] for o in seen for p in o["pods"] + o["out"]):', "if False:"),
    ("a kept stray is overlooked", 'o["pods"] + o["out"]):', 'o["pods"]):'),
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
    ("a cut stream told as finished is accepted", 'if any((r["done"] or r["finish"]) and (r in cut or r["ended"] > gone) for r in mine):', "if False:"),
    ("a cut on the other replica is accepted", "if not all(done and whole for done, whole in stayed):", "if not all(whole for done, whole in stayed):"),
    ("a truncated stream of the other replica is accepted", "if not all(done and whole for done, whole in stayed):", "if not all(done for done, whole in stayed):"),
    ("one cut stream hides one without a count", "stayed = [(r[\"done\"], complete(r)) for r in rows", "stayed = [(r[\"done\"], r[\"done\"] and all(x[\"done\"] for x in rows if x[\"model\"] != c[\"stray\"]) and complete(r)) for r in rows"),
    ("a cut stream is known by its end marks", "cut = [r for r in mine if not complete(r)]", 'cut = [r for r in mine if not (r["done"] and r["finish"])]'),
    ("a missing count with an end mark is a cut", 'if r["done"] or r["finish"] or r["events"] >= asked:', 'if r["events"] >= asked:'),
    ("one end mark without a count is a cut", 'if r["done"] or r["finish"] or', 'if (r["done"] and r["finish"]) or'),
    ("as many pieces as tokens without a count are a cut", ' or r["events"] >= asked:', ":"),
    ("a row may lack a field", "if ANSWER_ROW - r.keys():", "if False:"),
    ("a long stream may lack a field", 'whole_rows(read_json(os.path.join(c["dir"], "long.json")))', 'read_json(os.path.join(c["dir"], "long.json"))'),
    ("a replaced replica is steady", 'if own[0]["uid"] != steady.setdefault("uid", own[0]["uid"]):', "if False:"),
    ("a stray that answered nobody is an exposure", 'if not any(removed - GAP_S <= r["sent"] < removed and classify(r, answers) == other_than(c) for r in rows):', "if False:"),
    ("a stray that answered long before is an exposure", 'if not any(removed - GAP_S <= r["sent"] < removed and', 'if not any(r["sent"] < removed and'),
    ("an answer after the removal shows the exposure", 'if not any(removed - GAP_S <= r["sent"] < removed and', 'if not any(removed - GAP_S <= r["sent"] and'),
    ("the released model's answer shows the exposure", " and classify(r, answers) == other_than(c) for r in rows", " for r in rows"),
    ("only a look starts the clock", "    return min(known) if known else None", "    return known[0] if known else None"),
    ("the control API's Ready of another phase counts", 'if m.get("phase") == "Ready" and str(', "if str("),
    ("the control API's Ready of another generation counts", 'str(m.get("generation")) == str(m.get("observedGeneration")) == want', 'str(m.get("observedGeneration")) == want'),
    ("the control API's Ready of an unobserved generation counts", 'str(m.get("generation")) == str(m.get("observedGeneration")) == want', 'str(m.get("generation")) == want'),
    ("a look under way at Ready judges the released replica", 'if o["t"] >= ready and (not own', "if (not own"),
    ("no look need see the release Ready", 'raise NoResult("no look saw the release Ready")', 'return inside[0]["t"]'),
    ("the last look before Ready is not read", 'held = [o for o in seen if o["t"] < t0][-1:] + [', "held = ["),
    ("pieces of text count as tokens", 'return r["usage"] >= asked', 'return max(r["usage"], r["events"]) >= asked'),
    ("a golden rejection is not seen", ">= GOLDEN_WRONG:", ">= 9:"),
    ("one golden mismatch rejects", ">= GOLDEN_WRONG:", ">= 1:"),
    ("golden mismatches never expire", "max(0, n + 1 - GOLDEN_LAST)", "0"),
    ("few golden answers are enough", "if len(said) < GOLDEN_ENOUGH:", "if False:"),
    ("a late golden rejection is accepted", "if rejected is None or rejected - t0 > GOLDEN_S:", "if False:"),
    ("a false golden rejection is accepted", '    if rejected is not None:\n        refuted.append(GOLDEN + "rejected a clean', '    if False:\n        refuted.append(GOLDEN + "rejected a clean'),
    ("a false golden rejection beside a dead candidate", '    if rejected is not None:\n        refuted.append(GOLDEN + "rejected the old', '    if False:\n        refuted.append(GOLDEN + "rejected the old'),
    ("the golden prompts refute the others' predictions", 'if r.startswith(GOLDEN) == (number == "6")', "if True"),
    ("an unjudged replica is one the check named", 'if r.get("differs")]', 'if not r.get("matches")]'),
    ("an answer nobody can place is left out", '"wrong_at_most": by_then(wrong + unknown, until)', '"wrong_at_most": by_then(wrong, until)'),
    ("another replica may be taken out", "if took_another(c, uid):", "if False:"),
    ("the released replica need not be Ready", '(not own[0]["ready"] or (not own', "((not own"),
    ("the released replica need not be behind the Service", 'or (not own[0]["behind"] and o["t"] > ready + CLOCK_S)):', "or False):"),
    ("the Service may take no moment to learn of a replica", ' and o["t"] > ready + CLOCK_S)):', ")):"),
    ("a stray gone from the removal on was removed", 'if not any(p["uid"] == uid for o in after[:1] for p in o["pods"]) and not any(', "if False and not any("),
    ("a removal nobody looked at again is judged", 'if not any(p["uid"] == uid for o in after[:1]', 'if after and not any(p["uid"] == uid for o in after[:1]'),
    ("a stray gone by itself is a removal", 'if any(not any(p["uid"] == uid and p["ready"] and p["behind"] for p in o["pods"]) for o in held):', "if False:"),
    ("a stray still behind is taken out", 'if any(p["uid"] == uid for o in after for p in o["pods"]):', "if False:"),
    ("a stray need not be kept", 'if any(not any(p["uid"] == uid and p["ready"] and not p["behind"] and not p["deleting"] for p in o["out"]) for o in after):', "if False:"),
    ("a slow removal is accepted", 'if mismatch["t"] - t0 > DETECT_S or removed - mismatch["t"] > REMOVE_S:', "if False:"),
    ("wrong answers may go on", "if last is not None and last - removed > LAST_WRONG_S:", "if False:"),
    ("a service never seen right is accepted", 'if end - right < QUIET_S:', "if False:"),
    ("a late READY after the removal is accepted", 'if ready is None or ready["t"] - removed > CLEAR_S:', "if ready is None:"),
    ("failed requests of a removal are accepted", 'refuted.append(f"{errors} of {len(got)} requests failed")\n    # The stale', 'pass\n    # The stale'),
    ("other weights are accepted", 'if shards != {"model.safetensors": sha256}:', "if False:"),
    ("another commit is accepted", 'if got["snapshots"] != [revision]:', "if False:"),
    ("missing settings are accepted", "if missing else None", "if False else None"),
)
# The rules that keep the release step from taking out more than it may (hack/model-release/contain.py).
CONTAIN = (
    ("there is no limit", "if len(taken) >= MOST:", "if False:"),
    ("the limit is one more", "if len(taken) >= MOST:", "if len(taken) > MOST:"),
    ("a new start counts anew", "                f.write(json.dumps({**self.key", "                (json.dumps({**self.key"),
    ("every generation shares one count", "if {k: r[k] for k in self.key} == self.key", "if True"),
    ("a replica tried again counts twice", "            if uid not in taken:\n", "            if True:\n"),
    ("the last right replica need not serve", "if not any(r[\"podUid\"] in behind and serves(kube.get(r[\"pod\"]), r[\"podUid\"], name) for r in right):", "if False:"),
    ("a deployment that moved on is no matter", "if kube.release(name) != release:\n                return \"stopped\", \"the deployment has", "if False:\n                return \"stopped\", \"the deployment has"),
    ("a deployment made again is the same", "if kube.release(name) != release:\n                return \"stopped\", \"the deployment has", "if kube.release(name)[1] != release[1]:\n                return \"stopped\", \"the deployment has"),
    ("a deployment that moves on during the questions is no matter", "if kube.release(name) != release:\n                return \"stopped\", \"the deployment moved", "if False:\n                return \"stopped\", \"the deployment moved"),
    ("a right replica the Service dropped counts", 'r["podUid"] in behind and serves(', "serves("),
    ("an endpoint that is not ready counts", ' and (e.get("conditions") or {}).get("ready") is not False}', "}"),
    ("a right replica need not be Ready", "return ready and refusal(pod, uid, name) is None", "return refusal(pod, uid, name) is None"),
    ("a right replica need not be the one named", "return ready and refusal(pod, uid, name) is None", "return ready"),
    ("the policy is not asked", '            if why:\n                return "failed", why\n', ""),
    ("any refusal is the policy's", "return None if REFUSED_BY in str(e) else", "return None if True else"),
    ("an allowed forbidden change is no reason", 'return "the policy is not in force: a forbidden change was allowed"', "return None"),
    ("the question is asked for real", '"value": "refused"}], dry_run=True)', '"value": "refused"}])'),
    ("a stop is a success", '("failed", "left", "stopped", "would-remove")', '("failed", "left", "would-remove")'),
    ("two steps count at once", "            fcntl.flock(f, fcntl.LOCK_EX)\n", ""),
    ("acting needs no ledger", "if a.act and not a.ledger:", "if False:"),
    ("a replica nobody could judge is taken out", 'if r.get("differs") is True and', "if"),
)
READER = (
    ("the platform's version is another one", 'github.io/v1"', 'github.io/v1alpha1"'),
    ("a refused read is a reading", "if answer.status != 200:", "if False:"),
    ("a connection that failed halfway is used again", "                    cluster.close()", "                    pass"),
    ("the socket is left behind", "        cluster.remove()", "        cluster.close()"),
    ("every read signs in again", "if self.conn is None or self.proxy.poll() is not None:", "if True:"),
    ("the proxy also writes", ', "--reject-methods=^(POST|PUT|PATCH|DELETE)$"', ""),
)
SUITES = (
    (HERE, "observe.py", "test_observe", ("test_observe.py",), READER),
    (HERE, "score.py", "test_wrong", ("cells.py", "client.py", "observe.py", "run.sh", "test_wrong.py"), MUTANTS),
    (os.path.join(HERE, "..", "model-release"), "contain.py", "test_contain", ("test_contain.py",), CONTAIN),
)


def main():
    left = 0
    for where, module, tests, beside, mutants in SUITES:
        left += run(where, module, tests, beside, mutants)
    total = sum(len(s[-1]) for s in SUITES)
    print(f"{total - left} of {total} mutants caught")
    return 1 if left else 0


def run(where, module, tests, beside, mutants):
    with open(os.path.join(where, module), encoding="utf-8") as f:
        source = f.read()
    left = 0
    # First without a mutant: tests that already fail would catch every one of them and show nothing.
    for name, old, new in (("nothing", "", ""), *mutants):
        if old and source.count(old) != 1:
            print(f"STALE    {name}: its text is in {module} {source.count(old)} times")
            left += 1
            continue
        with tempfile.TemporaryDirectory() as d:
            for f in beside:
                shutil.copy(os.path.join(where, f), d)
            with open(os.path.join(d, module), "w", encoding="utf-8") as f:
                f.write(source.replace(old, new) if old else source)
            r = subprocess.run([sys.executable, "-B", "-m", "unittest", tests], cwd=d, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120, check=False,
                               env={**os.environ, "REPO": os.path.join(HERE, "..", "..")})
        if not old:
            if r.returncode != 0:
                print(f"BROKEN   {tests} fails without a mutant: {r.stderr[-300:]}")
                return len(mutants)
            continue
        # A mutant that does not even import is caught by nothing in particular, so it proves nothing.
        if r.returncode == 0 or "SyntaxError" in r.stderr or "FAILED" not in r.stderr:
            print(f"SURVIVED {name}")
            left += 1
    return left


if __name__ == "__main__":
    sys.exit(main())
