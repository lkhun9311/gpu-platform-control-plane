"""The verdict of hack/sglang-51541-session.sh run 4, step 0 or step 0b, from the records the cycles left in one run directory.

    verdict.py RUN_DIR 0     step 0: E2E A and C on 4,096 tokens, nine perf cycles
    verdict.py RUN_DIR 0b    step 0b: E2E A and C on 24,576 tokens, one stall check of C on 4,096, no perf cycle
    verdict.py RUN_DIR 0c    step 0c: 0b's E2E A and C with a prose A and B, the reference gated before any comparison
    verdict.py RUN_DIR 0c-smoke    step 0c's smoke: the reference for B alone, and whether it passes the gate
    verdict.py RUN_DIR 0d    step 0d: step 0c with B cut from A's own prompt at its third paragraph (prompt set natural-prefix)
    verdict.py RUN_DIR 0d-smoke    step 0d's smoke, which also prints the reference in full

Step 0b's part and step 0c's are at the end (main_0b, main_0c); everything above them is step 0's and is shared where they agree.

Run 4 has three arms: A is the base with decode eviction interval 1, B the fix with interval 1, C the fix with an interval so large that decode never retires a window row.
It prints the E2E result of A and C, the overall E2E verdict, every perf cycle with its per-request transfer fields, each arm's summary, and three answers.
  q0: is B's TTFT p50 above A's, as run 3 found?
  q1: does B's extra TTFT track the tokens the prefill sent, and does the prefill's measured transfer time account for it?
  q2: does C recover it, and at what decode KV cost?
Each answer is yes, partly, no or inconclusive, with the numbers it rests on; none of them names a cause the fields do not measure.
It exits 0 only when the run is complete: E2E "confirmed" (A shows the bug, C is clean), three valid perf cycles per arm on one decode pool, and the per-request transfer fields whole in every one.
An inconclusive answer does not make the run incomplete, since "the data cannot tell" is a result.
"confirmed" means: both E2E cycles ran on their own commit's tree, both references completed on servers that logged no fault and agree, A shows the bug, and C is clean.
A shows the bug when its complete B differs from the reference after a workload that completed, or when its decode server's pool check or an assertion fired during the workload.
C is clean when its workload completed, its B is complete and equal to the reference, and its decode server logged neither.
Logs are read whole, from the point each server's workload began, so startup messages count for no arm.
"""

import glob
import json
import math
import os
import re
import statistics
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
RC_PATH = "python/sglang/srt/mem_cache/radix_cache.py"
OVERLAY_FILES = {"before": 22, "after": 23}
FIX_LINES = {"before": "0", "after": "1"}
A_NEW, B_NEW = 400, 64
PERF_REQUESTS = 24 * 3
PERF_NEW = 160
# Each arm's tree and its decode server's eviction interval, as hack/sglang-51541/runner.sh runs them.
C_EVICTION_INTERVAL = 1000000000
ARMS = {"A": ("before", 1), "B": ("after", 1), "C": ("after", C_EVICTION_INTERVAL)}
E2E_ARMS = ["A", "C"]
PERF_ORDER = ["A", "B", "C", "C", "A", "B", "B", "C", "A"]
PER_ARM = 3
LEAK = re.compile(r"memory leak detected|Mem Leak Detected|pool-bytes memory leak")
FAULT = re.compile(r"AssertionError|StateCheckError|double free|Traceback")
# SGLang's per-request line with --enable-request-time-stats-logging (schedule_batch.py log_time_stats).
REQ_STATS = re.compile(
    r"ReqTimeStats\(rid=[^,]*, bootstrap_room=(\d+), input_len=(\d+), cached_input_len=(\d+), output_len=(\d+), attempts=\d+, type=(\w+)\): (.*)$"
)
# SGLang's decode batch line, every 40 decode steps by default (decode_log_interval).
DECODE_BATCH = re.compile(r"Decode batch, .*#window_\d+ token: (-?\d+), window_\d+ token usage: (-?[0-9.]+)")
# The share of the extra mean TTFT that the prefill's measured transfer time must reach before q1 says yes.
ACCOUNTS = 0.5
# Below this share a rise in transfer time is read as none, so rounding in SGLang's logged MB and GB/s cannot pass for an account.
NEGLIGIBLE = 0.1
CAVEAT = ("C differs from B in one setting, which changes both what decode keeps and how often its scheduler retires window rows;"
          " C bounds what keeping the window could give back and does not by itself say which of the two moved TTFT.")


def blob_of(state):
    """The radix_cache.py blob the state's manifest names."""
    for line in open(os.path.join(HERE, f"tree-{state}.txt")):
        meta, path = line.rstrip("\n").split("\t", 1)
        if path == RC_PATH:
            return meta.split()[2]
    return None


def kv(path):
    out = {}
    try:
        for line in open(path):
            k, _, v = line.rstrip("\n").partition("=")
            out[k] = v
    except OSError:
        pass
    return out


def load(path):
    try:
        with open(path) as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return None


def ids(rec):
    if not isinstance(rec, dict):
        return None
    return rec.get("output_ids") or rec.get("logprob_ids")


def log_text(path, offset=0):
    """A whole log from byte OFFSET on, or None when it cannot be read."""
    try:
        with open(path, "rb") as fh:
            fh.seek(offset)
            return fh.read().decode(errors="replace")
    except OSError:
        return None


def lines(path, pattern, offset=0):
    """The lines of a whole log, from byte OFFSET on, that match PATTERN."""
    text = log_text(path, offset)
    if text is None:
        return []
    return [x for x in text.splitlines() if pattern.search(x)]


def offset_of(cdir, st, name):
    off = st.get(f"{name}_log_offset")
    if not off or not off.isdigit() or not os.path.exists(f"{cdir}/{name}.log"):
        return None
    return int(off)


def log_scan(cdir, st, name):
    """Pool-check and fault lines of one server's log after its workload began, or None when the log or its offset is missing."""
    off = offset_of(cdir, st, name)
    if off is None:
        return None
    path = f"{cdir}/{name}.log"
    return {"leak": lines(path, LEAK, off), "fault": lines(path, FAULT, off)}


def cycle_names(step="0"):
    if step == "0b":
        return [f"e2e-{a}" for a in E2E_ARMS] + ["stall-C"]
    if step in ("0c", "0d"):
        return [f"e2e-{a}" for a in E2E_ARMS]
    return [f"e2e-{a}" for a in E2E_ARMS] + [f"perf{n}-{a}" for n, a in enumerate(PERF_ORDER, 1)]


def inventory(run, step="0"):
    """Each cycle's compiled extensions as the imported-files check set them apart: cycle -> {path under the checkout: set of sha256}.

    A cycle whose check left no count line is left out, since its own identity check already voids it as unread.
    """
    inv = {}
    for name in cycle_names(step):
        try:
            with open(os.path.join(run, name, "loaded-check.txt")) as fh:
                text = fh.read().splitlines()
        except OSError:
            continue
        if not any(x.startswith("extensions=") for x in text):
            continue
        exts = inv.setdefault(name, {})
        for line in text:
            parts = line.split()
            # EXTENSION <path under the checkout> sha256 <hex>
            if len(parts) == 4 and parts[0] == "EXTENSION" and parts[2] == "sha256":
                exts.setdefault(parts[1], set()).add(parts[3])
    return inv


def module_of(path):
    """The module a compiled extension's file is imported as: its directory and the name before the first dot."""
    d, f = os.path.split(path)
    return os.path.join(d, f.split(".", 1)[0])


def extension_problems(inv):
    """Why the cycles did not all load one and the same set of compiled extensions, or [] when they did.

    No manifest vouches for these files, so they are held to each other instead.
    A path whose sha256 differs between cycles is the plain case.
    The same module under another filename has only one sha256 per path, so the paths themselves must also match in every cycle.
    """
    bad = []
    by_path = {}
    for exts in inv.values():
        for p, shas in exts.items():
            by_path.setdefault(p, set()).update(shas)
    for p, shas in sorted(by_path.items()):
        if len(shas) > 1:
            bad.append(f"{p} differs between cycles")
    # Two files for one module mean the cycles did not import the same binary, whichever filename Python picked.
    by_module = {}
    for p in by_path:
        by_module.setdefault(module_of(p), set()).add(p)
    for m, ps in sorted(by_module.items()):
        if len(ps) > 1:
            bad.append(f"module {m} was loaded from {len(ps)} different files: {', '.join(sorted(ps))}")
    sets = {name: frozenset(exts) for name, exts in inv.items()}
    if len(set(sets.values())) > 1:
        empty = sorted(n for n, s in sets.items() if not s)
        if empty:
            bad.append(f"{', '.join(empty)} loaded no compiled extension while another cycle did")
        bad.append("the compiled extensions loaded differ between cycles: "
                   + "; ".join(f"{n} {','.join(sorted(s)) or 'none'}" for n, s in sets.items()))
    return bad


def probe_events(cdir):
    """Every JSON line the transfer probe wrote in this cycle, or [] when it wrote none."""
    out = []
    for f in sorted(glob.glob(os.path.join(cdir, "transfer", "*.jsonl"))):
        for line in open(f):
            try:
                out.append(json.loads(line))
            except ValueError:
                out.append({"event": "unreadable"})
    return out


def identity(cdir, arm, need_roles, ext_bad=()):
    """Why the cycle's tree, imports, eviction interval and machine are not the arm's, or [] when they are."""
    state, interval = ARMS[arm]
    st = kv(os.path.join(cdir, "state.txt"))
    # Every cycle must have loaded the same compiled extensions, by path and by bytes, or the arms did not share the rest of the image.
    bad = list(ext_bad)
    if st.get("state") != state:
        bad.append(f"state is {st.get('state')}")
    for k in ("image_tree", "state_tree", "overlay"):
        if st.get(k) != "ok":
            bad.append(f"{k}={st.get(k)}")
    if st.get("overlay_files") != str(OVERLAY_FILES[state]):
        bad.append(f"overlay_files={st.get('overlay_files')}, not {OVERLAY_FILES[state]}")
    # Python must import radix_cache from the checkout the overlay went into, whatever other copy the image holds.
    if not st.get("src_root") or st.get("radix_cache_file") != os.path.join(st["src_root"], RC_PATH):
        bad.append(f"radix_cache imported from {st.get('radix_cache_file')}")
    if st.get("radix_cache_blob") != blob_of(state):
        bad.append(f"radix_cache.py is {st.get('radix_cache_blob')}, not {state}'s {blob_of(state)}")
    if st.get("fix_line_count") != FIX_LINES[state]:
        bad.append(f"the fix's branch occurs {st.get('fix_line_count')} time(s)")
    if st.get("loaded_mismatched") != "0":
        bad.append(f"{st.get('loaded_mismatched') or 'unread'} imported file(s) differ from {state}'s commit")
    loaded_by = set(filter(None, st.get("radix_cache_loaded_by", "").split(",")))
    for r in need_roles:
        if r not in loaded_by:
            bad.append(f"no {r} process is shown to have imported radix_cache.py")
    if "A10G" not in st.get("gpu_name", ""):
        bad.append(f"gpu is {st.get('gpu_name')}")
    if not re.fullmatch(r"[1-9][0-9]*", st.get("decode_pool_actual", "")):
        bad.append(f"the decode pool was not read from its log ({st.get('decode_pool_actual')!r})")
    # The arms differ in one variable, so the decode server under test must be shown to have read the arm's value itself.
    if st.get("eviction_interval") != str(interval):
        bad.append(f"the cycle was started with eviction interval {st.get('eviction_interval')}, not arm {arm}'s {interval}")
    seen = {e.get("SGLANG_SWA_EVICTION_INTERVAL") for e in probe_events(cdir) if e.get("event") == "env" and e.get("role") == "decode"}
    if seen != {str(interval)}:
        bad.append(f"the decode server's processes saw SGLANG_SWA_EVICTION_INTERVAL {sorted(map(str, seen)) or 'nowhere'}, not {interval}")
    return bad, st


def first_diff(a, b):
    if a is None or b is None:
        return None
    for i, (x, y) in enumerate(zip(a, b)):
        if x != y:
            return i
    return None if len(a) == len(b) else min(len(a), len(b))


def whole(rec, cap, eos_stop):
    """Whether an answer has its tokens: run 4's run to their cap; step 0c's stop at EOS or at their cap."""
    n = len(ids(rec) or [])
    if not eos_stop:
        return n == cap
    return 1 <= n <= cap and (n == cap or ids(rec)[-1] == EOS_ID)


def e2e(run, arm, ext_bad=(), eos_stop=False):
    cdir = os.path.join(run, f"e2e-{arm}")
    bad, st = identity(cdir, arm, ["decode", "decode-ref"], ext_bad)
    a, b = load(f"{cdir}/run/a.json"), load(f"{cdir}/run/b.json")
    ra, rb = load(f"{cdir}/ref/a-ref.json"), load(f"{cdir}/ref/b-ref.json")
    r = {"arm": arm, "identity": bad, "transport": st.get("transport"), "attention_backend": st.get("attention_backend"),
         "decode_pool": st.get("decode_pool_actual"), "fillers_for_pool": st.get("workload_pool"),
         "generated": {k: st.get(k) for k in ("generated_sha256", "generated_version", "generated_commit", "generated_commit_is_base", "generated_loaded_by")}}
    if not whole(a, A_NEW, eos_stop):
        bad.append(f"A has {len(ids(a) or [])} tokens")
    if not whole(ra, A_NEW, eos_stop):
        bad.append(f"A-ref has {len(ids(ra) or [])} tokens")
    if not whole(rb, B_NEW, eos_stop):
        bad.append(f"the reference B has {len(ids(rb) or [])} tokens; no reference was computed")
    r["a_matches_ref"] = ids(a) == ids(ra) and ids(a) is not None
    r["b"] = ids(b)
    r["b_ref"] = ids(rb)
    r["b_tokens"] = len(ids(b) or [])
    r["b_matches_ref"] = ids(b) is not None and ids(b) == ids(rb)
    r["b_first_diff"] = first_diff(ids(b), ids(rb))
    lp, lpr = (b or {}).get("output_logprobs"), (rb or {}).get("output_logprobs")
    r["b_max_logprob_diff"] = (
        max(abs(x - y) for x, y in zip(lp, lpr)) if lp and lpr and (eos_stop or len(lp) == len(lpr)) and None not in lp + lpr else None
    )
    r["b_prompt_len"] = (b or {}).get("prompt_len")
    r["b_room"] = (b or {}).get("room")
    r["a_tokens"] = len(ids(a) or [])
    r["b_cached_tokens"] = (b or {}).get("cached_tokens")
    r["b_prefill_cached_tokens"] = (b or {}).get("prefill_cached_tokens")
    r["b_ref_cached_tokens"] = (rb or {}).get("cached_tokens")
    r["b_error"] = (b or {}).get("decode_error") or (b or {}).get("prefill_error")
    r["b_complete"] = whole(b, B_NEW, eos_stop) and not r["b_error"]
    r["distinct_ref_tokens"] = len(set(ids(rb) or []))
    r["e2e_rc"], r["ref_rc"] = st.get("e2e_rc"), st.get("ref_rc")
    logs = {name: log_scan(cdir, st, name) for name in ("decode", "prefill", "decode-ref", "prefill-ref")}
    r["logs"] = {k: v or {"leak": [], "fault": []} for k, v in logs.items()}
    if logs["decode"] is None:
        bad.append("the decode server's log or its workload offset is missing")
    # The decode server under test is the only one whose pool check or assertion speaks to the bug.
    r["decode_leak"] = len(r["logs"]["decode"]["leak"])
    r["decode_fault"] = len(r["logs"]["decode"]["fault"])
    # The prefill server and the reference servers have to run clean, or the comparison itself is in doubt.
    r["infra"] = []
    for name in ("prefill", "decode-ref", "prefill-ref"):
        if logs[name] is None:
            r["infra"].append(f"{name}'s log or its workload offset is missing")
        elif logs[name]["leak"] or logs[name]["fault"]:
            r["infra"].append(f"{name} logged {len(logs[name]['leak'])} pool-check and {len(logs[name]['fault'])} fault line(s)")
    if r["ref_rc"] != "0":
        r["infra"].append(f"the reference workload exited {r['ref_rc']}")
    return r


def e2e_verdict(b, a):
    """B is the arm that must show the bug (A), a the arm that must be clean (C)."""
    if b["identity"] or a["identity"]:
        return "void"
    if a["b_ref"] != b["b_ref"]:
        return "void-reference-differs"
    if a["transport"] != b["transport"]:
        return "void-transport-differs"
    # The two arms are compared only on the same decode pool, since the pool decides when freed slots go back out.
    if a["decode_pool"] != b["decode_pool"]:
        return "void-pool-differs"
    if b["infra"] or a["infra"]:
        return "void-infrastructure"
    checks_fired = b["decode_leak"] > 0 or b["decode_fault"] > 0
    diverged = b["b_complete"] and b["e2e_rc"] == "0" and not b["b_matches_ref"]
    after_clean = (a["b_complete"] and a["e2e_rc"] == "0" and a["b_matches_ref"]
                   and a["decode_leak"] == 0 and a["decode_fault"] == 0)
    if not after_clean:
        return "after-not-clean"
    if checks_fired or diverged:
        return "confirmed"
    if not b["b_complete"] or b["e2e_rc"] != "0":
        return "void-before-incomplete"
    return "bug-not-shown"


def pct(xs, q):
    """Nearest-rank percentile; with 72 requests p99 is the largest value."""
    xs = sorted(x for x in xs if x is not None)
    if not xs:
        return None
    return xs[max(0, math.ceil(q / 100 * len(xs)) - 1)]


def mean(xs):
    xs = [x for x in xs if x is not None]
    return statistics.fmean(xs) if xs else None


def req_stats(cdir, st, name):
    """SGLang's ReqTimeStats lines of one server after its workload began: bootstrap room -> fields, or None when the log is missing."""
    off = offset_of(cdir, st, name)
    if off is None:
        return None
    out = {}
    for line in (log_text(f"{cdir}/{name}.log", off) or "").splitlines():
        m = REQ_STATS.search(line)
        if not m:
            continue
        f = {"input_len": int(m.group(2)), "cached_input_len": int(m.group(3)), "output_len": int(m.group(4)), "type": m.group(5)}
        for part in m.group(6).split(", "):
            k, _, v = part.partition("=")
            num = re.match(r"-?[0-9.]+", v)
            f[k.strip()] = float(num.group(0)) if num else v
        out[int(m.group(1))] = f
    return out


def transfer_probe(cdir):
    """The prefill's KV sender as the probe saw it: bootstrap room -> decode_prefix_len, kv_indices, total_bytes."""
    out = {}
    for e in probe_events(cdir):
        if e.get("role") != "prefill" or e.get("room") is None:
            continue
        rec = out.setdefault(int(e["room"]), {})
        if e.get("event") == "decode_prefix_len":
            rec["decode_prefix_len"] = e.get("decode_prefix_len")
        elif e.get("event") == "transfer":
            rec["kv_indices"] = e.get("kv_indices")
            rec["kv_bytes"] = e.get("total_bytes")
    return out


def per_request(cdir, st, reqs):
    """Each measured request with its transfer fields, joined by bootstrap room, and why the join is not whole, if it is not.

    Native: the prefill's input and cached lengths, forward time, KV sent (MB) and transfer speed, and the decode's transfer wait.
    Probe: the decode prefix length the prefill sent from, and the KV indices and bytes its sender counted.
    """
    pre, dec, probe = req_stats(cdir, st, "prefill"), req_stats(cdir, st, "decode"), transfer_probe(cdir)
    rows, missing, disagree = [], 0, []
    for r in reqs:
        room, plen = r.get("room"), r.get("prompt_len")
        p, d, q = (pre or {}).get(room), (dec or {}).get(room), probe.get(room, {})
        row = {"room": room, "prompt_len": plen, "ttft_ms": r["ttft_s"] * 1000 if r.get("ttft_s") is not None else None}
        if p is None or d is None or q.get("decode_prefix_len") is None or q.get("kv_bytes") is None:
            missing += 1
            rows.append(row)
            continue
        # A join that pairs the wrong lines would still give numbers, so each side must agree on the prompt it saw.
        if p["input_len"] != plen or d["input_len"] != plen:
            disagree.append(f"room {room}: prompt {plen}, prefill {p['input_len']}, decode {d['input_len']}")
        if abs(p.get("transfer_total", -1.0) - q["kv_bytes"] / 2**20) > 0.006:
            disagree.append(f"room {room}: prefill logged {p.get('transfer_total')} MB, its sender counted {q['kv_bytes']} bytes")
        speed = p.get("transfer_speed")
        row.update({
            "decode_prefix_len": q["decode_prefix_len"],
            "transferred_tokens": plen - q["decode_prefix_len"],
            "kv_indices": q.get("kv_indices"),
            "kv_mb": q["kv_bytes"] / 2**20,
            # Mooncake reports no latency of its own, so SGLang's is the last chunk's, from transfer queue to done; it is total over speed.
            "transfer_ms": (p["transfer_total"] / 1024 / speed * 1000) if isinstance(speed, float) and speed > 0 else None,
            "decode_transfer_wait_ms": d.get("transfer_duration"),
            "prefill_computed": p["input_len"] - p["cached_input_len"],
            "prefill_forward_ms": p.get("forward_duration"),
            "decode_cached": d["cached_input_len"],
        })
        rows.append(row)
    why = []
    if pre is None or dec is None:
        why.append("a server log or its workload offset is missing")
    if missing:
        why.append(f"{missing} of {len(reqs)} requests lack a prefill line, a decode line or a probe record")
    why += disagree[:5]
    return rows, why


def peak_kv(cdir, st):
    """The largest decode window-pool token count and usage SGLang logged after the workload began, sampled every 40 decode steps."""
    off = offset_of(cdir, st, "decode")
    if off is None:
        return None, None
    vals = [(int(m.group(1)), float(m.group(2))) for m in (DECODE_BATCH.search(x) for x in (log_text(f"{cdir}/decode.log", off) or "").splitlines()) if m]
    if not vals:
        return None, None
    return max(v for v, _ in vals), max(u for _, u in vals)


REQUEST_FIELDS = ("transferred_tokens", "decode_prefix_len", "kv_mb", "transfer_ms", "decode_transfer_wait_ms", "prefill_computed", "prefill_forward_ms")


def request_means(rows, transfer_why):
    """Each per-request field's cycle mean, or None unless every request has it.

    A request missing one field, such as a transfer speed that rounded to 0.00, leaves that mean unset rather than averaged over the rest.
    """
    out = {}
    for k in REQUEST_FIELDS:
        per = [r.get(k) for r in rows]
        out[f"{k}_mean"] = None if transfer_why or not per or any(x is None for x in per) else mean(per)
    return out


def perf_cycle(cdir, arm, ext_bad=()):
    bad, st = identity(cdir, arm, ["decode"], ext_bad)
    p = load(f"{cdir}/perf/perf.json")
    reqs = [r for conv in (p or {}).get("conversations", []) for r in conv]
    # A cycle stands for the promised workload only if every request ran to its full length with both latencies measured.
    whole = [r for r in reqs if len(r.get("output_ids") or []) == PERF_NEW and r.get("completion_tokens") == PERF_NEW
             and not r.get("decode_error") and not r.get("prefill_error") and r.get("ttft_s") is not None and r.get("tpot_s") is not None]
    if len(reqs) != PERF_REQUESTS or len(whole) != PERF_REQUESTS:
        bad.append(f"{len(whole)} of {PERF_REQUESTS} requests ran whole ({len(reqs)} recorded)")
    if st.get("perf_rc") != "0":
        bad.append(f"the perf workload exited {st.get('perf_rc')}")
    out_tokens = sum(len(r.get("output_ids") or []) for r in reqs)
    prompt = sum(r.get("prompt_len") or 0 for r in reqs)
    rows, transfer_why = per_request(cdir, st, reqs)
    peak, peak_usage = peak_kv(cdir, st)
    m = {
        "ttft_p50_ms": pct([r.get("ttft_s") for r in reqs], 50),
        "ttft_p99_ms": pct([r.get("ttft_s") for r in reqs], 99),
        "ttft_mean_ms": mean([r.get("ttft_s") for r in reqs]),
        "tpot_p50_ms": pct([r.get("tpot_s") for r in reqs], 50),
        "throughput_tok_s": out_tokens / p["wall_s"] if p and p.get("wall_s") else None,
        "hit_rate": sum(r.get("cached_tokens") or 0 for r in reqs) / prompt if prompt else None,
        "prefill_hit_rate": sum(r.get("prefill_cached_tokens") or 0 for r in reqs) / prompt if prompt else None,
    }
    for k in list(m):
        if k.endswith("_ms") and m[k] is not None:
            m[k] *= 1000
    # The transfer fields are means over the measured requests, and only when every request has them, so no subset stands for the cycle.
    m.update(request_means(rows, transfer_why))
    m["peak_decode_kv_tokens"] = peak
    m["peak_decode_kv_usage"] = peak_usage
    scans = {name: log_scan(cdir, st, name) for name in ("decode", "prefill")}
    if None in scans.values():
        bad.append("a server log or its workload offset is missing")
    scans = {k: v or {"leak": [], "fault": []} for k, v in scans.items()}
    leak = scans["decode"]["leak"]
    fault = scans["decode"]["fault"] + scans["prefill"]["fault"] + scans["prefill"]["leak"]
    # A fault makes the timings those of a server in trouble; a decode pool-check line is the bug itself and is reported, not excluded.
    if fault:
        bad.append(f"{len(fault)} fault line(s) in the servers' logs")
    outs = {(c, t): r.get("output_ids") for c, conv in enumerate((p or {}).get("conversations", [])) for t, r in enumerate(conv)}
    return {"arm": arm, "identity": bad, "metrics": m, "leak_lines": len(leak), "fault_lines": len(fault), "rows": rows,
            "transfer_why": transfer_why, "outputs": outs, "transport": st.get("transport"), "decode_pool": st.get("decode_pool_actual")}


def stats(vals):
    return statistics.fmean(vals), (statistics.stdev(vals) if len(vals) > 1 else 0.0), min(vals), max(vals)


def compare(ref, other):
    """OTHER's mean less REF's, REF's range, and where the difference falls against that range.

    REF's own run-to-run range is the yardstick, so a noisier OTHER cannot widen the band it is judged by.
    """
    d = statistics.fmean(other) - statistics.fmean(ref)
    band = max(ref) - min(ref)
    return d, band, ("higher" if d > band else "lower" if d < -band else "inside")


def agreement(x, y):
    keys = set(x["outputs"]) & set(y["outputs"])
    same = sum(1 for k in keys if x["outputs"][k] and x["outputs"][k] == y["outputs"][k])
    return same, len(keys)


def vals(valid, arm, k):
    return [c["metrics"][k] for c in valid[arm] if c["metrics"][k] is not None]


def answers(valid, e2e_c):
    """q0, q1, q1_compute and q2, each a word and the numbers behind it."""
    out = {}
    short = [a for a in ARMS if len(valid[a]) < PER_ARM]
    if short:
        why = f"inconclusive: arm(s) {', '.join(short)} have fewer than {PER_ARM} valid perf cycles"
        return {"q0": why, "q1": why, "q1_compute": why, "q2": why}
    v = lambda a, k: vals(valid, a, k)
    d, band, where = compare(v("A", "ttft_p50_ms"), v("B", "ttft_p50_ms"))
    if where != "higher":
        out["q0"] = f"no: B's TTFT p50 is {d:+.1f} ms from A's, {where} A's range of {band:.1f} ms, so run 3's extra TTFT is not reproduced"
        why = "inconclusive: there is no extra TTFT in B to account for"
        out.update(q1=why, q1_compute=why, q2=why)
        return out
    out["q0"] = f"yes: B's TTFT p50 is {d:+.1f} ms ({d / statistics.fmean(v('A', 'ttft_p50_ms')) * 100:+.1f}%) above A's, outside A's range of {band:.1f} ms"
    incomplete = [f"perf cycle of arm {c['arm']}" for a in ARMS for c in valid[a] if c["transfer_why"]]
    # A mean that some request could not give (a transfer speed logged as 0.00) is missing, not small, so its cycle cannot answer.
    keys = ("prefill_computed_mean", "transferred_tokens_mean", "ttft_mean_ms", "transfer_ms_mean")
    incomplete += [f"{k} of arm {a}" for a in ARMS for k in keys if len(v(a, k)) != len(valid[a])]
    incomplete += [f"transfer_ms in a cycle of arm {c['arm']}" for a in ARMS for c in valid[a]
                   if not c["transfer_why"] and any(r.get("transfer_ms") is None for r in c["rows"])]
    if incomplete:
        why = f"inconclusive: the per-request transfer fields are not whole in {len(incomplete)} valid cycle(s)"
        out.update(q1=why, q1_compute=why)
    else:
        dc, bc, wc = compare(v("A", "prefill_computed_mean"), v("B", "prefill_computed_mean"))
        out["q1_compute"] = (f"{'unchanged' if wc == 'inside' else wc}: the prefill computed {dc:+.1f} tokens per request in B against A,"
                             f" {wc if wc == 'inside' else 'outside'} A's range of {bc:.1f}")
        dt, bt, wt = compare(v("A", "transferred_tokens_mean"), v("B", "transferred_tokens_mean"))
        dm, bm, wm = compare(v("A", "ttft_mean_ms"), v("B", "ttft_mean_ms"))
        dx, bx, wx = compare(v("A", "transfer_ms_mean"), v("B", "transfer_ms_mean"))
        tail = (f"B sent {dt:+.1f} tokens per request against A (A's range {bt:.1f}); the prefill's measured transfer time moved {dx:+.2f} ms"
                f" (A's range {bx:.2f}); mean TTFT moved {dm:+.1f} ms (A's range {bm:.1f})")
        if wt != "higher":
            out["q1"] = f"no: B did not send more tokens per request than A beyond A's range, so its extra TTFT does not track transferred tokens; {tail}; these fields do not establish its cause"
        elif wm != "higher":
            out["q1"] = f"inconclusive: B's mean TTFT is not above A's range, though its p50 is; {tail}"
        else:
            share = dx / dm
            # A rise inside A's range, or one too small to matter beside the extra TTFT, accounts for nothing.
            if wx != "higher" or share < NEGLIGIBLE:
                out["q1"] = (f"no: B sent more tokens, but the prefill's measured transfer time did not rise beyond A's range by a tenth of the extra mean TTFT ({share * 100:.0f}%); {tail};"
                             " the extra TTFT is not accounted for by measured transfer time, and these fields do not establish its cause")
            elif share >= ACCOUNTS:
                out["q1"] = f"yes: B's extra TTFT tracks transferred tokens, and measured transfer time accounts for {share * 100:.0f}% of the extra mean TTFT; {tail}"
            else:
                out["q1"] = f"partly: B sent more tokens and measured transfer time rose, but it accounts for only {share * 100:.0f}% of the extra mean TTFT; the rest is not attributed by these fields; {tail}"
    # q2: C must be clean and must have kept more than B, or it stands for nothing.
    dirty = [f"{c['leak_lines']} pool-check line(s)" for c in valid["C"] if c["leak_lines"]]
    if not e2e_c["clean"] or dirty:
        out["q2"] = f"inconclusive: C is not clean ({'; '.join([e2e_c['why']] * (not e2e_c['clean']) + dirty)}), so it is no upper bound to read"
        return out
    # Retention is read from the probe's decode_prefix_len, since cached_tokens is the larger of the prefill and decode hits and a prefill hit can stand in for it.
    pb_len, pc_len = v("B", "decode_prefix_len_mean"), v("C", "decode_prefix_len_mean")
    if len(pb_len) != len(valid["B"]) or len(pc_len) != len(valid["C"]) or not pb_len or not pc_len:
        out["q2"] = "inconclusive: the decode prefix length is not measured in every valid B and C cycle, so whether C kept what B frees is not established"
        return out
    dh, bh, wh = compare(pb_len, pc_len)
    if wh != "higher":
        out["q2"] = f"inconclusive: C's mean decode prefix length is {dh:+.1f} tokens from B's, not above B's range of {bh:.1f}, so C did not keep what B frees"
        return out
    a_m, b_m, c_m = (statistics.fmean(v(x, "ttft_p50_ms")) for x in "ABC")
    rec = (b_m - c_m) / (b_m - a_m)
    dcb, bcb, wcb = compare(v("B", "ttft_p50_ms"), v("C", "ttft_p50_ms"))
    dca, bca, wca = compare(v("A", "ttft_p50_ms"), v("C", "ttft_p50_ms"))
    pb, pc = v("B", "peak_decode_kv_tokens"), v("C", "peak_decode_kv_tokens")
    if pb and pc and len(pb) == len(valid["B"]) and len(pc) == len(valid["C"]):
        mb, mc = statistics.fmean(pb), statistics.fmean(pc)
        cost = f"at a sampled peak of {mc:.0f} decode KV tokens against B's {mb:.0f} ({mc - mb:+.0f}{f', {(mc - mb) / mb * 100:+.0f}%' if mb > 0 else ''})"
    else:
        cost = "at a decode KV cost the logs did not show"
    nums = f"C's TTFT p50 is {dcb:+.1f} ms from B's (B's range {bcb:.1f}) and {dca:+.1f} ms from A's (A's range {bca:.1f}); C recovers {rec * 100:.0f}% of B's extra"
    if wcb != "lower":
        out["q2"] = f"no: {nums}, which is inside or above B's range; {cost}"
    # C at or below A's range has recovered all of B's extra TTFT; partly is only for a C still slower than A.
    elif wca == "inside":
        out["q2"] = f"yes: {nums}, back inside A's range; {cost}"
    elif wca == "lower":
        out["q2"] = f"yes: {nums}, below A's range, so more than B's extra; {cost}"
    else:
        out["q2"] = f"partly: {nums}; {cost}"
    return out


def summarize_perf(run, e2e_c, ext_bad=()):
    cycles = []
    for n, arm in enumerate(PERF_ORDER, 1):
        cdir = os.path.join(run, f"perf{n}-{arm}")
        if os.path.isdir(cdir):
            cycles.append((n, perf_cycle(cdir, arm, ext_bad)))
    out = ["PERF (each cycle: fresh servers, warm-up, then 24 conversations x 3 turns, 160 tokens per answer, 6 conversations at a time)"]
    for n, c in cycles:
        m = c["metrics"]
        out.append(f"  perf{n}-{c['arm']} " + " ".join(f"{k}={v:.4g}" if isinstance(v, float) else f"{k}={v}" for k, v in m.items())
                   + f" leak_lines={c['leak_lines']} fault_lines={c['fault_lines']}" + (f" VOID: {'; '.join(c['identity'])}" if c["identity"] else "")
                   + (f" TRANSFER FIELDS INCOMPLETE: {'; '.join(c['transfer_why'])}" if c["transfer_why"] else ""))
    valid = {a: [c for _, c in cycles if c["arm"] == a and not c["identity"]] for a in ARMS}
    pools = sorted({c["decode_pool"] for a in valid for c in valid[a]})
    out.append(f"  decode pools: {pools}")
    out.append("  valid cycles: " + ", ".join(f"{a} {len(valid[a])}" for a in ARMS))
    whole = all(not c["transfer_why"] for a in valid for c in valid[a])
    ok = all(len(valid[a]) == PER_ARM for a in valid) and len(pools) == 1 and whole
    if all(valid[a] for a in valid):
        keys = list(valid["A"][0]["metrics"])
        out.append(f"  {'metric':26} " + " ".join(f"{a + ' mean (sd, min..max)':34}" for a in ARMS) + "  B-A [A range]  C-A [A range]  C-B [B range]")
        for k in keys:
            vs = {a: vals(valid, a, k) for a in ARMS}
            if not all(len(vs[a]) == len(valid[a]) for a in ARMS):
                out.append(f"  {k:26} not measured in every valid cycle")
                continue
            cells = []
            for a in ARMS:
                mu, sd, lo, hi = stats(vs[a])
                cells.append(f"{f'{mu:.4g} ({sd:.2g}, {lo:.4g}..{hi:.4g})':34}")
            diffs = []
            for ref, oth in (("A", "B"), ("A", "C"), ("B", "C")):
                d, band, where = compare(vs[ref], vs[oth])
                diffs.append(f"{d:+.4g} [{band:.3g}] {where}")
            out.append(f"  {k:26} " + " ".join(cells) + "  " + "  ".join(diffs))
        out.append("  hit_rate is the decode answer's cached_tokens over prompt tokens, which SGLang reports as the larger of the prefill-side and the decode-side hit.")
        out.append("  transferred_tokens is the prompt less the decode prefix length the prefill sent from (probe); kv_mb is what its sender counted (probe), held to SGLang's logged MB.")
        out.append("  transfer_ms is SGLang's own for Mooncake: the last chunk's time from transfer queue to done, logged as MB and GB/s.")
        out.append("  decode_transfer_wait_ms is the decode's wait in its transfer queue, which also holds the prefill's queue and forward.")
        out.append("  prefill_computed is the prefill's input less its cached input; peak_decode_kv is the largest window-pool count SGLang logged, every 40 decode steps.")
        out.append("  A's peak can be negative: the base double-counts freed slots, which is the bug.")
        for a, b in (("A", "A"), ("B", "B"), ("C", "C"), ("A", "B"), ("A", "C"), ("B", "C")):
            pairs = [agreement(x, y) for i, x in enumerate(valid[a]) for y in (valid[b][i + 1:] if a == b else valid[b])]
            out.append(f"  identical answers, {a} vs {b}: " + ", ".join(f"{s}/{n}" for s, n in pairs))
        out.append("  Batches mix requests by timing here, so same-arm agreement is the noise floor for these comparisons, not a correctness check.")
    ans = answers(valid, e2e_c)
    out.append(f"  {CAVEAT}")
    return out, ok, ans


def e2e_lines(res):
    out = []
    for a, r in res.items():
        out.append(f"E2E {a}: transport={r['transport']} attention={r['attention_backend']} decode_pool={r['decode_pool']} A==A-ref={r['a_matches_ref']}")
        out.append(f"  B vs reference: {'MATCH' if r['b_matches_ref'] else 'DIFFERS'} (first differing token {r['b_first_diff']}, max |logprob diff| {r['b_max_logprob_diff']})")
        out.append(f"  B cached_tokens: decode answer {r['b_cached_tokens']}, prefill answer {r['b_prefill_cached_tokens']}, of a {r['b_prompt_len']}-token prompt; the reference's {r['b_ref_cached_tokens']}")
        out.append(f"  B:   {r['b']}")
        out.append(f"  ref: {r['b_ref']} ({r['distinct_ref_tokens']} distinct tokens)")
        g = r["generated"]
        # The tracked blobs decide the code's identity; the version module's commit is reported beside them, not judged.
        out.append(f"  image's generated _version.py: version {g['generated_version']}, commit named {g['generated_commit']} (the base's: {g['generated_commit_is_base']}),"
                   f" sha256 {g['generated_sha256']}, imported by {g['generated_loaded_by']}")
        out.append(f"  decode pool-check lines {r['decode_leak']}, decode assertion/traceback lines {r['decode_fault']}; B complete={r['b_complete']} e2e_rc={r['e2e_rc']} ref_rc={r['ref_rc']}")
        for x in r["infra"]:
            out.append(f"  INFRASTRUCTURE: {x}")
        for name, v in r["logs"].items():
            for x in (v["leak"] + v["fault"])[:5]:
                out.append(f"    {name}: {x[:300]}")
        if r["identity"]:
            out.append(f"  VOID: {'; '.join(r['identity'])}")
    return out


def inventory_lines(inv, ext_bad):
    out = []
    # Each cycle's inventory is printed whole, so a reader sees which files and bytes the comparison rests on.
    for name, exts in inv.items():
        out.append(f"compiled extensions in {name}: " + ("; ".join(f"{p} sha256 {','.join(sorted(shas))}" for p, shas in sorted(exts.items())) or "none"))
    seen = {}
    for name, exts in inv.items():
        for p, shas in exts.items():
            for h in shas:
                seen.setdefault(p, {}).setdefault(h, []).append(name)
    for p, shas in sorted(seen.items()):
        out.append(f"compiled extension outside the trees: {p} " + "; ".join(f"sha256 {h} in {','.join(c)}" for h, c in sorted(shas.items())))
    for x in ext_bad:
        out.append(f"EXTENSION CHECK: {x}")
    return out


def main_0(run):
    inv = inventory(run)
    ext_bad = extension_problems(inv)
    res = {a: e2e(run, a, ext_bad) for a in E2E_ARMS}
    verdict = e2e_verdict(res["A"], res["C"])
    out = e2e_lines(res) + inventory_lines(inv, ext_bad)
    out.append(f"e2e_verdict={verdict}")
    # C counts as clean for q2 only when the E2E pair passed: C matched its reference with no pool check, beside an A that showed the bug.
    e2e_c = {"clean": verdict == "confirmed", "why": f"the E2E verdict is {verdict}"}
    perf, perf_ok, ans = summarize_perf(run, e2e_c, ext_bad)
    out += perf
    out.append(f"perf_complete={'yes' if perf_ok else 'no'}")
    for k in ("q0", "q1", "q1_compute", "q2"):
        out.append(f"{k}={ans[k]}")
    print("\n".join(out))
    return 0 if verdict == "confirmed" and perf_ok else 2


# ---------------------------------------------------------------- step 0b
# Step 0b changes only the E2E decode pool, so the verdict holds every other setting to run 4's.
B0_POOL = 24576
RUN4_POOL = 4096
RUN4_TRANSPORT = "mooncake"
# Run 4's E2E workload (hack/sglang-51541/workload.py): A, sixteen fillers sized from the 4,096 pool, then B.
P_LEN, B_FROM_A, FILLER_LEN, FILLER_NEW, FILLERS, FILLER_CONCURRENCY = 64, 300, 64, 300, 16, 8
STALL_CYCLE = "stall-C"
# The exit codes timeout gives a workload it cut short (state.sh runs it under timeout --kill-after=10).
STALL_RCS = ("124", "137")
# SGLang's decode batch line also counts the running and pre-allocating requests.
BATCH_COUNTS = re.compile(r"Decode batch, #running-req: (\d+),.*#window_\d+ token: (-?\d+), window_\d+ token usage: (-?[0-9.]+).*#prealloc-req: (\d+)")
RESERVED = re.compile(r"'num_reserved_decode_tokens': (\d+)")


def pool_bound(reserved):
    """The most tokens any admission of run 4's E2E workload can need, if no row is ever freed or evicted and the tree is credited nothing.

    A filler's admission: A's row and fifteen other fillers' rows held, the reserve of the eight requests in flight, and its own demand.
    B's admission: A's row and all sixteen fillers' rows held, nothing running, and B's demand.
    A request's demand is at most its prompt plus the larger of the reserve and its new tokens (decode.py _required_admission_tokens).
    """
    a_row, f_row = P_LEN + A_NEW, FILLER_LEN + FILLER_NEW
    filler = a_row + (FILLERS - 1) * f_row + reserved * FILLER_CONCURRENCY + FILLER_LEN + max(reserved, FILLER_NEW)
    b = a_row + FILLERS * f_row + (P_LEN + B_FROM_A) + max(reserved, B_NEW)
    return max(filler, b)


def admission(cdir, role="decode"):
    """The admission records one role's processes wrote, and whether the hook is shown installed and never missing."""
    ev = [e for e in probe_events(cdir) if e.get("role") == role]
    hooked = any(e.get("event") == "admission-hooked" for e in ev) and not any(e.get("event") == "admission-hook-missing" for e in ev)
    return hooked, [e for e in ev if e.get("event") == "admission"]


def is_int(x):
    return isinstance(x, int) and not isinstance(x, bool)


def excess(rec):
    """What a demand asks beyond the uncached prompt it allocates, or None when either is unrecorded."""
    d, a = rec.get("demand"), rec.get("allocated_tokens")
    return d - a if is_int(d) and is_int(a) else None


def filler_excess(recs):
    return sorted({excess(r) for r in recs if r.get("input_len") == FILLER_LEN and r.get("max_new_tokens") == FILLER_NEW and excess(r) is not None})


def refusal_facts(r):
    """One refused attempt's numbers, as recorded, or None when one of them is not a recorded integer."""
    keys = ("demand_full_tokens", "full_budget_tokens", "free_tokens", "tree_evictable", "credited_evictable", "prealloc_queue", "running")
    return {k: r.get(k) for k in keys} if all(is_int(r.get(k)) for k in keys) else None


def admission_answer(a_hooked, a_recs, c_hooked, c_recs, stall):
    """Whether the hypothesis holds: with the interval at 1e9 the admission demand is the full row, so the waiting requests' demand passes the pool and admission stalls.

    Confirmed: C's filler demand beyond its prompt is above A's, and at the stall a refused request did not fit even in the free tokens plus everything the tree could evict.
    Ruled out: C's filler demand beyond its prompt is no higher than A's, so the interval did not raise it.
    Not established: anything less.
    """
    missing = []
    for arm, hooked, recs in (("A", a_hooked, a_recs), ("C", c_hooked, c_recs)):
        if not hooked:
            missing.append(f"the admission hook is not shown installed in E2E {arm}'s decode server")
        elif not filler_excess(recs):
            missing.append(f"E2E {arm} recorded no filler admission with its demand and allocation")
    if missing:
        return "not-established: " + "; ".join(missing)
    ea, ec = filler_excess(a_recs), filler_excess(c_recs)
    if stall is None:
        facts = "the stall check on the 4,096 pool is void or missing, so the stall itself is not read"
    elif not stall["refused"]:
        facts = "the stall check on the 4,096 pool recorded no refused admission"
    elif stall["last"] is None:
        facts = f"the stall check recorded {len(stall['refused'])} refused admission(s) whose numbers are not all recorded"
    else:
        x = stall["last"]
        facts = (f"at the last refused admission on the 4,096 pool a request asked {x['demand_full_tokens']} tokens against a budget of {x['full_budget_tokens']},"
                 f" with {x['free_tokens']} free, {x['tree_evictable']} evictable in the tree of which {x['credited_evictable']} credited,"
                 f" {x['running']} running and {x['prealloc_queue']} waiting in pre-allocation ({len(stall['refused'])} refused attempt line(s))")
    if max(ec) <= max(ea):
        return (f"ruled-out: a filler's demand beyond its uncached prompt is {ec} tokens in C against {ea} in A,"
                f" so the eviction interval did not raise the admission demand; {facts}")
    # A refusal while other requests run is transient unless the workload never finished, so only a workload cut at its bound shows a stall.
    if stall is not None and not stall["stalled"]:
        return (f"not-established: C's filler demand beyond its prompt is {ec} against A's {ea}, but the stall check's workload was not cut at its bound"
                f" (stall_rc={stall['rc']}), so its refusals do not show a persistent stall; {facts}")
    whole = stall is not None and stall["refused"] and all(refusal_facts(r) is not None for r in stall["refused"])
    if whole and all(f["demand_full_tokens"] > f["free_tokens"] + f["tree_evictable"] for f in map(refusal_facts, stall["refused"])):
        return (f"confirmed: a filler's demand beyond its uncached prompt is {ec} tokens in C against {ea} in A,"
                f" and every refused request at the stall asked more than the free tokens and the tree's evictable ones together; {facts}")
    return f"not-established: C's filler demand beyond its prompt is {ec} against A's {ea}, but the stall does not show that demand alone refused it; {facts}"


def stall_summary(run, ext_bad):
    """The stall check's identity, its admission records and SGLang's own last decode batch counts, or why it cannot be read."""
    cdir = os.path.join(run, STALL_CYCLE)
    if not os.path.isdir(cdir):
        return None, [f"{STALL_CYCLE}: no record"]
    bad, st = identity(cdir, "C", ["decode"], ext_bad)
    if st.get("decode_pool_actual") != str(RUN4_POOL):
        bad.append(f"its decode pool is {st.get('decode_pool_actual')}, not run 4's {RUN4_POOL}")
    if st.get("transport") != RUN4_TRANSPORT:
        bad.append(f"its transport is {st.get('transport')}, not run 4's {RUN4_TRANSPORT}")
    hooked, recs = admission(cdir)
    if not hooked:
        bad.append("the admission hook is not shown installed in its decode server")
    off = offset_of(cdir, st, "decode")
    batches = [m for m in (BATCH_COUNTS.search(x) for x in (log_text(f"{cdir}/decode.log", off or 0) or "").splitlines()) if m] if off is not None else []
    last = batches[-1].groups() if batches else None
    refused = [r for r in recs if r.get("fits") is False]
    lines = [f"STALL CHECK {STALL_CYCLE}: decode_pool={st.get('decode_pool_actual')} transport={st.get('transport')} stall_rc={st.get('stall_rc')}"
             f" b_prompt={'written' if os.path.exists(f'{cdir}/run/b-prompt.json') else 'absent'}"
             f" admission lines {len(recs)}, refused {len(refused)}"]
    lines.append("  SGLang's last decode batch line: " + (f"#running-req {last[0]}, #window token {last[1]}, usage {last[2]}, #prealloc-req {last[3]}" if last else "none"))
    if bad:
        lines.append(f"  VOID: {'; '.join(bad)}")
        return None, lines
    # timeout exits 124 when it cut the workload at its bound and 137 when it had to kill it; any other code, 0 included, means the workload ended on its own.
    rc = st.get("stall_rc")
    return {"refused": refused, "last": refusal_facts(refused[-1]) if refused else None, "stalled": rc in STALL_RCS, "rc": rc}, lines


def b0_identity(r, st, cdir):
    """Step 0b's own conditions on an E2E cycle: the 0b pool in both phases, run 4's transport, and run 4's sixteen fillers."""
    bad = []
    for k in ("decode_pool_requested", "decode_pool_actual", "decode-ref_pool_actual"):
        if st.get(k) != str(B0_POOL):
            bad.append(f"{k} is {st.get(k)}, not step 0b's {B0_POOL}")
    if st.get("transport") != RUN4_TRANSPORT:
        bad.append(f"the transport is {st.get('transport')}, not run 4's {RUN4_TRANSPORT}")
    if st.get("workload_pool") != str(RUN4_POOL):
        bad.append(f"the fillers were sized from {st.get('workload_pool')}, not run 4's {RUN4_POOL}")
    try:
        phases = open(f"{cdir}/run/phases.txt").read()
    except OSError:
        phases = ""
    if f"fillers start n={FILLERS}\n" not in phases:
        bad.append(f"the run phase did not start run 4's {FILLERS} fillers")
    return bad


# Each diagnostic field below says unknown unless the cycle's identity, its decode log, its reference and its workload's completion establish the answer.
# A missing record reads as zero lines and no tokens, which would otherwise pass for a clean or non-reproducing arm.
def unestablished(r, need_ref=True, need_done=True):
    """Why one E2E cycle's record cannot establish a diagnostic field, or None when it can."""
    # A decode log that was not read is one of the identity problems e2e() records, so a void cycle covers it.
    if r["identity"]:
        return f"unknown: the cycle is void ({len(r['identity'])} identity problem(s))"
    if need_ref and r["infra"]:
        return f"unknown: the reference or its servers are in doubt ({'; '.join(r['infra'])})"
    if need_done and not (r["e2e_rc"] == "0" and r["b_complete"]):
        return f"unknown: the workload did not complete (e2e_rc={r['e2e_rc']}, B complete={r['b_complete']})"
    return None


def c_completed(c):
    why = unestablished(c, need_ref=False, need_done=False)
    if why or c["e2e_rc"] is None:
        return why or "unknown: no e2e_rc was recorded"
    return f"{'yes' if c['e2e_rc'] == '0' and c['b_complete'] else 'no'} (e2e_rc={c['e2e_rc']}, B complete={c['b_complete']})"


def c_matches(c):
    return unestablished(c) or f"{'yes' if c['b_matches_ref'] else 'no'} (first differing token {c['b_first_diff']})"


def c_clean(c):
    counts = f"(pool-check lines {c['decode_leak']}, fault lines {c['decode_fault']})"
    # A pool check that fired is read even from a workload that did not finish, but a quiet log is clean only over a whole workload.
    if not unestablished(c, need_ref=False, need_done=False) and (c["decode_leak"] or c["decode_fault"]):
        return f"no {counts}"
    return unestablished(c, need_ref=False) or f"yes {counts}"


def a_shows_bug(a):
    counts = f"pool-check lines {a['decode_leak']}, fault lines {a['decode_fault']}"
    if not unestablished(a, need_ref=False, need_done=False) and (a["decode_leak"] or a["decode_fault"]):
        return f"yes ({counts})"
    why = unestablished(a)
    if why:
        return why
    if not a["b_matches_ref"]:
        return f"yes ({counts}, B differs from the reference)"
    return f"no: A no longer reproduces the bug on the {B0_POOL}-token pool (no pool check or fault fired, and B matches the reference)"


def main_0b(run):
    inv = inventory(run, "0b")
    ext_bad = extension_problems(inv)
    res = {}
    for a in E2E_ARMS:
        cdir = os.path.join(run, f"e2e-{a}")
        r = e2e(run, a, ext_bad)
        r["identity"] += b0_identity(r, kv(os.path.join(cdir, "state.txt")), cdir)
        res[a] = r
    verdict = e2e_verdict(res["A"], res["C"])
    out = e2e_lines(res) + inventory_lines(inv, ext_bad)
    a, c = res["A"], res["C"]
    reserved = [int(m.group(1)) for m in (RESERVED.search(log_text(os.path.join(run, "e2e-C", "decode.log")) or ""),) if m]
    if reserved:
        bound = pool_bound(reserved[0])
        out.append(f"pool: {B0_POOL} tokens for both phases of A and C; with num_reserved_decode_tokens={reserved[0]} from C's decode log,"
                   f" no admission of the workload needs more than {bound}" + ("" if bound <= B0_POOL else f" -- POOL BELOW THE BOUND"))
    else:
        out.append(f"pool: {B0_POOL} tokens; num_reserved_decode_tokens was not read from C's decode log, so the bound is not shown")
    out.append(f"e2e_verdict={verdict}")
    for x, f in (("c_e2e_completed", c_completed(c)), ("c_matches_reference", c_matches(c)), ("c_clean", c_clean(c)), ("a_shows_bug", a_shows_bug(a))):
        out.append(f"{x}={f}")
    hooks = {x: admission(os.path.join(run, f"e2e-{x}")) for x in E2E_ARMS}
    for x, (hooked, recs) in hooks.items():
        out.append(f"admission in E2E {x}: hook {'installed' if hooked else 'NOT SHOWN'}, {len(recs)} line(s), {sum(1 for r in recs if r.get('fits') is False)} refused,"
                   f" filler demand beyond the prompt {filler_excess(recs)}")
    stall, lines = stall_summary(run, ext_bad)
    out += lines
    ans = admission_answer(hooks["A"][0], hooks["A"][1], hooks["C"][0], hooks["C"][1], stall)
    out.append(f"admission_hypothesis={ans}")
    out.append("  The demand, its inputs, the budget and the decision are the probe's, read where SGLang computes them; the queue and pool counts are read right after.")
    out.append("  The decode batch counts are SGLang's own, every 40 decode steps.")
    print("\n".join(out))
    whole = not ans.startswith("not-established: the admission hook") and "recorded no filler admission" not in ans
    return 0 if verdict == "confirmed" and whole else 2


# ---------------------------------------------------------------- step 0c
# Step 0b's B and its reference were 64 tokens of id 0, so their match said nothing; step 0c gates the reference before it compares.
# Unlimited-OCR's generation_config.json at 8249d20b names eos_token_id 1.
EOS_ID = 1
REF_MIN_DISTINCT = 16
WINDOW = 128
# Step 0b's B: 364 tokens, all of them cached, 336 of them freed when A finished, so its last 128 positions held 100 slots both cached and freed.
B0_FREED_IN_WINDOW = 100
A_MIN_TOKENS = 4
HEAD_N = 32


# Each prose step's prompt set, as state.sh records it.
PROMPT_SET = {"0c": "natural", "0d": "natural-prefix"}


def c0_identity(r, st, cdir, step="0c"):
    """Step 0b's conditions, plus 0c's or 0d's prompts and the attention backend 0b ran."""
    bad = b0_identity(r, st, cdir)
    if st.get("prompt_set") != PROMPT_SET[step]:
        bad.append(f"the prompt set is {st.get('prompt_set')}, not step {step}'s {PROMPT_SET[step]}")
    if r["attention_backend"] != "flashinfer":
        bad.append(f"the attention backend is {r['attention_backend']}, not 0b's flashinfer")
    return bad


def reference_gate(arm, r):
    """Why one arm's reference B cannot be compared against, or [] when it can."""
    ref = r["b_ref"]
    if not ref or len(ref) > B_NEW:
        return [f"{arm}'s reference B has {len(ref or [])} tokens, not 1 to {B_NEW}"]
    bad = []
    if len(set(ref)) < REF_MIN_DISTINCT:
        bad.append(f"{arm}'s reference B has {len(set(ref))} distinct token(s) of {len(ref)}, under {REF_MIN_DISTINCT}")
    if ref[0] == EOS_ID:
        bad.append(f"{arm}'s reference B starts with EOS (id {EOS_ID})")
    return bad


def shape_gate(shape):
    """Why B's prompt, as the workload built it, does not reach as far into A's freed slots as step 0b's did, or [] when it does.

    The shape assumes A's shortest answer, one token, so it holds whatever A says before its EOS.
    """
    if not isinstance(shape, dict) or not all(is_int(shape.get(k)) for k in ("b_len", "shared", "freed_cached_in_b_window")):
        return ["B's prompt shape (run/b-shape.json) is missing or incomplete"]
    bad = []
    if shape.get("bos_first") is not True:
        bad.append("A's prompt does not start with the tokenizer's BOS")
    # B's cached prefix must run past one whole window, so its attention can reach a slot only the tree holds.
    if shape["shared"] <= WINDOW:
        bad.append(f"B shares {shape['shared']} tokens with A's prompt, not more than one window of {WINDOW}")
    if shape["freed_cached_in_b_window"] < B0_FREED_IN_WINDOW:
        bad.append(f"B's last {WINDOW} positions hold {shape['freed_cached_in_b_window']} freed cached slots, under 0b's {B0_FREED_IN_WINDOW}")
    return bad


def prefix_gate(shape):
    """Why step 0d's B is not the recorded B cut from A's own prompt, or [] when it is.

    Step 0c's B ended in a question and its reference answered EOS at once; step 0d's B is A's ids up to A's third paragraph, so B can hold nothing A's prompt does not.
    """
    if not isinstance(shape, dict) or not all(is_int(shape.get(k)) for k in ("b_len", "shared")):
        return ["B's prompt shape (run/b-shape.json) is missing or incomplete"]
    bad = []
    if shape.get("prompt_set") != "natural-prefix":
        bad.append(f"B's prompt shape is step {shape.get('prompt_set')}'s, not natural-prefix")
    if shape.get("b_ids_recorded") is not True:
        bad.append("B's ids are not shown to be the recorded ones (workload.py B0D_IDS)")
    if shape["shared"] != shape["b_len"]:
        bad.append(f"B's {shape['b_len']} ids are not a prefix of A's prompt: they share {shape['shared']}")
    return bad


def a_gate(arm, n):
    """Why A did not run long enough on decode for its window to retire a slot, or [] when it did."""
    # A request whose answer ends at its prebuilt token is released before any decode forward (batch_result_processor.py process_batch_result_prebuilt).
    # Decode retires window slots only from a request's second decode forward on (schedule_batch.py maybe_evict_swa, decode_batch_idx >= 1), which gives its third token.
    # So A must answer past that, and a fourth token shows the request ran on after the forward that retired its slots.
    if not is_int(n) or n < A_MIN_TOKENS:
        return [f"{arm}'s A answered {n} token(s), under the {A_MIN_TOKENS} that show its window retired slots"]
    return []


def reached_gate(arm, r, shape, prefix):
    """Why B did not attend over slots the decode radix cache held, or [] when the decode prefix it was sent from reaches into its window.

    PREFIX is the decode prefix length the prefill's sender popped for B's room (probe).
    The decode answer's cached_tokens is not used, since SGLang reports there the larger of the prefill's hit and the decode's.
    """
    c = prefix
    if not isinstance(shape, dict) or not is_int(shape.get("b_len")):
        return [f"{arm}'s B has no recorded length to place its cached tokens against"]
    # The shape describes the prompt the workload built, so B must be shown to have sent that prompt and not another.
    if r["b_prompt_len"] != shape["b_len"]:
        return [f"{arm}'s B sent {r['b_prompt_len']} tokens, not the {shape['b_len']} of the prompt its shape describes"]
    if not is_int(c):
        return [f"{arm}'s B has no decode prefix length from the probe to place against its window"]
    if c <= shape["b_len"] - WINDOW:
        return [f"{arm}'s B was sent from a decode prefix of {c} tokens, so none of its last {WINDOW} positions came from the decode radix cache"]
    return []


def arm_lines(arm, r, cdir):
    """What one arm's B did against its reference, whatever the gates say."""
    b, ref = r["b"] or [], r["b_ref"] or []
    same = sum(1 for x, y in zip(b, ref) if x == y)
    heads = [(load(f"{cdir}/{f}") or {}).get("text_head") for f in ("run/b.json", "ref/b-ref.json")]
    return [f"arm {arm}: first_differing_token={r['b_first_diff']} exact_match={same}/{max(len(b), len(ref))} b_tokens={len(b)} ref_tokens={len(ref)} max_logprob_diff={r['b_max_logprob_diff']}"
            f" leak_lines={r['decode_leak']} fault_lines={r['decode_fault']} a_tokens={r['a_tokens']} b_decode_prefix={r.get('b_decode_prefix')} b_cached_tokens={r['b_cached_tokens']}",
            f"  B, first {HEAD_N} tokens:   {json.dumps(heads[0])}",
            f"  ref, first {HEAD_N} tokens: {json.dumps(heads[1])}"]


def main_0c(run, step="0c"):
    inv = inventory(run, step)
    ext_bad = extension_problems(inv)
    res, shapes, out = {}, {}, []
    for a in E2E_ARMS:
        cdir = os.path.join(run, f"e2e-{a}")
        r = e2e(run, a, ext_bad, eos_stop=True)
        r["identity"] += c0_identity(r, kv(os.path.join(cdir, "state.txt")), cdir, step)
        res[a] = r
        shapes[a] = load(os.path.join(cdir, "run", "b-shape.json"))
    out += e2e_lines(res) + inventory_lines(inv, ext_bad)
    shape = shapes["A"]
    if isinstance(shape, dict) and all(is_int(shape.get(k)) for k in ("a_len", "b_len", "shared", "a_row", "freed_end", "b_window_start", "freed_cached_in_b_window")):
        out.append(f"B's prompt: {shape['b_len']} tokens (A's prompt {shape['a_len']}, shared {shape['shared']}); with A's shortest answer its row is {shape['a_row']},"
                   f" so slots 0 to {shape['freed_end'] - 1} are freed at interval 1; B's last {WINDOW} positions ({shape['b_window_start']} to {shape['b_len'] - 1})"
                   f" hold {shape['freed_cached_in_b_window']} of them; 0b's B held {B0_FREED_IN_WINDOW}")
    gate = []
    if shapes["A"] != shapes["C"]:
        gate.append("A's and C's cycles built different B prompts")
    gate += shape_gate(shape)
    if step == "0d":
        gate += prefix_gate(shape)
    for a in E2E_ARMS:
        room = res[a]["b_room"]
        prefix = transfer_probe(os.path.join(run, f"e2e-{a}")).get(room, {}).get("decode_prefix_len") if is_int(room) else None
        res[a]["b_decode_prefix"] = prefix
        gate += a_gate(a, res[a]["a_tokens"]) + reference_gate(a, res[a]) + reached_gate(a, res[a], shape, prefix)
    for a in E2E_ARMS:
        out += arm_lines(a, res[a], os.path.join(run, f"e2e-{a}"))
    verdict = e2e_verdict(res["A"], res["C"])
    # A void pair is void whatever the gate says; a pair that is whole but whose reference cannot be compared against is not run, not judged.
    if verdict.startswith("void"):
        out.append(f"e2e_verdict={verdict}")
    elif gate:
        verdict = "NOT RUN"
        out.append(f"e2e_verdict=NOT RUN: {'; '.join(gate)}")
    else:
        out.append(f"e2e_verdict={verdict}")
    out += [f"GATE: {x}" for x in gate]
    if verdict != "NOT RUN":
        for x, f in (("c_e2e_completed", c_completed(res["C"])), ("c_matches_reference", c_matches(res["C"])), ("c_clean", c_clean(res["C"])), ("a_shows_bug", a_shows_bug(res["A"]))):
            out.append(f"{x}={f}")
    print("\n".join(out))
    return 0 if verdict == "confirmed" else 2


SMOKE_CYCLE = "refsmoke-C"


def main_0c_smoke(run, step="0c-smoke"):
    """Step 0c's or 0d's smoke: whether the reference for B's prose prompt passes the gate, on the pair the full run's references use."""
    full = step.removesuffix("-smoke")
    cdir = os.path.join(run, SMOKE_CYCLE)
    st = kv(os.path.join(cdir, "state.txt"))
    void_why = []
    # The smoke's pair is arm C's tree with its decode radix cache off and interval 1, as every reference pair is.
    for k, want in (("state", "after"), ("image_tree", "ok"), ("state_tree", "ok"), ("overlay", "ok"), ("transport", RUN4_TRANSPORT),
                    ("prompt_set", PROMPT_SET[full]), ("decode_pool_requested", str(B0_POOL)), ("ref_rc", "0")):
        if st.get(k) != want:
            void_why.append(f"{k} is {st.get(k)}, not {want}")
    # The servers must be shown to have run the fix's code, as identity() holds every full-run cycle to it.
    for k, want in (("loaded_mismatched", "0"), ("radix_cache_blob", blob_of("after")), ("fix_line_count", FIX_LINES["after"])):
        if st.get(k) != want:
            void_why.append(f"{k} is {st.get(k)}, not {want}")
    if not st.get("src_root") or st.get("radix_cache_file") != os.path.join(st["src_root"], RC_PATH):
        void_why.append(f"radix_cache imported from {st.get('radix_cache_file')}")
    if "decode" not in set(filter(None, st.get("radix_cache_loaded_by", "").split(","))):
        void_why.append("no decode process is shown to have imported radix_cache.py")
    rb = load(os.path.join(cdir, "ref", "b-ref.json")) or {}
    ra = load(os.path.join(cdir, "ref", "a-ref.json")) or {}
    shape = load(os.path.join(cdir, "ref", "b-shape.json"))
    out = [f"SMOKE {SMOKE_CYCLE}: transport={st.get('transport')} decode_pool={st.get('decode_pool_actual')} ref_rc={st.get('ref_rc')}"
           f" b_prompt={(shape or {}).get('b_len')} tokens, reference {len(ids(rb) or [])} tokens, finish {rb.get('finish_reason')}",
           f"  reference, first {HEAD_N} tokens: {json.dumps(rb.get('text_head'))}",
           f"  A on the same pair: {len(ids(ra) or [])} tokens, finish {ra.get('finish_reason')}"]
    gate = reference_gate("the smoke", {"b_ref": ids(rb)}) + shape_gate(shape) + a_gate("the smoke", len(ids(ra) or []))
    if full == "0d":
        gate += prefix_gate(shape)
        # The reference in full, pass or fail, so a smoke that fails again leaves the runtime session the whole answer and not its first 32 tokens.
        out += [f"  reference, in full: {len(ids(rb) or [])} ids {json.dumps(ids(rb))}",
                f"  reference text, in full: {json.dumps(rb.get('text'))}",
                f"  reference logprobs, in full: {json.dumps(rb.get('output_logprobs'))}",
                f"  A on the same pair, text in full: {json.dumps(ra.get('text'))}"]
    # The full run takes a reference only when it stopped at EOS or at its cap with no request error, so the smoke holds it to the same.
    err = rb.get("decode_error") or rb.get("prefill_error")
    if err or not whole(rb, B_NEW, True):
        gate.append(f"the smoke's reference B is not whole ({len(ids(rb) or [])} tokens, finish {rb.get('finish_reason')}, error {err})")
    # A is held to the same, since the full run voids a cycle whose A or A-ref is not whole.
    a_err = ra.get("decode_error") or ra.get("prefill_error")
    if a_err or not whole(ra, A_NEW, True):
        gate.append(f"the smoke's A is not whole ({len(ids(ra) or [])} tokens, finish {ra.get('finish_reason')}, error {a_err})")
    # The full run voids a pair whose reference servers logged a pool check or a fault, so the smoke reads both of its logs from where the workload began.
    for name in ("prefill", "decode"):
        scan = log_scan(cdir, st, name)
        if scan is None:
            void_why.append(f"{name}'s log or its workload offset is missing")
        elif scan["leak"] or scan["fault"]:
            void_why.append(f"{name} logged {len(scan['leak'])} pool-check and {len(scan['fault'])} fault line(s)")
    if void_why:
        out.append(f"  VOID: {'; '.join(void_why)}")
        out.append("smoke_gate=UNKNOWN: the smoke cycle is not shown to be the full run's reference pair")
        print("\n".join(out))
        return 2
    out.append(f"smoke_gate={'FAIL: ' + '; '.join(gate) if gate else 'PASS'}")
    print("\n".join(out))
    return 2 if gate else 0


def main():
    steps = {"0": main_0, "0b": main_0b, "0c": main_0c, "0c-smoke": main_0c_smoke, "0d": main_0c, "0d-smoke": main_0c_smoke}
    if len(sys.argv) != 3 or sys.argv[2] not in steps:
        sys.stderr.write("usage: verdict.py RUN_DIR 0|0b|0c|0c-smoke|0d|0d-smoke\n")
        return 2
    if sys.argv[2] in ("0c", "0c-smoke", "0d", "0d-smoke"):
        return steps[sys.argv[2]](sys.argv[1], sys.argv[2])
    return steps[sys.argv[2]](sys.argv[1])


if __name__ == "__main__":
    sys.exit(main())
