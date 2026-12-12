"""Runs train.py's gpt workload through each registered fault, and every component control, against an uninterrupted run.

Each case is one or two attempts of two gloo ranks under torchrun in the CPU torch image, on a fresh directory standing
in for the shared volume, judged by equivalence.py, the rule score_eks.py applies to the paid session.

    python3 experiments/distributed-restart/check_realtrain.py CORPUS [IMAGE [guard|large]]

guard runs only the fault-step guard, which takes seconds.
large runs the 10.7M-parameter EKS shape for 30 steps, checks two baselines and one resumed rank kill bit for bit, and
skips the learning check because 30 steps is too short to establish learning.

CORPUS is Tiny Shakespeare's input.txt, which train.py refuses unless its sha256 is the pinned one.
A fault case passes only if both attempts' every step loss equals the baseline's for that rank and step, the final
weights equal the baseline's, every restored component equals what that rank saved, and attempt 2 resumed from the step
the fault leaves.
Each control drops or misroutes one component and must fail that rule, and fail it on the evidence named for it, so a
control that "fails" because its run crashed shows nothing.

What this does not show: NCCL, CUDA, a second machine, or Kubernetes; those are the kind rehearsal's and the paid
session's.
"""

from __future__ import annotations

import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import uuid

import equivalence as eq

CORPUS = pathlib.Path(sys.argv[1]).resolve() if len(sys.argv) > 1 else None
IMAGE = sys.argv[2] if len(sys.argv) > 2 else "distributed-restart:torch251"
MODE = sys.argv[3] if len(sys.argv) > 3 else ""
LARGE = MODE == "large"
HERE = pathlib.Path(__file__).resolve().parent
STEPS, SAVE_EVERY, WORLD = (30 if LARGE else 300), 10, 2
# The registered fault step, and a late one after the epoch boundary at step 241, so a resume restores a nonzero epoch.
EARLY, LATE = 150, 260
ATTEMPT_TIMEOUT = 1200 if LARGE else 300
FAILURES: list[str] = []


def attempt(state: pathlib.Path, number: int, **env: str) -> tuple[int, list[dict], str]:
    settings = {"CKPT_WORKLOAD": "gpt", "CKPT_STEPS": str(STEPS), "CKPT_SAVE_EVERY": str(SAVE_EVERY),
                "CKPT_DATA": "/corpus/input.txt", "CKPT_DIR": "/state", "CKPT_JOB_ID": "job",
                "TRAINING_ATTEMPT": str(number), "CKPT_RUN_ID": state.name, "HOME": "/tmp", "OMP_NUM_THREADS": "1", **env}
    if LARGE:
        settings.update({"CKPT_GPT_LAYERS": "6", "CKPT_GPT_HEADS": "6", "CKPT_GPT_WIDTH": "384",
                         "CKPT_GPT_CONTEXT": "256", "CKPT_GPT_BATCH": "32"})
    name = f"realtrain-check-{uuid.uuid4().hex[:12]}"
    cmd = ["docker", "run", "--rm", "--name", name, "--network", "none", "--user", f"{os.getuid()}:{os.getgid()}",
           "-v", f"{state}:/state", "-v", f"{HERE}:/code:ro", "-v", f"{CORPUS}:/corpus/input.txt:ro"]
    for k, v in settings.items():
        cmd += ["-e", f"{k}={v}"]
    cmd += [IMAGE, "torchrun", "--standalone", "--nproc-per-node", str(WORLD), "--max-restarts", "0", "/code/train.py"]
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True, timeout=ATTEMPT_TIMEOUT)
    except subprocess.TimeoutExpired:
        subprocess.run(["docker", "rm", "-f", name], capture_output=True, text=True)
        return -1, [], f"attempt {number} timed out after {ATTEMPT_TIMEOUT} s"
    records = [json.loads(line) for line in proc.stdout.splitlines() if line.startswith("{")]
    return proc.returncode, records, proc.stderr


def fresh() -> pathlib.Path:
    path = pathlib.Path(tempfile.mkdtemp(prefix="realtrain-", dir=os.environ.get("TMPDIR")))
    path.chmod(0o777)
    return path


def check(name: str, ok: bool, detail: str) -> None:
    print(f"{'ok  ' if ok else 'FAIL'} {name}: {detail}")
    if not ok:
        FAILURES.append(name)


def run_case(fault: str, load: str, extra: dict[str, str] | None = None) -> tuple[list[dict], int, int, str]:
    """Attempt 1 with the fault, attempt 2 with the load mode; both attempts' records with their exit codes."""
    state = fresh()
    try:
        rc1, r1, err1 = attempt(state, 1, CKPT_FAULT=fault, **(extra or {}))
        rc2, r2, err2 = attempt(state, 2, CKPT_LOAD=load)
        return r1 + r2, rc1, rc2, err1 + "\n" + err2
    finally:
        shutil.rmtree(state, ignore_errors=True)


def resumed_from(records: list[dict]) -> set:
    return {r.get("from_step") for r in records if r.get("event") == "resume" and r.get("attempt") == 2}


def print_costs(label: str, records: list[dict]) -> None:
    """Print every storage measurement so the large check leaves its checkpoint-path costs visible."""
    for r in records:
        if r.get("event") == "checkpoint":
            print(f"measure {label} attempt {r['attempt']} rank {r['rank']} step {r['step']}: "
                  f"bytes={r.get('bytes')} save_s={r.get('save_s')}")
        elif r.get("event") == "resume":
            print(f"measure {label} attempt {r['attempt']} rank {r['rank']} resume step {r.get('from_step')}: "
                  f"load_s={r.get('load_s')}")


def fault_guard() -> None:
    """The trainer refuses a save fault on a step that saves nothing, and runs one on the final step, which always saves.

    The final step need not fall on the interval: 15 steps saving every 10 save at 10 and 15.
    """
    state = fresh()
    try:
        rc, recs, err = attempt(state, 1, CKPT_STEPS="15", CKPT_FAULT="kill-before-fsync:15:1")
        fired = [r for r in recs if r.get("event") == "fault"]
        check("a save fault on the final, off-interval step fires", rc != 0 and len(fired) == 1,
              f"exit {rc}, {len(fired)} fault record(s)" + ("" if fired else f"; {err[-300:]}"))
    finally:
        shutil.rmtree(state, ignore_errors=True)
    state = fresh()
    try:
        rc, recs, err = attempt(state, 1, CKPT_STEPS="15", CKPT_FAULT="kill-before-fsync:14:1")
        check("a save fault on a step that saves nothing is refused", rc != 0 and not recs and "does not save" in err,
              f"exit {rc}, {len(recs)} record(s)")
    finally:
        shutil.rmtree(state, ignore_errors=True)


def large_check() -> int:
    """Check the paid-run shape, its CPU determinism and one checkpoint resume without a short-run learning claim."""
    baselines = []
    for i in range(2):
        state = fresh()
        try:
            rc, recs, err = attempt(state, 1)
            print_costs(f"baseline-{i + 1}", recs)
        finally:
            shutil.rmtree(state, ignore_errors=True)
        check(f"large baseline {i + 1} completes", rc == 0 and bool(recs),
              f"exit {rc}" + ("" if rc == 0 else f"; {err[-400:]}"))
        starts = [r for r in recs if r.get("event") == "start"]
        shape = {(r.get("gpt_layers"), r.get("gpt_heads"), r.get("gpt_width"), r.get("gpt_context"),
                  r.get("gpt_batch")) for r in starts}
        params = sorted({r.get("params_count") for r in starts}, key=str)
        check(f"large baseline {i + 1} uses the EKS shape", shape == {(6, 6, 384, 256, 32)},
              f"start shapes {sorted(shape, key=str)}, params_count {params}")
        baselines.append(recs)
    same = eq.baselines_identical(baselines[0], baselines[1], STEPS, WORLD)
    check("large baselines are bit-identical", not same, "; ".join(same) or f"all {STEPS * WORLD} losses and the weights")
    print("ok   large learning check skipped: 30 steps is too short")
    curve, _ = eq.curve(baselines[0], 1)
    finals, _ = eq.final_digests(baselines[0], 1, STEPS, WORLD)
    recs, rc1, rc2, err = run_case("kill-before-fsync:20:1", "full")
    print_costs("rank-kill", recs)
    fired = [r for r in recs if r.get("event") == "fault" and r.get("attempt") == 1]
    check("large rank-kill fires and attempt 1 fails", len(fired) == 1 and rc1 != 0,
          f"{len(fired)} fault record(s), attempt 1 exit {rc1}")
    check("large rank-kill resumes from step 10", rc2 == 0 and resumed_from(recs) == {10},
          f"exit {rc2}, resumed from {sorted(resumed_from(recs), key=str)}" + ("" if rc2 == 0 else f"; {err[-300:]}"))
    found = {"curve": eq.compare_curve(recs, curve),
             "final": eq.compare_finals(recs, 2, STEPS, WORLD, finals),
             "restore": eq.restore_problems(recs, WORLD)}
    bad = [f"{name}: {problems[0]}" for name, problems in found.items() if problems]
    check("large rank-kill is bit-identical to baseline 1", not bad,
          "; ".join(bad) or "every loss, the final weights and every restored component")
    print(f"{len(FAILURES)} failure(s)" + (f": {', '.join(FAILURES)}" if FAILURES else ""))
    return 1 if FAILURES else 0


def main() -> int:
    if CORPUS is None or not CORPUS.is_file():
        print(__doc__, file=sys.stderr)
        return 2
    if MODE not in ("", "guard", "large"):
        print(__doc__, file=sys.stderr)
        return 2
    if LARGE:
        return large_check()
    fault_guard()
    if sys.argv[3:] == ["guard"]:
        return 1 if FAILURES else 0
    base = []
    for i in range(2):
        state = fresh()
        rc, recs, err = attempt(state, 1)
        shutil.rmtree(state, ignore_errors=True)
        check(f"baseline {i + 1} completes", rc == 0 and bool(recs), f"exit {rc}" + ("" if rc == 0 else f"; {err[-400:]}"))
        base.append(recs)
    same = eq.baselines_identical(base[0], base[1], STEPS, WORLD)
    check("two baselines are bit-identical", not same, "; ".join(same) or f"all {STEPS * WORLD} losses and the weights")
    learn = eq.learning_problems(base[0], STEPS, WORLD)
    vals = sorted((r["step"], r["val_loss"]) for r in base[0] if r.get("event") == "eval" and r.get("rank") == 0)
    check("the baseline learns", not learn, "; ".join(learn) or f"validation loss {vals[0][1]:.3f} -> {vals[-1][1]:.3f}")
    curve, _ = eq.curve(base[0], 1)
    finals, _ = eq.final_digests(base[0], 1, STEPS, WORLD)

    def judge(recs: list[dict]) -> dict[str, list[str]]:
        return {"curve": eq.compare_curve(recs, curve), "final": eq.compare_finals(recs, 2, STEPS, WORLD, finals),
                "restore": eq.restore_problems(recs, WORLD)}

    # The faults: each must reproduce the baseline exactly, from the step it leaves.
    faults = [
        ("rank-kill", f"kill-before-fsync:{EARLY}:1", {}, EARLY - SAVE_EVERY),
        ("hang", f"hang:{EARLY}:1", {"CKPT_COLLECTIVE_TIMEOUT": "10"}, EARLY - SAVE_EVERY),
        ("rank-kill after the epoch boundary", f"kill-before-fsync:{LATE}:1", {}, LATE - SAVE_EVERY),
    ]
    for name, fault, extra, want in faults:
        recs, rc1, rc2, err = run_case(fault, "full", extra)
        fired = [r for r in recs if r.get("event") == "fault" and r.get("attempt") == 1]
        check(f"{name}: the fault fired and attempt 1 failed", len(fired) == 1 and rc1 != 0,
              f"{len(fired)} fault record(s), attempt 1 exit {rc1}")
        if name == "hang":
            # The peer's own error, not the launcher's teardown, ended the attempt: gloo names the timed-out wait.
            errors = [r.get("error", "") for r in recs if r.get("event") == "error" and r.get("attempt") == 1]
            check("hang: rank 0 failed on its collective's timeout", any("Timed out" in e or "timeout" in e.lower() for e in errors),
                  f"error records {errors[:2]}")
        check(f"{name}: attempt 2 resumed from step {want}", rc2 == 0 and resumed_from(recs) == {want},
              f"exit {rc2}, resumed from {sorted(resumed_from(recs), key=str)}")
        got = judge(recs)
        bad = [f"{k}: {v[0]}" for k, v in got.items() if v]
        check(f"{name}: identical to the baseline", not bad, "; ".join(bad) or "every loss, the final weights and every restored component")

    # The controls, each resumed at the late fault, after the epoch boundary: each must be seen, on the named evidence.
    # rank1-no-model is the case the restore digests exist for: DDP repairs the weights, so the losses alone pass it.
    controls = [
        ("no-optimizer", ("curve", "restore")), ("no-scheduler", ("curve", "restore")),
        ("no-sampler", ("curve", "restore")), ("no-epoch", ("curve", "restore")),
        ("no-rng", ("curve", "restore")), ("wrong-rank-rng", ("curve", "restore")),
        ("rank1-no-model", ("restore",)),
    ]
    for load, must in controls:
        recs, _, rc2, err = run_case(f"kill-before-fsync:{LATE}:1", load)
        if rc2 != 0 or resumed_from(recs) != {LATE - SAVE_EVERY}:
            check(f"control {load}: a valid resume to judge", False, f"attempt 2 exit {rc2}, resumed from {sorted(resumed_from(recs), key=str)}; {err[-300:]}")
            continue
        got = judge(recs)
        seen = [k for k in must if got[k]]
        check(f"control {load} is caught by {', '.join(must)}", seen == list(must),
              "; ".join(f"{k}: {got[k][0] if got[k] else 'nothing'}" for k in ("curve", "final", "restore")))
        if load == "rank1-no-model":
            check("control rank1-no-model: the losses alone would have passed it", not got["curve"] and not got["final"],
                  "so the restore digest is what sees a rank that kept its fresh weights")

    print(f"{len(FAILURES)} failure(s)" + (f": {', '.join(FAILURES)}" if FAILURES else ""))
    return 1 if FAILURES else 0


if __name__ == "__main__":
    sys.exit(main())
