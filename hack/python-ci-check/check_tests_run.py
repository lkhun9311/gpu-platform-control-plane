#!/usr/bin/env python3
"""Fails when a committed Python test file runs nowhere: in no unittest suite hack/python-ci.sh discovers, and in no
Makefile recipe that runs unittest on it.

Usage: check_tests_run.py SUITE_DIR...   (run from the repository root)

A file counts as discovered by a suite only when unittest discover would load it: its name is a valid module name
matching test_*.py, and every directory between the suite and the file is a package.
A file counts as run by the Makefile only when a recipe command, continuation lines joined, passes it to unittest as
an exact path, or cds into its directory and passes its module name.
Upstream contribution kits under docs/oss/ and oss/ are run by their own kit scripts and are not checked here.
Exit 0 when every file runs somewhere, 1 when one does not or the file listing is empty, 2 on a usage error.
"""

import re
import shlex
import subprocess
import sys
from pathlib import PurePosixPath, Path

TEST_NAME = re.compile(r"^test_\w*\.py$")


def tracked_tests():
    """Every tracked test_*.py, read NUL-separated so no path is quoted or escaped."""
    out = subprocess.run(["git", "ls-files", "-z", "--", ":(glob)**/test_*.py"], check=True,
                         capture_output=True).stdout.decode()
    return [p for p in out.split("\0") if p and not p.startswith(("docs/oss/", "oss/"))]


def discovered(suite, path):
    """True when unittest discover started in suite would load path."""
    p, s = PurePosixPath(path), PurePosixPath(suite)
    if s not in p.parents or not TEST_NAME.match(p.name) or not p.stem.isidentifier():
        return False
    d = p.parent
    while d != s:
        if not Path(d, "__init__.py").is_file():
            return False
        d = d.parent
    return True


def recipe_commands(makefile):
    """The Makefile's recipe commands that run unittest, with backslash continuations joined and comments dropped."""
    lines, cmds, cur = Path(makefile).read_text().splitlines(), [], None
    for line in lines:
        if cur is None:
            if not line.startswith("\t"):
                continue
            cur = line[1:]
        else:
            cur += " " + line.strip()
        if cur.endswith("\\"):
            cur = cur[:-1]
            continue
        cmd = cur.lstrip("@-+ ")
        cur = None
        if not cmd.startswith("#") and "unittest" in cmd:
            cmds.append(cmd)
    return cmds


SEPARATORS = {";", "&&", "||", "|"}


def simple_commands(cmd):
    """The recipe command split into its simple commands, each a word list, with a trailing comment dropped."""
    try:
        # comments=True drops a trailing shell comment, which runs nothing whatever it names.
        words = shlex.split(cmd.replace(";", " ; ").replace("&&", " && ").replace("||", " || "), comments=True)
    except ValueError:
        return []
    out, cur = [], []
    for w in words:
        if w in SEPARATORS:
            out.append(cur)
            cur = []
        else:
            cur.append(w)
    out.append(cur)
    return [c for c in out if c]


def run_by_make(path, cmds):
    """True when a recipe's unittest command takes path as an argument, or follows a cd into its directory and takes its
    module name.
    A word elsewhere in the recipe, such as an echo of the path, does not count.
    """
    p = PurePosixPath(path)
    for cmd in cmds:
        cwd = None
        for words in simple_commands(cmd):
            if words[0] == "cd" and len(words) == 2:
                cwd = words[1]
                continue
            if "unittest" not in words:
                continue
            args = words[words.index("unittest") + 1:]
            if path in args or (cwd == str(p.parent) and p.stem in args):
                return True
    return False


def main(argv):
    if len(argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    suites = argv[1:]
    tests = tracked_tests()
    if not tests:
        print("FAIL git ls-files listed no test file")
        return 1
    cmds = recipe_commands("Makefile")
    unrun = [t for t in tests if not any(discovered(s, t) for s in suites) and not run_by_make(t, cmds)]
    if unrun:
        print("FAIL test files that nothing runs: " + " ".join(unrun))
        return 1
    print(f"ok   every committed test file is in a suite or a make target ({len(tests)} files)")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
