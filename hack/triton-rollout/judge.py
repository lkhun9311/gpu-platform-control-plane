#!/usr/bin/env python3
"""Decides the four release checks of the Triton rollout rehearsal from what the control API streamed.

usage: judge.py DIR

DIR holds case.json, which names the revisions, the replicas and the Pods put behind the Service, and one file of JSON
lines for each call.
It prints one JSON object with a verdict and a reason for each check.

A check is "pass" or "fail" only when the evidence it needs is there.
Anything else is "no result": a stream that was never made or was cut short says nothing, and an absent replica in it must
not read as one that agreed.
"""
import json
import pathlib
import sys

READY = "ROLLOUT_STATE_READY"
MISMATCH = "ROLLOUT_STATE_SERVED_MISMATCH"
UNVERIFIED = "ROLLOUT_STATE_UNVERIFIED"
# The server ends a stream that never reached READY with this, so it shows that the whole time was watched.
WATCHED = "DEADLINE_EXCEEDED"
EDITED = "written after the Pod was created"


class NoResult(Exception):
    """The evidence for a check is missing or is not of the case the check is about."""


class Failed(Exception):
    """The evidence is there and says that the check does not hold."""


def lines(path):
    """The JSON lines of a call; a missing, empty or unreadable file is no result."""
    try:
        got = [json.loads(line) for line in path.read_text().splitlines() if line.strip()]
    except (OSError, ValueError) as e:
        raise NoResult(f"{path.name} cannot be read: {e.__class__.__name__}") from e
    if not got or not all(isinstance(m, dict) for m in got):
        raise NoResult(f"{path.name} holds no answer")
    return got


def answered(path, revision):
    """The generation a release call answered with, for the revision it was asked for."""
    release = lines(path)[0]
    if "error" in release or "current" not in release:
        raise NoResult(f"{path.name}: the call was refused ({release.get('error', 'no release')})")
    if release["current"].get("modelRevision") != revision:
        raise Failed(f"{path.name}: the release answers revision {release['current'].get('modelRevision')!r}, not {revision}")
    return release["generation"]


def stream(path, generation):
    """The statuses of a stream and the code it ended with, or an empty code."""
    got = lines(path)
    end = got[-1].get("error", "")
    statuses = [m for m in got if "state" in m]
    if not statuses:
        raise NoResult(f"{path.name} holds no status ({end or 'ended'})")
    if end not in ("", WATCHED):
        raise NoResult(f"{path.name} was cut short by {end}")
    if any(m.get("targetGeneration") != generation for m in statuses):
        raise NoResult(f"{path.name} is of another generation than {generation}")
    return statuses, end


def replicas(status, path, count):
    got = status.get("served", {}).get("replicas", [])
    if len(got) != count:
        raise NoResult(f"{path.name}: {len(got)} replica(s) were asked, not {count}")
    return got


def reaches_ready(path, generation, revision, count):
    """The stream ends READY, and every replica proves the revision."""
    statuses, end = stream(path, generation)
    if end:
        raise Failed(f"{path.name}: never READY, last {statuses[-1]['state']}: {statuses[-1].get('served', {}).get('reason')}")
    if statuses[-1]["state"] != READY:
        raise NoResult(f"{path.name} ended at {statuses[-1]['state']} with no code")
    for r in replicas(statuses[-1], path, count):
        if not r.get("matches") or r.get("modelRevision") != revision:
            raise Failed(f"{path.name}: READY although {r.get('pod')} reports revision {r.get('modelRevision')!r}")


def held_out(path, generation, revision, count, odd, state):
    """The stream is watched to its end, is never READY and singles out the one odd replica, which is returned."""
    statuses, end = stream(path, generation)
    if any(m["state"] == READY for m in statuses):
        raise Failed(f"{path.name}: READY with {odd} behind the Service")
    if not end:
        raise NoResult(f"{path.name} ended with no code before the time was up")
    last = statuses[-1]
    asked = {r.get("pod"): r for r in replicas(last, path, count)}
    if odd not in asked:
        raise NoResult(f"{path.name}: {odd} was never asked")
    if last["state"] != state:
        raise Failed(f"{path.name}: {last['state']} and not {state}")
    if [p for p, r in asked.items() if not r.get("matches")] != [odd] or f"{odd}: " not in last["served"].get("reason", ""):
        raise Failed(f"{path.name}: {odd} is not the one replica named: {last['served'].get('reason')}")
    if any(r.get("modelRevision") != revision for p, r in asked.items() if p != odd):
        raise Failed(f"{path.name}: a matching replica reports another revision than {revision}")
    return asked[odd]


def mismatch(path, generation, revision, count, odd, wrong):
    r = held_out(path, generation, revision, count, odd, MISMATCH)
    if not r.get("differs") or r.get("modelRevision") != wrong:
        raise Failed(f"{path.name}: {odd} is not told as one on revision {wrong}")


def release_ready(d, case):
    reaches_ready(d / "release-ready.jsonl", answered(d / "release.jsonl", case["released"]), case["released"], case["replicas"])


def release_mismatch(d, case):
    generation = answered(d / "release.jsonl", case["released"])
    mismatch(d / "release-mismatch.jsonl", generation, case["released"], case["replicas"] + 1, case["wrong"], case["before"])


def release_unverified(d, case):
    generation = answered(d / "release.jsonl", case["released"])
    try:
        log = (d / "edited-engine.log").read_text().split()
    except OSError as e:
        raise NoResult("the edited replica's engine left no log") from e
    # The Pod's object now names the released revision, and only the engine's own words show that it read another.
    if case["before"] not in log or case["released"] in log:
        raise NoResult("the edited replica's engine did not read the revision before, so nothing was hidden by the edit")
    path = d / "release-unverified.jsonl"
    r = held_out(path, generation, case["released"], case["replicas"] + 1, case["edited"], UNVERIFIED)
    if r.get("differs") or EDITED not in r.get("reason", ""):
        raise Failed(f"{path.name}: the reason is not the edit: {r.get('reason')}")


def rollback(d, case):
    generation = answered(d / "rollback.jsonl", case["before"])
    mismatch(d / "rollback-mismatch.jsonl", generation, case["before"], case["replicas"] + 1, case["wrong"], case["released"])
    reaches_ready(d / "rollback-ready.jsonl", generation, case["before"], case["replicas"])


CHECKS = {"release_ready": release_ready, "release_mismatch": release_mismatch, "release_unverified": release_unverified,
          "rollback": rollback}


def judge(d):
    """Every check's verdict; a case file that cannot be read leaves all of them without a result."""
    out = {}
    for name, check in CHECKS.items():
        try:
            check(d, lines(d / "case.json")[0])
            out[name] = {"verdict": "pass", "why": ""}
        except Failed as e:
            out[name] = {"verdict": "fail", "why": str(e)}
        except NoResult as e:
            out[name] = {"verdict": "no result", "why": str(e)}
        except (KeyError, TypeError, AttributeError) as e:
            # An answer of another shape was not understood, which is no finding about the release.
            out[name] = {"verdict": "no result", "why": f"an answer has another shape: {e!r}"}
    return out


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: judge.py DIR")
    print(json.dumps(judge(pathlib.Path(sys.argv[1]))))
