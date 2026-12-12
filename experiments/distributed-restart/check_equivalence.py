"""equivalence.py against synthetic trainer records: a faithful resume passes, and each way a resume can differ is named.

    python3 experiments/distributed-restart/check_equivalence.py

No torch, no Docker: the records are built here in the shapes train.py emits, so the rule is checked apart from any run.
Each defect is one change to a faithful resume, and must be reported by the function that owns it and by no other,
so a check that passes everything, or one that refuses for the wrong reason, both fail here.
"""

from __future__ import annotations

import copy
import sys

import equivalence as eq

STEPS, WORLD, EVERY, FAULT = 30, 2, 10, 15
FAILURES: list[str] = []


def loss(rank: int, step: int) -> float:
    return 4.0 - 0.05 * step + 0.001 * rank


def comps(rank: int, step: int) -> dict[str, str]:
    return {k: f"{k}-{rank}-{step}" for k in ("model", "optimizer", "scheduler", "sampler", "rng")}


def baseline() -> list[dict]:
    recs = []
    for rank in range(WORLD):
        recs.append({"attempt": 1, "rank": rank, "event": "eval", "step": 0, "val_loss": 4.4})
        for step in range(1, STEPS + 1):
            recs.append({"attempt": 1, "rank": rank, "event": "step", "step": step, "loss": loss(rank, step),
                         "digest": "w" * 64 if step == STEPS else None})
            if step % EVERY == 0:
                recs.append({"attempt": 1, "rank": rank, "event": "checkpoint", "step": step, "components": comps(rank, step)})
        recs.append({"attempt": 1, "rank": rank, "event": "eval", "step": STEPS, "val_loss": 2.4})
    return recs


def resumed() -> list[dict]:
    """A kill at FAULT: attempt 1 to FAULT, attempt 2 from the save before it, replaying the steps between."""
    recs = []
    resume = FAULT - FAULT % EVERY
    for rank in range(WORLD):
        for step in range(1, FAULT + 1):
            recs.append({"attempt": 1, "rank": rank, "event": "step", "step": step, "loss": loss(rank, step), "digest": None})
            if step % EVERY == 0:
                recs.append({"attempt": 1, "rank": rank, "event": "checkpoint", "step": step, "components": comps(rank, step)})
        recs.append({"attempt": 2, "rank": rank, "event": "restored", "step": resume, "components": comps(rank, resume)})
        for step in range(resume + 1, STEPS + 1):
            recs.append({"attempt": 2, "rank": rank, "event": "step", "step": step, "loss": loss(rank, step),
                         "digest": "w" * 64 if step == STEPS else None})
    return recs


def judge(recs: list[dict], base: list[dict]) -> dict[str, list[str]]:
    curve, _ = eq.curve(base, 1)
    finals, _ = eq.final_digests(base, 1, STEPS, WORLD)
    return {"curve": eq.compare_curve(recs, curve), "final": eq.compare_finals(recs, 2, STEPS, WORLD, finals),
            "restore": eq.restore_problems(recs, WORLD)}


def expect(name: str, got: dict[str, list[str]], only: str | None, text: str = "") -> None:
    flagged = sorted(k for k, v in got.items() if v)
    want = [only] if only else []
    ok = flagged == want and (not only or any(text in p for p in got[only]))
    print(f"{'ok  ' if ok else 'FAIL'} {name}: flagged {flagged or 'nothing'}"
          + (f", e.g. {got[only][0] if got.get(only) else ''}" if only else ""))
    if not ok:
        FAILURES.append(name)


def find(recs: list[dict], **match) -> dict:
    return next(r for r in recs if all(r.get(k) == v for k, v in match.items()))


def main() -> int:
    base = baseline()
    expect("a faithful resume", judge(resumed(), base), None)

    r = resumed()
    find(r, attempt=2, rank=1, event="step", step=FAULT)["loss"] += 1e-7
    expect("a replayed step one ulp-scale off", judge(r, base), "curve", f"rank 1 step {FAULT}")

    r = resumed()
    find(r, attempt=1, rank=0, event="step", step=3)["loss"] = loss(1, 3)
    expect("another rank's loss in rank 0's place", judge(r, base), "curve", "rank 0 step 3")

    r = resumed()
    find(r, attempt=2, rank=0, event="step", step=STEPS)["digest"] = "x" * 64
    expect("different final weights", judge(r, base), "final", "rank 0 ended")

    r = resumed()
    find(r, attempt=2, rank=1, event="restored")["components"]["model"] = "fresh"
    expect("rank 1 kept fresh weights", judge(r, base), "restore", "['model']")

    r = resumed()
    restored = [find(r, attempt=2, rank=k, event="restored") for k in range(WORLD)]
    restored[0]["components"]["rng"], restored[1]["components"]["rng"] = (restored[1]["components"]["rng"],
                                                                          restored[0]["components"]["rng"])
    expect("ranks given each other's RNG", judge(r, base), "restore", "['rng']")

    r = [x for x in resumed() if not (x.get("event") == "restored" and x.get("rank") == 1)]
    expect("a rank with no restore record", judge(r, base), "restore", "ranks [0]")

    r = resumed()
    r.append({"attempt": 2, "rank": 0, "event": "step", "step": STEPS, "loss": float("nan"), "digest": None})
    expect("a NaN loss", judge(r, base), "curve", "not a finite number")

    r = resumed()
    r.append(dict(find(r, attempt=2, rank=0, event="step", step=20), loss=1.0))
    expect("one step recorded with two losses", judge(r, base), "curve", "two losses")

    # The learning check and the baselines' identity.
    problems = eq.learning_problems(base, STEPS, WORLD)
    print(f"{'ok  ' if not problems else 'FAIL'} a baseline that learned 2 nats passes: {problems or 'nothing flagged'}")
    if problems:
        FAILURES.append("learning")
    flat = copy.deepcopy(base)
    for x in flat:
        if x.get("event") == "eval" and x["step"] == STEPS:
            x["val_loss"] = 3.5
    problems = eq.learning_problems(flat, STEPS, WORLD)
    print(f"{'ok  ' if problems else 'FAIL'} a baseline that learned 0.9 nats is refused: {problems[:1]}")
    if not problems:
        FAILURES.append("no learning")
    same = eq.baselines_identical(base, copy.deepcopy(base), STEPS, WORLD)
    print(f"{'ok  ' if not same else 'FAIL'} two identical baselines agree: {same or 'nothing flagged'}")
    if same:
        FAILURES.append("identical baselines")
    other = copy.deepcopy(base)
    find(other, rank=1, event="step", step=7)["loss"] += 1e-6
    diff = eq.baselines_identical(base, other, STEPS, WORLD)
    print(f"{'ok  ' if diff else 'FAIL'} baselines one loss apart disagree: {diff[:1]}")
    if not diff:
        FAILURES.append("differing baselines")
    # Two baselines that lost the same record still agree with each other, and must not pass for that.
    cut = [x for x in base if not (x.get("event") == "step" and x["rank"] == 0 and x["step"] == 9)]
    short = eq.baselines_identical(cut, copy.deepcopy(cut), STEPS, WORLD)
    print(f"{'ok  ' if short else 'FAIL'} two baselines missing the same step are refused: {short[:1]}")
    if not short:
        FAILURES.append("incomplete baselines")

    print(f"{len(FAILURES)} failure(s)" + (f": {', '.join(FAILURES)}" if FAILURES else ""))
    return 1 if FAILURES else 0


if __name__ == "__main__":
    sys.exit(main())
