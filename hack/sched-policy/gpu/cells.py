#!/usr/bin/env python3
"""The cells of the GPU study, their order, their Kueue objects and jobs, and the time they take (issue 1011).

Usage: cells.py plan SHAPE        the expected and the bounded seconds of the cells, which the session prices
       cells.py list SHAPE        one line per cell in the registered order: REPETITION ARM

An arm is POLICY-CHECKPOINT[-whole].
Policy `never` lends GPUs and does not take them back, and `any` reclaims them within the cohort.
`whole` is an owner that needs every GPU of one node, which only the shape with several GPUs on a node can ask for.
"""
import math
import sys

GPU = "nvidia.com/gpu"
QUEUE = "kueue.x-k8s.io/queue-name"
# GPUs on each of the two nodes; the owner's quota, the borrower's quota and the loan are all this number.
SHAPES = {"2x1": 1, "2x4": 4}
REPS = 3
# The policies alternate, and the second repetition runs the first one backwards, so a drift does not favour an arm.
ORDER = [
    ["never-off", "any-off", "never-interval", "any-interval", "any-term"],
    ["any-term", "any-interval", "never-interval", "any-off", "never-off"],
    ["any-interval", "never-off", "any-term", "never-interval", "any-off"],
]
WHOLE, WHOLE_AT = "any-interval-whole", (5, 0, 2)
# Everything is a share of the borrower's work, so a rehearsal on a CPU shortens one number.
WORK_S = 240
EVERY, TRIGGER, OWNER = 1 / 8, 3.25 / 8, 1 / 4
# A cell that has not ended by then is stuck, and what it leaves has this long to go.
CELL_S, CLEAR_S = 900, 120
# Cells the host disturbed may be repeated, this many in a whole session.
RETRIES = 2


def cells(shape):
    out = []
    for rep, arms in enumerate(ORDER):
        arms = list(arms)
        if SHAPES[shape] > 1:
            arms.insert(WHOLE_AT[rep], WHOLE)
        out += [(rep + 1, a) for a in arms]
    return out


def arm(name):
    policy, ckpt, *whole = name.split("-")
    if policy not in ("never", "any") or ckpt not in ("off", "interval", "term") or whole not in ([], ["whole"]):
        raise SystemExit(f"cells: {name} is not an arm")
    return {"policy": policy, "ckpt": ckpt, "whole": bool(whole)}


def config(step_s, work_s):
    """The step counts of every cell of a session, from the step time its own calibration measured."""
    steps = round(work_s / step_s)
    every = max(2, round(steps * EVERY))
    return {"step_s": step_s, "steps": every * 8, "every": every, "trigger": round(every * TRIGGER / EVERY), "owner_steps": every * 2}


def plan_cell(name, start=20, work=WORK_S):
    """The seconds a cell should take: a Pod needs `start` to its first step, and a stopped job begins again from what it saved."""
    a = arm(name)
    ask = start + work * TRIGGER
    survivor = start + work
    if a["policy"] == "never":
        return survivor + start + work * OWNER
    owner_from = survivor if a["whole"] else ask
    owner_end = owner_from + start + work * OWNER
    # The reclaimed job comes back when either the owner or the borrower that stayed has gone.
    back = min(owner_end, survivor)
    left = work if a["ckpt"] == "off" else work * (1 - TRIGGER) + (work * EVERY / 4 if a["ckpt"] == "interval" else 0)
    return max(owner_end, back + start + left)


def plan(shape):
    names = [n for _, n in cells(shape)]
    # Creating the queues and watches and clearing the cluster took the kind study under half a minute a segment.
    expected = sum(plan_cell(n) + 30 for n in names)
    return math.ceil(expected), (len(names) + RETRIES) * (CELL_S + CLEAR_S)


def queues(policy, per_node):
    api = "kueue.x-k8s.io/v1beta2"

    def group(n):
        # Kueue refuses a job that asks for a resource its queue does not list, and these jobs ask for CPU and memory too.
        # Their quotas are far above what all jobs ask for together, so only the cards are ever short, lent or reclaimed.
        quota = {GPU: str(n), "cpu": "1k", "memory": "4Ti"}
        return [{"coveredResources": list(quota), "flavors": [{"name": "sched-gpu", "resources": [{"name": r, "nominalQuota": q} for r, q in quota.items()]}]}]

    out = [{"apiVersion": api, "kind": "ResourceFlavor", "metadata": {"name": "sched-gpu"}, "spec": {"nodeLabels": {"platform.lkhun9311.github.io/train": "true"}}}]
    for t in "xy":
        out.append({"apiVersion": api, "kind": "ClusterQueue", "metadata": {"name": f"sched-{t}"}, "spec": {
            "cohortName": "sched-pool", "namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": f"tenant-{t}"}}, "queueingStrategy": "BestEffortFIFO",
            "resourceGroups": group(per_node), "preemption": {"reclaimWithinCohort": policy.capitalize(), "withinClusterQueue": "LowerPriority"}}})
        out.append({"apiVersion": api, "kind": "LocalQueue", "metadata": {"name": "sched", "namespace": f"tenant-{t}"}, "spec": {"clusterQueue": f"sched-{t}"}})
    return out


def job(cell, name, tenant, env, image, cards=1, queue=True, spread=False, cpu="1", memory="4Gi"):
    labels = {"sched-cell": cell}
    env = {"HUB": "http://sched-hub.sched-study.svc:8080", "CELL": cell, "JOB": name, **env}
    spec = {
        "restartPolicy": "Never", "terminationGracePeriodSeconds": 30,
        "nodeSelector": {"platform.lkhun9311.github.io/train": "true"},
        "tolerations": [{"key": GPU, "operator": "Exists", "effect": "NoSchedule"}],
        "volumes": [{"name": "code", "configMap": {"name": "sched-train"}}],
        "containers": [{
            # Run by python itself, because a shell as the first process would not pass the signal on.
            "name": "train", "image": image, "imagePullPolicy": "IfNotPresent", "command": ["python", "-u", "/code/train.py"],
            "env": [{"name": k, "value": str(v)} for k, v in env.items()] + [
                {"name": n, "valueFrom": {"fieldRef": {"fieldPath": p}}} for n, p in (("POD_NAME", "metadata.name"), ("NODE_NAME", "spec.nodeName"))],
            "volumeMounts": [{"name": "code", "mountPath": "/code"}],
            "resources": {"requests": {"cpu": cpu, "memory": memory}, "limits": {GPU: str(cards)}}}]}
    if spread:
        spec["affinity"] = {"podAntiAffinity": {"requiredDuringSchedulingIgnoredDuringExecution": [{
            "labelSelector": {"matchLabels": labels}, "topologyKey": "kubernetes.io/hostname"}]}}
    meta = {"name": name, "namespace": f"tenant-{tenant}", "labels": {**labels, **({QUEUE: "sched"} if queue else {})}}
    # No retry: a job that failed on its own is a broken cell, while one Kueue stopped starts again whatever this says.
    return {"apiVersion": "batch/v1", "kind": "Job", "metadata": meta, "spec": {
        "suspend": queue, "parallelism": 1, "completions": 1, "backoffLimit": 0, "template": {"metadata": {"labels": labels}, "spec": spec}}}


def borrowers(per_node):
    return [f"b{i}" for i in range(2 * per_node)]


def owners(per_node, whole):
    return ["o0"] if whole else [f"o{i}" for i in range(per_node)]


if __name__ == "__main__":
    if len(sys.argv) != 3 or sys.argv[1] not in ("plan", "list") or sys.argv[2] not in SHAPES:
        raise SystemExit(__doc__)
    if sys.argv[1] == "plan":
        print(*plan(sys.argv[2]))
    else:
        for r, n in cells(sys.argv[2]):
            print(r, n)
