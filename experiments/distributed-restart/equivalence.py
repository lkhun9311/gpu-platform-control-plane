"""Whether a resumed gpt run is the uninterrupted run, read from the trainer's records alone.

score_eks.py applies these to a paid session and check_realtrain.py to local runs, so both judge a resume by one rule.
Each function returns the problems it found, as sentences, and an empty list when there are none; it never decides a
verdict, because whether a difference is a failure or the point (a negative control) is the caller's registration.

The rule, registered in docs/superpowers/specs/2026-12-12-restart-real-training-design.md:
- every step a rank recorded, in any attempt, has the loss the uninterrupted run recorded for that rank at that step,
  bit for bit;
- every rank ends with the uninterrupted run's state-dict digest;
- every component a rank restored (model, optimizer, scheduler, sampler, RNG) has the digest that rank's save of that
  step recorded, read before DDP could overwrite the model.
"""

from __future__ import annotations

import math
import re

# The learning check: the last validation loss at least this far below the untrained model's, in nats.
MIN_LEARNING_NATS = 1.0


def _ints(*values: object) -> bool:
    return all(isinstance(v, int) and not isinstance(v, bool) for v in values)


def curve(records: list[dict], attempt: int | None = None) -> tuple[dict[tuple[int, int], float], list[str]]:
    """Each (rank, step)'s training loss, from the step records of one attempt or of all; and what was wrong with them.

    A (rank, step) recorded twice with different losses is a problem: the same step replayed after a resume must give the
    same loss, so two values are a resume that did not reproduce, and keeping either one would hide it.
    """
    out: dict[tuple[int, int], float] = {}
    problems = []
    for r in records:
        if r.get("event") != "step" or (attempt is not None and r.get("attempt") != attempt):
            continue
        rank, step, loss = r.get("rank"), r.get("step"), r.get("loss")
        if not _ints(rank, step):
            problems.append(f"a step record names rank {rank!r} step {step!r}, not whole numbers")
            continue
        if not isinstance(loss, float) or not math.isfinite(loss):
            problems.append(f"rank {rank} step {step} recorded loss {loss!r}, not a finite number")
            continue
        key = (rank, step)
        if key in out and out[key] != loss:
            problems.append(f"rank {rank} step {step} recorded two losses, {out[key]!r} and {loss!r}")
        out.setdefault(key, loss)
    return out, problems


def compare_curve(records: list[dict], baseline: dict[tuple[int, int], float]) -> list[str]:
    """Every step record, of every attempt and rank, against the baseline's loss for that rank and step.

    Replayed steps are compared too: each attempt's records are read apart, so a replay that differed from the first
    pass is seen even where the first pass matched.
    """
    problems = []
    attempts = sorted({r.get("attempt") for r in records if r.get("event") == "step"}, key=str)
    for a in attempts:
        got, bad = curve(records, a)
        problems += [f"attempt {a}: {p}" for p in bad]
        for (rank, step), loss in sorted(got.items()):
            want = baseline.get((rank, step))
            if want is None:
                problems.append(f"attempt {a} rank {rank} step {step} has no baseline loss to compare with")
            elif loss != want:
                problems.append(f"attempt {a} rank {rank} step {step} loss {loss!r}, the baseline's {want!r}")
    return problems


def final_digests(records: list[dict], attempt: int, steps: int, world: int) -> tuple[dict[int, str], list[str]]:
    """Each rank's state-dict digest at the last step of the attempt."""
    out, problems = {}, []
    for rank in range(world):
        found = {r.get("digest") for r in records if r.get("event") == "step" and r.get("attempt") == attempt
                 and r.get("rank") == rank and r.get("step") == steps}
        found.discard(None)
        if len(found) != 1:
            problems.append(f"attempt {attempt} rank {rank} recorded {len(found)} digests at its last step {steps}, want one")
            continue
        out[rank] = found.pop()
    return out, problems


def compare_finals(records: list[dict], attempt: int, steps: int, world: int, baseline: dict[int, str]) -> list[str]:
    got, problems = final_digests(records, attempt, steps, world)
    for rank, d in sorted(got.items()):
        if d != baseline.get(rank):
            problems.append(f"rank {rank} ended with weights {d[:12]}, the baseline's {str(baseline.get(rank))[:12]}")
    return problems


# What every checkpoint holds, and so what every save and restore record must name with a digest.
# A component named by neither record would otherwise compare as equal, and a restore with no evidence would pass.
REQUIRED_COMPONENTS = ("model", "optimizer", "scheduler", "sampler", "rng")


def restore_problems(records: list[dict], world: int, cuda: bool = False) -> list[str]:
    """Each rank of attempt 2 restored, component by component, what its own save of that step recorded.

    The save is attempt 1's record of the same rank and step: a rank given another rank's state, or one that kept a
    freshly built component, differs here even when DDP or chance makes its losses match.
    """
    problems = []
    saved: dict[tuple[int, int], dict] = {}
    for r in records:
        if r.get("event") == "checkpoint" and r.get("attempt") == 1 and isinstance(r.get("components"), dict):
            saved[(r.get("rank"), r.get("step"))] = r["components"]
    restored = [r for r in records if r.get("event") == "restored" and r.get("attempt") == 2]
    ranks = sorted(r.get("rank") for r in restored)
    if ranks != list(range(world)):
        return [f"attempt 2 has restore records from ranks {ranks}, want every rank of {world}"]
    for r in sorted(restored, key=lambda x: x["rank"]):
        rank, step, got = r["rank"], r.get("step"), r.get("components") or {}
        want = saved.get((rank, step))
        if want is None:
            # A kill-after-latest publishes the checkpoint and dies before the barrier, so no rank records the save;
            # the restore cannot be checked against a save nobody recorded, and that is said rather than passed.
            problems.append(f"rank {rank} restored step {step}, whose save attempt 1 never recorded")
            continue
        required = REQUIRED_COMPONENTS + (("cuda_rng",) if cuda else ())
        absent = [n for n in required for side in (want, got) if not (isinstance(side.get(n), str) and side.get(n))]
        if absent:
            problems.append(f"rank {rank} restored step {step} without a digest of {sorted(set(absent))} on both its save "
                            f"and its restore record, so those components are not shown restored")
            continue
        names = sorted(set(want) | set(got))
        bad = [n for n in names if want.get(n) != got.get(n)]
        if bad:
            problems.append(f"rank {rank} restored step {step} with {bad} differing from what it saved")
    return problems


def control_restore_problems(records: list[dict], world: int, cuda: bool = False) -> list[str]:
    """Why the RNG control's restore does not show an RNG-only difference; empty when it does.

    Every rank's save and restore must carry every required digest, every component but the RNG must be equal, and at
    least one rank's RNG must differ between two recorded digests.
    A digest absent from a record is missing evidence, never the difference the control is looking for.
    """
    found = restore_problems(records, world, cuda)
    missing = [p for p in found if "without a digest" in p or "never recorded" in p or "restore records from" in p]
    if missing:
        return missing
    rng_only = re.compile(r"with \['(cuda_)?rng'(, '(cuda_)?rng')?\] differing from what it saved$")
    other = [p for p in found if not rng_only.search(p)]
    if other:
        return [f"the restore differed beyond the RNG: {p}" for p in other]
    if not found:
        return ["every rank restored the RNG it saved, so the control's restore shows no RNG difference"]
    return []


def control_problems(records: list[dict], baseline: dict[tuple[int, int], float]) -> list[str]:
    """Why a run resumed without its RNG does not show that the comparison sees the RNG; empty when it does.

    It does when every record is well formed, attempt 1 equals the baseline wherever it stepped, and attempt 2 then
    differs from it in at least one finite loss.
    A missing or non-finite loss is a broken record, not a divergence, so it refuses the control instead of passing it.
    """
    problems = []
    for a in (1, 2):
        got, bad = curve(records, a)
        problems += [f"attempt {a}: {p}" for p in bad]
        differ = [(k, s) for (k, s), loss in got.items() if baseline.get((k, s)) is None or loss != baseline[(k, s)]]
        if a == 1 and differ:
            problems.append(f"attempt 1 already differs from the baseline at {sorted(differ)[:3]}, before any resume")
        if a == 2 and not differ and not problems:
            problems.append("resuming without the RNG left every loss equal to the baseline's, so the comparison is blind to it")
    return problems


def learning_problems(records: list[dict], steps: int, world: int) -> list[str]:
    """Each rank's validation loss fell by at least MIN_LEARNING_NATS from step 0 to the last step."""
    problems = []
    for rank in range(world):
        vals = {r.get("step"): r.get("val_loss") for r in records if r.get("event") == "eval" and r.get("rank") == rank}
        first, last = vals.get(0), vals.get(steps)
        if not all(isinstance(v, float) and math.isfinite(v) for v in (first, last)):
            problems.append(f"rank {rank} has validation losses {first!r} at step 0 and {last!r} at step {steps}")
        elif first - last < MIN_LEARNING_NATS:
            problems.append(f"rank {rank}'s validation loss fell {first - last:.3f} nats, from {first:.3f} to {last:.3f}, "
                            f"less than {MIN_LEARNING_NATS}")
    return problems


def baselines_identical(a: list[dict], b: list[dict], steps: int, world: int) -> list[str]:
    """Two uninterrupted runs agree bit for bit on every step's loss and on the final weights, and are complete.

    Two runs that both lost the same records would still agree, so each must hold every (rank, step) from 1 to steps.
    """
    problems = []
    want = {(rank, step) for rank in range(world) for step in range(1, steps + 1)}
    curves = []
    for name, recs in (("the first", a), ("the second", b)):
        c, bad = curve(recs, 1)
        problems += [f"{name} baseline: {p}" for p in bad]
        if set(c) != want:
            problems.append(f"{name} baseline holds {len(c)} of the {len(want)} (rank, step) losses")
        curves.append(c)
    differ = sorted(k for k in want if k in curves[0] and k in curves[1] and curves[0][k] != curves[1][k])
    if differ:
        gap = max(abs(curves[0][k] - curves[1][k]) for k in differ)
        problems.append(f"the baselines' losses differ at {len(differ)} (rank, step), the first {differ[0]}, "
                        f"by up to {gap:.3g}")
    da, pa = final_digests(a, 1, steps, world)
    db, pb = final_digests(b, 1, steps, world)
    problems += pa + pb
    if da and db and da != db:
        problems.append("the baselines ended with different weights")
    return problems
