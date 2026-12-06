"""Schedules for the #719 P/D kit: W2 Poisson cells, the gate's prompts and the idle probes.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md ("Workloads", "Cells, time and cost").
Every prompt is a list of token IDs drawn from a seeded generator, so every arm replays the same bytes and the schedule hash
proves it.
"""

import hashlib
import json
import math
import random

W2_PROMPT, W2_OUTPUT = 4096, 256
WARMUP_S = 10.0
MIN_WINDOW_S = 120.0
MIN_EXPECTED = 150
# Qwen2.5's vocabulary is 151,643 regular tokens; ids are drawn below its special tokens and above the first thousand,
# so no prompt contains an end-of-text or chat-template token.
ID_LO, ID_HI = 1000, 150000
GATE_PROMPTS, GATE_OUTPUT = 8, 16
PROBE_PROMPTS, PROBE_OUTPUT = 20, 16
TRANSFER_PROBE_LENGTHS = (512, 1024, 2048, 4096)


def window_s(rate):
    """The measured window: at least 120 s and long enough to expect 150 arrivals (the design's window rule)."""
    return max(MIN_WINDOW_S, float(math.ceil(MIN_EXPECTED / rate)))


def prompt(seed, n):
    r = random.Random(seed)
    return [r.randrange(ID_LO, ID_HI) for _ in range(n)]


def cell(rate, seed, tag):
    """One W2 cell: Poisson arrivals at `rate` over the warm-up and the measured window, every request distinct.

    Requests arriving in the first 10 s are the warm-up population and never enter a figure.
    """
    win = window_s(rate)
    end = WARMUP_S + win
    r = random.Random(f"arrivals:{seed}:{rate}")
    reqs, t, i = [], 0.0, 0
    while True:
        t += r.expovariate(rate)
        if t >= end:
            break
        pseed = f"{tag}:{seed}:{rate}:{i}"
        reqs.append({"rid": f"{tag}-s{seed}-r{rate:g}-{i:05d}", "offset": t, "prompt_seed": pseed,
                     "prompt": prompt(pseed, W2_PROMPT), "max_tokens": W2_OUTPUT,
                     "population": "warmup" if t < WARMUP_S else "eval"})
        i += 1
    return {"rate": rate, "seed": seed, "warmup_s": WARMUP_S, "window_s": win, "requests": reqs,
            "schedule_hash": schedule_hash(reqs)}


def schedule_hash(reqs):
    """A hash of offsets, prompt seeds and output lengths, the same for every arm at one rate and seed."""
    canon = [[round(q["offset"], 6), q["prompt_seed"], q["max_tokens"]] for q in reqs]
    return hashlib.sha256(json.dumps(canon).encode()).hexdigest()


def gate_prompts():
    return [{"rid": f"gate-{i}", "prompt_seed": f"gate:{i}", "prompt": prompt(f"gate:{i}", W2_PROMPT), "max_tokens": GATE_OUTPUT}
            for i in range(GATE_PROMPTS)]


def probe_prompts(tag):
    return [{"rid": f"probe-{tag}-{i}", "prompt_seed": f"probe:{i}", "prompt": prompt(f"probe:{i}", W2_PROMPT),
             "max_tokens": PROBE_OUTPUT} for i in range(PROBE_PROMPTS)]


def slo_prompts():
    """The 20 isolated W2 requests whose p50 sets SLO_TTFT and SLO_TPOT; full 256-token outputs, so TPOT is measured."""
    return [{"rid": f"slo-{i}", "prompt_seed": f"slo:{i}", "prompt": prompt(f"slo:{i}", W2_PROMPT), "max_tokens": W2_OUTPUT}
            for i in range(20)]


def transfer_probe():
    out = []
    for n in TRANSFER_PROBE_LENGTHS:
        for i in range(5):
            out.append({"rid": f"xfer-{n}-{i}", "prompt_seed": f"xfer:{n}:{i}", "prompt": prompt(f"xfer:{n}:{i}", n),
                        "max_tokens": PROBE_OUTPUT, "prompt_len": n})
    return out


def ladder(start, rungs):
    """The pilot's x1.5 ladder; the design prints these rounded (1.69, 2.53, 3.8), and the exact rates are recorded."""
    return [round(start * 1.5 ** k, 3) for k in range(rungs)]
