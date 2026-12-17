#!/usr/bin/env python3
"""Tests that a pooled-against-dedicated cell's manifest stamps its topology as the arm, and no other study's can.

  python3 -m unittest hack/eks-serve/pool-study/test_manifest.py
"""
import os
import sys
import unittest

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "holdcap-study"))
import derive_manifest  # noqa: E402

sys.path.insert(0, HERE)
import score_pool as sp  # noqa: E402

GATEWAY = ("http://gw:8080", "a" * 40, "gw@sha256:" + "b" * 64, "engine@sha256:" + "c" * 64)


def archived(i=1):
    with open(os.path.join(sp.DEFAULT_DIAGNOSTIC, f"manifest-off-{i}.yaml")) as f:
        return yaml.safe_load(f)


class ManifestTest(unittest.TestCase):
    def test_each_topology_is_stamped_and_the_full_trace_kept(self):
        for arm in sp.ARMS:
            out = derive_manifest.derive(archived(2), arm, *GATEWAY, sp.STUDY)
            self.assertEqual((out["study"], out["arm"]), (sp.STUDY, arm))
            # Both tenants' rows are replayed in both arms, so the block's own trace and checksum are kept.
            self.assertEqual((out["tracePath"], out["traceChecksum"]), ("trace-off-2.jsonl", sp.frozen_trace(sp.DEFAULT_DIAGNOSTIC, 852)[1]))

    def test_an_admission_mode_is_not_a_topology(self):
        with self.assertRaisesRegex(ValueError, "not one of Dedicated2, Pooled2"):
            derive_manifest.derive(archived(), "Off", *GATEWAY, sp.STUDY)

    def test_a_topology_is_refused_for_the_saved_study(self):
        with self.assertRaisesRegex(ValueError, "not one of Off, HoldCap"):
            derive_manifest.derive(archived(), sp.POOLED, *GATEWAY, "gpu-hours-saved-2026-12-12")


if __name__ == "__main__":
    unittest.main()
