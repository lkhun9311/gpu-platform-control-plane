#!/usr/bin/env python3
"""Tabulates the Triton against vLLM rounds that triton.sh wrote; it judges nothing, because no pass bar was registered.

  python3 -I hack/eks-serve/gpu-case/score_triton.py <phase directory>

Each row is one `vllm bench serve` result file, the client's own numbers, never averaged across rounds or engines.
A table is only a comparison if every cell measured the same work, so the exit status says whether it did:

  0  every cell is present and complete, and the two servers were given and returned the same tokens
  2  a result file is missing, or a cell has a failed request or fewer completions than prompts
  3  every cell is complete, but a cell's token totals differ from its counterpart's or from the registered output length

triton.sh already stops a round whose client completed fewer than all its prompts.
This check is repeated here because the table is also re-made from a committed archive, where nothing else reads the counts.
A stub row (rehearse-triton-kind.sh) carries no token totals, so only its completions are checked and it is marked stub.
"""

import json
import os
import sys

ROUNDS = (1, 2)
TARGETS = ("vllm", "triton")
CONCURRENCY = (1, 4, 16)
# These mirror PROMPTS and OUTPUT_LEN in triton.sh; hack/test/check-triton-score.sh fails if they drift apart.
PROMPTS = 200
OUTPUT_LEN = 128


def main(d):
    print(
        "round | engine | concurrency | completed | failed | input tok | output tok | TTFT p50 ms | TTFT p99 ms | "
        "output tok/s | ready s | note"
    )
    incomplete = 0
    differ = 0
    for r in ROUNDS:
        ready = {}
        path = os.path.join(d, f"round{r}-ready-seconds.txt")
        if os.path.exists(path):
            for line in open(path):
                name, _, secs = line.strip().partition(" ")
                ready[name] = secs
        for c in CONCURRENCY:
            rows = {}
            for t in TARGETS:
                f = os.path.join(d, f"round{r}-{t}-c{c}.json")
                if not os.path.exists(f):
                    print(f"{r} | {t} | {c} | MISSING")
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
                if j.get("stub"):
                    notes.append("stub")
                else:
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
                print(
                    f"{r} | {t} | {c} | {completed} | {failed} | {j.get('total_input_tokens', '-')} | "
                    f"{j.get('total_output_tokens', '-')} | {j.get('p50_ttft_ms', float('nan')):.1f} | "
                    f"{j.get('p99_ttft_ms', float('nan')):.1f} | {j.get('output_throughput', float('nan')):.1f} | "
                    f"{ready.get(t, '?')} | {'; '.join(notes)}"
                )
            # Both clients use the same seed and tokenizer, so the two servers must have been sent the same prompts.
            if len(rows) == 2 and rows["vllm"].get("total_input_tokens") != rows[
                "triton"
            ].get("total_input_tokens"):
                print(
                    f"{r} | both | {c} | INPUT TOKENS DIFFER: vllm {rows['vllm'].get('total_input_tokens')}, "
                    f"triton {rows['triton'].get('total_input_tokens')}"
                )
                differ += 1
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
    sys.exit(main(sys.argv[1]))
