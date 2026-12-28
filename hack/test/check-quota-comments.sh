#!/usr/bin/env bash
# Checks that no comment of the cluster root says an EC2 quota is some number today.
# AWS holds that number and placement.tf reads it at plan time, so a comment that restates it goes stale with no failure.
# A dated value in the past tense is history and stays.
# Mutation that turns this red: put "the Spot quota is 0 on this account" back into either file.
set -uo pipefail
cd "$(dirname "$0")/../.." || exit 1
python3 - infra/aws/cluster <<'PY'
import pathlib, re, sys
# A comment wraps, so its lines are joined before a sentence is looked for.
# The dots inside a quoted quota name or a number do not end a sentence, and a full stop before a space does.
CLAIM = re.compile(r"\bquota\b(?:(?!\.\s).){0,120}?\b(?:is|are) (?:now |still )?\d+\b", re.IGNORECASE)
found = read = 0
for p in sorted(pathlib.Path(sys.argv[1]).glob("*.tf")):
    comment, start = [], 0
    for n, line in enumerate(p.read_text().splitlines() + [""], 1):
        m = re.match(r"\s*#\s?(.*)", line)
        if m:
            start = start or n
            comment.append(m.group(1))
            continue
        if comment:
            read += 1
            for c in CLAIM.finditer(" ".join(comment)):
                found += 1
                print(f"FAIL: {p}: the comment at line {start} states a quota's value today: ...{c.group(0)[-60:]}")
        comment, start = [], 0
if not read:
    sys.exit("FAIL: no comment was read, so nothing was checked")
if found:
    sys.exit(1)
print(f"ok: none of {read} comments states a quota's value today")
PY
