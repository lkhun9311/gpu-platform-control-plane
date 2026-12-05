#!/usr/bin/env python3
"""Tabulates the Triton against vLLM rounds that triton.sh wrote; it judges nothing, because no pass bar was registered.

  python3 -I hack/eks-serve/gpu-case/score_triton.py <phase directory>

Each row is one `vllm bench serve` result file, the client's own numbers, never averaged across rounds or engines.
A missing result file is printed as MISSING and makes the exit status 2.
"""
import json
import os
import sys

ROUNDS = (1, 2)
TARGETS = ("vllm", "triton")
CONCURRENCY = (1, 4, 16)


def main(d):
    print("round | engine | concurrency | completed | TTFT p50 ms | TTFT p99 ms | output tok/s | ready s")
    missing = 0
    for r in ROUNDS:
        ready = {}
        path = os.path.join(d, f"round{r}-ready-seconds.txt")
        if os.path.exists(path):
            for line in open(path):
                name, _, secs = line.strip().partition(" ")
                ready[name] = secs
        for t in TARGETS:
            for c in CONCURRENCY:
                f = os.path.join(d, f"round{r}-{t}-c{c}.json")
                if not os.path.exists(f):
                    print(f"{r} | {t} | {c} | MISSING")
                    missing += 1
                    continue
                j = json.load(open(f))
                print(f"{r} | {t} | {c} | {j.get('completed')} | {j.get('p50_ttft_ms', float('nan')):.1f} | "
                      f"{j.get('p99_ttft_ms', float('nan')):.1f} | {j.get('output_throughput', float('nan')):.1f} | {ready.get(t, '?')}")
    return 2 if missing else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1]))
