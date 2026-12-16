"""equivalence.py against synthetic trainer records: a faithful resume passes, and each way a resume can differ is named.

    python3 experiments/distributed-restart/check_equivalence.py

No torch, no Docker: the records are built here in the shapes train.py emits, so the rule is checked apart from any run.
Each defect is one change to a faithful resume, and must be reported by the function that owns it and by no other,
so a check that passes everything, or one that refuses for the wrong reason, both fail here.
"""

from __future__ import annotations

import copy
import json
import pathlib
import sys
import tempfile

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

    # A restore is evidence only for the components it names: one absent from both records, or records with none,
    # must be refused rather than compared as equal.
    r = resumed()
    for x in r:
        if x.get("event") in ("checkpoint", "restored"):
            x["components"].pop("optimizer", None)
    expect("the optimizer named by neither save nor restore", judge(r, base), "restore", "optimizer")
    r = resumed()
    for x in r:
        if x.get("event") in ("checkpoint", "restored"):
            x["components"] = {}
    expect("saves and restores naming no component", judge(r, base), "restore", "model")
    r = resumed()
    for x in r:
        if x.get("event") in ("checkpoint", "restored"):
            x["components"]["model"] = ""
    expect("an empty model digest on both sides", judge(r, base), "restore", "model")
    cuda = eq.restore_problems(resumed(), WORLD, cuda=True)
    print(f"{'ok  ' if cuda and 'cuda_rng' in cuda[0] else 'FAIL'} a CUDA run's restore without the CUDA RNG: {cuda[:1]}")
    if not (cuda and "cuda_rng" in cuda[0]):
        FAILURES.append("cuda rng required")

    # The RNG control: shown only by attempt 1 matching and attempt 2 then differing in a finite loss.
    def control(recs: list[dict]) -> list[str]:
        return eq.control_problems(recs, eq.curve(base, 1)[0])

    def expect_control(name: str, recs: list[dict], want_refused: bool, text: str = "") -> None:
        got = control(recs)
        ok = bool(got) == want_refused and (not text or any(text in p for p in got))
        print(f"{'ok  ' if ok else 'FAIL'} control, {name}: {got[:1] or 'accepted'}")
        if not ok:
            FAILURES.append(f"control {name}")

    r = resumed()
    find(r, attempt=2, rank=0, event="step", step=20)["loss"] += 0.01
    expect_control("attempt 2 diverged after a matching attempt 1", r, False)
    expect_control("every loss equal", resumed(), True, "blind")
    r = resumed()
    find(r, attempt=1, rank=0, event="step", step=3)["loss"] = float("nan")
    expect_control("an attempt-1 NaN and attempt 2 equal", r, True, "not a finite number")
    r = [x for x in resumed() if not (x.get("event") == "step" and x["attempt"] == 1 and x["rank"] == 1 and x["step"] == 4)]
    r[0:0] = [{"attempt": 1, "rank": 1, "event": "step", "step": 4, "loss": None, "digest": None}]
    expect_control("an attempt-1 loss missing and attempt 2 equal", r, True)
    r = resumed()
    find(r, attempt=1, rank=0, event="step", step=3)["loss"] += 0.5
    find(r, attempt=2, rank=0, event="step", step=20)["loss"] += 0.01
    expect_control("attempt 1 already off the baseline", r, True, "attempt 1")
    r = resumed()
    find(r, attempt=2, rank=0, event="step", step=20)["loss"] = float("inf")
    expect_control("attempt 2 differing only by an infinite loss", r, True, "not a finite number")

    # The control's restore: the RNG alone differs between two recorded digests, and nothing is missing.
    def expect_restore(name: str, recs: list[dict], want_refused: bool, text: str = "") -> None:
        got = eq.control_restore_problems(recs, WORLD)
        ok = bool(got) == want_refused and (not text or any(text in p for p in got))
        print(f"{'ok  ' if ok else 'FAIL'} control restore, {name}: {got[:1] or 'accepted'}")
        if not ok:
            FAILURES.append(f"control restore {name}")

    r = resumed()
    for x in r:
        if x.get("event") == "restored":
            x["components"]["rng"] = "fresh"
    expect_restore("the RNG alone differing", r, False)
    expect_restore("nothing differing", resumed(), True, "no RNG difference")
    r = resumed()
    for x in r:
        if x.get("event") in ("checkpoint", "restored"):
            x["components"].pop("rng")
    expect_restore("the RNG digest absent from every record", r, True, "without a digest")
    r = resumed()
    for x in r:
        if x.get("event") == "restored":
            x["components"]["rng"], x["components"]["optimizer"] = "fresh", "fresh"
    expect_restore("the optimizer differing with the RNG", r, True, "beyond the RNG")

    # The scorer times every in-trainer fault, the hang included, by the trainer's record: the runner marks none of them.
    sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
    import score_eks
    score_eks.configure({"stage": "realtrain"})
    for kind in ("rank-kill", "hang", "no-rng-control"):
        case = score_eks.Case.__new__(score_eks.Case)
        case.kind, case.marks = kind, {}
        case.rec = lambda event, attempt: [{"event": event, "ts": "x", "_node": "n"}]
        case.runner_time = lambda record: 42.0
        case.clock = lambda node: (0.0, 0.25)
        try:
            got = case.fault_time()
        except Exception as exc:  # noqa: BLE001 - any failure is the result being shown
            got = f"{type(exc).__name__}: {exc}"
        ok = got == (42.0, 0.25)
        print(f"{'ok  ' if ok else 'FAIL'} realtrain {kind} fault timed by the trainer's record: {got}")
        if not ok:
            FAILURES.append(f"fault time {kind}")

    def realtrain_figures(kind: str, completed: tuple[int, int], resumed_step: int, fault_step: int,
                          checkpoint_steps: tuple[int, ...] = (140,), step_sleep: float | None = 0.0,
                          withhold_lost: bool = False, complete_ranks: tuple[int, ...] | None = None,
                          cut: str = ""):
        case = score_eks.Case.__new__(score_eks.Case)
        case.kind = kind
        records = []
        for rank, last in enumerate(completed):
            records.extend({"attempt": 1, "rank": rank, "event": "step", "step": step,
                            "_runner": float(step)} for step in range(1, last + 1))
            records.extend({"attempt": 1, "rank": rank, "event": "checkpoint", "step": step,
                            "bytes": 1_000_000, "save_s": 0.1} for step in checkpoint_steps)
            records.append({"attempt": 2, "rank": rank, "event": "resume", "from_step": resumed_step,
                            "load_s": 0.2})
            if step_sleep is not None:
                records.append({"attempt": 1, "rank": rank, "event": "start", "step_sleep": step_sleep})
        if kind in score_eks.IN_TRAINER_FAULT:
            records.append({"attempt": 1, "rank": 1, "event": "fault", "step": fault_step})
        case.records = records
        case.rec = lambda event, attempt, rank=None: [
            r for r in records if r.get("event") == event and r.get("attempt") == attempt
            and (rank is None or r.get("rank") == rank)
        ]
        case.runner_time = lambda record: record["_runner"]
        case.save_costs = lambda attempt, completed: [0.1, 0.1]
        if complete_ranks is None and not cut:
            return case.realtrain_fault_figures(resumed_step, withhold_lost=withhold_lost)
        return case.realtrain_fault_figures(resumed_step, withhold_lost=withhold_lost,
                                            complete_ranks=complete_ranks, cut=cut)

    for name, args, want, want_step_time in (
        ("rank-kill counts the completed cut-save step", ("rank-kill", (150, 150), 140, 150), 10, 1.0),
        ("hang excludes the step whose forward pass never ran", ("hang", (150, 149), 140, 150), 9, 1.0),
        ("terminate-wait counts training and a checkpoint after its request",
         ("terminate-wait", (160, 160), 150, 145, (140, 150), 0.25), 10, 0.75),
    ):
        try:
            figures = realtrain_figures(*args)
            got = figures.get("lost_steps")
        except Exception as exc:  # noqa: BLE001 - the regression reports the scorer's refusal
            got = f"{type(exc).__name__}: {exc}"
            figures = {}
        ok = (got == want and figures.get("lost_wall_s") == want
              and figures.get("step_time_s") == want_step_time
              and figures.get("lost_work_s") == want * want_step_time)
        print(f"{'ok  ' if ok else 'FAIL'} realtrain {name}: {figures or got}")
        if not ok:
            FAILURES.append(f"realtrain {name}")

    try:
        realtrain_figures("rank-kill", (150, 150), 140, 150, step_sleep=None)
        missing_sleep = "accepted"
    except score_eks.Verdict as exc:
        missing_sleep = f"{exc.kind}: {exc.reason}"
    ok = missing_sleep.startswith("VOID:") and "step sleep" in missing_sleep
    print(f"{'ok  ' if ok else 'FAIL'} realtrain missing step sleep voids lost-work seconds: {missing_sleep}")
    if not ok:
        FAILURES.append("realtrain missing step sleep")

    withheld = realtrain_figures("rank-kill", (150, 150), 140, 150, withhold_lost=True)
    ok = all(withheld.get(key) is None for key in ("lost_steps", "step_time_s", "lost_work_s", "lost_wall_s"))
    print(f"{'ok  ' if ok else 'FAIL'} both cut attempt-1 logs withhold every lost-work figure: {withheld}")
    if not ok:
        FAILURES.append("realtrain withheld lost figures")

    with tempfile.TemporaryDirectory() as raw:
        case = score_eks.Case.__new__(score_eks.Case)
        case.dir = pathlib.Path(raw)
        pods = [
            {"uid": "uid-0", "index": "0", "attempt_token": "1"},
            {"uid": "uid-1", "index": "1", "attempt_token": "1"},
        ]
        streams = [
            {"uid": "uid-0", "stream": 1, "exit": 0, "container": "terminated"},
            {"uid": "uid-1", "stream": 1, "exit": 1, "container": "terminated"},
        ]
        (case.dir / "pods.jsonl").write_text("".join(json.dumps(row) + "\n" for row in pods))
        (case.dir / "streams.jsonl").write_text("".join(json.dumps(row) + "\n" for row in streams))
        case.records = [
            {"_uid": "uid-0", "attempt": 1, "rank": 0},
            {"_uid": "uid-1", "attempt": 1, "rank": 1},
        ]
        status = case.attempt1_stream_status()
    want_status = ([0], [1], "uid-1's last stream exited 1")
    ok = status == want_status
    print(f"{'ok  ' if ok else 'FAIL'} attempt-1 Pod streams map to complete and cut ranks: {status}")
    if not ok:
        FAILURES.append("attempt-1 stream rank map")

    for name, completed, complete in (
        ("one cut stream uses a complete nonzero rank's lockstep bound", (149, 150), (1,)),
        ("a cut rank ending three steps early still uses S minus one", (150, 147), (0,)),
    ):
        try:
            bounded = realtrain_figures("terminate-wait", completed, 140, 145, (140,), 0.25,
                                        complete_ranks=complete, cut="uid-cut's last stream exited 1")
        except Exception as exc:  # noqa: BLE001 - the regression reports the scorer's refusal
            bounded = f"{type(exc).__name__}: {exc}"
        want = {
            "lost_steps": None,
            "lost_steps_range": [9, 10],
            "step_time_s": 0.75,
            "lost_work_s_range": [6.75, 7.5],
            "lost_wall_s_range": [9.0, 10.0],
            "lost_steps_basis": f"lockstep bound from complete rank(s) {list(complete)}; "
                                "cut: uid-cut's last stream exited 1",
        }
        ok = isinstance(bounded, dict) and all(bounded.get(key) == value for key, value in want.items())
        print(f"{'ok  ' if ok else 'FAIL'} realtrain {name}: {bounded}")
        if not ok:
            FAILURES.append(f"realtrain {name}")

    try:
        bounded = realtrain_figures("terminate-wait", (150, 147), 150, 145, (140,), 0.25,
                                    complete_ranks=(0,), cut="uid-cut's last stream exited 1")
    except Exception as exc:  # noqa: BLE001 - the regression reports the scorer's refusal
        bounded = f"{type(exc).__name__}: {exc}"
    ok = isinstance(bounded, dict) and bounded.get("lost_steps_range") == [0, 0]
    print(f"{'ok  ' if ok else 'FAIL'} realtrain a cut checkpoint record cannot lower the agreed resume bound: {bounded}")
    if not ok:
        FAILURES.append("realtrain resumed lockstep lower bound")

    figures = [
        {"checkpoint_mb": 1.0, "save_s": 0.1, "load_s": 0.2, "lost_work_s": 1.0, "lost_wall_s": 2.0},
        {"checkpoint_mb": 3.0, "save_s": 0.3, "load_s": 0.4, "lost_work_s": None, "lost_wall_s": None},
    ]
    try:
        parts = score_eks.realtrain_figure_summary(figures, bounded=True)
    except Exception as exc:  # noqa: BLE001 - the regression reports the scorer's refusal
        parts = [f"{type(exc).__name__}: {exc}"]
    want_parts = [
        "checkpoint MB median 2.000 MB, range 1.000 to 3.000 MB over 2 of 2 accepted",
        "save median 0.200 s, range 0.100 to 0.300 s over 2 of 2 accepted",
        "load median 0.300 s, range 0.200 to 0.400 s over 2 of 2 accepted",
        "lost-work median 1.0 s, range 1.0 to 1.0 s over 1 of 2 accepted",
        "lost-wall median 2.0 s, range 2.0 to 2.0 s over 1 of 2 accepted",
    ]
    ok = parts == want_parts
    print(f"{'ok  ' if ok else 'FAIL'} realtrain summary gives every median its own sample count: {parts}")
    if not ok:
        FAILURES.append("realtrain figure sample counts")

    try:
        published = realtrain_figures("terminate-wait", (149, 149), 150, 145, (140, 150), 0.25)
        published_result = published.get("lost_steps")
    except Exception as exc:  # noqa: BLE001 - the regression reports the scorer's refusal
        published_result = f"{type(exc).__name__}: {exc}"
    ok = published_result == 0
    print(f"{'ok  ' if ok else 'FAIL'} a published resume above the last logged completion remains valid: {published_result}")
    if not ok:
        FAILURES.append("published resume above completion")

    try:
        realtrain_figures("terminate-wait", (149, 149), 150, 145, (140,), 0.25)
        unpublished_result = "accepted"
    except score_eks.Verdict as exc:
        unpublished_result = f"{exc.kind}: {exc.reason}"
    ok = unpublished_result.startswith("VOID:") and "not an attempt 1 checkpoint" in unpublished_result
    print(f"{'ok  ' if ok else 'FAIL'} an unpublished resume above the last completion is refused: {unpublished_result}")
    if not ok:
        FAILURES.append("unpublished resume above completion")

    with tempfile.TemporaryDirectory() as raw:
        case = score_eks.Case.__new__(score_eks.Case)
        case.kind, case.dir = "terminate-wait", pathlib.Path(raw)
        response = {"TerminatingInstances": [{"PreviousState": {"Name": "shutting-down"}}]}
        (case.dir / "terminate-instances.json").write_text(json.dumps(response))
        try:
            case.check_spot_reclaim()
            reclaim = "accepted"
        except score_eks.Verdict as exc:
            reclaim = f"{exc.kind}: {exc.reason}"
    ok = reclaim.startswith("VOID:") and "shutting-down" in reclaim
    print(f"{'ok  ' if ok else 'FAIL'} terminate-wait refuses an instance already being reclaimed: {reclaim}")
    if not ok:
        FAILURES.append("terminate reclaim")

    with tempfile.TemporaryDirectory() as raw:
        case = score_eks.Case.__new__(score_eks.Case)
        case.kind, case.dir = "terminate-wait", pathlib.Path(raw)
        case.spec = {"target": {"node": "gpu-target"}}
        response = {"TerminatingInstances": [{"PreviousState": {"Name": "running"}}]}
        target = {"metadata": {"name": "gpu-target", "uid": "uid-target", "labels": {
            "platform.lkhun9311.github.io/gpu": "true"}}}
        other = {"metadata": {"name": "gpu-other", "uid": "uid-other", "labels": {
            "platform.lkhun9311.github.io/gpu": "true"}}}
        (case.dir / "terminate-instances.json").write_text(json.dumps(response))
        (case.dir / "nodes-before.json").write_text(json.dumps({"items": [target, other]}))
        (case.dir / "nodes-after.json").write_text(json.dumps({"items": []}))
        try:
            case.check_spot_reclaim()
            reclaim = "accepted"
        except score_eks.Verdict as exc:
            reclaim = f"{exc.kind}: {exc.reason}"
    ok = reclaim.startswith("VOID:") and "gpu-other" in reclaim and "gpu-target" not in reclaim
    print(f"{'ok  ' if ok else 'FAIL'} a terminate case refuses a vanished non-target GPU node: {reclaim}")
    if not ok:
        FAILURES.append("terminate non-target reclaim")

    with tempfile.TemporaryDirectory() as raw:
        case = score_eks.Case.__new__(score_eks.Case)
        case.kind, case.dir = "rank-kill", pathlib.Path(raw)
        gpu = {"metadata": {"name": "gpu-a", "uid": "uid-a", "labels": {
            "platform.lkhun9311.github.io/gpu": "true"}}}
        (case.dir / "nodes-before.json").write_text(json.dumps({"items": [gpu]}))
        (case.dir / "nodes-after.json").write_text(json.dumps({"items": []}))
        try:
            case.check_spot_reclaim()
            reclaim = "accepted"
        except score_eks.Verdict as exc:
            reclaim = f"{exc.kind}: {exc.reason}"
    ok = reclaim.startswith("VOID:") and "gpu-a" in reclaim
    print(f"{'ok  ' if ok else 'FAIL'} a non-terminate case refuses a vanished GPU node: {reclaim}")
    if not ok:
        FAILURES.append("non-terminate reclaim")

    # The reference a realtrain run carries to its later cases: none once the second baseline is not accepted, in
    # either reader, since without it the run has not shown itself deterministic.
    class Fake:
        records = ["first baseline"]
    ref = score_eks.carry_reference("reference", Fake(), True, None)
    seq = [("reference-2", True), ("rank-kill-1", True)]
    kept = [score_eks.carry_reference(n, Fake(), acc, ref) for n, acc in seq]
    dropped = score_eks.carry_reference("reference-2", Fake(), False, ref)
    after = score_eks.carry_reference("rank-kill-1", Fake(), True, dropped)
    ok = ref == ["first baseline"] and kept == [ref, ref] and dropped is None and after is None
    print(f"{'ok  ' if ok else 'FAIL'} a refused second baseline leaves the later cases no reference: "
          f"carried {kept}, after a refusal {dropped} then {after}")
    if not ok:
        FAILURES.append("second baseline gate")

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
