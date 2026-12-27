"""The registered cells of the wrong-answers study and the time they may take (issue 1128).

Registration: docs/superpowers/specs/2026-12-27-wrong-answers-registration.md

  cells.py budget     the runner's bound and its expected time, in seconds
  cells.py bound NAME one of the bounds below, for run.sh
"""

import sys

REPS = 3
# One repetition in the only order its states allow: each cell starts from what the one before it left.
LOOP = ("stale", "cut", "clean-release", "rollback", "clean-rollback")
# After the repetitions, because it needs the other rollout strategy, and each change of that restarts the engine.
LAST = ("nostart",)
KINDS = LOOP + LAST

RATE = 4.0
# The time each arm is watched over, from the first moment the controller calls the release Ready.
WINDOW_S = 120
CONTROL_S = 45
# A candidate that cannot start is watched from the release on, long enough for the kubelet to restart it.
NOSTART_S = 240
CUT_STREAMS = 6
CUT_TOKENS = 3000

# A start took 136 and 140 s in the pool study with a larger model, 39 s of it the download.
ENGINE_WAIT_S = 600
# The first two starts pull the 9.11 GB image as well.
FIRST_ENGINE_WAIT_S = 1200
CUT_WAIT_S = 90
GONE_WAIT_S = 120
SETTLE_WAIT_S = 120
CALIBRATE_WAIT_S = 300
SCORE_WAIT_S = 120
# Room for the single calls of one repetition, each of which normally answers in under a second.
CALLS_S = 300


def repetition_bound():
    # Four engine starts: the stray of the old release, the release, the stray of the new one and the rollback.
    return 4 * ENGINE_WAIT_S + 2 * WINDOW_S + 2 * CONTROL_S + CUT_WAIT_S + 2 * GONE_WAIT_S + SETTLE_WAIT_S + CALLS_S


def nostart_bound():
    return NOSTART_S + SETTLE_WAIT_S + 60


def run_bound():
    return FIRST_ENGINE_WAIT_S + CALIBRATE_WAIT_S + REPS * repetition_bound() + ENGINE_WAIT_S + REPS * nostart_bound() + SCORE_WAIT_S


def run_expected():
    # 140 s for a start, 300 s for the first two with their image, and what the windows themselves last.
    return 300 + 60 + REPS * (4 * 140 + 2 * WINDOW_S + 2 * CONTROL_S + 30 + 60) + 140 + REPS * (NOSTART_S + 20) + 10


def main(argv):
    if argv == ["budget"]:
        print(run_bound(), run_expected())
        return 0
    if len(argv) == 2 and argv[0] == "bound" and argv[1] in ("REPETITION", "NOSTART"):
        print(repetition_bound() if argv[1] == "REPETITION" else nostart_bound())
        return 0
    if len(argv) == 2 and argv[0] == "bound" and isinstance(globals().get(argv[1]), (int, float)):
        print(globals()[argv[1]])
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
