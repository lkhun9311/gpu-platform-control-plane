#!/usr/bin/env python3
"""Fails when a workflow under .github/workflows leaves one of six limits to habit.

  check-workflow-limits.py [ROOT] [--allow FILE]

ROOT is the repository, or any directory that holds .github/workflows; every .yml and .yaml file there is read.
Nothing here names a workflow or a job, so a workflow added tomorrow is held to the same rules without an edit.

  timeout      a job that runs steps has no timeout-minutes, so a hung step holds a runner for GitHub's six hours
  permissions  a workflow has no top-level permissions, or it or one of its jobs grants write-all, which is every right at once
  checkout     a checkout keeps the token in .git/config, where every later step of the job can read it
  pin          an action or a reusable workflow of another repository is not named by a full commit SHA, or a container
               a workflow names (in uses, container or services) has no sha256 digest
  trigger      pull_request_target or workflow_run, which run with the base repository's rights on another's change
  cancel       a job with a write right can be cancelled half way: by a newer run that is not a pull request's, or by a
               pull request's run that shares its concurrency group

An exception is a line of hack/workflow-limits.allow: rule, workflow file, job (or - for the workflow), and the reason.
An exception that no longer matches anything fails too, so the file cannot keep a hole open after its cause is gone.
"""
import glob
import os
import re
import sys

import yaml

SHA = re.compile(r"^[0-9a-f]{40}$")
DIGEST = re.compile(r"@sha256:[0-9a-f]{64}$")
PRIVILEGED_TRIGGERS = ("pull_request_target", "workflow_run")
# A newer run may stop an older one only when both belong to a pull request, where the older result is moot.
# On a push, a schedule or a dispatch the same setting could stop a job between two writes.
PR_ONLY = "${{ github.event_name == 'pull_request' }}"
PER_REF = "${{ github.ref }}"
MAX_TIMEOUT = 360


def triggers(wf):
    """The events of a workflow as a mapping, whichever of the three forms it is written in."""
    # PyYAML reads the unquoted key on as the boolean true, and a rule that looked for "on" would see no trigger at all.
    on = wf.get("on", wf.get(True))
    if isinstance(on, str):
        return {on: None}
    if isinstance(on, list):
        return {str(e): None for e in on}
    if isinstance(on, dict):
        return {str(k): v for k, v in on.items()}
    return None


def writes(permissions):
    """The scopes a permissions value grants write on."""
    if permissions == "write-all":
        return ["write-all"]
    if isinstance(permissions, dict):
        return sorted(k for k, v in permissions.items() if v == "write")
    return []


def cancels(block):
    """Whether a concurrency block may cancel a run that is not a pull request's."""
    if not isinstance(block, dict):
        return False
    value = block.get("cancel-in-progress", False)
    if value is False or value == "false":
        return False
    if not (isinstance(value, str) and value.strip() == PR_ONLY):
        return True
    # The newer run decides, so a pull request's run must not share a group with a push's run.
    # github.ref is refs/pull/N/merge for a pull request and a branch or tag for everything else, so a group that holds it keeps them apart.
    return PER_REF not in str(block.get("group", ""))


def uses_problem(ref):
    """Why a uses value is not pinned, or None."""
    if ref.startswith("./"):
        return None
    if ref.startswith("docker://"):
        return None if DIGEST.search(ref) else "names a container without a sha256 digest"
    if "@" not in ref or not SHA.match(ref.rsplit("@", 1)[1]):
        return "is not pinned to a full commit SHA"
    return None


def images(job):
    """The container images a job names outside its steps, as (where, image)."""
    out = []
    container = job.get("container")
    if isinstance(container, str):
        out.append(("its container", container))
    elif isinstance(container, dict):
        out.append(("its container", str(container.get("image", ""))))
    for service, spec in (job.get("services") or {}).items():
        out.append((f"its service {service}", str((spec or {}).get("image", "")) if isinstance(spec, dict) else str(spec)))
    return out


def check_workflow(name, wf):
    """Findings as (rule, job or '-', message)."""
    out = []
    on = triggers(wf)
    if on is None:
        out.append(("trigger", "-", "its triggers could not be read, so no rule about them was applied"))
        on = {}
    for event in PRIVILEGED_TRIGGERS:
        if event in on:
            out.append(("trigger", "-", f"runs on {event}"))
    if "permissions" not in wf:
        out.append(("permissions", "-", "has no top-level permissions"))
    elif wf["permissions"] == "write-all":
        out.append(("permissions", "-", "grants write-all at the top level"))
    jobs = wf.get("jobs")
    if not isinstance(jobs, dict) or not jobs:
        out.append(("timeout", "-", "has no job that could be read"))
        return out
    for job_id, job in jobs.items():
        if not isinstance(job, dict):
            out.append(("timeout", job_id, "is not a mapping"))
            continue
        if "uses" in job:
            # A job that calls a workflow cannot carry a timeout; the jobs of the called file are read as that file's own.
            why = uses_problem(str(job["uses"]))
            if why:
                out.append(("pin", job_id, f"calls {job['uses']}, which {why}"))
        else:
            t = job.get("timeout-minutes")
            if not isinstance(t, int) or isinstance(t, bool) or not 0 < t <= MAX_TIMEOUT:
                out.append(("timeout", job_id, f"has no timeout-minutes between 1 and {MAX_TIMEOUT}" + ("" if t is None else f" (found {t!r})")))
        if job.get("permissions") == "write-all":
            out.append(("permissions", job_id, "grants write-all"))
        for where, image in images(job):
            if not DIGEST.search(image):
                out.append(("pin", job_id, f"runs {where} from {image or 'an image that could not be read'}, which has no sha256 digest"))
        for n, step in enumerate(job.get("steps") or [], 1):
            ref = str((step or {}).get("uses", ""))
            if not ref:
                continue
            label = step.get("name") or f"step {n}"
            why = uses_problem(ref)
            if why:
                out.append(("pin", job_id, f"step {label!r} uses {ref}, which {why}"))
            if re.match(r"^actions/checkout(@|$)", ref):
                keep = (step.get("with") or {}).get("persist-credentials")
                if keep is not False and keep != "false":
                    out.append(("checkout", job_id, f"step {label!r} checks out without persist-credentials: false"))
        held = writes(job["permissions"] if "permissions" in job else wf.get("permissions"))
        if held:
            for level, block in (("workflow", wf.get("concurrency")), ("job", job.get("concurrency"))):
                if cancels(block):
                    out.append(("cancel", job_id, f"holds {', '.join(held)} and the {level}'s concurrency cancels runs in progress "
                                f"(cancel-in-progress: {block.get('cancel-in-progress')!r}, group: {block.get('group')!r}); "
                                f"only false, or {PR_ONLY} in a group that holds {PER_REF}, is accepted"))
    return out


def read_allow(path):
    rows = []
    if not os.path.exists(path):
        return rows
    for n, line in enumerate(open(path, encoding="utf-8"), 1):
        line = line.rstrip("\n")
        if not line or line.startswith("#"):
            continue
        parts = line.split("\t")
        if len(parts) != 4 or not all(p.strip() for p in parts):
            print(f"FAIL: {path}:{n}: expected rule, workflow file, job or -, and a reason, separated by tabs")
            sys.exit(1)
        rows.append(tuple(parts))
    return rows


def main(argv):
    args = argv[1:]
    allow_path = None
    if "--allow" in args:
        i = args.index("--allow")
        allow_path = args[i + 1]
        del args[i:i + 2]
    root = args[0] if args else os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
    if allow_path is None:
        allow_path = os.path.join(root, "hack/workflow-limits.allow")
    allow = read_allow(allow_path)
    used = set()
    files = sorted(glob.glob(os.path.join(root, ".github/workflows/*.yml")) + glob.glob(os.path.join(root, ".github/workflows/*.yaml")))
    if not files:
        print(f"FAIL: no workflow file under {root}/.github/workflows, so nothing was checked")
        return 1
    problems = jobs_read = 0
    for path in files:
        name = os.path.basename(path)
        try:
            wf = yaml.safe_load(open(path, encoding="utf-8"))
        except yaml.YAMLError as e:
            print(f"FAIL: {name}: does not parse: {str(e).splitlines()[0]}")
            problems += 1
            continue
        if not isinstance(wf, dict):
            print(f"FAIL: {name}: is not a workflow")
            problems += 1
            continue
        jobs_read += len(wf.get("jobs") or {})
        for rule, job, message in check_workflow(name, wf):
            match = [a for a in allow if a[:3] == (rule, name, job)]
            if match:
                used.update(match)
                print(f"allowed: {rule}: {name}: {job}: {message} ({match[0][3]})")
                continue
            subject = name if job == "-" else f"{name}: job {job}"
            print(f"FAIL: {rule}: {subject} {message}")
            problems += 1
    for a in allow:
        if a not in used:
            print(f"FAIL: {allow_path}: the exception {a[0]} {a[1]} {a[2]} matches nothing any more")
            problems += 1
    print(f"read {len(files)} workflow files and {jobs_read} jobs")
    if problems:
        print(f"check-workflow-limits: {problems} problem(s)")
        return 1
    print("check-workflow-limits: every workflow keeps the six limits")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
