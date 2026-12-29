#!/usr/bin/env python3
"""Holds the gates of the control API, billing and the console to the files they depend on.

  check-component-gates.py           every rule below; prints one line per finding and exits 1 when there is any
  check-component-gates.py --table   the table of changed file to the pull request jobs that run for it

Rules:
  paths    every file a component's tests read from outside its own directory, and every file of its own, passes the path
           filter of each of its workflows, and a workflow's push and pull request filters are the same list;
           a test that holds a path leaving its project must be listed in OUTSIDE_READS with what it reads
  inputs   every outside file a JVM service's tests read is an input of its Gradle test task, so a change reruns the tests
  readme   every command a gate job runs is in the component's README, so the README names what CI runs
  shape    each gate workflow runs on pull requests and on pushes to dev and main only, grants no more than contents: read,
           bounds every job with a timeout, pins every action to a commit and keeps no credential after checkout
  ignored  a library finding is accepted in hack/vuln-scan/trivyignore.yaml because a feature is absent,
           so that feature must stay absent from the services' sources for as long as the acceptance is in the file

The paths rule is checked against the real files, not against an example name, so a filter narrowed to one level is seen.
The workflows are read with PyYAML, which hack/python-ci-requirements.txt pins.
"""
import pathlib
import re
import subprocess
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parent.parent
WORKFLOWS = ".github/workflows"

# The workflows this file answers for, the directory each component's own files live in, and its test sources.
# also names what a workflow runs for besides the component: the scan's own script and lists.
COMPONENTS = {
    "control-api": {
        "dir": "services/control-api",
        "tests": ["services/control-api/src/test/**/*.java", "services/control-api/src/test/**/*.kt"],
        "workflows": {"control-api.yml": [], "jvm-gates.yml": ["hack/vuln-scan.py", "hack/vuln-scan/**"]},
    },
    "billing": {
        "dir": "services/billing",
        "tests": ["services/billing/src/test/**/*.java", "services/billing/src/test/**/*.kt"],
        "workflows": {"billing.yml": [], "jvm-gates.yml": ["hack/vuln-scan.py", "hack/vuln-scan/**"]},
    },
    "console": {
        "dir": "web/console",
        "tests": ["web/console/src/**/*.test.ts", "web/console/src/**/*.test.tsx"],
        "workflows": {"console.yml": []},
    },
}
# The workflows whose jobs read the tests' outside files; the lint and the library scan read the service's directory only.
TEST_WORKFLOWS = {"control-api.yml", "billing.yml", "console.yml"}
# A test source that holds one of these may read a file outside its project.
LEAVES_THE_PROJECT = {
    "control-api": re.compile(r'"\.\./'),
    "billing": re.compile(r'"\.\./'),
    "console": re.compile(r"process\.cwd\(\)"),
}
# Each such test, with the repository files it reads as path filters would name them.
# An empty list is a test whose dotted string is a name it sends, not a file it opens.
# A test that leaves its project and is not here is a finding, so a new outside read cannot go unlisted.
OUTSIDE_READS = {
    "services/control-api/src/test/java/io/github/lkhun9311/gpuaas/controlapi/GatewayExportContractTest.java": [
        "internal/usage/testdata/export-page.json",
    ],
    "services/control-api/src/test/java/io/github/lkhun9311/gpuaas/controlapi/RequestEvidenceTest.java": [
        "config/incident-logs/collector-config.yaml",
    ],
    "services/control-api/src/test/kotlin/io/github/lkhun9311/gpuaas/controlapi/MetricsScrapeTest.kt": [
        "config/prometheus/control_api_monitor.yaml",
        "config/prometheus/kustomization.yaml",
    ],
    "services/control-api/src/test/java/io/github/lkhun9311/gpuaas/controlapi/release/EngineCommandLineTest.java": [
        "internal/controller/testdata/**",
        "internal/controller/inference_engine.go",
        "internal/controller/inference_engine_tls.go",
        "internal/engineargs/engineargs.go",
    ],
    "services/control-api/src/test/java/io/github/lkhun9311/gpuaas/controlapi/release/ServedEvidenceTest.java": [
        "docs/superpowers/specs/2026-12-26-served-revision-check-design.md",
        "docs/superpowers/specs/2026-12-28-triton-served-revision-design.md",
    ],
    "services/control-api/src/test/java/io/github/lkhun9311/gpuaas/controlapi/release/TritonRepositoryTest.java": [
        "internal/controller/testdata/triton-pod-template.golden.json",
    ],
    "services/control-api/src/test/kotlin/io/github/lkhun9311/gpuaas/controlapi/release/grpc/TritonReleaseTest.kt": [
        "internal/controller/testdata/triton-pod-template.golden.json",
    ],
    # Every Go file of the controller that is not a test, for the reasons it gives a deployment.
    "services/control-api/src/test/kotlin/io/github/lkhun9311/gpuaas/controlapi/release/TenantDeploymentStateTest.kt": [
        "internal/controller/*.go",
    ],
    "services/control-api/src/test/kotlin/io/github/lkhun9311/gpuaas/controlapi/release/grpc/ModelReleaseGrpcTest.kt": [],
    "services/control-api/src/test/kotlin/io/github/lkhun9311/gpuaas/controlapi/release/kubernetes/KubernetesAdaptersTest.kt": [],
    "services/billing/src/test/kotlin/io/github/lkhun9311/gpuaas/billing/batch/StaleAfterDeadlineTest.kt": [
        "services/control-api/deploy/billing-kind.yaml",
    ],
    "services/billing/src/test/kotlin/io/github/lkhun9311/gpuaas/billing/infracost/SessionRecordingTest.kt": [
        "hack/eks-gitops-session.sh",
    ],
    "web/console/src/api/metric-names.test.ts": ["internal/gateway/metrics.go"],
    "web/console/src/report-words.test.ts": ["internal/incident/decide.go", "internal/incident/investigate.go"],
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
    "internal/controller/inference_engine_tls.go",
    "internal/controller/inferencedeployment_controller.go",
    "internal/controller/testdata/triton-pod-template.golden.json",
    "config/incident-logs/collector-config.yaml",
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
    """The files the rules read.

    changed maps a path to its new text, or to None for a file taken away, so the self-test can show a rule one fault
    without writing a copy of the repository.
    """

    def __init__(self, root=ROOT, changed=None):
        self.root = pathlib.Path(root)
        self.changed = dict(changed or {})
        self._files = None

    def text(self, path):
        if path in self.changed:
            if self.changed[path] is None:
                raise FileNotFoundError(path)
            return self.changed[path]
        return (self.root / path).read_text(encoding="utf-8")

    def files(self):
        """Every file a clean checkout holds, plus the ones not yet added that no ignore rule hides."""
        if self._files is None:
            out = subprocess.run(["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"], cwd=self.root,
                                 check=True, capture_output=True).stdout.decode()
            listed = {f for f in out.split("\0") if f and (self.root / f).is_file()}
            listed |= {f for f, text in self.changed.items() if text is not None}
            listed -= {f for f, text in self.changed.items() if text is None}
            if not listed:
                sys.exit("component gates: git listed no file, so nothing was checked")
            self._files = sorted(listed)
        return self._files

    def exists(self, path):
        return path in self.files()

    def glob(self, pattern):
        regex = glob_regex(pattern)
        return [f for f in self.files() if regex.match(f)]

    def workflow(self, name):
        doc = yaml.safe_load(self.text(f"{WORKFLOWS}/{name}"))
        # YAML reads the bare key on as the boolean true.
        doc["on"] = doc.pop(True) if True in doc else doc.get("on")
        return doc

    def workflow_names(self):
        return [f.rsplit("/", 1)[-1] for f in self.glob(f"{WORKFLOWS}/*.yml")]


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


def gradle_inputs(tree, directory):
    """What a service's build.gradle reads from outside its directory.

    Returns the single files, the directories a file tree is taken from, and the directories compiled as source.
    A file tree's include and exclude lines are not read: a file under its directory counts as declared.
    """
    files, trees, sources = set(), set(), set()
    for line in tree.text(f"{directory}/build.gradle").splitlines():
        if not re.search(r"inputs\.files?|srcDir|fileTree", line):
            continue
        in_tree = set(re.findall(r"fileTree\('(\.\./[^']*)'", line))
        in_source = set(re.findall(r"srcDir\s*\(?\s*'(\.\./[^']*)'", line))
        for quoted in re.findall(r"'(\.\./[^']*)'", line):
            parts = []
            for part in (directory + "/" + quoted).split("/"):
                if part == "..":
                    parts.pop()
                else:
                    parts.append(part)
            (sources if quoted in in_source else trees if quoted in in_tree else files).add("/".join(parts))
    return files, trees, sources


def reads_of(tree, component):
    """The outside files a component's tests read, each with the test that reads it, and the findings about the list."""
    found, reads = [], {}
    spec = COMPONENTS[component]
    tests = [f for pattern in spec["tests"] for f in tree.glob(pattern)]
    if not tests:
        found.append(f"paths: {spec['dir']} has no test source, so its outside reads were not looked for")
    leaving = {f for f in tests if LEAVES_THE_PROJECT[component].search(tree.text(f))}
    listed = {f for f in OUTSIDE_READS if f.startswith(spec["dir"] + "/")}
    for test in sorted(leaving - listed):
        found.append(f"paths: {test} holds a path that leaves {spec['dir']} and is not in OUTSIDE_READS")
    for test in sorted(listed - leaving):
        found.append(f"paths: {test} is in OUTSIDE_READS and holds no path that leaves {spec['dir']}")
    for test in sorted(listed & leaving):
        text = tree.text(test)
        for pattern in OUTSIDE_READS[test]:
            hits = tree.glob(pattern)
            if not hits:
                found.append(f"paths: {test} is said to read {pattern}, which matches no file")
            # The file's name or its directory must be in the test, or the list has drifted from what the test reads.
            fixed = pattern.split("*", 1)[0].rstrip("/")
            if fixed.rsplit("/", 1)[-1] not in text and fixed not in text:
                found.append(f"paths: {test} does not name {pattern}")
            for path in hits:
                reads.setdefault(path, test)
    return reads, found


def check_paths(tree):
    found = []
    for component, spec in COMPONENTS.items():
        reads, problems = reads_of(tree, component)
        found += problems
        own = tree.glob(spec["dir"] + "/**")
        if not own:
            found.append(f"paths: {spec['dir']} holds no file")
        compiled = set()
        if tree.exists(f"{spec['dir']}/build.gradle"):
            files, trees, sources = gradle_inputs(tree, spec["dir"])
            undeclared = sorted(p for p in reads if p not in files and not any(p.startswith(d + "/") for d in trees | sources))
            for path in undeclared[:5]:
                found.append(f"inputs: {spec['dir']}/build.gradle does not declare {path}, which {reads[path].rsplit('/', 1)[-1]} reads")
            if len(undeclared) > 5:
                found.append(f"inputs: {spec['dir']}/build.gradle misses {len(undeclared) - 5} more file(s) its tests read")
            # A directory compiled as source is read whole by the build, whichever test then uses it.
            for directory in sources:
                hits = tree.glob(directory + "/**")
                if not hits:
                    found.append(f"paths: {spec['dir']}/build.gradle compiles {directory}, which holds no file")
                compiled |= set(hits)
        for name, also in spec["workflows"].items():
            doc = tree.workflow(name)
            push, pull = trigger(doc, "push"), trigger(doc, "pull_request")
            if push is None or pull is None:
                found.append(f"paths: {name} does not run on both push and pull_request")
                continue
            if push.get("paths") != pull.get("paths"):
                found.append(f"paths: {name} filters push and pull_request with different lists")
            needed = set(own) | {f"{WORKFLOWS}/{name}"}
            for pattern in also:
                needed |= set(tree.glob(pattern))
            if name in TEST_WORKFLOWS:
                needed |= set(reads) | compiled
            missed = sorted(p for p in needed if not runs_for(doc, "pull_request", p))
            for path in missed[:5]:
                found.append(f"paths: {name} does not run when {path} changes, and {component} reads it")
            if len(missed) > 5:
                found.append(f"paths: {name} misses {len(missed) - 5} more file(s) that {component} reads")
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
