"""Tests of hack/check-doc-links.py on pages written for them."""

import importlib.util
import os
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("check_doc_links", os.path.join(os.path.dirname(os.path.abspath(__file__)), "check-doc-links.py"))
check = importlib.util.module_from_spec(spec)
spec.loader.exec_module(check)


class Links(unittest.TestCase):
    def of(self, text):
        with tempfile.TemporaryDirectory() as d:
            os.makedirs(os.path.join(d, "a", "runs", "T065635Z"))
            with open(os.path.join(d, "a", "page.md"), "w", encoding="utf-8") as f:
                f.write(text)
            return check.broken(d, ["a/page.md"])

    def test_two_swapped_digits_in_a_run_directory_are_found(self):
        self.assertEqual(self.of("See [the run](runs/T066535Z)."), ([("a/page.md", "runs/T066535Z")], 1))
        self.assertEqual(self.of("See [the run](runs/T065635Z)."), ([], 1))

    def test_a_link_is_read_from_the_folder_of_its_page(self):
        self.assertEqual(self.of("[up](../a/runs) [none](a/runs)"), ([("a/page.md", "a/runs")], 2))

    def test_the_text_and_the_title_of_a_link_do_not_hide_it(self):
        for text in ("[`run.sh`](gone.sh)", '[x](gone.sh "title")', "![x](gone.sh)", "[x](gone.sh#part)", "[x](<gone.sh>)"):
            with self.subTest(text=text):
                self.assertEqual(self.of(text), ([("a/page.md", "gone.sh")], 1))

    def test_what_a_reader_cannot_follow_here_is_not_judged(self):
        for text in ("[x](https://example.com/gone)", "[x](#part)", "[x](mailto:a@example.com)", "<!-- [x](gone) -->", "```\n[x](gone)\n```\n", "`[x](gone)`"):
            with self.subTest(text=text):
                self.assertEqual(self.of(text), ([], 0))

    def test_a_link_after_a_code_block_is_read(self):
        self.assertEqual(self.of("```\n[x](gone)\n```\n\n[y](missing)\n"), ([("a/page.md", "missing")], 1))


if __name__ == "__main__":
    unittest.main()
