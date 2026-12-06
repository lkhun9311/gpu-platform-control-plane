#!/usr/bin/env python3
"""Fail when the control API README's test count differs from the executed suite.

The README states a total and a per-class breakdown.
The Gradle JUnit XML reports under build/test-results/test hold what actually ran.
Both must agree, class by class, or this exits 1.
It also exits 1 when the report is missing or empty, so a skipped test run cannot pass it.
"""
import glob
import re
import sys
import xml.etree.ElementTree as ET

README = sys.argv[1] if len(sys.argv) > 1 else "services/control-api/README.md"
REPORTS = sys.argv[2] if len(sys.argv) > 2 else "services/control-api/build/test-results/test"


def stated(path):
    text = open(path, encoding="utf-8").read()
    m = re.search(r"^(\d+) tests: (.+?)\.$", text, re.M | re.S)
    if not m:
        sys.exit(f"{path}: no '<N> tests: ...' line found")
    per_class = {name: int(n) for name, n in re.findall(r"`(\w+Test)` \((\d+)", m.group(2))}
    return int(m.group(1)), per_class


def executed(path):
    files = sorted(glob.glob(f"{path}/TEST-*.xml"))
    if not files:
        sys.exit(f"{path}: no JUnit reports; run ./gradlew test first")
    per_class = {}
    for f in files:
        root = ET.parse(f).getroot()
        per_class[root.get("name").rsplit(".", 1)[-1]] = int(root.get("tests"))
    return per_class


def main():
    total, stated_classes = stated(README)
    ran = executed(REPORTS)
    problems = []
    if sum(stated_classes.values()) != total:
        problems.append(f"README breakdown sums to {sum(stated_classes.values())}, not its stated {total}")
    if sum(ran.values()) != total:
        problems.append(f"README states {total} tests, the suite executed {sum(ran.values())}")
    for name in sorted(set(stated_classes) | set(ran)):
        if stated_classes.get(name) != ran.get(name):
            problems.append(f"{name}: README {stated_classes.get(name)}, executed {ran.get(name)}")
    if problems:
        print("\n".join(problems))
        sys.exit(1)
    print(f"README test count matches the executed suite: {total}")


if __name__ == "__main__":
    main()
