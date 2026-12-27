"""The registered cells of the wrong-answers study and the time they may take (issue 1128).

Registration: docs/superpowers/specs/2026-12-27-wrong-answers-registration.md

  cells.py budget     the runner's bound and its expected time, in seconds
  cells.py bound NAME one of the bounds below, for run.sh
"""

import sys

REPS = 3
# One repetition in the only order its states allow: each cell starts from what the one before it left.
LOOP = ("stale", "cut", "rollback", "stale-acted", "clean-release", "rollback-acted", "clean-rollback")
# After the repetitions, because a candidate that fails is what a study cut short can best do without.
LAST = ("nostart",)
KINDS = LOOP + LAST

RATE = 4.0
# The golden prompts are extra traffic: a quarter of the clients' own.
GOLDEN_RATE = 1.0
# The time each arm is watched over, from the first moment the controller calls the release Ready.
WINDOW_S = 120
# Ten seconds to detect, five to remove, thirty until the check says READY and fifteen in which nothing may go wrong.
ACTED_S = 60
CONTROL_S = 45
# A candidate that cannot start is watched from the release on, long enough for the kubelet to restart it.
NOSTART_S = 240
# Each stream reaches one of two replicas by chance, and with eight all of them miss the one that is ended once in 256 cells.
CUT_STREAMS = 8
CUT_TOKENS = 3000
# As many answers at once as the most the cells ever have open, the eight long streams.
ASK_AT_ONCE = 8
ASK_TIMES = 5

# A start took 136 and 140 s in the pool study with a larger model, 39 s of it the download.
ENGINE_WAIT_S = 600
# The first two starts pull the 9.11 GB image as well.
FIRST_ENGINE_WAIT_S = 1200
ORPHAN_WAIT_S = 30
CUT_WAIT_S = 90
GONE_WAIT_S = 120
SETTLE_WAIT_S = 120
# Four rounds of questions of at most 150 s each, and the second engine's end.
CALIBRATE_WAIT_S = 720
SCORE_WAIT_S = 120
# Room for the single calls of one repetition, each of which normally answers in under a second.
CALLS_S = 400


def repetition_bound():
    # Four engine starts, one for each release or rollback that leaves a replica behind.
    return (4 * (ENGINE_WAIT_S + 2 * ORPHAN_WAIT_S + GONE_WAIT_S) + 2 * WINDOW_S + 2 * ACTED_S + 2 * CONTROL_S + CUT_WAIT_S + CALLS_S)


def nostart_bound():
    return NOSTART_S + SETTLE_WAIT_S + 60


def run_bound():
    return FIRST_ENGINE_WAIT_S + CALIBRATE_WAIT_S + REPS * repetition_bound() + REPS * nostart_bound() + SCORE_WAIT_S


def run_expected():
    # 140 s for a start, 300 s for the first two with their image, and what the windows themselves last.
    return 300 + 120 + REPS * (4 * 140 + 2 * WINDOW_S + 2 * ACTED_S + 2 * CONTROL_S + 30 + 100) + REPS * (NOSTART_S + 20) + 10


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
