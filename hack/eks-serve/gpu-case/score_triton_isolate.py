#!/usr/bin/env python3
"""Scores the Triton phase that holds the vLLM build fixed, against the rules registered before the run.

  python3 -I hack/eks-serve/gpu-case/score_triton_isolate.py <phase directory> <rounds> <sweeps per round>
  python3 -I hack/eks-serve/gpu-case/score_triton_isolate.py --identity <phase directory> <round>
  python3 -I hack/eks-serve/gpu-case/score_triton_isolate.py --cell <result.json> <prompts> <input> <output> <concurrency>
  python3 -I hack/eks-serve/gpu-case/score_triton_isolate.py --pair <vllm result.json> <triton result.json> <concurrency>

The two short forms are what triton.sh runs during the phase, so it stops on a failed gate before spending more cards:
--identity checks G1 and G2 for one round once both engines are Ready, --cell checks one result and its prompt log as
it is copied, and --pair checks G3's prompts and G5's texts for a cell once both arms have run it.

Both arms run the same Triton 26.10 image: one as `vllm serve`, one as Triton's OpenAI frontend over its vLLM backend.
So a difference between them is the serving path's (frontend, Triton core, Python backend), not the vLLM build's.
That reading holds only if the run shows the arms were the same everywhere else, so the gates come first:

  G1  in each round both Pods ran the same image digest, and it is the one triton.sh pinned (pinned-image.txt)
  G2  in each round both engines resolved the registered settings, and the same values for every setting in
      SAME_SETTINGS, as printed by engine-hook/sitecustomize.py; their "Initializing a V1 LLM engine" lines also match
  G3  every request of every cell had the registered input and output token counts, and the two arms were sent the
      same prompts (the same sha256 multiset, from the patched client's prompt log)
  G4  every cell is present and complete, labelled as the cell it is, and its throughput is its tokens over its duration
  G5  the two arms returned the same text for every prompt at concurrency 1

Exit status: 0 every gate passed; 2 a cell is missing or incomplete (G4); 3 token counts or prompts differ (G3);
4 the image or engine configuration differs or was not recorded (G1, G2); 5 G1 to G4 passed and G5 did not.
With exit 5 the table is printed, but no difference may be attributed to the serving path, because the two arms did not
compute the same tokens.
G6 is reported, not gated: when a response does not stream one chunk per output token, its TTFT and TPOT are times of
chunks, not of tokens, so those columns are withheld for that shape and concurrency; throughput does not depend on it.

The decision rules below were registered in the design before the run.
Changing them after reading the data would make the verdict a description of this data, not a test.
"""

import json
import math
import os
import statistics
import sys

TARGETS = ("vllm", "triton")
# name: (input tokens, output tokens, {concurrency: prompts}); mirrors SHAPES in triton.sh, and
# test_score_triton_isolate.py fails if the two drift apart.
SHAPES = {
    "i1024o128": (1024, 128, {1: 96, 4: 200, 16: 600}),
    "i256o512": (256, 512, {1: 24, 4: 96, 16: 192}),
    # The output-length series: the same 32 prompts of 1,024 tokens at concurrency 1, three output lengths.
    "len128": (1024, 128, {1: 32}),
    "len256": (1024, 256, {1: 32}),
    "len512": (1024, 512, {1: 32}),
}
SERIES = ("len128", "len256", "len512")
# The one comparison the run is registered to decide; every other cell is a secondary, pointwise interval.
PRIMARY = ("i1024o128", 16)
# A difference smaller than this is registered as no practical difference.
# It is fixed before the run and does not widen with the run's own spread, so a noisy run reads inconclusive.
EQUIV_PP = 0.5
# The settings triton.sh gives both engines, as the engine resolves them.
REGISTERED = {
    ("model_config", "model"): "Qwen/Qwen2.5-3B-Instruct",
    ("model_config", "revision"): "aa8e72537993ba99e69dfaafa59ed015b17504d1",
    ("model_config", "tokenizer_revision"): "aa8e72537993ba99e69dfaafa59ed015b17504d1",
    ("model_config", "dtype"): "torch.float16",
    ("model_config", "max_model_len"): 16384,
    ("model_config", "generation_config"): "vllm",
    ("scheduler_config", "max_num_seqs"): 64,
    ("scheduler_config", "max_num_batched_tokens"): 512,
    ("scheduler_config", "async_scheduling"): False,
    ("cache_config", "gpu_memory_utilization"): 0.8,
    ("cache_config", "enable_prefix_caching"): False,
}
# Settings nobody set that still change scheduling or kernels; both arms must have resolved the same value.
SAME_SETTINGS = (
    ("model_config", "seed"), ("model_config", "enforce_eager"), ("model_config", "quantization"),
    ("scheduler_config", "enable_chunked_prefill"), ("scheduler_config", "policy"),
    ("scheduler_config", "long_prefill_token_threshold"),
    ("cache_config", "block_size"), ("cache_config", "cache_dtype"), ("cache_config", "kv_cache_memory_bytes"),
    ("parallel_config", "tensor_parallel_size"), ("parallel_config", "pipeline_parallel_size"),
    ("parallel_config", "data_parallel_size"),
    ("compilation_config", "mode"), ("compilation_config", "cudagraph_mode"),
    ("compilation_config", "cudagraph_capture_sizes"), ("compilation_config", "max_cudagraph_capture_size"),
)
HOOK_MARK = "GPUCASE-RESOLVED-CONFIG "
CONFIG_MARK = "Initializing a V1 LLM engine"
# Two-sided 95% Student t quantiles by degrees of freedom.
T975 = {1: 12.706, 2: 4.303, 3: 3.182, 4: 2.776, 5: 2.571, 6: 2.447, 7: 2.365, 8: 2.306, 9: 2.262, 10: 2.228, 11: 2.201}


def sweeps_of(rounds, sweeps):
    """(label, file prefix, which engine ran first) for every sweep, in triton.sh's order.

    Rounds alternate the node assignment (odd: vLLM on the first node), and the first engine alternates by pairs of
    rounds, so with four rounds of one sweep each assignment runs once with each engine first.
    """
    out = []
    for r in range(1, rounds + 1):
        for k in range(1, sweeps + 1):
            g = ((r - 1) // 2) * sweeps + (k - 1)
            out.append((f"{r}.s{k}", f"round{r}-s{k}", "vllm" if g % 2 == 0 else "triton"))
    return out


def round_means(pairs):
    """The mean of each round's values, in round order, from (sweep label, value) pairs.

    Sweeps within a round share one deployment of both engines, so they are not independent; the round is the replicate,
    and an interval over sweeps would count one deployment several times.
    """
    by = {}
    for label, x in pairs:
        by.setdefault(int(label.split(".")[0]), []).append(x)
    return [statistics.fmean(by[r]) for r in sorted(by)]


def figure(j, key, spec):
    """One figure of a result file for the table, or "-" when it is absent or not a number.

    Such a row is already refused by its note, and a NaN default would still print as "nan", which reads as measured.
    """
    v = j.get(key)
    return "-" if not isinstance(v, (int, float)) or math.isnan(v) else format(v, spec)


def interval(xs):
    """(mean, low, high) with a 95% t interval; low and high are None for fewer than two values."""
    m = statistics.fmean(xs)
    if len(xs) < 2:
        return m, None, None
    h = T975[len(xs) - 1] * statistics.stdev(xs) / math.sqrt(len(xs))
    return m, m - h, m + h


def fmt(xs, unit=""):
    m, lo, hi = interval(xs)
    if lo is None:
        return f"{m:+.3f}{unit} (one round, no interval)"
    return f"{m:+.3f}{unit} ({lo:+.3f} to {hi:+.3f})"


def verdict(xs):
    """The registered reading of per-sweep percentage differences in output throughput."""
    m, lo, hi = interval(xs)
    if lo is None:
        return "inconclusive (one round)"
    inside = -EQUIV_PP < lo and hi < EQUIV_PP
    if lo > 0 or hi < 0:
        tail = f", less than {EQUIV_PP} pp" if inside else ""
        return f"Triton's serving path changes output throughput by {m:+.2f}%{tail}"
    if inside:
        return f"no difference of {EQUIV_PP} pp or more"
    return "inconclusive"


def read_lines(path):
    if not os.path.exists(path):
        return None
    with open(path) as f:
        return [line.rstrip("\n") for line in f if line.strip()]


def is_stub(d):
    """True for a kind rehearsal, whose pinned image is the Python image standing in for both arms."""
    pin = read_lines(os.path.join(d, "pinned-image.txt"))
    return bool(pin) and "tritonserver" not in pin[0]


def resolved_config(d, r, t):
    """The engine's resolved configuration from round r's log of arm t, or None."""
    for line in read_lines(os.path.join(d, f"round{r}-{t}-resolved-config.txt")) or []:
        if HOOK_MARK in line:
            try:
                return json.loads(line[line.index(HOOK_MARK) + len(HOOK_MARK):])
            except ValueError:
                return None
    return None


def identity_gates(d, stub, rounds):
    """G1 and G2 for the given rounds; returns a list of failures."""
    bad = []
    pin = read_lines(os.path.join(d, "pinned-image.txt"))
    digest = pin[0].split("@")[-1] if pin else None
    if not digest or not digest.startswith("sha256:"):
        bad.append("G1: pinned-image.txt does not hold a digest")
    for r in rounds:
        ids = {}
        for line in read_lines(os.path.join(d, f"round{r}-image-ids.txt")) or []:
            name, _, image_id = line.partition(" ")
            ids[name] = image_id
        for t in TARGETS:
            if not ids.get(t):
                bad.append(f"G1: round {r}: no image ID recorded for {t}")
            elif digest and not ids[t].endswith(digest) and not stub:
                # The kind rehearsal's runtime may report the platform manifest's digest, not the pinned index's.
                bad.append(f"G1: round {r}: {t} ran {ids[t]}, not the pinned {digest}")
        if ids.get("vllm") and ids.get("triton") and ids["vllm"] != ids["triton"]:
            bad.append(f"G1: round {r}: the two arms ran different images")
        lines = {}
        for t in TARGETS:
            got = read_lines(os.path.join(d, f"round{r}-{t}-engine-config.txt"))
            if not got or CONFIG_MARK not in got[0]:
                bad.append(f"G2: round {r}: no engine configuration line recorded for {t}")
            else:
                # The line's prefix carries a timestamp and a process ID; the configuration starts at the marker.
                lines[t] = got[0][got[0].index(CONFIG_MARK):]
        if len(lines) == 2 and lines["vllm"] != lines["triton"]:
            bad.append(f"G2: round {r}: the engines logged different configuration lines")
        cfg = {t: resolved_config(d, r, t) for t in TARGETS}
        for t in TARGETS:
            if cfg[t] is None or "error" in cfg[t]:
                bad.append(f"G2: round {r}: no resolved configuration recorded for {t}")
        if None in cfg.values() or any("error" in c for c in cfg.values()):
            continue
        for (section, key), want in REGISTERED.items():
            for t in TARGETS:
                got = cfg[t].get(section, {}).get(key, "<absent>")
                if got != want:
                    bad.append(f"G2: round {r}: {t} resolved {section}.{key} = {got!r}, registered {want!r}")
        for section, key in SAME_SETTINGS:
            a, b = (cfg[t].get(section, {}).get(key, "<absent>") for t in TARGETS)
            # Two absent values would compare equal, and a gate on a setting neither record holds checks nothing.
            if "<absent>" in (a, b):
                bad.append(f"G2: round {r}: {section}.{key} is not recorded (vllm {a!r}, triton {b!r})")
            elif a != b:
                bad.append(f"G2: round {r}: {section}.{key} is {a!r} for vllm and {b!r} for triton")
    return bad


def other_setting_differences(d, rounds):
    """Resolved settings outside the gate that differ between the arms, for the record."""
    out = []
    for r in rounds:
        cfg = {t: resolved_config(d, r, t) for t in TARGETS}
        if None in cfg.values():
            continue
        gated = set(REGISTERED) | set(SAME_SETTINGS)
        for section in sorted(set(cfg["vllm"]) | set(cfg["triton"])):
            a, b = cfg["vllm"].get(section), cfg["triton"].get(section)
            if not isinstance(a, dict) or not isinstance(b, dict):
                if a != b:
                    out.append(f"round {r}: {section}: vllm {a!r}, triton {b!r}")
                continue
            for key in sorted(set(a) | set(b)):
                if (section, key) not in gated and a.get(key) != b.get(key):
                    out.append(f"round {r}: {section}.{key}: vllm {a.get(key)!r}, triton {b.get(key)!r}")
    return out


# What each arm's client names the model, so a result filed under the other arm's name is refused.
MODEL_IDS = {"vllm": "Qwen/Qwen2.5-3B-Instruct", "triton": "qwen"}
# The summary figures the comparison reads; each must be a finite positive number.
FIGURES = ("output_throughput", "duration", "mean_ttft_ms", "mean_tpot_ms", "p99_ttft_ms", "mean_e2el_ms")
# The pinned client records a TPOT of zero when a response streams in one chunk, so its latency equals its TTFT.
# That delivery is G6's to report, and it withholds timing differences rather than voiding the cell's throughput.
ZERO_ALLOWED = ("mean_tpot_ms",)


def cell_problems(j, prompts, inp, outp, c, target=None):
    """(incomplete, token) problems of one result file, as lists of strings."""
    incomplete, tokens = [], []
    if target and j.get("model_id") != MODEL_IDS[target]:
        incomplete.append(f"MODEL {j.get('model_id')!r} IS NOT THE {target} ARM'S {MODEL_IDS[target]!r}")
    # A result with no start time cannot be told apart from a copy of another, so it is refused here, where both the
    # per-cell check and the final scorer read it.
    if not isinstance(j.get("date"), str) or not j["date"].strip():
        incomplete.append("NO RESULT DATE")
    if j.get("completed") != prompts or j.get("failed", 0):
        incomplete.append(f"INCOMPLETE: {j.get('completed')} of {prompts} completed, {j.get('failed')} failed")
        # The patched client puts the reason a request did not count into its error, so the first one is shown.
        first = next((e for e in j.get("errors") or [] if e), "")
        if first:
            incomplete.append("first error: " + first.strip().splitlines()[-1][:200])
    # A file copied under the wrong name would otherwise be read as another cell's measurement.
    if j.get("num_prompts") != prompts or j.get("max_concurrency") != c:
        incomplete.append(f"CELL IS num_prompts {j.get('num_prompts')}, max_concurrency {j.get('max_concurrency')}")
    texts = j.get("generated_texts")
    if texts is None or len(texts) != j.get("completed"):
        incomplete.append("GENERATED TEXTS NOT ONE PER REQUEST")
    ins, outs = j.get("input_lens"), j.get("output_lens")
    if ins is None or outs is None or len(ins) != prompts or len(outs) != prompts:
        tokens.append("PER-REQUEST TOKEN COUNTS NOT RECORDED FOR EVERY REQUEST")
    else:
        wrong_in = sum(1 for x in ins if x != inp)
        wrong_out = sum(1 for x in outs if x != outp)
        if wrong_in or wrong_out:
            tokens.append(f"TOKENS: {wrong_in} inputs not {inp}, {wrong_out} outputs not {outp}")
    # Output throughput is the client's total output over its duration; a value that is not is not this cell's.
    # The kind rehearsal's stub client writes the same fields, so these checks run there too.
    tot, dur, tput = j.get("total_output_tokens"), j.get("duration"), j.get("output_throughput")
    if tot != prompts * outp:
        tokens.append(f"TOTAL OUTPUT {tot}, registered {prompts * outp}")
    elif not dur or tput is None or abs(tput - tot / dur) > 1e-6 * max(1.0, tput):
        tokens.append(f"OUTPUT THROUGHPUT {tput} IS NOT {tot} TOKENS OVER {dur} S")
    # A NaN compares false with everything, so it would pass the check above; each figure is tested on its own.
    bad = [k for k in FIGURES if not (isinstance(j.get(k), (int, float)) and math.isfinite(j[k])
                                      and (j[k] > 0 or (k in ZERO_ALLOWED and j[k] == 0)))]
    if bad:
        tokens.append("NOT A FINITE POSITIVE NUMBER: " + ", ".join(bad))
    # The mean E2E drives the output-length fit, so it must be the mean of the per-request latencies saved with it.
    lat = j.get("latencies")
    if not isinstance(lat, list) or len(lat) != prompts:
        tokens.append("PER-REQUEST LATENCIES NOT RECORDED FOR EVERY REQUEST")
    # A NaN latency makes the mean NaN, and the comparison below is then false, so each latency is tested first.
    elif not all(isinstance(x, (int, float)) and math.isfinite(x) and x > 0 for x in lat):
        tokens.append("A PER-REQUEST LATENCY IS NOT A FINITE POSITIVE NUMBER")
    elif "mean_e2el_ms" not in bad and abs(1000.0 * statistics.fmean(lat) - j["mean_e2el_ms"]) > 1e-6 * j["mean_e2el_ms"]:
        tokens.append(f"MEAN E2E {j['mean_e2el_ms']} MS IS NOT THE MEAN OF ITS {len(lat)} LATENCIES")
    return incomplete, tokens


def figures_finite(j):
    """True when every compared figure and every per-request latency is a finite number."""
    lat = j.get("latencies")
    nums = [j.get(k) for k in FIGURES] + (lat if isinstance(lat, list) else [])
    return all(isinstance(x, (int, float)) and math.isfinite(x) for x in nums)


def prompt_log(path):
    """The sorted sha256 list of the patched client's prompt log, or None."""
    lines = read_lines(path)
    return None if lines is None else sorted(line.split()[0] for line in lines)


def one_chunk_per_token(j, outp, prompts):
    """True when every request streamed as many chunks as output tokens (outp - 1 inter-chunk gaps).

    Equal counts do not show that chunk boundaries are token boundaries, only that the counts agree.
    """
    itls = j.get("itls")
    return isinstance(itls, list) and len(itls) == prompts and all(len(x) == outp - 1 for x in itls)


def main(d, rounds, sweeps):
    sw = sweeps_of(rounds, sweeps)
    incomplete, differ = [], []
    results = {}
    stub = is_stub(d)
    chunked = {}
    # Each result's start time, so one file copied to two cells, two arms or two rounds is refused.
    stamps = {}
    print("sweep | engine | shape | concurrency | completed | failed | output tok/s | mean TTFT ms | mean TPOT ms | "
          "TTFT p99 ms | mean E2E ms | note")
    for label, prefix, _ in sw:
        for shape, (inp, outp, prompts) in SHAPES.items():
            for c, n in prompts.items():
                rows = {}
                for t in TARGETS:
                    f = os.path.join(d, f"{prefix}-{t}-{shape}-c{c}.json")
                    if not os.path.exists(f):
                        print(f"{label} | {t} | {shape} | {c} | MISSING")
                        incomplete.append(f"{label} {t} {shape} c{c}: missing")
                        continue
                    with open(f) as fh:
                        j = json.load(fh)
                    inc, tok = cell_problems(j, n, inp, outp, c, t)
                    stamp = j.get("date")
                    # A date that is not a string is already refused above, and is not a key to compare.
                    if isinstance(stamp, str) and stamp.strip():
                        if stamp in stamps:
                            inc.append(f"SAME RESULT DATE {stamp} AS {stamps[stamp]}")
                        stamps.setdefault(stamp, f"{label} {t} {shape} c{c}")
                    hashes = prompt_log(f[: -len(".json")] + ".prompts")
                    if hashes is None or len(hashes) != n:
                        tok.append(f"PROMPT LOG HOLDS {None if hashes is None else len(hashes)} of {n} prompts")
                    notes = inc + tok
                    if inc:
                        incomplete.append(f"{label} {t} {shape} c{c}")
                    if tok:
                        differ.append(f"{label} {t} {shape} c{c}")
                    if j.get("stub"):
                        notes.append("stub")
                    if not one_chunk_per_token(j, outp, n):
                        chunked[(shape, c)] = True
                        notes.append("G6: chunk count is not the token count")
                    j["_hashes"] = hashes
                    # An incomplete cell is reported and refused, but its figures are not compared: a cell with every
                    # request failed has no throughput to divide by.
                    # A cell whose figures are not all finite is left out of the comparison as well, because one NaN
                    # in a round's values makes the interval itself fail before the refusal is printed.
                    j["_incomplete"] = bool(inc) or not figures_finite(j)
                    rows[t] = j
                    print(f"{label} | {t} | {shape} | {c} | {j.get('completed')} | {j.get('failed')} | "
                          f"{figure(j, 'output_throughput', '.2f')} | {figure(j, 'mean_ttft_ms', '.2f')} | "
                          f"{figure(j, 'mean_tpot_ms', '.3f')} | {figure(j, 'p99_ttft_ms', '.1f')} | "
                          f"{figure(j, 'mean_e2el_ms', '.1f')} | {'; '.join(notes)}")
                if len(rows) == 2:
                    v, t = rows["vllm"], rows["triton"]
                    # The same seed and client send the same prompts, so the lists must match request by request.
                    if v.get("input_lens") != t.get("input_lens"):
                        print(f"{label} | both | {shape} | {c} | INPUT TOKENS DIFFER BETWEEN THE ARMS")
                        differ.append(f"{label} {shape} c{c}: input lists differ")
                    if v["_hashes"] is not None and v["_hashes"] != t["_hashes"]:
                        print(f"{label} | both | {shape} | {c} | THE ARMS WERE SENT DIFFERENT PROMPTS")
                        differ.append(f"{label} {shape} c{c}: prompts differ")
                    results[(label, shape, c)] = rows
    ident = identity_gates(d, stub, range(1, rounds + 1))
    for b in ident:
        print(b)

    g5, table = [], []
    for shape, (_, _, prompts) in SHAPES.items():
        for c in prompts:
            pct, dttft, dtpot, de2e = [], [], [], []
            same = total = 0
            for label, _, _ in sw:
                rows = results.get((label, shape, c))
                if not rows or rows["vllm"]["_incomplete"] or rows["triton"]["_incomplete"]:
                    continue
                v, t = rows["vllm"], rows["triton"]
                pct.append((label, 100.0 * (t["output_throughput"] / v["output_throughput"] - 1.0)))
                dttft.append((label, t["mean_ttft_ms"] - v["mean_ttft_ms"]))
                dtpot.append((label, t["mean_tpot_ms"] - v["mean_tpot_ms"]))
                de2e.append((label, t["mean_e2el_ms"] - v["mean_e2el_ms"]))
                vt, tt = v.get("generated_texts") or [], t.get("generated_texts") or []
                k = sum(1 for x, y in zip(vt, tt) if x == y)
                same, total = same + k, total + len(vt)
                if c == 1 and (k != len(vt) or len(vt) != len(tt)):
                    g5.append(f"G5: {label} {shape}: {k} of {len(vt)} texts identical at concurrency 1")
            if not pct:
                continue
            pct, dttft, dtpot, de2e = (round_means(x) for x in (pct, dttft, dtpot, de2e))
            table.append((shape, c, pct, dttft, dtpot, de2e, same, total))
    # A reading is a claim about the serving path, so it is printed only when every gate passed; otherwise the figures
    # are shown as observations of runs that did not meet the registration.
    passed = not (incomplete or differ or ident or g5)
    print()
    print("shape | concurrency | Triton output tok/s against vLLM, % (95% t over rounds) | reading | "
          "TTFT diff ms | TPOT diff ms | E2E diff ms | identical texts")
    for shape, c, pct, dttft, dtpot, de2e, same, total in table:
        tag = " (primary)" if (shape, c) == PRIMARY else ""
        timing = ("withheld, G6" if chunked.get((shape, c)) else f"{fmt(dttft)} | {fmt(dtpot)}").split(" | ")
        if len(timing) == 1:
            timing = timing * 2
        reading = verdict(pct) if passed else "not read, a gate failed"
        print(f"{shape} | {c}{tag} | {fmt(pct, '%')} | {reading} | {timing[0]} | {timing[1]} | {fmt(de2e)} | "
              f"{same} of {total}")
    series_summary(results, sw, passed)
    idle_cpu_summary(d, sw)
    for line in other_setting_differences(d, range(1, rounds + 1)):
        print("not gated, differs: " + line)
    for g in g5:
        print(g)

    if incomplete:
        print(f"{len(incomplete)} cell(s) missing or incomplete; this table is not a comparison", file=sys.stderr)
        return 2
    if differ:
        print(f"{len(differ)} token or prompt check(s) failed; the arms did not do the registered work", file=sys.stderr)
        return 3
    if ident:
        print(f"{len(ident)} identity check(s) failed; the arms may differ by more than the serving path",
              file=sys.stderr)
        return 4
    if g5:
        print("the arms returned different texts at concurrency 1; no difference is attributed to the serving path",
              file=sys.stderr)
        return 5
    return 0


def series_summary(results, sw, passed=True):
    """Per sweep, Triton's extra mean E2E latency at 128, 256 and 512 output tokens, fitted as a + b x tokens.

    The same seed and count should send the same prompts at the three lengths, so only the output length changes; a
    sweep whose prompt logs show otherwise is left out of the fit, because its three cells did not differ in one thing.
    b is the extra time per output token and a the extra time per request; each is read as present only when its
    interval excludes zero, and the result is described as consistent with that form, not as its mechanism.
    """
    xs = [SHAPES[s][1] for s in SERIES]
    a_list, b_list, resid, mixed = [], [], [], []
    for label, _, _ in sw:
        ys, hashes = [], []
        for s in SERIES:
            rows = results.get((label, s, 1))
            if not rows or rows["vllm"]["_incomplete"] or rows["triton"]["_incomplete"]:
                break
            ys.append(rows["triton"]["mean_e2el_ms"] - rows["vllm"]["mean_e2el_ms"])
            hashes.append(rows["vllm"]["_hashes"])
        if len(ys) != len(SERIES):
            continue
        if hashes[0] is None or any(h != hashes[0] for h in hashes):
            mixed.append(label)
            continue
        mx, my = statistics.fmean(xs), statistics.fmean(ys)
        b = sum((x - mx) * (y - my) for x, y in zip(xs, ys)) / sum((x - mx) ** 2 for x in xs)
        a = my - b * mx
        b_list.append((label, b))
        a_list.append((label, a))
        resid.append((label, ys[1] - (a + b * xs[1])))
    if mixed:
        print(f"output-length series: left out {', '.join(mixed)}, whose prompts were not the same at the three lengths")
    if not b_list:
        print("output-length series: not scored, no sweep has all its cells with the same prompts")
        return
    a_list, b_list, resid = round_means(a_list), round_means(b_list), round_means(resid)
    print(f"output-length series, concurrency 1, 32 prompts of 1,024 tokens: extra E2E = a + b x output tokens; "
          f"b = {fmt(b_list, ' ms/token')}, a = {fmt(a_list, ' ms')}, residual at 256 = {fmt(resid, ' ms')}")
    if not passed:
        print("  components not read, a gate failed")
        return
    # The fit is over 128 to 512 tokens, so the intercept is an extrapolation to no output, not a measured fixed cost.
    for name, xs_ in (("fitted per-output-token", b_list), ("fitted per-request", a_list)):
        _, lo, hi = interval(xs_)
        present = lo is not None and (lo > 0 or hi < 0)
        print(f"  {name} component: {'present' if present else 'not shown'}")


def idle_cpu_summary(d, sw):
    """CPU seconds the idle engine used while the other was measured, per measured arm, for the record.

    The client shares the idle engine's node, so this is the neighbour each arm's client had; it is not a gate.
    """
    used = {t: [] for t in TARGETS}
    for _, prefix, _ in sw:
        for shape, (_, _, prompts) in SHAPES.items():
            for c in prompts:
                for t in TARGETS:
                    lines = read_lines(os.path.join(d, f"{prefix}-{t}-{shape}-c{c}.idle-cpu.txt")) or []
                    parts = lines[0].split() if lines else []
                    if len(parts) == 3 and parts[1].isdigit() and parts[2].isdigit():
                        used[t].append((int(parts[2]) - int(parts[1])) / 1e6)
    for t in TARGETS:
        other = "triton" if t == "vllm" else "vllm"
        xs = used[t]
        if xs:
            print(f"idle {other} engine while {t} was measured: {statistics.fmean(xs):.2f} CPU s per cell "
                  f"(max {max(xs):.2f}, {len(xs)} cells)")
        else:
            print(f"idle {other} engine while {t} was measured: not recorded")


def check_round(d, r):
    bad = identity_gates(d, is_stub(d), (r,))
    print("; ".join(bad) if bad else f"round {r}: same image, registered and equal engine settings")
    return 4 if bad else 0


def check_cell(path, prompts, inp, outp, c):
    with open(path) as f:
        j = json.load(f)
    # The arm is in the file name (round1-s1-vllm-..., warmup-round1-triton), so a result of the other arm is refused.
    name = os.path.basename(path)
    target = next((t for t in TARGETS if f"-{t}-" in name or name.endswith(f"-{t}.json")), None)
    inc, tok = cell_problems(j, prompts, inp, outp, c, target)
    hashes = prompt_log(path[: -len(".json")] + ".prompts")
    if hashes is None or len(hashes) != prompts:
        tok.append(f"PROMPT LOG HOLDS {None if hashes is None else len(hashes)} of {prompts} prompts")
    print("; ".join(inc + tok) if inc or tok else "complete, every request's token counts as registered")
    return 2 if inc else 3 if tok else 0


def check_pair(vpath, tpath, c):
    """G3 and G5 for one cell once both arms have run it, so a difference stops the phase at the first cell it shows."""
    j = {}
    for t, path in (("vllm", vpath), ("triton", tpath)):
        with open(path) as f:
            j[t] = json.load(f)
        j[t]["_hashes"] = prompt_log(path[: -len(".json")] + ".prompts")
    bad = []
    if j["vllm"].get("input_lens") != j["triton"].get("input_lens"):
        bad.append("INPUT TOKENS DIFFER BETWEEN THE ARMS")
    if j["vllm"]["_hashes"] is None or j["vllm"]["_hashes"] != j["triton"]["_hashes"]:
        bad.append("THE ARMS WERE SENT DIFFERENT PROMPTS")
    if bad:
        print("; ".join(bad))
        return 3
    vt, tt = j["vllm"].get("generated_texts") or [], j["triton"].get("generated_texts") or []
    if c == 1 and (vt != tt or not vt):
        print(f"G5: {sum(1 for x, y in zip(vt, tt) if x == y)} of {len(vt)} texts identical at concurrency 1")
        return 5
    print("same prompts" + (", same texts" if c == 1 else ""))
    return 0


if __name__ == "__main__":
    a = sys.argv[1:]
    if a[:1] == ["--identity"] and len(a) == 3:
        sys.exit(check_round(a[1], int(a[2])))
    if a[:1] == ["--cell"] and len(a) == 6:
        sys.exit(check_cell(a[1], *map(int, a[2:])))
    if a[:1] == ["--pair"] and len(a) == 4:
        sys.exit(check_pair(a[1], a[2], int(a[3])))
    if len(a) == 3 and not a[0].startswith("--"):
        sys.exit(main(a[0], int(a[1]), int(a[2])))
    print("\n".join(__doc__.splitlines()[2:5]), file=sys.stderr)
    sys.exit(64)
