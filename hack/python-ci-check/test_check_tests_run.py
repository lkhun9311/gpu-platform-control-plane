"""Pins what check_tests_run.py counts as a test file that runs, each rule with a case that would slip through without it."""

import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_tests_run as c  # noqa: E402

MAKEFILE = "\n".join([
    "scorer-tests:",
    "\t@# python3 -m unittest experiments/mlops-w2/test_new.py is only a comment",
    "\tcd hack/study && python3 -m unittest test_score  # experiments/inline/test_c.py is not run",
    "\tpython3 -m unittest experiments/cpu-ddp/test_train.py \\",
    "\t\texperiments/wrapped/test_long.py",
    "\techo experiments/echoed/test_e.py && python3 -m unittest experiments/cpu-ddp/test_train.py",
    "",
])


class Repo:
    """A throwaway git repository holding the given files, entered for the duration of a test."""

    def __init__(self, files):
        self.files = files

    def __enter__(self):
        self.old = os.getcwd()
        self.tmp = tempfile.TemporaryDirectory()
        os.chdir(self.tmp.name)
        subprocess.run(["git", "init", "-q"], check=True)
        for path, text in self.files.items():
            Path(path).parent.mkdir(parents=True, exist_ok=True)
            Path(path).write_text(text)
        subprocess.run(["git", "add", "-A"], check=True)
        return self

    def __exit__(self, *exc):
        os.chdir(self.old)
        self.tmp.cleanup()


def unrun(files, suites=("suite",)):
    with Repo({"Makefile": MAKEFILE, **files}):
        cmds = c.recipe_commands("Makefile")
        return [t for t in c.tracked_tests() if not any(c.discovered(s, t) for s in suites) and not c.run_by_make(t, cmds)]


class TestCheckTestsRun(unittest.TestCase):
    def test_covered_files_pass(self):
        self.assertEqual(unrun({
            "suite/test_a.py": "",
            "suite/pkg/__init__.py": "", "suite/pkg/test_b.py": "",
            "hack/study/test_score.py": "",
            "experiments/cpu-ddp/test_train.py": "",
            "experiments/wrapped/test_long.py": "",
            "hack/latest_results.py": "",
        }), [])

    # Mutation that turns this red: count every file under a suite directory as discovered.
    def test_a_file_discover_skips_is_unrun(self):
        self.assertEqual(unrun({"suite/nopkg/test_x.py": "", "suite/test_new-case.py": ""}),
                         ["suite/nopkg/test_x.py", "suite/test_new-case.py"])

    # Mutation that turns this red: match a recipe by substring rather than by an exact argument.
    def test_a_name_inside_another_path_is_unrun(self):
        self.assertEqual(unrun({"test_train.py": ""}), ["test_train.py"])

    # Mutation that turns this red: keep comment lines among the recipe commands.
    def test_a_directory_named_only_in_a_comment_is_unrun(self):
        self.assertEqual(unrun({"experiments/mlops-w2/test_new.py": ""}), ["experiments/mlops-w2/test_new.py"])

    # Mutation that turns this red: read the Makefile line by line without joining continuations.
    # Mutation that turns this red: tokenise recipe commands without dropping a trailing comment.
    def test_a_path_in_a_trailing_comment_is_unrun(self):
        self.assertEqual(unrun({"experiments/inline/test_c.py": ""}), ["experiments/inline/test_c.py"])

    # Mutation that turns this red: count the path anywhere in a recipe that runs unittest.
    def test_a_path_only_echoed_is_unrun(self):
        self.assertEqual(unrun({"experiments/echoed/test_e.py": ""}), ["experiments/echoed/test_e.py"])

    def test_a_continued_recipe_line_counts(self):
        self.assertEqual(unrun({"experiments/wrapped/test_long.py": ""}), [])

    # Mutation that turns this red: list the files without -z, so git quotes a non-ASCII path.
    def test_a_non_ascii_path_is_read_as_written(self):
        self.assertEqual(unrun({"suite/test_café.py": ""}), [])

    def test_an_empty_listing_fails(self):
        with Repo({"Makefile": MAKEFILE, "suite/other.py": ""}):
            self.assertEqual(c.main(["check", "suite"]), 1)


if __name__ == "__main__":
    unittest.main()
