#!/usr/bin/env python3
"""Runs `make infra-validate` as shards, and checks that the shards together are the whole of it.

  infra-shards.py harness SCRIPT...   run the harness scripts make collected, or one share of them
  infra-shards.py targets SHARD       print the make arguments of one CI shard
  infra-shards.py check [ROOT]        compare what the shards would run with what infra-validate would run
  infra-shards.py names [ROOT]        print every command and harness with the shard that runs it

harness reads HARNESS_SHARD (i/n, empty for all) and HARNESS_LIST (1 to name the share and run nothing).
The share is computed from the list make passes and the seconds in hack/harness-weights.tsv.
It is not written down per script, so a harness added to the Makefile is in exactly one share without a second edit.

check asks make itself, with `make -n`, what infra-validate and each shard would run.
It does not read the shard table to decide what a shard runs, because a list rebuilt from the table would agree with it.
"""
import collections
import os
import re
import statistics
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
TABLE = "hack/infra-shards.tsv"
WEIGHTS = "hack/harness-weights.tsv"
WORKFLOW = ".github/workflows/ci.yml"
JOB = "infra-validate"
# Targets that only download a tool.
# Every shard that needs the tool runs them again on its own runner, so they are left out of the exactly-once count.
PROVISION = ("terraform", "kustomize", "actionlint", "promtool")
SHARD_RE = re.compile(r"^([1-9][0-9]*)/([1-9][0-9]*)$")
HARNESS_CALL = re.compile(r'^HARNESS_SHARD="([^"]*)" HARNESS_LIST="[^"]*" .*hack/infra-shards\.py harness ')
SHARD_CALL = "hack/infra-shards.py targets"


def die(msg, code=2):
    print(f"infra-shards: {msg}", file=sys.stderr)
    sys.exit(code)


def read_weights(root):
    """Seconds per harness script, and the scripts the file names more than once."""
    weights, doubled = {}, []
    path = os.path.join(root, WEIGHTS)
    for n, line in enumerate(open(path, encoding="utf-8"), 1):
        line = line.rstrip("\n")
        if not line or line.startswith("#"):
            continue
        parts = line.split("\t")
        if len(parts) != 2 or not re.fullmatch(r"[0-9]+(\.[0-9]+)?", parts[0]):
            die(f"{WEIGHTS}:{n}: expected seconds, a tab and a script: {line!r}")
        if parts[1] in weights:
            doubled.append(parts[1])
        weights[parts[1]] = float(parts[0])
    return weights, doubled


def parse_shard(spec):
    """(i, n) for i/n with 1 <= i <= n, None for the empty spec, and an exit for anything else."""
    if spec == "":
        return None
    m = SHARD_RE.match(spec)
    if not m or int(m.group(1)) > int(m.group(2)):
        # A share that cannot be read must not run nothing and pass, and must not quietly run everything either.
        die(f"SHARD must be i/n with 1 <= i <= n, got {spec!r}")
    return int(m.group(1)), int(m.group(2))


def split(scripts, weights, n):
    """The share, 0 to n-1, of each position in scripts.

    Heaviest first, each to the share that is lightest so far, so one slow script does not land on another.
    Every tie is broken by name and position, so every runner computes the same split from the same commit.
    """
    known = [weights[s] for s in scripts if s in weights]
    # A script without a measured time still has to run somewhere, so it is given the middle of the known ones.
    default = statistics.median(known) if known else 1.0
    order = sorted(range(len(scripts)), key=lambda i: (-weights.get(scripts[i], default), scripts[i], i))
    load = [0.0] * n
    share = [0] * len(scripts)
    for i in order:
        k = min(range(n), key=lambda b: (load[b], b))
        share[i] = k
        load[k] += weights.get(scripts[i], default)
    return share, load


def harness(scripts):
    if not scripts:
        die("no harness script was named, so nothing would be checked", 1)
    spec = parse_shard(os.environ.get("HARNESS_SHARD", ""))
    list_only = os.environ.get("HARNESS_LIST", "")
    if list_only not in ("", "1"):
        die(f"LIST must be 1 or unset, got {list_only!r}")
    weights, _ = read_weights(HERE + "/..")
    if spec:
        share, load = split(scripts, weights, spec[1])
        mine = [s for s, k in zip(scripts, share) if k == spec[0] - 1]
        label = f"shard {spec[0]}/{spec[1]}, {len(mine)} of {len(scripts)} scripts, about {load[spec[0] - 1] / 60:.1f} min by the weights"
    else:
        mine = list(scripts)
        label = f"all {len(scripts)} scripts"
    if list_only:
        for s in mine:
            print(s)
        return 0
    print(f"harness-check: {label}", flush=True)
    took, failed = [], []
    for s in mine:
        start = time.monotonic()
        rc = subprocess.call(["bash", s])
        secs = time.monotonic() - start
        took.append((secs, s))
        if rc != 0:
            failed.append(s)
            print(f"harness-check: {s} failed", file=sys.stderr, flush=True)
        # One line per script whatever it printed itself, so a slow one can be found in the job log.
        print(f"harness-check: {secs:7.1f} s  {'ok    ' if rc == 0 else 'FAILED'}  {s}", flush=True)
    print(f"harness-check: {label}: {sum(t for t, _ in took):.0f} s in all, slowest first:")
    for secs, s in sorted(took, reverse=True):
        print(f"harness-check: {secs:7.1f}\t{s}")
    if failed:
        print(f"harness-check: {len(failed)} of {len(mine)} failed: {' '.join(failed)}", file=sys.stderr)
        return 1
    return 0


def read_table(root):
    """The rows of the shard table as (shard, target, variable or '')."""
    rows = []
    for n, line in enumerate(open(os.path.join(root, TABLE), encoding="utf-8"), 1):
        line = line.rstrip("\n")
        if not line or line.startswith("#"):
            continue
        parts = line.split("\t")
        if len(parts) not in (2, 3) or not all(re.fullmatch(r"[A-Za-z0-9_./=-]+", p) for p in parts):
            die(f"{TABLE}:{n}: expected a shard, a tab, a make target and at most one VAR=value: {line!r}")
        if len(parts) == 3 and "=" not in parts[2]:
            die(f"{TABLE}:{n}: the third field must be VAR=value: {line!r}")
        if "=" in parts[1] or parts[1].startswith("-"):
            die(f"{TABLE}:{n}: the second field must be a make target: {line!r}")
        rows.append((parts[0], parts[1], parts[2] if len(parts) == 3 else ""))
    return rows


def targets(name, root):
    rows = [r for r in read_table(root) if r[0] == name]
    if not rows:
        known = sorted({r[0] for r in read_table(root)})
        die(f"no shard named {name!r} in {TABLE}; the shards are: {' '.join(known)}")
    variables = sorted({r[2] for r in rows if r[2]})
    if len(variables) > 1:
        # make applies a command-line variable to every target of the invocation, so two would each reach the wrong one.
        die(f"shard {name} sets more than one variable: {' '.join(variables)}")
    print(" ".join([r[1] for r in rows] + variables))
    return 0


def make(root, *args):
    """What make prints for args, as lines, with the make that called this script taken out of the environment."""
    env = {k: v for k, v in os.environ.items() if k not in ("MAKEFLAGS", "MFLAGS", "MAKELEVEL", "MAKEOVERRIDES", "INFRA_SHARD", "SHARD", "LIST")}
    p = subprocess.run(["make", "--no-print-directory", *args], cwd=root, env=env, text=True, capture_output=True)
    if p.returncode != 0:
        die(f"make {' '.join(args)} exited {p.returncode}: {p.stderr.strip()[-400:]}", 1)
    return p.stdout.splitlines()


def cut(lines, block):
    """lines without each run of them that equals block, and how many runs were cut."""
    out, n, i = [], 0, 0
    while i < len(lines):
        if block and lines[i:i + len(block)] == block:
            n += 1
            i += len(block)
        else:
            out.append(lines[i])
            i += 1
    return out, n


def would_run(root):
    """For infra-validate and for each shard, the commands and the harness scripts make would run."""
    provision = set(make(root, "-n", *PROVISION))
    # The harness recipe prints the same lines in every shard and differs only in the share it is given.
    blank = [HARNESS_CALL.sub(lambda m: m.group(0).replace(f'"{m.group(1)}"', '""', 1), x)
             for x in make(root, "-n", "-o", "terraform", "-o", "kustomize", "harness-check")]
    if not blank or not HARNESS_CALL.match(blank[-1]):
        die("make -n harness-check does not end in the harness runner, so its scripts cannot be listed", 1)

    def account(lines):
        shares = [m.group(1) for m in map(HARNESS_CALL.match, lines) if m]
        lines = [HARNESS_CALL.sub(lambda m: m.group(0).replace(f'"{m.group(1)}"', '""', 1), x) for x in lines]
        lines, runs = cut(lines, blank)
        if runs != len(shares):
            die("a harness runner line was found outside the harness-check recipe", 1)
        scripts = []
        for share in shares:
            extra = [f"SHARD={share}"] if share else []
            scripts += make(root, "-s", "-o", "terraform", "-o", "kustomize", "harness-check", "LIST=1", *extra)
        commands = [x for x in lines if x.strip() and x not in provision and SHARD_CALL not in x]
        return commands, scripts

    whole = account(make(root, "-n", "infra-validate"))
    shards = collections.OrderedDict()
    for name in dict.fromkeys(r[0] for r in read_table(root)):
        shards[name] = account(make(root, "-n", "infra-shard", f"INFRA_SHARD={name}"))
    return whole, shards


def compare(kind, whole, per_shard):
    """Problems where the shards together do not run each item of whole exactly as often as infra-validate does."""
    want = collections.Counter(whole)
    got = collections.Counter()
    where = collections.defaultdict(list)
    for name, items in per_shard.items():
        for item in items:
            got[item] += 1
            where[item].append(name)
    problems = []
    for item in sorted(set(want) | set(got)):
        short = item if len(item) <= 160 else item[:157] + "..."
        if got[item] < want[item]:
            problems.append(f"missing: no shard runs this {kind} ({got[item]} of {want[item]}): {short}")
        elif want[item] == 0:
            problems.append(f"not in infra-validate: shard {', '.join(sorted(set(where[item])))} runs a {kind} infra-validate does not: {short}")
        elif got[item] > want[item]:
            problems.append(f"doubled: shards {', '.join(where[item])} run this {kind} {got[item]} times against {want[item]}: {short}")
    return problems


def matrix_problems(root, shards):
    import yaml  # PyYAML, as hack/test/check-ci-image-lookup.sh needs it for the same file.

    wf = yaml.safe_load(open(os.path.join(root, WORKFLOW), encoding="utf-8"))
    job = (wf.get("jobs") or {}).get(JOB) or {}
    strategy = job.get("strategy") or {}
    matrix = strategy.get("matrix") or {}
    legs = matrix.get("shard") if isinstance(matrix, dict) else None
    problems = []
    # The legs GitHub runs are compared by name, so nothing may take a leg away, multiply the legs or let one fail unseen.
    if isinstance(matrix, dict) and set(matrix) - {"shard"}:
        problems.append(f"{WORKFLOW}: the matrix of job {JOB} sets {sorted(set(matrix) - {'shard'})}, and only the list of shards is read")
    for key in ("if", "continue-on-error"):
        if key in job:
            problems.append(f"{WORKFLOW}: job {JOB} sets {key}, so a leg could be skipped or fail without turning red")
    if not isinstance(legs, list) or not legs:
        return [f"{WORKFLOW}: job {JOB} has no matrix of shards"]
    for leg in legs:
        if legs.count(leg) > 1:
            problems.append(f"{WORKFLOW}: the matrix names shard {leg} more than once")
    for name in sorted(set(shards) - set(legs)):
        problems.append(f"{WORKFLOW}: the matrix does not run shard {name}, so its checks run nowhere")
    for leg in sorted(set(map(str, legs)) - set(shards)):
        problems.append(f"{WORKFLOW}: the matrix names shard {leg}, which {TABLE} does not have")
    # GitHub cancels the other legs of a matrix when one fails unless this is false, and a cancelled shard checked nothing.
    if strategy.get("fail-fast") is not False:
        problems.append(f"{WORKFLOW}: job {JOB} does not set fail-fast: false")
    # The leg must run the shard it is named for: a step that named one shard for every leg would leave the others unrun.
    bound = False
    for step in job.get("steps") or []:
        m = re.fullmatch(r'make infra-shard INFRA_SHARD="\$([A-Za-z_][A-Za-z0-9_]*)"', str(step.get("run", "")).strip())
        if m and (step.get("env") or {}).get(m.group(1)) == "${{ matrix.shard }}" and not {"if", "continue-on-error"} & set(step):
            bound = True
    if not bound:
        problems.append(f"{WORKFLOW}: no step of job {JOB} runs make infra-shard with the shard of its own matrix leg")
    return problems


def check(root, names_only=False):
    whole, shards = would_run(root)
    if names_only:
        for name, (commands, scripts) in shards.items():
            for x in commands:
                print(f"{name}\tcommand\t{x}")
            for x in scripts:
                print(f"{name}\tharness\t{x}")
        return 0
    problems = compare("command", whole[0], {k: v[0] for k, v in shards.items()})
    problems += compare("harness", whole[1], {k: v[1] for k, v in shards.items()})
    if not whole[0] or not whole[1]:
        problems.append("make -n infra-validate named no command or no harness, so nothing was compared")
    problems += matrix_problems(root, shards)
    weights, doubled = read_weights(root)
    for s in doubled:
        problems.append(f"{WEIGHTS} names {s} more than once")
    for s in sorted(set(whole[1]) - set(weights)):
        print(f"note: {s} has no line in {WEIGHTS} and is placed as a script of middle length")
    for s in sorted(set(weights) - set(whole[1])):
        print(f"note: {WEIGHTS} names {s}, which harness-check no longer runs")
    for name, (commands, scripts) in shards.items():
        print(f"shard {name}: {len(commands)} command lines, {len(scripts)} harness scripts")
    print(f"infra-validate: {len(whole[0])} command lines, {len(whole[1])} harness scripts")
    if problems:
        for p in problems:
            print(f"FAIL: {p}")
        print(f"infra-shards: {len(problems)} problem(s); the shards are not the whole of infra-validate")
        return 1
    print("infra-shards: every command and every harness of infra-validate is run by exactly one shard")
    return 0


def main(argv):
    if len(argv) >= 2 and argv[1] == "harness":
        return harness(argv[2:])
    if len(argv) == 3 and argv[1] == "targets":
        return targets(argv[2], HERE + "/..")
    if len(argv) in (2, 3) and argv[1] in ("check", "names"):
        return check(argv[2] if len(argv) == 3 else HERE + "/..", names_only=argv[1] == "names")
    die(__doc__.strip().split("\n\n")[1])


if __name__ == "__main__":
    sys.exit(main(sys.argv))
