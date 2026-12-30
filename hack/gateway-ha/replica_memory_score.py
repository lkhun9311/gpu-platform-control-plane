#!/usr/bin/env python3
"""Scores the replica memory study: which one change to today's gateway settings stops the restart under overload.

Usage: python3 -I hack/gateway-ha/replica_memory_score.py <out-dir>

The evidence is what hack/gateway-ha/replica-memory-kind.sh writes (issue #1154).
Every arm differs from `asis` by one setting, and every run is one ramp on a fresh gateway Pod.

A run counts only with all of its evidence: the health gate, a load that ran every step and wrote every row, the Pod
as the kubelet last saw it, the Pod's cgroup counters read before and after the load, and a Pod that carried the
arm's setting.
A run without one of these is NO RESULT, and so is an arm with such a run or with fewer than three repetitions.
No arm gets a verdict unless today's settings restarted from an OOM kill in every repetition, because an arm cannot
be said to stop a restart that did not happen.

The scorer prints the result and writes it to <out-dir>/replica-memory-score.json.
It exits 0 only when every arm has a verdict.
"""
import gzip
import importlib.util
import json
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location("gwha_score", os.path.join(HERE, "score.py"))
score = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(score)

STUDY = "gateway-replica-memory-2026-12-30"
BASELINE = "asis"
ARMS = (BASELINE, "mem", "cpu", "gomemlimit", "bound")
MIN_REPS = 3
# The codes the replica bound refuses with (internal/gateway/replicabound.go).
REFUSAL_CODES = ("replica_full", "replica_tenant_full")
OOM_REASON = "OOMKilled"
# A final cgroup reading this much before the last request was sent could miss a kill at the end of the load.
END_SLACK_MS = 1000
# The load takes its first request from the schedule at once; the stored runs differ by at most a few milliseconds.
START_SLACK_MS = 1000
# The step rule is the registered ramp's: hack/gateway-ha/score.py holds the numbers.
SLO_ERROR_RATE = score.SLO_ERROR_RATE
SLO_TTFT_P99_MS = score.SLO_TTFT_P99_MS
WARMUP_S = score.WARMUP_S

_UNITS = {"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "k": 10 ** 3, "M": 10 ** 6, "G": 10 ** 9, "": 1}


class Refused(Exception):
    """Evidence is missing or contradicts itself; the message says which."""


def quantity_bytes(q: str) -> int:
    m = re.fullmatch(r"([0-9]+)(Ki|Mi|Gi|k|M|G|)", str(q))
    if not m:
        raise Refused(f"cannot read the memory quantity {q!r}")
    return int(m.group(1)) * _UNITS[m.group(2)]


def cpu_millis(q: str) -> int:
    m = re.fullmatch(r"([0-9]+)(m?)", str(q))
    if not m:
        raise Refused(f"cannot read the CPU quantity {q!r}")
    return int(m.group(1)) * (1 if m.group(2) else 1000)


def read_json(path: str):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except FileNotFoundError:
        raise Refused(f"{os.path.basename(path)} is missing") from None
    except (OSError, ValueError) as e:
        raise Refused(f"{os.path.basename(path)} cannot be read: {e}") from None


def open_rows(d: str, name: str):
    """The run's rows, compressed or not; the runner compresses them because a ramp writes several hundred thousand."""
    for fname, opener in ((f"{name}.jsonl.gz", gzip.open), (f"{name}.jsonl", open)):
        path = os.path.join(d, "runs", fname)
        if os.path.exists(path):
            return opener(path, "rt", encoding="utf-8")
    raise Refused(f"{name}.jsonl(.gz) is missing")


def scheduled(rate, step_s) -> int:
    """How many requests the load sends in one step, cut to a whole number as the load itself cuts it."""
    return int(float(rate) * float(step_s))


def seconds(q: str) -> float:
    """A step length as the runner passes it to the load: a number with ms, s or m."""
    m = re.fullmatch(r"([0-9]+(?:\.[0-9]+)?)(ms|s|m)", str(q))
    if not m:
        raise Refused(f"cannot read the step length {q!r}")
    return float(m.group(1)) * {"ms": 0.001, "s": 1, "m": 60}[m.group(2)]


def read_steps(d: str, name: str, meta: dict) -> dict:
    """Per step: scheduled, completed, refused by the bound, failed otherwise, and whether the step met the objective."""
    steps, n, last_sent, first_due = {}, 0, 0.0, float("inf")
    try:
        with open_rows(d, name) as f:
            for line in f:
                if not line.strip():
                    continue
                r = json.loads(line)
                n += 1
                s = steps.setdefault(int(r["step"]), {"rates": set(), "seqs": set(), "n": 0, "completed": 0, "refused": 0,
                                                     "rows": []})
                s["n"] += 1
                s["rates"].add(r["rate"])
                s["seqs"].add(int(r["seq"]))
                done = r.get("outcome") == "completed"
                refused = (not done) and r.get("status") == 503 and r.get("code") in REFUSAL_CODES
                s["completed"] += done
                s["refused"] += refused
                s["rows"].append((float(r["sched_unix_ms"]), done, float(r.get("ttft_ms") or 0)))
                first_due = min(first_due, float(r["sched_unix_ms"]))
                last_sent = max(last_sent, float(r.get("sent_unix_ms") or 0))
    except (OSError, ValueError, KeyError, TypeError, EOFError) as e:
        raise Refused(f"the rows of {name} cannot be read: {e!r}") from None
    if n == 0:
        raise Refused(f"{name} has no rows")
    if n != meta.get("rows_written"):
        raise Refused(f"{name} has {n} rows and its metadata says {meta.get('rows_written')} were written")
    # The rows and the metadata are two files, so a copied one is told by the start the load wrote into the other.
    lag = first_due - float(meta["start_unix_ms"])
    if not 0 <= lag <= START_SLACK_MS:
        raise Refused(f"the first row of {name} is due {lag:.0f} ms after the start its metadata gives, so they are of two runs")
    # The total alone would let a row of one step, or a second copy of a row, stand in for a missing one.
    if sorted(steps) != list(range(len(meta["rates"]))):
        raise Refused(f"{name} has rows of the steps {sorted(steps)}, not of every step once")
    for idx, rate in enumerate(meta["rates"]):
        s, due = steps[idx], scheduled(rate, meta["step_s"])
        if s["rates"] != {rate}:
            raise Refused(f"step {idx} of {name} has rows at the rates {sorted(s['rates'], key=str)}, and it was run at {rate}")
        if s["n"] != due or s["seqs"] != set(range(due)):
            raise Refused(f"step {idx} of {name} has {s['n']} rows with {len(s['seqs'])} sequence numbers, not each of {due} once")
        s["rate"] = rate
    out = []
    for idx in sorted(steps):
        s = steps[idx]
        start = min(t for t, _, _ in s["rows"])
        past = [(done, ttft) for t, done, ttft in s["rows"] if t >= start + WARMUP_S * 1000]
        errors = sum(1 for done, _ in past if not done)
        p99 = score.pct([ttft for done, ttft in past if done], 99)
        ok = bool(past) and errors / len(past) <= SLO_ERROR_RATE and p99 is not None and p99 <= SLO_TTFT_P99_MS
        out.append({"step": idx, "rate": s["rate"], "scheduled": s["n"], "completed": s["completed"],
                    "refused_by_bound": s["refused"], "failed": s["n"] - s["completed"] - s["refused"],
                    "ttft_p99_ms": p99, "met_objective": ok})
    met = None
    for s in out:
        if not s["met_objective"]:
            break
        met = s["rate"]
    return {"steps": out, "rows": n, "first_due_ms": first_due, "last_sent_ms": last_sent, "max_rate_meeting_objective": met}


def read_cgroup(d: str, name: str) -> dict:
    """The Pod cgroup's counters over the run, and each container cgroup's limit and peak.

    The Pod's cgroup outlives a container restart, so its oom_kill count and peak cover a container that was killed.
    """
    path = os.path.join(d, "runs", f"{name}.cgroup.tsv")
    pod, children = {}, {}
    try:
        with open(path, encoding="utf-8") as f:
            for line in f:
                parts = line.rstrip("\n").split("\t")
                if len(parts) != 4 or parts[0] == "unix_ms":
                    continue
                ms, scope, key, value = float(parts[0]), parts[1], parts[2], parts[3]
                if scope == "pod":
                    pod.setdefault(key, []).append((ms, value))
                else:
                    children.setdefault(scope, {}).setdefault(key, []).append((ms, value))
    except FileNotFoundError:
        raise Refused(f"{name}.cgroup.tsv is missing") from None
    except (OSError, ValueError) as e:
        raise Refused(f"{name}.cgroup.tsv cannot be read: {e}") from None

    def ints(key):
        try:
            return [(ms, int(v)) for ms, v in pod.get(key, [])]
        except ValueError:
            raise Refused(f"{name}.cgroup.tsv has a {key} that is not a number") from None

    kills, peaks = ints("memory.events.oom_kill"), ints("memory.peak")
    if len(kills) < 2:
        raise Refused(f"{name} has {len(kills)} reading(s) of the Pod's memory.events, and a difference needs two")
    if not peaks:
        raise Refused(f"{name} has no reading of the Pod's memory.peak")
    limits, child_peak = set(), 0
    for series in children.values():
        for _, v in series.get("memory.max", []):
            if v.isdigit():
                limits.add(int(v))
        for _, v in series.get("memory.peak", []):
            if v.isdigit():
                child_peak = max(child_peak, int(v))
    return {"first_ms": kills[0][0], "last_ms": kills[-1][0], "readings": len(kills),
            "oom_kills_before": kills[0][1], "oom_kills": kills[-1][1] - kills[0][1],
            "pod_peak_bytes": max(v for _, v in peaks), "container_peak_bytes": child_peak or None,
            "container_limits_bytes": sorted(limits)}


def read_samples(d: str, name: str) -> dict:
    """The highest readings of the gateway's own metrics; a reading the gateway did not answer is counted, not hidden."""
    path = os.path.join(d, "runs", f"{name}.samples.tsv")
    cols = ("held", "held_peak", "rss_bytes", "heap_inuse_bytes", "refused")
    top = dict.fromkeys(cols)
    answered = missed = 0
    try:
        with open(path, encoding="utf-8") as f:
            header = f.readline().rstrip("\n").split("\t")
            for line in f:
                row = dict(zip(header, line.rstrip("\n").split("\t")))
                if not row.get("rss_bytes"):
                    missed += 1
                    continue
                answered += 1
                for c in cols:
                    if row.get(c):
                        v = float(row[c])
                        top[c] = v if top[c] is None else max(top[c], v)
    except FileNotFoundError:
        raise Refused(f"{name}.samples.tsv is missing") from None
    except (OSError, ValueError) as e:
        raise Refused(f"{name}.samples.tsv cannot be read: {e}") from None
    return {"answered": answered, "unanswered": missed, **{f"max_{c}": top[c] for c in cols}}


def applied_settings(pod: dict) -> dict:
    """What the Pod actually ran with, read from its own spec and not from what the runner meant to apply."""
    c = pod["spec"]["containers"][0]
    limits = c.get("resources", {}).get("limits", {})
    env = {e["name"]: e.get("value") for e in c.get("env", [])}
    bound = 0
    for a in c.get("args", []):
        m = re.fullmatch(r"--replica-max-requests=([0-9]+)", a)
        if m:
            bound = int(m.group(1))
    return {"memory_limit_bytes": quantity_bytes(limits.get("memory", "")), "cpu_limit_millis": cpu_millis(limits.get("cpu", "")),
            "gomemlimit": env.get("GOMEMLIMIT") or "", "bound": bound}


def wanted_settings(arm: dict) -> dict:
    return {"memory_limit_bytes": quantity_bytes(arm["memory_limit"]), "cpu_limit_millis": cpu_millis(arm["cpu_limit"]),
            "gomemlimit": arm.get("gomemlimit") or "", "bound": int(arm.get("bound") or 0)}


def score_run(d: str, name: str, rates: list, step_s: float, arm_name: str, registered: dict) -> dict:
    """One ramp's result, or {"valid": False, "why": ...} when any of its evidence is missing or contradicts itself."""
    runs = os.path.join(d, "runs")
    try:
        gate = read_json(os.path.join(runs, f"{name}.gate.json"))
        if gate.get("ok") is not True:
            raise Refused("the arm failed its health gate, so the ramp did not start on a healthy gateway")
        meta = read_json(os.path.join(runs, f"{name}.meta.json"))
        if meta.get("interrupted") is not False:
            raise Refused("the load was interrupted")
        if meta.get("rows_written") != meta.get("rows_expected"):
            raise Refused(f"the load wrote {meta.get('rows_written')} of {meta.get('rows_expected')} rows")
        if meta.get("rates") != rates or meta.get("steps_run") != len(rates):
            raise Refused(f"the load ran {meta.get('steps_run')} step(s) of {meta.get('rates')}, not every step of {rates}")
        if abs(float(meta["step_s"]) - step_s) > 1e-9:
            raise Refused(f"each step of the load lasted {meta['step_s']} s, and the manifest registers {step_s} s")
        load = read_steps(d, name, meta)

        arm = read_json(os.path.join(runs, f"{name}.arm.json"))
        pods = read_json(os.path.join(runs, f"{name}.pod-final.json")).get("items", [])
        if len(pods) != 1:
            raise Refused(f"{len(pods)} gateway Pods after the run, and the study is of one replica")
        pod = pods[0]
        # The arm record lies beside the run, so only the manifest says which settings this arm was registered with.
        if arm.get("arm") != arm_name:
            raise Refused(f"the run's record is of the arm {arm.get('arm')!r}, not {arm_name}")
        want, got = wanted_settings(registered), applied_settings(pod)
        if wanted_settings(arm) != want:
            raise Refused(f"the run's record does not hold the settings the manifest registers for {arm_name}")
        if want != got:
            diff = {k: (want[k], got[k]) for k in want if want[k] != got[k]}
            raise Refused(f"the Pod did not carry the arm's settings (wanted, found): {diff}")
        statuses = pod.get("status", {}).get("containerStatuses", [])
        if len(statuses) != 1:
            raise Refused(f"the Pod reports {len(statuses)} container statuses")
        st = statuses[0]
        restarts = int(st["restartCount"])
        # A container that is dead now has not been counted as a restart yet, and it has stopped all the same.
        dead = (st.get("state") or {}).get("terminated")
        stops = restarts + (1 if dead else 0)
        if stops == 0 and not (st.get("state") or {}).get("running"):
            raise Refused("the container is neither running nor stopped in the last snapshot, so whether it lived is not known")
        last = dead or (st.get("lastState") or {}).get("terminated") or {}
        last_reason = last.get("reason")
        before = gate.get("pods", {})
        if len(before) != 1 or next(iter(before.values())).get("uid") != pod["metadata"]["uid"]:
            raise Refused("the Pod after the run is not the Pod that passed the gate, so its counters do not cover the run")
        if next(iter(before.values())).get("restarts") != 0:
            raise Refused("the Pod had already restarted before the ramp began")

        cg = read_cgroup(d, name)
        if cg["oom_kills_before"] != 0:
            raise Refused(f"the Pod's cgroup already counted {cg['oom_kills_before']} OOM kill(s) before the ramp")
        if cg["first_ms"] > load["first_due_ms"]:
            raise Refused("the first cgroup reading is from after the load began, so this Pod is not shown to have served all of it")
        if cg["last_ms"] < load["last_sent_ms"] - END_SLACK_MS:
            raise Refused("the last cgroup reading is from before the load ended, so a later kill would be missed")
        if got["memory_limit_bytes"] not in cg["container_limits_bytes"]:
            raise Refused(f"no container cgroup had the limit {got['memory_limit_bytes']}; found {cg['container_limits_bytes']}")
        samples = read_samples(d, name)
        if samples["answered"] == 0 or samples["max_held_peak"] is None:
            raise Refused("the gateway never answered a metrics reading, so the requests it held are not known")

        # The kubelet's last state and the kernel's counter must tell the same story before the cause is named.
        if stops == 0 and last_reason is None and cg["oom_kills"] == 0:
            cause = None
        elif stops > 0 and last_reason == OOM_REASON and cg["oom_kills"] >= 1:
            cause = "oom"
        elif stops > 0 and last_reason not in (None, OOM_REASON) and cg["oom_kills"] == 0:
            cause = f"other: {last_reason} exit {last.get('exitCode')}"
        else:
            raise Refused(f"the kubelet reports {stops} stop(s) with last reason {last_reason}, and the cgroup counted "
                          f"{cg['oom_kills']} OOM kill(s); the two do not agree on what happened")
    except Refused as e:
        return {"name": name, "valid": False, "why": str(e)}
    except (KeyError, TypeError, IndexError, ValueError) as e:
        return {"name": name, "valid": False, "why": f"evidence with an unexpected shape: {e!r}"}
    tot = {k: sum(s[k] for s in load["steps"]) for k in ("scheduled", "completed", "refused_by_bound", "failed")}
    return {"name": name, "valid": True, "pod_uid": pod["metadata"]["uid"], "restarts": restarts, "stops": stops, "cause": cause, "last_finished_at": last.get("finishedAt"),
            "settings": got, **tot, "max_rate_meeting_objective": load["max_rate_meeting_objective"],
            "steps": load["steps"], "cgroup": cg, "samples": samples}


def score_arm(runs: list[dict], reps: int) -> dict:
    bad = [r for r in runs if not r["valid"]]
    if reps < MIN_REPS or len(runs) < MIN_REPS:
        return {"result": False, "why": f"{len(runs)} repetition(s) of {reps} registered, fewer than {MIN_REPS}"}
    if bad:
        return {"result": False, "why": "; ".join(f"{r['name']}: {r['why']}" for r in bad)}
    return {"result": True, "reps": len(runs), "restarted": sum(1 for r in runs if r["stops"] > 0),
            "oom_killed": sum(1 for r in runs if r["cause"] == "oom")}


def verdict(arm: str, summary: dict, baseline: dict) -> str:
    if not summary["result"]:
        return f"NO RESULT: {summary['why']}"
    if arm == BASELINE:
        if summary["oom_killed"] == summary["reps"]:
            return f"REPRODUCED: OOM killed in {summary['oom_killed']} of {summary['reps']}"
        return (f"NOT REPRODUCED: OOM killed in {summary['oom_killed']} of {summary['reps']}, "
                f"restarted in {summary['restarted']}")
    if not baseline["result"]:
        return "NO VERDICT: today's settings have no result to compare with"
    if baseline["oom_killed"] != baseline["reps"]:
        return "NO VERDICT: today's settings were not OOM killed in every repetition, so there is no restart to stop"
    if summary["restarted"] == 0:
        return f"STOPS THE RESTART: restarted in 0 of {summary['reps']}"
    return (f"DOES NOT STOP THE RESTART: restarted in {summary['restarted']} of {summary['reps']}, "
            f"{summary['oom_killed']} from an OOM kill")


def score_dir(d: str) -> dict:
    manifest = read_json(os.path.join(d, "manifest.json"))
    if manifest.get("study") != STUDY:
        raise Refused(f"manifest.json is of study {manifest.get('study')!r}, not {STUDY}")
    reps, rates, arms = int(manifest["reps"]), manifest["rates"], manifest["arms"]
    if list(arms) != list(ARMS):
        raise Refused(f"the run's arms are {arms}, not {list(ARMS)}; a missing arm cannot be scored as absent")
    registered = {s["arm"]: s for s in manifest.get("settings") or []}
    if set(registered) != set(ARMS):
        raise Refused(f"the manifest registers settings for {sorted(registered)}, not for each of {list(ARMS)}")
    step_s = seconds(manifest.get("step"))
    out = {"study": STUDY, "commit": manifest.get("commit"), "dirty_files": manifest.get("dirty_files"), "reps": reps,
           "rates": rates, "arms": {}}
    for arm in ARMS:
        runs = [score_run(d, f"ramp-{arm}-r{rep}", rates, step_s, arm, registered[arm]) for rep in range(1, reps + 1)]
        out["arms"][arm] = {"runs": runs}
    # A run copied into another place would make three repetitions of one Pod.
    seen = {}
    for arm in ARMS:
        for r in out["arms"][arm]["runs"]:
            if r["valid"]:
                seen.setdefault(r["pod_uid"], []).append(r)
    for uid, same in seen.items():
        if len(same) > 1:
            for r in same:
                r.update(valid=False, why=f"the same Pod is the evidence of {', '.join(x['name'] for x in same)}")
    for arm in ARMS:
        runs = out["arms"][arm]["runs"]
        out["arms"][arm] = {"runs": runs, "summary": score_arm(runs, reps)}
    base = out["arms"][BASELINE]["summary"]
    for arm in ARMS:
        out["arms"][arm]["verdict"] = verdict(arm, out["arms"][arm]["summary"], base)
    out["every_arm_has_a_verdict"] = all(
        a["verdict"].startswith(("REPRODUCED", "STOPS", "DOES NOT STOP")) for a in out["arms"].values())
    if manifest.get("dirty_files") not in (0, "0"):
        out["every_arm_has_a_verdict"] = False
        out["refused"] = (f"{manifest.get('dirty_files')} uncommitted file(s) when the run was made, "
                          "so the gateway that ran is not any committed version")
    return out


def mib(v) -> str:
    return "-" if v is None else f"{v / (1 << 20):.1f}"


def render(out: dict) -> str:
    lines = [f"study {out['study']} commit {out['commit']} reps {out['reps']} rates {out['rates']}"]
    if out.get("refused"):
        lines.append(f"REFUSED: {out['refused']}")
    for arm, a in out["arms"].items():
        lines.append(f"\n{arm}: {a['verdict']}")
        for r in a["runs"]:
            if not r["valid"]:
                lines.append(f"  {r['name']}: NO RESULT: {r['why']}")
                continue
            cg, sm = r["cgroup"], r["samples"]
            lines.append(
                f"  {r['name']}: restarts {r['restarts']} cause {r['cause']} | cgroup oom_kill {cg['oom_kills']} "
                f"pod peak {mib(cg['pod_peak_bytes'])} MiB of limit {mib(r['settings']['memory_limit_bytes'])} MiB | "
                f"held peak {sm['max_held_peak']} rss max {mib(sm['max_rss_bytes'])} MiB "
                f"({sm['unanswered']} of {sm['answered'] + sm['unanswered']} scrapes unanswered) | "
                f"scheduled {r['scheduled']} completed {r['completed']} refused by the bound {r['refused_by_bound']} "
                f"failed {r['failed']} | highest rate meeting the objective {r['max_rate_meeting_objective']}")
    return "\n".join(lines)


def main(argv) -> int:
    if len(argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2
    try:
        out = score_dir(argv[1])
    except Refused as e:
        print(f"NO RESULT: {e}")
        return 1
    with open(os.path.join(argv[1], "replica-memory-score.json"), "w", encoding="utf-8") as f:
        json.dump(out, f, indent=1)
    print(render(out))
    return 0 if out["every_arm_has_a_verdict"] else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
