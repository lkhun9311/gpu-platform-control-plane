"""Checks that the client Pod's loadgens sent at the rates the phase registered.

A loadgen that runs short of CPU sends late and so sends fewer requests into a fault window, which changes the result
it is meant to measure.
The client Pod asks the scheduler for 250m, not a core, so each phase reads its own rows for this before its verdict
can stand: every run's send lag p99 within MAX_LAG_P99_MS, the bound the gateway HA registration set, and every step's
achieved rate, its sent requests over the time they took to send, at least MIN_ACHIEVED of its rate.

Usage: client_keeps_up.py RUNS_DIR OUT_JSON; exits 0 when every run kept up, 1 when one did not, 2 when there is
nothing to read.
"""

import glob
import json
import os
import sys

MAX_LAG_P99_MS = 20.0
MIN_ACHIEVED = 0.98


def p99(values):
    if not values:
        return None
    s = sorted(values)
    return s[int(0.99 * (len(s) - 1))]


def check_run(rows, meta):
    sent = [r for r in rows if r.get("outcome") != "unsent"]
    lag = p99([float(r["lag_ms"]) for r in sent])
    why = []
    if lag is None:
        why.append("no request was sent")
    elif lag > MAX_LAG_P99_MS:
        why.append(f"send lag p99 {lag:.1f} ms over {MAX_LAG_P99_MS:g}")
    steps = []
    # A step the loadgen never reached, or a run interrupted by its own stop, has no rate it promised to keep.
    for i, rate in enumerate(meta.get("rates", [])[: meta.get("steps_run", 0)]):
        step_rows = [r for r in sent if r.get("step") == i]
        n = len(step_rows)
        step_s = float(meta["step_s"])
        # An open-loop client writes a row for every slot however late it sends, so a starved one shows as a step
        # whose sends spread past the step's length, not as missing rows.
        span_s = step_s
        if step_rows:
            first = min(float(r["sched_unix_ms"]) for r in step_rows)
            last = max(float(r["sent_unix_ms"]) for r in step_rows)
            span_s = max(step_s, (last - first) / 1000.0)
        achieved = n / span_s if span_s > 0 else 0.0
        steps.append({"step": i, "rate": rate, "sent": n, "achieved_per_s": round(achieved, 3)})
        if not meta.get("interrupted") and achieved < MIN_ACHIEVED * rate:
            why.append(f"step {i} achieved {achieved:.2f}/s of {rate:g}/s")
    return {"lag_p99_ms": lag, "steps": steps, "interrupted": bool(meta.get("interrupted")), "short": why}


def check_dir(d):
    runs = {}
    for meta_path in sorted(glob.glob(os.path.join(d, "*.meta.json"))):
        rows_path = meta_path[: -len(".meta.json")] + ".jsonl"
        name = os.path.basename(rows_path)[: -len(".jsonl")]
        if not os.path.exists(rows_path):
            runs[name] = {"short": ["rows file missing"]}
            continue
        with open(meta_path, encoding="utf-8") as f:
            meta = json.load(f)
        with open(rows_path, encoding="utf-8") as f:
            rows = [json.loads(line) for line in f if line.strip()]
        runs[name] = check_run(rows, meta)
    return runs


def main(argv):
    if len(argv) != 3:
        print("usage: client_keeps_up.py RUNS_DIR OUT_JSON", file=sys.stderr)
        return 2
    runs = check_dir(argv[1])
    with open(argv[2], "w", encoding="utf-8") as f:
        json.dump(runs, f, indent=1, sort_keys=True)
    if not runs:
        print(f"no loadgen run in {argv[1]}")
        return 2
    short = {n: r["short"] for n, r in runs.items() if r["short"]}
    if short:
        n, why = next(iter(sorted(short.items())))
        print(f"the client did not keep up in {len(short)} of {len(runs)} run(s), first {n}: {'; '.join(why)}")
        return 1
    worst = max(r["lag_p99_ms"] for r in runs.values())
    print(f"the client kept up in all {len(runs)} run(s); worst send lag p99 {worst:.2f} ms")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
