#!/usr/bin/env python3
"""How far the cluster's clock is from this machine's, as two bounds that hold whatever the network did.

A cell's window and its fault are timed here, and the requests and their rows on the cluster's nodes.
The question goes down one psql session that is already open, so starting kubectl is not part of what is timed.
The cluster read its clock between the question and the answer, so the offset is between answer-minus-reply and
answer-minus-question, and the narrowest of several tries is kept.

Usage: clock.py COMMAND...   COMMAND runs `psql -tAX`; prints [low, high] in seconds, cluster minus this machine
"""

import json
import math
import subprocess
import sys
import time

TRIES = 7


def ask(psql, sql):
    psql.stdin.write(sql + "\n")
    psql.stdin.flush()
    line = psql.stdout.readline()
    if not line:
        raise EOFError("the session ended")
    return float(line)


def bounds(psql):
    ask(psql, "SELECT 1;")
    best = None
    for _ in range(TRIES):
        asked = time.time()
        there = ask(psql, "SELECT extract(epoch FROM clock_timestamp());")
        answered = time.time()
        if best is None or answered - asked < best[1] - best[0]:
            best = (there - answered, there - asked)
    return best


def main():
    psql = subprocess.Popen(sys.argv[1:], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    try:
        low, high = bounds(psql)
    except (EOFError, ValueError, OSError) as e:
        print(f"the clocks could not be compared: {e}", file=sys.stderr)
        return 1
    finally:
        psql.kill()
        psql.wait()
    # Rounded outward, so the printed bounds never leave out an offset the measured ones hold.
    print(json.dumps([math.floor(low * 1000) / 1000, math.ceil(high * 1000) / 1000]))
    return 0


if __name__ == "__main__":
    sys.exit(main())
