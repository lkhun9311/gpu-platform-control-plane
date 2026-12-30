"""Tests of summarize.py: python3 -m unittest experiments/gateway-held-memory/test_summarize.py"""
import importlib.util
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("summarize", os.path.join(HERE, "summarize.py"))
summarize = importlib.util.module_from_spec(spec)
spec.loader.exec_module(summarize)


def row(cell="c", rep=1, state="held", held=10, n=10, heap=2000, stack=300, rss=5000):
    return {"cell": cell, "rep": str(rep), "state": state, "held": str(held), "n": str(n),
            "heap_live": str(heap), "stack_inuse": str(stack), "rss": str(rss)}


def reps(k=3, **held):
    out = []
    for i in range(1, k + 1):
        out += [row(rep=i, state="base", held=0, heap=1000, stack=100, rss=4000), row(rep=i, **held)]
    return out


class SummarizeTest(unittest.TestCase):
    def test_a_figure_is_the_difference_per_held_request_of_one_repetition(self):
        figures, refusals = summarize.summarize(reps())
        self.assertEqual(refusals, {})
        self.assertEqual(figures["c"][0], {"rep": 1, "n": 10, "heap_live": 100.0, "stack_inuse": 20.0, "rss": 100.0})
        self.assertEqual(len(figures["c"]), 3)

    def test_fewer_than_three_repetitions_is_no_result(self):
        figures, refusals = summarize.summarize(reps(2))
        self.assertEqual(figures, {})
        self.assertIn("fewer than 3", refusals["c"])

    def test_a_repetition_whose_requests_were_not_all_held_is_no_result(self):
        figures, refusals = summarize.summarize(reps(held=9))
        self.assertEqual(figures, {})
        self.assertIn("held 9 of 10", refusals["c"])

    def test_a_base_reading_that_held_requests_is_no_result(self):
        rows = reps()
        rows[0]["held"] = "1"
        self.assertIn("over a base of 1", summarize.summarize(rows)[1]["c"])

    def test_a_missing_reading_is_no_result(self):
        rows = [r for r in reps() if not (r["rep"] == "2" and r["state"] == "base")]
        self.assertIn("0 base and 1 held", summarize.summarize(rows)[1]["c"])

    def test_one_refused_cell_does_not_hide_another_cells_figures(self):
        rows = reps() + [dict(r, cell="d") for r in reps(1)]
        figures, refusals = summarize.summarize(rows)
        self.assertIn("c", figures)
        self.assertIn("d", refusals)

    def test_the_committed_rows_give_a_figure_for_every_cell(self):
        path = os.path.join(HERE, "rows-20261230.tsv")
        figures, refusals = summarize.summarize(summarize.load(path))
        self.assertEqual(refusals, {})
        self.assertEqual(sorted(figures), ["1mb-plain", "1mb-stream", "1mb-upload-half", "1mb-upload-last-byte",
                                           "short-plain", "short-stream"])
        self.assertEqual(summarize.main(["summarize.py", path]), 0)


if __name__ == "__main__":
    unittest.main()
