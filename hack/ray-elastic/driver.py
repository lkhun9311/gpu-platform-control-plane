"""The RayJob's driver: counts primes over a fixed range in Ray tasks and records every finished task on a volume.

The volume outlives the RayCluster, so a later attempt reads what is already counted and runs only the rest.
That makes a restart from zero and a resumption different in the file, not only in the elapsed time.

The three stages exist to make the real autoscaler act.
`wide-a` keeps three workers busy, `narrow` runs one task at a time in one actor so two workers go idle, `wide-b` wants three again.
"""

import json
import os
import sys
import time

BASE = 10_000_000
SPAN = int(os.environ.get("TASK_SPAN", "400000"))
STAGES = (("wide-a", 12, 3), ("narrow", 80, 1), ("wide-b", 60, 3))


def plan():
    """Every task as (index, stage, parallelism), in the order the stages run."""
    out, i = [], 0
    for stage, count, width in STAGES:
        for _ in range(count):
            out.append((i, stage, width))
            i += 1
    return out


def count_primes(lo, hi):
    """Trial division on purpose: the task has to cost CPU time, and its answer can be checked by a sieve."""
    found = 0
    for n in range(lo | 1, hi, 2):
        d = 3
        while d * d <= n:
            if n % d == 0:
                break
            d += 2
        else:
            found += 1
    return found


def sieve_count(lo, hi):
    """The same count by a different method, so a lost or doubled task shows as a wrong total."""
    root = int(hi**0.5) + 1
    small = bytearray([1]) * (root + 1)
    seg = bytearray([1]) * (hi - lo)
    for p in range(2, root + 1):
        if small[p]:
            small[p * p :: p] = bytes(len(range(p * p, root + 1, p)))
            first = max(p * p, (lo + p - 1) // p * p)
            seg[first - lo :: p] = bytes(len(range(first, hi, p)))
    return sum(seg)


def read_rows(path):
    if not os.path.exists(path):
        return []
    rows = []
    with open(path) as f:
        for line in f:
            # A head killed in the middle of a write leaves a last line that is not JSON; that task counts as not done.
            try:
                rows.append(json.loads(line))
            except ValueError:
                continue
    return rows


def main(path):
    import ray

    before = read_rows(path)
    done = {r["i"]: r["primes"] for r in before if r["ev"] == "task"}
    attempt = 1 + sum(r["ev"] == "start" for r in before)
    log = open(path, "a")

    def write(row):
        row["attempt"] = attempt
        # A leading newline ends a line an earlier attempt left half written.
        log.write("\n" + json.dumps(row))
        log.flush()
        os.fsync(log.fileno())

    write({"ev": "start", "t": time.time(), "done_before": len(done), "cluster": os.environ.get("RAY_CLUSTER_NAME", "")})
    ray.init()

    # A task lost with its worker is retried by Ray; the driver records it once, when its result arrives.
    def count(i):
        t0 = time.time()
        primes = count_primes(BASE + i * SPAN, BASE + (i + 1) * SPAN)
        return {"i": i, "t0": t0, "t1": time.time(), "primes": primes, "node": ray.get_runtime_context().get_node_id()[:12]}

    work = ray.remote(num_cpus=1)(count)

    @ray.remote(num_cpus=1)
    class Reducer:
        def run(self, i):
            return count(i)

    # Ray places single tasks on any free worker in turn, which leaves none idle long enough to be removed.
    # An actor stays on one worker, as a reducer that holds state does.
    reducer = None
    tasks = plan()
    for stage, _, width in STAGES:
        todo = [i for i, s, _ in tasks if s == stage and i not in done]
        running = []
        if width == 1 and todo:
            reducer = Reducer.remote()
        elif reducer is not None:
            # The next stage needs the CPU the actor holds.
            ray.kill(reducer)
            reducer = None
        while todo or running:
            while todo and len(running) < width:
                i = todo.pop(0)
                running.append(reducer.run.remote(i) if width == 1 else work.remote(i))
            ready, running = ray.wait(running, num_returns=1)
            for r in ray.get(ready):
                done[r["i"]] = r["primes"]
                write({"ev": "task", "t": time.time(), "stage": stage, **r})
    want = sieve_count(BASE, BASE + len(tasks) * SPAN)
    write({"ev": "end", "t": time.time(), "total": sum(done.values()), "want": want, "tasks": len(done)})
    if sum(done.values()) != want:
        sys.exit("the total does not match the sieve")


if __name__ == "__main__":
    main(sys.argv[1])
