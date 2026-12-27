#!/usr/bin/env python3
"""Scores the 21 kept EKS repetitions of 2026-12-13 again, by both scorers, from the unchanged archive.

It holds the verdicts published in runs/eks-20261213t093242z-c606ac/rescored-2026-12-26 to the programs and the files.

    python3 hack/billing-e2e-kind/test_kept_set.py
"""
import contextlib
import hashlib
import io
import json
import os
import shutil
import sys
import tarfile
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import compare_class  # noqa: E402
import score_cells  # noqa: E402

RUN = os.path.join(HERE, "runs", "eks-20261213t093242z-c606ac")
# What #933 asked about: how each of the four sets of streams ended, and the class every one of its eight requests has.
FOUR = {"cuts-04": ("engine error", "unknown"), "cuts-05": ("engine error", "unknown"),
        "cuts-06": ("aborted", "exact"), "cuts-12": ("engine error", "unknown")}


class KeptSetTest(unittest.TestCase):

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp()
        cls.addClassCleanup(shutil.rmtree, cls.tmp)
        with tarfile.open(os.path.join(RUN, "set.tar.xz")) as t:
            t.extractall(cls.tmp, filter="data")
        cls.set = os.path.join(cls.tmp, "set")
        cls.runs = ["full"] + ["cuts-%02d" % i for i in range(1, 21)]

    def test_the_files_are_the_ones_the_archive_lists(self):
        seen = 0
        with open(os.path.join(RUN, "set.SHA256SUMS")) as fh:
            for line in fh:
                want, name = line.split(maxsplit=1)
                with open(os.path.join(self.tmp, name.strip()), "rb") as f:
                    self.assertEqual(hashlib.sha256(f.read()).hexdigest(), want, name)
                seen += 1
        self.assertEqual(seen, 4731)

    def test_the_records_alone_agree_with_every_row_and_invoice(self):
        verdicts, pairs = {}, {}
        for run in self.runs:
            for cell in sorted(os.listdir(os.path.join(self.set, run, "cells"))):
                doc = compare_class.compare(os.path.join(self.set, run, "cells", cell))
                verdicts.setdefault(doc["verdict"], []).append("%s/%s" % (run, cell))
                for k, v in doc["pairs"].items():
                    pairs[k] = pairs.get(k, 0) + v
                if cell == "engine-cut":
                    self.assertEqual(doc["expected"], {FOUR.get(run, (None, "unknown"))[1]: 8}, run)
                    self.assertEqual(doc["final"], run == "cuts-06", run)
        self.assertEqual({k: len(v) for k, v in verdicts.items()}, {"AGREES": 48, "WEAKER": 1})
        self.assertEqual(verdicts["WEAKER"], ["full/gw-replaced"])
        self.assertEqual(pairs, {"exact->exact": 1278, "exact->missing": 20, "unknown->unknown": 328})

    def test_the_present_scorer_reads_the_four_as_cuts(self):
        work = os.path.join(self.tmp, "scored")
        shutil.copytree(self.set, work)
        for run in self.runs:
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(score_cells.main(os.path.join(work, run)), 0, run)
            with open(os.path.join(work, run, "cells", "engine-cut", "cell-verdict.json")) as fh:
                cut = json.load(fh)["checks"]["cut"]
            self.assertEqual(cut["endings"], {FOUR.get(run, ("engine error, dropped",))[0]: 8}, run)
            self.assertEqual(len(cut["notes"]), 8 if run == "cuts-06" else 0, run)
            self.assertEqual(cut["rows_without_engine_count"], 0 if run == "cuts-06" else 8, run)

    def test_a_real_cell_delivered_twice(self):
        # after-gap is 50 finished requests on a reconciled invoice, which is what redelivery has to end as.
        def cell(root, change=None):
            d = os.path.join(root, "redelivery")
            shutil.copytree(os.path.join(self.set, "full", "cells", "after-gap"), d)
            with open(os.path.join(d, "gateway-records.jsonl")) as fh:
                last = json.loads(fh.readlines()[-1])["seq"]
            fault = {"cursor_put_back_to": last - 50, "cursor_before": last, "cursor_after": last, "ledger_before": "L", "ledger_after": "L",
                     "resets_before": 0, "resets_after": 0, "conflicts_before": 0, "conflicts_after": 0}
            with open(os.path.join(d, "fault.json"), "w") as fh:
                json.dump(fault, fh)
            with open(os.path.join(d, "settings.json")) as fh:
                settings = dict(json.load(fh), cell="redelivery")
            with open(os.path.join(d, "settings.json"), "w") as fh:
                json.dump(settings, fh)
            if change:
                name = change
                p = os.path.join(d, name)
                with open(p) as fh:
                    rows = json.load(fh, parse_float=str)
                rows.append(dict(next(r for r in rows if "after-gap" in r.get("request_id", "after-gap")), entry_id="again"))
                with open(p, "w") as fh:
                    json.dump(rows, fh)
            return score_cells.score_cell(d)["verdict"]
        for change, want in ((None, "PASS"), ("invoice-lines.json", "FAIL"), ("control-api-ledger.json", "FAIL")):
            with tempfile.TemporaryDirectory() as root, contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(cell(root, change), want, change)


if __name__ == "__main__":
    unittest.main()
