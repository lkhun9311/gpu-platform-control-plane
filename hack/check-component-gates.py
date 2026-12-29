#!/usr/bin/env python3
"""Holds the gates of the control API, billing and the console to the files they depend on.

  check-component-gates.py           every rule below; prints one line per finding and exits 1 when there is any
  check-component-gates.py --table   the table of changed file to the pull request jobs that run for it

Rules:
  paths    a file a component's tests read from outside its own directory is in the path filter of each of its workflows,
           and a workflow's push and pull request filters are the same list
  readme   every command a gate job runs is in the component's README, so the README names what CI runs
  shape    each gate workflow runs on pull requests and on pushes to dev and main only, grants no more than contents: read,
           bounds every job with a timeout, pins every action to a commit and keeps no credential after checkout
  ignored  a library finding is accepted in hack/vuln-scan/trivyignore.yaml because a feature is absent,
           so that feature must stay absent from the services' sources for as long as the acceptance is in the file

The workflows are read with PyYAML, which hack/python-ci-requirements.txt pins.
"""
import pathlib
import re
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parent.parent
WORKFLOWS = ".github/workflows"

# The workflows this file answers for, and the directory each component's own files live in.
COMPONENTS = {
    "control-api": {"dir": "services/control-api", "workflows": ["control-api.yml", "jvm-gates.yml"]},
    "billing": {"dir": "services/billing", "workflows": ["billing.yml", "jvm-gates.yml"]},
    "console": {"dir": "web/console", "workflows": ["console.yml"]},
}
# The jobs whose commands the README must name, with the README and what the job's variables stand for.
README_JOBS = [
    ("services/control-api/README.md", "control-api.yml", "test", {}),
    ("services/control-api/README.md", "jvm-gates.yml", "kotlin-lint", {}),
    ("services/control-api/README.md", "jvm-gates.yml", "dependencies", {"SERVICE": "control-api"}),
    ("services/control-api/README.md", "image-scan.yml", "scan", {"IMAGE": "control-api"}),
    ("services/billing/README.md", "billing.yml", "test", {}),
    ("services/billing/README.md", "jvm-gates.yml", "kotlin-lint", {}),
    ("services/billing/README.md", "jvm-gates.yml", "dependencies", {"SERVICE": "billing"}),
    ("services/billing/README.md", "image-scan.yml", "scan", {"IMAGE": "billing"}),
    ("web/console/README.md", "console.yml", "typecheck", {}),
    ("web/console/README.md", "console.yml", "lint", {}),
    ("web/console/README.md", "console.yml", "test", {}),
    ("web/console/README.md", "console.yml", "audit", {}),
]
# The workflows added with these gates; the older ones are not held to the shape rule here.
SHAPED = ["console.yml", "jvm-gates.yml", "image-scan.yml", "gate-wiring.yml"]
# The console tests that read a file outside web/console, with what each reads.
# A test that reads the working directory and is not named here is a finding, so a new outside read cannot go unlisted.
CONSOLE_OUTSIDE_READS = {
    "web/console/src/api/metric-names.test.ts": ["internal/gateway/metrics.go"],
    "web/console/src/report-words.test.ts": ["internal/incident/decide.go", "internal/incident/investigate.go"],
}
# What each acceptance in trivyignore.yaml says the services do not have.
# A feature is refused only while its acceptance is in the file, so it can come back with the library that fixes it.
ABSENT_FEATURES = {
    "CVE-2026-47884": r"XsltView",
    "CVE-2026-47889": r"spring-boot-starter-webflux|spring-boot-starter-jetty",
    "CVE-2026-47890": r"SseEmitter|ResponseBodyEmitter|text/event-stream|TEXT_EVENT_STREAM",
    "CVE-2026-59313": r"SseEmitter|ResponseBodyEmitter|text/event-stream|TEXT_EVENT_STREAM",
    "CVE-2026-59282": r"@ModelAttribute|@InitBinder|WebDataBinder",
}
IGNORE_FILE = "hack/vuln-scan/trivyignore.yaml"
# One example per kind of change, for the table.
EXAMPLES = [
    "services/control-api/src/main/proto/gpuaas/v1/usage.proto",
    "services/control-api/src/main/java/Example.java",
    "services/control-api/deploy/billing-kind.yaml",
    "services/billing/src/main/kotlin/Example.kt",
    "internal/usage/testdata/export-page.json",
    "internal/controller/inference_engine.go",
    "internal/controller/testdata/inference-vllm.golden.json",
    "internal/engineargs/engineargs.go",
    "hack/eks-gitops-session.sh",
    "internal/gateway/metrics.go",
    "internal/incident/decide.go",
    "web/console/src/App.tsx",
    "web/console/package-lock.json",
    "hack/vuln-scan/images.json",
    "Dockerfile.gateway",
    "docs/README.md",
]


def glob_regex(pattern):
    """A workflow path filter as a regular expression: * stops at a slash and ** does not."""
    out = ""
    i = 0
    while i < len(pattern):
        if pattern.startswith("**/", i):
            out += "(?:.*/)?"
            i += 3
        elif pattern.startswith("**", i):
            out += ".*"
            i += 2
        elif pattern[i] == "*":
            out += "[^/]*"
            i += 1
        elif pattern[i] == "?":
            out += "[^/]"
            i += 1
        else:
            out += re.escape(pattern[i])
            i += 1
    return re.compile(out + r"\Z")


def matches(filters, path):
    """Whether a changed path passes a paths list; a later ! pattern takes a path back out, as GitHub reads it."""
    hit = False
    for pattern in filters:
        if pattern.startswith("!"):
            if glob_regex(pattern[1:]).match(path):
                hit = False
        elif glob_regex(pattern).match(path):
            hit = True
    return hit


class Tree:
    """The files the rules read, so the self-test can hand in a changed copy."""

    def __init__(self, root=ROOT):
        self.root = pathlib.Path(root)

    def text(self, path):
        return (self.root / path).read_text(encoding="utf-8")

    def exists(self, path):
        return (self.root / path).exists()

    def workflow(self, name):
        doc = yaml.safe_load(self.text(f"{WORKFLOWS}/{name}"))
        # YAML reads the bare key on as the boolean true.
        doc["on"] = doc.pop(True) if True in doc else doc.get("on")
        return doc

    def workflow_names(self):
        return sorted(p.name for p in (self.root / WORKFLOWS).glob("*.yml"))

    def glob(self, pattern):
        return sorted(str(p.relative_to(self.root)) for p in self.root.glob(pattern))


def trigger(doc, event):
    """The event's settings, or None when the workflow does not run on it."""
    on = doc["on"]
    if isinstance(on, str):
        return {} if on == event else None
    if isinstance(on, list):
        return {} if event in on else None
    if event not in on:
        return None
    return on[event] or {}


def runs_for(doc, event, path):
    settings = trigger(doc, event)
    if settings is None:
        return False
    if "paths-ignore" in settings:
        return not matches(settings["paths-ignore"], path)
    return "paths" not in settings or matches(settings["paths"], path)


def gradle_outside_reads(tree, directory):
    """The files a service's Gradle build declares as inputs from outside its own directory, as repository paths."""
    text = tree.text(f"{directory}/build.gradle")
    found = set()
    for call in re.findall(r"(?:inputs\.files?|srcDir|fileTree)\s*\(?([^\n]*)", text):
        for quoted in re.findall(r"'(\.\./[^']*)'", call):
            parts = []
            for part in (directory + "/" + quoted).split("/"):
                if part == "..":
                    parts.pop()
                else:
                    parts.append(part)
            found.add("/".join(parts))
    return sorted(found)


def outside_reads(tree, component):
    """One example file per outside read of a component: a directory stands for a file inside it."""
    directory = COMPONENTS[component]["dir"]
    reads = []
    if tree.exists(f"{directory}/build.gradle"):
        for path in gradle_outside_reads(tree, directory):
            reads.append(path if "." in path.rsplit("/", 1)[-1] else path + "/example")
    if component == "console":
        for paths in CONSOLE_OUTSIDE_READS.values():
            reads += paths
    return reads


def check_paths(tree):
    found = []
    for component, spec in COMPONENTS.items():
        reads = outside_reads(tree, component)
        for name in spec["workflows"]:
            doc = tree.workflow(name)
            push, pull = trigger(doc, "push"), trigger(doc, "pull_request")
            if push is None or pull is None:
                found.append(f"paths: {name} does not run on both push and pull_request")
                continue
            if push.get("paths") != pull.get("paths"):
                found.append(f"paths: {name} filters push and pull_request with different lists")
            # The lint and the dependency scan read the service's own directory only; the tests are what read outside it.
            if name == "jvm-gates.yml":
                reads_here = [f"{spec['dir']}/build.gradle"]
            else:
                reads_here = reads + [f"{spec['dir']}/example", f"{WORKFLOWS}/{name}"]
            for path in reads_here:
                if not runs_for(doc, "pull_request", path):
                    found.append(f"paths: {name} does not run when {path} changes, and {component} reads it")
    listed = set(CONSOLE_OUTSIDE_READS)
    reading = {p for p in tree.glob("web/console/src/**/*.test.ts*") if "process.cwd()" in tree.text(p)}
    for path in sorted(reading - listed):
        found.append(f"paths: {path} reads outside web/console and is not in CONSOLE_OUTSIDE_READS")
    for path in sorted(listed - reading):
        found.append(f"paths: {path} is in CONSOLE_OUTSIDE_READS and no longer reads the working directory")
    for test, paths in CONSOLE_OUTSIDE_READS.items():
        if test not in reading:
            continue
        for path in paths:
            if not tree.exists(path):
                found.append(f"paths: {test} is said to read {path}, which does not exist")
            # The directory or the file's name must be in the test, or the list has drifted from what it reads.
            text = tree.text(test)
            if path.rsplit("/", 1)[-1] not in text and path.rsplit("/", 1)[0].rsplit("/", 1)[-1] not in text:
                found.append(f"paths: {test} does not name {path}")
    return found


def job_commands(doc, job, variables):
    """Each run line of a job, with the job's variables filled in as the README would write them."""
    commands = []
    for step in doc["jobs"][job]["steps"]:
        if "run" not in step:
            continue
        for line in str(step["run"]).strip().splitlines():
            line = line.strip()
            # A step that only hands a value to the next job is not a command anyone runs by hand.
            if "GITHUB_OUTPUT" in line:
                continue
            for name, value in variables.items():
                line = line.replace(f"${name}", value)
            commands.append(line.replace('"', ""))
    return commands


def check_readme(tree):
    found = []
    for readme, name, job, variables in README_JOBS:
        if not tree.exists(readme):
            found.append(f"readme: {readme} does not exist")
            continue
        text = tree.text(readme)
        doc = tree.workflow(name)
        if job not in doc["jobs"]:
            found.append(f"readme: {name} has no job {job}")
            continue
        commands = job_commands(doc, job, variables)
        if not commands:
            found.append(f"readme: {name} job {job} runs no command")
        for command in commands:
            if command not in text:
                found.append(f"readme: {readme} does not name `{command}`, which {name} job {job} runs")
    return found


def check_shape(tree):
    found = []
    for name in SHAPED:
        doc = tree.workflow(name)
        on = doc["on"]
        if not isinstance(on, dict) or set(on) != {"push", "pull_request"}:
            found.append(f"shape: {name} must run on push and pull_request and nothing else")
        elif (on["push"] or {}).get("branches") != ["dev", "main"]:
            found.append(f"shape: {name} must run on pushes to dev and main only")
        if doc.get("permissions") != {}:
            found.append(f"shape: {name} must grant nothing at the top")
        for job_id, job in doc["jobs"].items():
            if job.get("permissions") != {"contents": "read"}:
                found.append(f"shape: {name} job {job_id} must have contents: read and nothing else")
            if not isinstance(job.get("timeout-minutes"), int):
                found.append(f"shape: {name} job {job_id} has no timeout-minutes")
            for step in job["steps"]:
                uses = step.get("uses")
                if uses is None:
                    continue
                if not re.fullmatch(r"[\w.-]+/[\w./-]+@[0-9a-f]{40}", uses):
                    found.append(f"shape: {name} job {job_id} uses {uses}, which is not pinned to a commit")
                if uses.startswith("actions/checkout@") and (step.get("with") or {}).get("persist-credentials") is not False:
                    found.append(f"shape: {name} job {job_id} checks out without persist-credentials: false")
    return found


def check_ignored(tree):
    found = []
    accepted = {entry["id"] for entry in yaml.safe_load(tree.text(IGNORE_FILE)).get("vulnerabilities") or []}
    refused = {cve: re.compile(pattern) for cve, pattern in ABSENT_FEATURES.items() if cve in accepted}
    for pattern in ("services/*/src/main/**/*.java", "services/*/src/main/**/*.kt", "services/*/build.gradle"):
        for path in tree.glob(pattern):
            text = tree.text(path)
            for cve, feature in sorted(refused.items()):
                hit = feature.search(text)
                if hit:
                    found.append(f"ignored: {path} has {hit.group(0)}, and {IGNORE_FILE} accepts {cve} because the services do not use it")
    return found


def check(tree):
    return check_paths(tree) + check_readme(tree) + check_shape(tree) + check_ignored(tree)


def table(tree):
    """The jobs a path filter decides, per changed file, and under it the workflows no filter holds back."""
    docs = {name: tree.workflow(name) for name in tree.workflow_names()}
    on_pull = {n: d for n, d in docs.items() if trigger(d, "pull_request") is not None}
    filtered = {n for n, d in on_pull.items() if {"paths", "paths-ignore"} & set(trigger(d, "pull_request"))}
    always = sorted(d["name"] for n, d in on_pull.items() if n not in filtered)
    lines = ["| Changed file | Path-filtered pull request jobs that run |", "|---|---|"]
    for path in EXAMPLES:
        jobs = []
        for name, doc in on_pull.items():
            if name in filtered and runs_for(doc, "pull_request", path):
                jobs += [f"{doc['name']} / {job.get('name', job_id)}" for job_id, job in doc["jobs"].items()]
        lines.append(f"| `{path}` | {'; '.join(jobs) or 'none'} |")
    lines += ["", "Every pull request also runs the workflows with no path filter: " + ", ".join(always) + "."]
    return "\n".join(lines)


def main(argv):
    tree = Tree()
    if argv == ["--table"]:
        print(table(tree))
        return 0
    if argv:
        sys.exit(__doc__)
    found = check(tree)
    for line in found:
        print(line)
    if not found:
        print(f"component gates: ok, {len(README_JOBS)} jobs' commands named in the READMEs and {len(COMPONENTS)} components' outside reads filtered")
    return 1 if found else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
