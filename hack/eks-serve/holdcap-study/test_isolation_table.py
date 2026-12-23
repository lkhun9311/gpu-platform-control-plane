#!/usr/bin/env python3
"""Pins the isolation table the noisy-neighbor page cites, recomputed from the archived rows.

  python3 -m unittest hack/eks-serve/holdcap-study/test_isolation_table.py
"""
import os
import shutil
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import isolation_table as it  # noqa: E402

PUBLISHED = """block | condition | session | premium TTFT p50 ms | premium TTFT p99 ms | premium served
851 | shared, Off | 20261209 Off | 386.9 | 1461.7 | 3833 of 3833
851 | shared, HoldCap | 20261209 HoldCap | 128.9 | 418.9 | 3833 of 3833
851 | shared, HoldCap | 20261211 Shared | 130.1 | 415.2 | 3833 of 3833
851 | premium alone | 20261211 DedicatedPremium | 40.7 | 59.1 | 3833 of 3833
852 | shared, Off | 20261209 Off | 608.7 | 1515.9 | 3911 of 3911
852 | shared, HoldCap | 20261209 HoldCap | 156.6 | 449.3 | 3911 of 3911
852 | shared, HoldCap | 20261211 Shared | 158.3 | 446.0 | 3911 of 3911
852 | premium alone | 20261211 DedicatedPremium | 42.5 | 64.8 | 3911 of 3911
853 | shared, Off | 20261209 Off | 372.8 | 1498.5 | 3917 of 3917
853 | shared, HoldCap | 20261209 HoldCap | 134.3 | 443.4 | 3917 of 3917
853 | shared, HoldCap | 20261211 Shared | 129.1 | 434.7 | 3917 of 3917
853 | premium alone | 20261211 DedicatedPremium | 40.9 | 60.6 | 3917 of 3917"""


class IsolationTableTest(unittest.TestCase):
    def test_the_table_the_page_cites(self):
        self.assertEqual("\n".join(it.table()), PUBLISHED)

    def test_rows_that_do_not_match_their_checksum_are_refused(self):
        runs = tempfile.mkdtemp()
        try:
            for _, session, arm in it.CONDITIONS:
                src = os.path.join(it.HERE, "runs", session, "holdcap-study", "cells", f"851-{arm}")
                dst = os.path.join(runs, session, "holdcap-study", "cells", f"851-{arm}")
                shutil.copytree(src, dst)
            cell = os.path.join(runs, "eks-session-20261211T161335Z", "holdcap-study", "cells", "851-DedicatedPremium")
            with open(os.path.join(cell, "SHA256SUMS")) as f:
                text = f.read()
            with open(os.path.join(cell, "SHA256SUMS"), "w") as f:
                f.write(text.replace(text.split()[0], "0" * 64, 1))
            with self.assertRaisesRegex(it.Unscorable, "851-DedicatedPremium: the rows do not match SHA256SUMS"):
                it.table(runs)
        finally:
            shutil.rmtree(runs)

    def test_a_condition_that_replayed_other_premium_rows_is_refused(self):
        # Shifting every premium offset by 1 ms in the second condition stands for a different load.
        real = it.premium_load
        calls = []

        def shifted(rows):
            calls.append(1)
            load = real(rows)
            return load if len(calls) != 2 else [(i, o + 1) for i, o in load]

        with mock.patch.object(it, "premium_load", shifted):
            with self.assertRaisesRegex(it.Unscorable, "block 851: eks-session-20261209T014315Z HoldCap replayed other"):
                it.table()


if __name__ == "__main__":
    unittest.main()
