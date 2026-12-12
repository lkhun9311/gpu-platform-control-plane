"""Each check the realtrain stage added to score_eks.py, shown to fail on a real run with one record changed.

    python3 hack/test/restart-kind/check_realtrain_scorer.py RUN_DIR

RUN_DIR is a realtrain run of hack/restart-lifecycle-kind.sh (run g), whose cases the scorer accepted.
Each mutation copies the run, changes one thing in one case's evidence, scores the copy with the kind shim scorer
(score_eks.py with only its backend and transport checks moved to gloo), and requires that case's verdict and reason to
be the ones the mutation is for.
The unmutated copy is scored first and must reproduce the run's verdicts, so a mutation's effect is not a scorer that
refuses everything.
Prints one line per mutation, ok or FAIL, and exits 1 if any FAIL.
"""

from __future__ import annotations

import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parents[3]
SHIM = ROOT / "hack/test/restart-kind/score_kind_shim.py"
FAILURES: list[str] = []


def score(run: pathlib.Path) -> dict[str, tuple[str, str]]:
    out = subprocess.run([sys.executable, str(SHIM), str(run)], capture_output=True, text=True, timeout=600).stdout
    verdicts = {}
    for line in out.splitlines():
        m = re.match(r"^(ACCEPTED|FAILED|VOID|NOTRUN)\s+(\S+?):?(?:\s(.*))?$", line)
        if m:
            verdicts[m.group(2)] = (m.group(1), m.group(3) or "")
    return verdicts


def edit_records(case: pathlib.Path, change) -> int:
    """Applies change(record) to every trainer record in the case's logs, rewriting those it returns True for.

    Every copy of a record is changed, since a log read twice holds it twice and an unchanged copy would be scored too.
    """
    n = 0
    for log in sorted(case.glob("log-*.txt")):
        lines = log.read_text(errors="replace").splitlines(keepends=True)
        for i, line in enumerate(lines):
            if not line.startswith('{"ts": '):
                continue
            rec = json.loads(line)
            if change(rec):
                lines[i] = json.dumps(rec) + "\n"
                n += 1
        log.write_text("".join(lines))
    return n


def mutation(name: str, case: str, apply, want: str, reason: str, run: pathlib.Path) -> None:
    with tempfile.TemporaryDirectory(dir=run.parent) as tmp:
        copy = pathlib.Path(tmp) / run.name
        shutil.copytree(run, copy)
        changed = apply(copy / case)
        if not changed:
            print(f"FAIL {name}: the mutation changed nothing in {case}, so it shows nothing")
            FAILURES.append(name)
            return
        got = score(copy).get(case, ("absent", ""))
    ok = got[0] == want and reason in got[1]
    print(f"{'ok  ' if ok else 'FAIL'} {name}: {case} {got[0]}: {got[1][:220]}")
    if not ok:
        FAILURES.append(name)


PHASES_DRIVER = """
import importlib.util, pathlib, sys
root = pathlib.Path(sys.argv[1])
def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod
shim = load("score_kind_shim", root / "hack/test/restart-kind/score_kind_shim.py")
phases = load("phases_eks", root / "experiments/distributed-restart/phases_eks.py")
phases.score_eks = shim.score_eks
sys.exit(phases.main(["phases_eks.py", sys.argv[2]]))
"""


def phases(run: pathlib.Path, verdicts: dict[str, tuple[str, str]]) -> None:
    """phases_eks.py, with the kind shim's two gloo checks, must split every fault case the scorer accepted.

    The control is left out: in the full stage's archive phases_eks.py reports it "not split, it has no recovery".

    It builds its cases apart from the scorer's main, so it must configure the stage and take the stage's reference
    itself; read with the earlier stages' fault step and an MLP reference it splits none of them.
    """
    out = subprocess.run([sys.executable, "-c", PHASES_DRIVER, str(ROOT), str(run)], capture_output=True, text=True,
                         timeout=600).stdout
    want = sorted(n for n, v in verdicts.items() if v[0] == "ACCEPTED"
                  and n.startswith(("rank-kill-", "hang-", "terminate-wait-")))
    split = sorted(n for n in want if re.search(rf"^{re.escape(n)} \(", out, re.M))
    ok = bool(want) and split == want
    print(f"{'ok  ' if ok else 'FAIL'} phases_eks.py splits {len(split)} of the {len(want)} accepted fault cases"
          + ("" if ok else f": {[ln for ln in out.splitlines() if ln.split(':')[0] in set(want) - set(split)][:3]}"))
    if not ok:
        FAILURES.append("phases")


def main(argv: list[str]) -> int:
    if len(argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    run = pathlib.Path(argv[1]).resolve()
    base = score(run)
    print(f"the run as recorded: {sorted((k, v[0]) for k, v in base.items())}")
    need = ["reference", "reference-2", "no-rng-control", "rank-kill-1", "hang-1"]
    if any(base.get(c, ("",))[0] != "ACCEPTED" for c in need):
        print(f"FAIL the run's own verdicts: {[(c, base.get(c)) for c in need]}; mutations of a case not accepted show nothing")
        return 1
    phases(run, base)

    def loss_off(d: pathlib.Path) -> int:
        def change(r: dict) -> bool:
            if r.get("event") == "step" and r.get("attempt") == 2 and r.get("rank") == 1 and r.get("step") == 145:
                r["loss"] = r["loss"] + 1e-6
                return True
            return False
        return edit_records(d, change)
    mutation("a replayed step's loss off by 1e-6", "rank-kill-1", loss_off, "FAILED", "not the uninterrupted run", run)

    def first_step_off(d: pathlib.Path) -> int:
        return edit_records(d, (lambda r: r.get("event") == "step" and r.get("attempt") == 1 and r.get("rank") == 0
                                          and r.get("step") == 1 and not r.update(loss=r["loss"] * 2)))
    mutation("attempt 1's first loss doubled", "hang-1", first_step_off, "FAILED", "not the uninterrupted run", run)

    def final_off(d: pathlib.Path) -> int:
        return edit_records(d, (lambda r: r.get("event") == "step" and r.get("attempt") == 2 and r.get("rank") == 0
                                          and r.get("digest") and r.get("step") == 300 and not r.update(digest="0" * 64)))
    mutation("different final weights", "rank-kill-1", final_off, "FAILED", "ended with weights", run)

    def restore_off(d: pathlib.Path) -> int:
        return edit_records(d, (lambda r: r.get("event") == "restored" and r.get("rank") == 1
                                          and not r["components"].update(model="0" * 64)))
    mutation("rank 1 restored other weights", "rank-kill-1", restore_off, "FAILED", "['model']", run)

    def stale(d: pathlib.Path) -> int:
        # A newer checkpoint attempt 1 published, which the resume passed over.
        listing = d / "shared-files.txt"
        job = json.loads((d / "case.json").read_text())["job_id"]
        lines = listing.read_text().splitlines()
        lines.append(f"/state/{job}/a1/00000150-{'e' * 32}/MANIFEST")
        listing.write_text("\n".join(lines) + "\n")
        return 1
    mutation("a newer published checkpoint passed over", "rank-kill-1", stale, "FAILED", "had published step 150", run)

    def no_timeout(d: pathlib.Path) -> int:
        return edit_records(d, lambda r: r.get("event") == "error" and r.get("attempt") == 1 and r.get("rank") == 0
                            and not r.update(error="RuntimeError: something else"))
    mutation("a hang with no timeout shown", "hang-1", no_timeout, "VOID", "timed-out wait", run)

    def second_baseline_off(d: pathlib.Path) -> int:
        return edit_records(d, (lambda r: r.get("event") == "step" and r.get("rank") == 1 and r.get("step") == 200
                                          and not r.update(loss=r["loss"] + 1e-6)))
    mutation("a second baseline one loss apart", "reference-2", second_baseline_off, "FAILED", "not bit-identical", run)
    # And with it refused, no later case is accepted as equal to the uninterrupted run.
    mutation("a fault case after the second baseline was refused", "rank-kill-1",
             lambda d: second_baseline_off(d.parent / "reference-2"), "FAILED", "did not reproduce", run)

    def no_learning(d: pathlib.Path) -> int:
        return edit_records(d, lambda r: r.get("event") == "eval" and r.get("step") == 300 and not r.update(val_loss=4.0))
    mutation("a baseline that did not learn", "reference", no_learning, "FAILED", "did not learn", run)

    def control_other(d: pathlib.Path) -> int:
        return edit_records(d, (lambda r: r.get("event") == "restored" and r.get("rank") == 0
                                          and not r["components"].update(optimizer="0" * 64)))
    mutation("the control differing in more than the RNG", "no-rng-control", control_other, "FAILED", "beyond the RNG", run)

    def control_no_rng_digest(d: pathlib.Path) -> int:
        # The RNG digests dropped from every save and restore record: missing evidence, not the RNG difference.
        return edit_records(d, lambda r: r.get("event") in ("checkpoint", "restored") and isinstance(r.get("components"), dict)
                            and "rng" in r["components"] and r["components"].pop("rng") is not None)
    mutation("a control whose records carry no RNG digest", "no-rng-control", control_no_rng_digest, "FAILED",
             "without a digest", run)

    def control_blind(d: pathlib.Path) -> int:
        # The control's every loss replaced by the baseline's, as a comparison blind to the RNG would see it.
        base_loss = {}
        for log in sorted((d.parent / "reference").glob("log-*.txt")):
            for line in log.read_text(errors="replace").splitlines():
                if line.startswith('{"ts": '):
                    r = json.loads(line)
                    if r.get("event") == "step":
                        base_loss[(r["rank"], r["step"])] = r["loss"]
        return edit_records(d, lambda r: r.get("event") == "step" and (r["rank"], r["step"]) in base_loss
                            and r["loss"] != base_loss[(r["rank"], r["step"])] and not r.update(loss=base_loss[(r["rank"], r["step"])]))
    mutation("a control whose losses match the baseline", "no-rng-control", control_blind, "FAILED", "blind", run)

    print(f"{len(FAILURES)} failure(s)" + (f": {', '.join(FAILURES)}" if FAILURES else ""))
    return 1 if FAILURES else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
