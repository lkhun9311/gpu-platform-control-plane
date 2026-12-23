#!/usr/bin/env python3
"""Tabulates the Triton against vLLM rounds that triton.sh wrote; it judges nothing, because no pass bar was registered.

  python3 -I hack/eks-serve/gpu-case/score_triton.py <phase directory> [sweeps per round, default 1]

With one sweep the files are round<r>-<engine>-c<c>.json, as on 2026-12-08, and the output is the table alone.
With more, they are round<r>-s<k>-<engine>-c<c>.json, the round column reads <r>.s<k>, and a summary follows the table:
per concurrency, Triton's mean TTFT less vLLM's in each sweep, their mean and a t interval over the sweeps, the same
split by which engine ran first, and, at concurrency 1, how many generated texts the two servers returned alike.

Each row is one `vllm bench serve` result file, the client's own numbers, never averaged across rounds or engines.
A table is only a comparison if every cell measured the same work, so the exit status says whether it did:

  0  every cell is present and complete, and the two servers were given and returned the same tokens
  2  a result file is missing, a cell has a failed request or fewer completions than prompts, a real cell records no
     input token total, or a cell's generated texts are not one per completed request
  3  every cell is complete, but a cell's token totals differ from its counterpart's or from the registered output length

triton.sh already stops a round whose client completed fewer than all its prompts.
This check is repeated here because the table is also re-made from a committed archive, where nothing else reads the counts.
A stub row (rehearse-triton-kind.sh) carries no token totals, so only its completions are checked and it is marked stub.
"""

import json
import math
import os
import statistics
import sys

ROUNDS = (1, 2)
TARGETS = ("vllm", "triton")
CONCURRENCY = (1, 4, 16)
# These mirror PROMPTS and OUTPUT_LEN in triton.sh; hack/test/check-triton-score.sh fails if they drift apart.
PROMPTS = 200
OUTPUT_LEN = 128
# Two-sided 95% Student t quantiles by degrees of freedom; two rounds of up to five sweeps give at most nine.
T975 = {1: 12.706, 2: 4.303, 3: 3.182, 4: 2.776, 5: 2.571, 6: 2.447, 7: 2.365, 8: 2.306, 9: 2.262}


def cells(r, sweeps):
    """The (label, file prefix, which engine ran first) of each sweep of round r, in triton.sh's order."""
    if sweeps == 1:
        return [(str(r), f"round{r}", "vllm" if r == 1 else "triton")]
    return [(f"{r}.s{k}", f"round{r}-s{k}", "vllm" if ((r - 1) * sweeps + k) % 2 == 1 else "triton")
            for k in range(1, sweeps + 1)]


def figure(j, key, spec):
    """One figure of a result file for the table, or "-" when the client did not write it.

    A NaN default would print as "nan", which reads as a figure that was measured.
    """
    v = j.get(key)
    return "-" if not isinstance(v, (int, float)) or math.isnan(v) else format(v, spec)


def interval(xs):
    """Mean and 95% t interval of xs, or the mean alone when there is one value."""
    m = statistics.fmean(xs)
    if len(xs) < 2:
        return f"{m:+.2f} ms (one sweep, no interval)"
    h = T975[len(xs) - 1] * statistics.stdev(xs) / math.sqrt(len(xs))
    return f"{m:+.2f} ms, 95% t interval {m - h:+.2f} to {m + h:+.2f} over {len(xs)} sweeps"


def summary(results, sweeps):
    """Prints the paired differences; results maps (label, first, engine, concurrency) to a complete result."""
    print()
    print("concurrency | Triton mean TTFT less vLLM's | vLLM first | Triton first | identical texts at c1")
    for c in CONCURRENCY:
        diff = {"vllm": [], "triton": []}
        same = total = 0
        recorded = True
        short = False
        for r in ROUNDS:
            for label, _, first in cells(r, sweeps):
                v, t = results.get((label, "vllm", c)), results.get((label, "triton", c))
                if v is None or t is None:
                    continue
                diff[first].append(t["mean_ttft_ms"] - v["mean_ttft_ms"])
                vt, tt = v.get("generated_texts"), t.get("generated_texts")
                if vt is None or tt is None:
                    recorded = False
                # Two arrays of equal length can both be short, and zipping them would shrink the denominator unseen.
                # main has already refused such a cell, so here the count is withheld rather than printed over fewer requests.
                elif len(vt) != PROMPTS or len(tt) != PROMPTS:
                    short = True
                else:
                    same += sum(1 for a, b in zip(vt, tt) if a == b)
                    total += len(vt)
        both = diff["vllm"] + diff["triton"]
        if not both:
            continue
        if c != 1:
            texts = "-"
        elif short:
            texts = "refused: a text array is not one per completed request"
        else:
            texts = f"{same} of {total}" if recorded and total else "not recorded"
        print(f"{c} | {interval(both)} | {interval(diff['vllm']) if diff['vllm'] else '-'} | "
              f"{interval(diff['triton']) if diff['triton'] else '-'} | {texts}")


def main(d, sweeps=1):
    print(
        "round | engine | concurrency | completed | failed | input tok | output tok | TTFT p50 ms | TTFT p99 ms | "
        "output tok/s | ready s | note"
    )
    incomplete = 0
    differ = 0
    results = {}
    for r in ROUNDS:
        ready = {}
        path = os.path.join(d, f"round{r}-ready-seconds.txt")
        if os.path.exists(path):
            for line in open(path):
                name, _, secs = line.strip().partition(" ")
                ready[name] = secs
        for label, prefix, _ in cells(r, sweeps):
            for c in CONCURRENCY:
                rows = {}
                for t in TARGETS:
                    f = os.path.join(d, f"{prefix}-{t}-c{c}.json")
                    if not os.path.exists(f):
                        print(f"{label} | {t} | {c} | MISSING")
                        incomplete += 1
                        continue
                    j = json.load(open(f))
                    notes = []
                    completed, failed = j.get("completed"), j.get("failed", 0)
                    # On 2026-12-08 three Triton files held 0 completed and 200 failed, with latencies of zero.
                    if completed != PROMPTS or failed:
                        notes.append(
                            f"INCOMPLETE: {completed} of {PROMPTS} completed, {failed} failed"
                        )
                        incomplete += 1
                    texts = j.get("generated_texts")
                    # The text parity counts one text per completed request, so an array of any other length is refused.
                    # Comparing the two arms' lengths with each other is not enough: both can be short by the same amount.
                    if texts is not None and len(texts) != completed:
                        notes.append(f"GENERATED TEXTS {len(texts)}, completed {completed}")
                        incomplete += 1
                    if j.get("stub"):
                        notes.append("stub")
                    else:
                        # Two absent input totals would compare equal below, so an absent one is refused on its own row.
                        if j.get("total_input_tokens") is None:
                            notes.append("INPUT TOKENS NOT RECORDED")
                            incomplete += 1
                        # --ignore-eos asks each request for exactly OUTPUT_LEN tokens.
                        # A server that stops early, or a client that counts the reply another way, changes tok/s without
                        # changing the work the column claims, so the total is checked rather than assumed.
                        out = j.get("total_output_tokens")
                        if out != PROMPTS * OUTPUT_LEN:
                            notes.append(
                                f"OUTPUT TOKENS {out}, registered {PROMPTS * OUTPUT_LEN}"
                            )
                            differ += 1
                        rows[t] = j
                        if completed == PROMPTS and not failed:
                            results[(label, t, c)] = j
                    print(
                        f"{label} | {t} | {c} | {completed} | {failed} | {j.get('total_input_tokens', '-')} | "
                        f"{j.get('total_output_tokens', '-')} | {figure(j, 'p50_ttft_ms', '.1f')} | "
                        f"{figure(j, 'p99_ttft_ms', '.1f')} | {figure(j, 'output_throughput', '.1f')} | "
                        f"{ready.get(t, '?')} | {'; '.join(notes)}"
                    )
                # Both clients use the same seed and tokenizer, so the two servers must have been sent the same prompts.
                ins = [rows[t].get("total_input_tokens") for t in rows]
                if len(rows) == 2 and None not in ins and ins[0] != ins[1]:
                    print(
                        f"{label} | both | {c} | INPUT TOKENS DIFFER: vllm {rows['vllm'].get('total_input_tokens')}, "
                        f"triton {rows['triton'].get('total_input_tokens')}"
                    )
                    differ += 1
    if sweeps > 1:
        summary(results, sweeps)
    if incomplete:
        print(
            f"{incomplete} cell(s) missing or incomplete; this table is not a comparison",
            file=sys.stderr,
        )
        return 2
    if differ:
        print(
            f"{differ} token total(s) differ; the servers did not do the same work in every cell",
            file=sys.stderr,
        )
        return 3
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1], int(sys.argv[2]) if len(sys.argv) > 2 else 1))
