"""The verdict of sglang#51541 GPU run 5, from the records runner.sh step 5 left in one sweep directory.

    verdict5.py SWEEP_DIR

Run 5 is three rounds on a shrunk decode pool with run 4's prompts.
Each round has e2e5-A<r> (the base, interval 1, with the round's reference pair, decode radix cache off) and e2e5-B<r> (the fix, interval 1, no reference of its own).
The rule is the run 5 request's (storage open-source/contributions/sglang/pure-swa-window-evicted/gpu-run5-request-draft.md):
  VALID+      the base shows an allocation error or B output divergence in at least 2 of 3 cycles,
              the fix shows none and B hits 64 cached tokens, and the reference matches the fix's output.
  VALID-null  no divergence and no allocation error on the base.
Anything else is printed as what it is: mixed, fix-not-clean, or incomplete when a round did not finish.
An allocation error is a fault line on the base's decode server after its workload began: an assertion, a traceback, a double free,
an out-of-memory or allocation failure, or a CUDA fault.
SGLang's idle pool check ("pool memory leak detected") is counted and printed beside it, and is not counted as an allocation error,
since run 3 and run 4 already showed it on the base.
"""

import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import verdict as v  # noqa: E402

ROUNDS = 3
FIX_CACHED = 64
ALLOC = re.compile(
    r"AssertionError|StateCheckError|double free|Traceback|out of memory|OutOfMemory|[Aa]llocation (failed|error)"
    r"|alloc(ate)? failed|CUDA error|illegal memory access|device-side assert"
)


def scan(cdir, st, name):
    off = v.offset_of(cdir, st, name)
    if off is None:
        return None
    path = f"{cdir}/{name}.log"
    return {"leak": v.lines(path, v.LEAK, off), "fault": v.lines(path, ALLOC, off)}


def window_min(cdir, st):
    """The lowest window-token count SGLang's decode batch lines logged after the workload began, or None."""
    off = v.offset_of(cdir, st, "decode")
    if off is None:
        return None
    vals = [int(m.group(1)) for x in v.lines(f"{cdir}/decode.log", v.DECODE_BATCH, off) if (m := v.DECODE_BATCH.search(x))]
    return min(vals) if vals else None


def cycle(sweep, arm, r):
    cdir = os.path.join(sweep, f"e2e5-{arm}{r}")
    if not os.path.isdir(cdir):
        return {"name": f"e2e5-{arm}{r}", "ran": False}
    need = ["decode", "decode-ref"] if arm == "A" else ["decode"]
    bad, st = v.identity(cdir, arm, need)
    a, b = v.load(f"{cdir}/run/a.json"), v.load(f"{cdir}/run/b.json")
    rec = {"name": f"e2e5-{arm}{r}", "ran": True, "arm": arm, "identity": bad, "st": st, "cdir": cdir,
           "transport": st.get("transport"), "decode_pool": st.get("decode_pool_actual"), "e2e_rc": st.get("e2e_rc"),
           "a": v.ids(a), "b": v.ids(b), "b_prompt": v.load(f"{cdir}/run/b-prompt.json"),
           "b_lp": (b or {}).get("output_logprobs"), "b_cached": (b or {}).get("cached_tokens"),
           "b_prefill_cached": (b or {}).get("prefill_cached_tokens"),
           "b_error": (b or {}).get("decode_error") or (b or {}).get("prefill_error")}
    rec["b_complete"] = v.whole(b, v.B_NEW, False) and not rec["b_error"]
    rec["a_complete"] = v.whole(a, v.A_NEW, False)
    logs = {n: scan(cdir, st, n) for n in ("decode", "prefill", "decode-ref", "prefill-ref")}
    rec["logs"] = logs
    rec["infra"] = []
    if logs["decode"] is None:
        rec["infra"].append("the decode log or its workload offset is missing")
    if logs["prefill"] is None:
        rec["infra"].append("the prefill log or its workload offset is missing")
    elif logs["prefill"]["fault"] or logs["prefill"]["leak"]:
        rec["infra"].append(f"prefill logged {len(logs['prefill']['leak'])} pool-check and {len(logs['prefill']['fault'])} fault line(s)")
    rec["decode_leak"] = len((logs["decode"] or {}).get("leak", []))
    rec["decode_fault"] = len((logs["decode"] or {}).get("fault", []))
    rec["window_min"] = window_min(cdir, st)
    if arm == "A":
        ra, rb = v.load(f"{cdir}/ref/a-ref.json"), v.load(f"{cdir}/ref/b-ref.json")
        rec["ref_a"], rec["ref_b"], rec["ref_lp"] = v.ids(ra), v.ids(rb), (rb or {}).get("output_logprobs")
        rec["ref_b_cached"] = (rb or {}).get("cached_tokens")
        rec["ref_rc"] = st.get("ref_rc")
        rec["ref_ok"] = v.whole(rb, v.B_NEW, False) and v.whole(ra, v.A_NEW, False) and rec["ref_rc"] == "0"
        for n in ("decode-ref", "prefill-ref"):
            if logs[n] is None:
                rec["ref_ok"] = False
                rec["infra"].append(f"{n}'s log or its workload offset is missing")
            elif logs[n]["fault"] or logs[n]["leak"]:
                rec["ref_ok"] = False
                rec["infra"].append(f"{n} logged {len(logs[n]['leak'])} pool-check and {len(logs[n]['fault'])} fault line(s)")
    return rec


def max_lp_diff(x, y):
    if not x or not y or len(x) != len(y) or None in x + y:
        return None
    return max(abs(p - q) for p, q in zip(x, y))


def judge(rnd):
    """Each cycle of one round, set against that round's reference."""
    A, B = rnd["A"], rnd["B"]
    ref = A if A.get("ran") and A.get("ref_ok") else None
    out = {}
    for c in (A, B):
        if not c.get("ran"):
            out[c["name"]] = ("not-run", "")
            continue
        if c["identity"]:
            out[c["name"]] = ("void-identity", "; ".join(c["identity"]))
            continue
        if c["infra"] and not (c["arm"] == "A" and all("ref" in x for x in c["infra"]) and not c["decode_fault"]):
            out[c["name"]] = ("void-infrastructure", "; ".join(c["infra"]))
            continue
        faulted = c["decode_fault"] > 0
        if ref is None:
            # Without a reference only a fault on the decode server under test can be read.
            out[c["name"]] = ("shows-alloc-error" if faulted else "void-no-reference", "the round's reference did not complete")
            continue
        if c["b_prompt"] != A["b_prompt"]:
            out[c["name"]] = ("void-prompt-differs", "B's prompt is not the one the round's reference answered")
            continue
        diverged = c["b_complete"] and c["e2e_rc"] == "0" and c["b"] != ref["ref_b"]
        c["first_diff"] = v.first_diff(c["b"], ref["ref_b"])
        c["lp_diff"] = max_lp_diff(c["b_lp"], ref["ref_lp"])
        if c["arm"] == "A":
            if faulted or diverged:
                out[c["name"]] = ("shows", ("alloc-error " if faulted else "") + ("divergence" if diverged else ""))
            elif not c["b_complete"] or c["e2e_rc"] != "0":
                out[c["name"]] = ("void-incomplete", f"e2e_rc={c['e2e_rc']} b_complete={c['b_complete']} error={c['b_error']}")
            else:
                out[c["name"]] = ("no-divergence", "")
        else:
            clean = (not faulted and c["b_complete"] and c["e2e_rc"] == "0" and c["b"] == ref["ref_b"] and c["b_cached"] == FIX_CACHED)
            why = []
            if faulted:
                why.append(f"{c['decode_fault']} fault line(s)")
            if not c["b_complete"] or c["e2e_rc"] != "0":
                why.append(f"incomplete (e2e_rc={c['e2e_rc']})")
            elif c["b"] != ref["ref_b"]:
                why.append(f"B differs from the reference at token {c['first_diff']}")
            if c["b_cached"] != FIX_CACHED:
                why.append(f"B cached {c['b_cached']}, not {FIX_CACHED}")
            out[c["name"]] = ("clean" if clean else "not-clean", "; ".join(why))
    return out


def main():
    sweep = sys.argv[1]
    rounds = [{"A": cycle(sweep, "A", r), "B": cycle(sweep, "B", r)} for r in range(1, ROUNDS + 1)]
    verdicts = {}
    for i, rnd in enumerate(rounds, 1):
        j = judge(rnd)
        verdicts.update(j)
        for c in (rnd["A"], rnd["B"]):
            name = c["name"]
            res, why = j[name]
            print(f"{name}: {res}{' (' + why + ')' if why else ''}")
            if not c.get("ran"):
                continue
            print(f"  transport={c['transport']} decode_pool={c['decode_pool']} e2e_rc={c['e2e_rc']} A tokens={len(c['a'] or [])}"
                  f" B complete={c['b_complete']} B decode cached_tokens={c['b_cached']} B prefill cached_tokens={c['b_prefill_cached']}")
            print(f"  decode pool-check lines={c['decode_leak']} decode fault lines={c['decode_fault']} lowest window token count={c['window_min']}")
            if "first_diff" in c:
                print(f"  B vs the round's reference: first differing token {c['first_diff']}, max |logprob diff| {c.get('lp_diff')}")
            for x in (c["logs"].get("decode") or {}).get("fault", [])[:8]:
                print(f"    decode fault: {x[:300]}")
            if c["arm"] == "A":
                print(f"  reference: ok={c['ref_ok']} rc={c['ref_rc']} B cached_tokens={c.get('ref_b_cached')} distinct B tokens={len(set(c.get('ref_b') or []))}"
                      f" A==A-ref={c['a'] == c.get('ref_a') and c['a'] is not None}")
            if c["infra"]:
                print(f"  infrastructure: {'; '.join(c['infra'])}")
    base = [verdicts[f"e2e5-A{r}"][0] for r in range(1, ROUNDS + 1)]
    fix = [verdicts[f"e2e5-B{r}"][0] for r in range(1, ROUNDS + 1)]
    shows = sum(x in ("shows", "shows-alloc-error") for x in base)
    null = sum(x == "no-divergence" for x in base)
    clean = sum(x == "clean" for x in fix)
    print(f"base cycles: {base}")
    print(f"fix cycles: {fix}")
    print(f"base shows an allocation error or divergence in {shows} of {ROUNDS}; fix clean (no fault, matches the reference, 64 cached) in {clean} of {ROUNDS}")
    if shows >= 2 and clean == ROUNDS:
        verdict = "VALID+"
    elif null == ROUNDS and clean == ROUNDS:
        verdict = "VALID-null"
    elif any(x.startswith("void") or x == "not-run" for x in base + fix):
        verdict = "incomplete"
    elif clean != ROUNDS:
        verdict = "fix-not-clean"
    else:
        verdict = "mixed"
    print(f"verdict={verdict}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
