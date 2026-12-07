"""The verdict of sglang#51541 GPU run 6, from the records runner.sh step 6 left in one sweep directory.

    verdict6.py SWEEP_DIR

Run 6 is run 5 on a decode pool B fits in (storage open-source/contributions/sglang/pure-swa-window-evicted/gpu-run6-request.md, commit d7e95ef5).
Its calibration runs the fix alone at 1,536, 2,048 and 3,072 tokens and keeps the smallest size where B finishes with 64 cached tokens.
Then three rounds at that size, each with e2e6-A<r> (the base, interval 1, no reference) and e2e6-B<r> (the fix, interval 1, with the round's
decode-radix-cache-off reference).
The reference rides on the fix because run 5's base stalled before it wrote B's prompt, so a reference tied to the base never ran.
With the decode radix cache off, the fix's radix_cache.py hunk is not on the reference's path.
The rule is the request's:
  VALID+      the base shows an allocator error, B output divergence, or a decode stall longer than 60 s with the window count below zero,
              in at least 2 of 3 cycles; the fix shows none, B hits 64 cached tokens, and the reference matches the fix's output.
  VALID-null  the base completes B with output equal to the reference and no stall, in 3 of 3, and the fix is clean in 3 of 3.
  incomplete  B is not admitted under the fix even at 3,072, or a round's reference does not run, or a cycle did not run.
Anything else is printed as what it is: fix-not-clean or mixed.
A stall is a stretch longer than STALL_S without a decode "Decode batch" line, read from the workload's start on (see batch_gaps);
the window count is the one the batch line before it printed.
Gaps over RECORD_S are printed for the record and judge nothing.
"""

import datetime
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import verdict as v  # noqa: E402

ROUNDS = 3
POOLS = (1536, 2048, 3072)
FIX_CACHED = 64
STALL_S = 60
RECORD_S = 30
# The request names allocator errors; run 5's fault pattern is kept and the allocator's own failure words are added.
ALLOC = re.compile(
    r"AssertionError|StateCheckError|double free|Traceback|out of memory|OutOfMemory|[Aa]llocation (failed|error)"
    r"|alloc(ate)? failed|CUDA error|illegal memory access|device-side assert"
)
STAMP = re.compile(r"^\[(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)")
DISCONNECT = re.compile(r"Request is disconnected from the client side")


def scan(cdir, st, name):
    off = v.offset_of(cdir, st, name)
    if off is None:
        return None
    path = f"{cdir}/{name}.log"
    return {"leak": v.lines(path, v.LEAK, off), "fault": v.lines(path, ALLOC, off)}


def batch_gaps(cdir, st):
    """(seconds without decode progress, window count, batch line's time) for every decode batch line, or None without a log.

    A batch line's gap runs to the next batch line, because request bookkeeping lines in the same second are not decode progress.
    After the last batch line the gap counts only when the workload did not finish (e2e_rc is not 0), since a finished workload leaves
    the server idle on purpose; it then runs to the first client disconnect the workload's timeout caused, else to the stop mark.
    """
    off = v.offset_of(cdir, st, "decode")
    text = v.log_text(f"{cdir}/decode.log", off) if off is not None else None
    if text is None:
        return None
    stamped = []
    for x in text.splitlines():
        m = STAMP.match(x)
        if m:
            stamped.append((datetime.datetime.strptime(m.group(1), "%Y-%m-%d %H:%M:%S").replace(tzinfo=datetime.timezone.utc), x))
    batches = [(t, int(m.group(1))) for t, x in stamped if (m := v.DECODE_BATCH.search(x))]
    out = [((n[0] - t).total_seconds(), w, t.strftime("%H:%M:%S")) for (t, w), n in zip(batches, batches[1:])]
    if batches and st.get("e2e_rc") != "0":
        t, w = batches[-1]
        end = next((u for u, x in stamped if u >= t and DISCONNECT.search(x)), None)
        stop = st.get("decode_stop_epoch", "")
        if end is None and stop.isdigit():
            end = datetime.datetime.fromtimestamp(int(stop), datetime.timezone.utc)
        if end is not None:
            out.append(((end - t).total_seconds(), w, t.strftime("%H:%M:%S")))
    return out


def cycle(sweep, name, arm, with_ref):
    cdir = os.path.join(sweep, name)
    if not os.path.isdir(cdir):
        return {"name": name, "ran": False}
    need = ["decode", "decode-ref"] if with_ref else ["decode"]
    bad, st = v.identity(cdir, arm, need)
    a, b = v.load(f"{cdir}/run/a.json"), v.load(f"{cdir}/run/b.json")
    rec = {"name": name, "ran": True, "arm": arm, "identity": bad, "st": st, "cdir": cdir,
           "transport": st.get("transport"), "decode_pool": st.get("decode_pool_actual"), "e2e_rc": st.get("e2e_rc"),
           "a": v.ids(a), "b": v.ids(b), "b_prompt": v.load(f"{cdir}/run/b-prompt.json"),
           "b_lp": (b or {}).get("output_logprobs"), "b_cached": (b or {}).get("cached_tokens"),
           "b_prefill_cached": (b or {}).get("prefill_cached_tokens"),
           "b_error": (b or {}).get("decode_error") or (b or {}).get("prefill_error")}
    rec["b_complete"] = v.whole(b, v.B_NEW, False) and not rec["b_error"]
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
    g = batch_gaps(cdir, st) or []
    rec["window_min"] = min((x[1] for x in g), default=None)
    rec["stalls_neg"] = [x for x in g if x[0] > STALL_S and x[1] < 0]
    rec["gaps_30"] = [x for x in g if x[0] > RECORD_S]
    if with_ref:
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
    """Each cycle of one round, set against that round's reference, which the fix cycle carries."""
    A, B = rnd["A"], rnd["B"]
    ref = B if B.get("ran") and B.get("ref_ok") else None
    out = {}
    for c in (A, B):
        if not c.get("ran"):
            out[c["name"]] = ("not-run", "")
            continue
        if c["identity"]:
            out[c["name"]] = ("void-identity", "; ".join(c["identity"]))
            continue
        # A failed reference voids only the reference, so the fix cycle that carried it is still read for its own decode server.
        if c["infra"] and not (c["arm"] == "B" and all("ref" in x for x in c["infra"]) and not c["decode_fault"]):
            out[c["name"]] = ("void-infrastructure", "; ".join(c["infra"]))
            continue
        faulted = c["decode_fault"] > 0
        stalled = bool(c["stalls_neg"])
        if ref is None:
            # The request calls a round without its reference incomplete; what the base showed is still printed.
            seen = [w for w, on in (("alloc-error", faulted), ("stall", stalled)) if on]
            out[c["name"]] = ("void-no-reference", "the round's reference did not complete" + (f"; shows {' '.join(seen)}" if seen else ""))
            continue
        same_prompt = c["b_prompt"] == B["b_prompt"]
        diverged = same_prompt and c["b_complete"] and c["e2e_rc"] == "0" and c["b"] != ref["ref_b"]
        c["first_diff"] = v.first_diff(c["b"], ref["ref_b"])
        c["lp_diff"] = max_lp_diff(c["b_lp"], ref["ref_lp"])
        if c["arm"] == "A":
            if faulted or diverged or stalled:
                out[c["name"]] = ("shows", " ".join(w for w, on in (("alloc-error", faulted), ("divergence", diverged), ("stall", stalled)) if on))
            elif c["b_prompt"] is not None and not same_prompt:
                out[c["name"]] = ("void-prompt-differs", "B's prompt is not the one the round's reference answered")
            elif not c["b_complete"] or c["e2e_rc"] != "0":
                out[c["name"]] = ("void-incomplete", f"e2e_rc={c['e2e_rc']} b_complete={c['b_complete']} error={c['b_error']}")
            else:
                out[c["name"]] = ("no-divergence", "")
        else:
            why = []
            if faulted:
                why.append(f"{c['decode_fault']} fault line(s)")
            if stalled:
                why.append(f"stall over {STALL_S} s with the window count below zero")
            if not c["b_complete"] or c["e2e_rc"] != "0":
                why.append(f"incomplete (e2e_rc={c['e2e_rc']})")
            elif c["b"] != ref["ref_b"]:
                why.append(f"B differs from the reference at token {c['first_diff']}")
            if c["b_cached"] != FIX_CACHED:
                why.append(f"B cached {c['b_cached']}, not {FIX_CACHED}")
            out[c["name"]] = ("not-clean" if why else "clean", "; ".join(why))
    return out


def show(c):
    print(f"  transport={c['transport']} decode_pool={c['decode_pool']} e2e_rc={c['e2e_rc']} A tokens={len(c['a'] or [])}"
          f" B complete={c['b_complete']} B decode cached_tokens={c['b_cached']} B prefill cached_tokens={c['b_prefill_cached']}")
    print(f"  decode pool-check lines={c['decode_leak']} decode fault lines={c['decode_fault']} lowest window token count={c['window_min']}")
    for s in c["gaps_30"]:
        print(f"  gap over {RECORD_S} s: {s[0]:.0f} s after the {s[2]} batch line, window count {s[1]}")
    for x in (c["logs"].get("decode") or {}).get("fault", [])[:8]:
        print(f"    decode fault: {x[:300]}")


def verdict_of(base, fix):
    shows = sum(x == "shows" for x in base)
    null = sum(x == "no-divergence" for x in base)
    clean = sum(x == "clean" for x in fix)
    if shows >= 2 and clean == ROUNDS:
        return "VALID+", shows, clean
    if null == ROUNDS and clean == ROUNDS:
        return "VALID-null", shows, clean
    if any(x.startswith("void") or x == "not-run" for x in base + fix):
        return "incomplete", shows, clean
    if clean != ROUNDS:
        return "fix-not-clean", shows, clean
    return "mixed", shows, clean


def main():
    sweep = sys.argv[1]
    for p in POOLS:
        c = cycle(sweep, f"cal6-B-{p}", "B", False)
        if c.get("ran"):
            print(f"cal6-B-{p}: identity={'ok' if not c['identity'] else '; '.join(c['identity'])}")
            show(c)
    chosen = None
    path = os.path.join(sweep, "calibration.txt")
    if os.path.exists(path):
        val = open(path).read().strip().removeprefix("pool=")
        chosen = int(val) if val.isdigit() else None
    print(f"calibration: {chosen if chosen else 'no size up to 3072 admitted B'}")
    if chosen is None:
        print("verdict=incomplete")
        return
    rounds = [{"A": cycle(sweep, f"e2e6-A{r}", "A", False), "B": cycle(sweep, f"e2e6-B{r}", "B", True)} for r in range(1, ROUNDS + 1)]
    verdicts = {}
    for rnd in rounds:
        j = judge(rnd)
        verdicts.update(j)
        for c in (rnd["A"], rnd["B"]):
            res, why = j[c["name"]]
            print(f"{c['name']}: {res}{' (' + why + ')' if why else ''}")
            if not c.get("ran"):
                continue
            show(c)
            if "first_diff" in c:
                print(f"  B vs the round's reference: first differing token {c['first_diff']}, max |logprob diff| {c.get('lp_diff')}")
            if c["arm"] == "B":
                print(f"  reference: ok={c['ref_ok']} rc={c['ref_rc']} B cached_tokens={c.get('ref_b_cached')}"
                      f" A==A-ref={c['a'] is not None and c['a'] == c.get('ref_a')}")
            if c["infra"]:
                print(f"  infrastructure: {'; '.join(c['infra'])}")
    base = [verdicts[f"e2e6-A{r}"][0] for r in range(1, ROUNDS + 1)]
    fix = [verdicts[f"e2e6-B{r}"][0] for r in range(1, ROUNDS + 1)]
    verdict, shows, clean = verdict_of(base, fix)
    print(f"base cycles: {base}")
    print(f"fix cycles: {fix}")
    print(f"base shows an allocator error, divergence or negative-window stall in {shows} of {ROUNDS}; fix clean in {clean} of {ROUNDS}")
    print(f"verdict={verdict}")


if __name__ == "__main__":
    main()
