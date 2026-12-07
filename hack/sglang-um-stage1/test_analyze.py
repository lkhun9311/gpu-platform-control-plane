"""Offline checks of analyze.py on synthetic results: each verdict, the boundaries of the 3% and spread rules, and the nsys reader.

Run: python3 hack/sglang-um-stage1/test_analyze.py
"""

import json
import os
import sqlite3
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import analyze  # noqa: E402

KVF = "alloc (sglang/srt/mem_cache/kv/alloc/demand.py:{})"
SCHED = "event_loop (sglang/srt/managers/scheduler.py:10)"


def write(path, text):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write(text)


def pyspy(kv_samples, total=1000, leaf=True):
    # kv_samples of total samples carry the kv frame, twice in one stack to check it counts once.
    other = total - kv_samples
    kv_stack = f"{SCHED};{KVF.format(5)};helper (sglang/srt/mem_cache/kv/plan.py:3);{KVF.format(9)}"
    if not leaf:
        kv_stack += ";cudaStreamSynchronize (libcudart.so.13)"
    return f"{kv_stack} {kv_samples}\n{SCHED} {other}\n"


def results(root, model, b1, b64, a_itl, b_itl, cs=(1, 64)):
    write(f"{root}/{model}/B/c1/pyspy.txt", pyspy(b1))
    write(f"{root}/{model}/B/c64/pyspy.txt", pyspy(b64))
    write(f"{root}/{model}/A/c64/pyspy.txt", pyspy(0))
    for arm, vals in (("A", a_itl), ("B", b_itl)):
        for c in cs:
            for i, v in enumerate(vals, 1):
                # Two lines: only the last one is this run's.
                write(f"{root}/{model}/{arm}/c{c}/rep{i}.json",
                      json.dumps({"mean_itl_ms": 999}) + "\n" + json.dumps({"mean_itl_ms": v, "p99_itl_ms": 1}) + "\n")


class T(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(dir=os.environ.get("TMPDIR"))

    def site(self, rep):
        return rep["sites"]["alloc (sglang/srt/mem_cache/kv/alloc/demand.py)"]

    def test_pass(self):
        results(self.d, "m", 40, 50, [10.0, 10.2, 10.1], [10.5, 10.6, 10.4])
        r = analyze.judge(self.d, "m")
        self.assertEqual(r["verdict"], "PASS")
        self.assertAlmostEqual(self.site(r)["share"][1], 0.04)
        self.assertAlmostEqual(r["pyspy"]["Bc1"]["any_kv_share"], 0.04)

    def test_only_one_capture_over_threshold_fails(self):
        results(self.d, "m", 29, 50, [10.0, 10.2, 10.1], [10.5, 10.6, 10.4])
        r = analyze.judge(self.d, "m")
        self.assertEqual(r["verdict"], "FAIL")
        self.assertTrue(self.site(r)["crit1"])
        self.assertFalse(self.site(r)["crit2"])

    def test_threshold_is_inclusive(self):
        results(self.d, "m", 30, 30, [10.0, 10.2, 10.1], [10.5, 10.6, 10.4])
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "PASS")

    def test_inside_spread_is_visible_not_costly(self):
        # B is worse by 0.15 ms, A's spread is 0.2 ms.
        results(self.d, "m", 40, 50, [10.0, 10.2, 10.1], [10.25, 10.25, 10.25])
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "VISIBLE-NOT-COSTLY")

    def test_delta_equal_to_spread_is_not_worse(self):
        results(self.d, "m", 40, 50, [1.0, 2.0, 1.5], [2.5, 2.5, 2.5])
        r = analyze.judge(self.d, "m")
        self.assertEqual(self.site(r)["crit3"][64]["delta"], self.site(r)["crit3"][64]["a_spread"])
        self.assertEqual(r["verdict"], "VISIBLE-NOT-COSTLY")

    def test_missing_c1_reps_leave_c1_unknown(self):
        results(self.d, "m", 40, 50, [10.0, 10.2, 10.1], [10.25, 10.25, 10.25], cs=(64,))
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "INCOMPLETE")

    def test_cost_at_c1_only_passes(self):
        results(self.d, "m", 40, 50, [10.0, 10.2, 10.1], [10.25, 10.25, 10.25], cs=(64,))
        for i, v in enumerate([5.0, 5.1, 5.0], 1):
            write(f"{self.d}/m/A/c1/rep{i}.json", json.dumps({"mean_itl_ms": v}) + "\n")
        write(f"{self.d}/m/B/c1/rep1.json", json.dumps({"mean_itl_ms": 6.0}) + "\n")
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "PASS")

    def test_two_a_reps_is_incomplete(self):
        results(self.d, "m", 40, 50, [10.0, 10.2], [11.0, 11.0, 11.0])
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "INCOMPLETE")

    def test_missing_capture_is_incomplete(self):
        results(self.d, "m", 0, 0, [10.0, 10.2, 10.1], [10.5, 10.6, 10.4])
        os.remove(f"{self.d}/m/B/c1/pyspy.txt")
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "INCOMPLETE")

    def test_no_kv_frames_fails(self):
        results(self.d, "m", 0, 0, [10.0, 10.2, 10.1], [12.0, 12.0, 12.0])
        self.assertEqual(analyze.judge(self.d, "m")["verdict"], "FAIL")

    def test_leaf_and_deepest(self):
        write(f"{self.d}/x.txt", pyspy(100, leaf=False))
        p = analyze.parse_pyspy(f"{self.d}/x.txt")
        self.assertEqual(p["leaf_share"], {})
        self.assertAlmostEqual(p["deepest_kv_share"]["alloc (sglang/srt/mem_cache/kv/alloc/demand.py)"], 0.1)
        self.assertAlmostEqual(p["site_share"]["helper (sglang/srt/mem_cache/kv/plan.py)"], 0.1)

    def test_nsys(self):
        p = f"{self.d}/t.sqlite"
        con = sqlite3.connect(p)
        con.executescript("""
          create table StringIds(id integer, value text);
          insert into StringIds values (1,'cudaStreamSynchronize_v3020'),(2,'cudaLaunchKernel_v7000'),(3,'cudaMemcpy_v3020'),
            (10,'free_pages (/sgl-workspace/sglang/python/sglang/srt/mem_cache/kv/alloc/demand.py:12)'),(11,'run (threading.py:1)');
          create table CUPTI_ACTIVITY_KIND_RUNTIME(start integer, end integer, nameId integer, correlationId integer, callchainId integer);
          insert into CUPTI_ACTIVITY_KIND_RUNTIME values (0,100,2,1,0),(100,400,1,2,7),(400,1000,3,3,0),(900,1000,3,4,0);
          create table CUPTI_ACTIVITY_KIND_MEMCPY(correlationId integer, copyKind integer);
          insert into CUPTI_ACTIVITY_KIND_MEMCPY values (3,2),(4,1);
          create table PYTHON_CALLCHAINS(id integer, stackDepth integer, symbol integer);
          insert into PYTHON_CALLCHAINS values (7,0,10),(7,1,11);
        """)
        con.commit()
        n = analyze.parse_nsys(p)
        self.assertEqual(n["span_ns"], 1000)
        self.assertEqual(n["by_api"]["cudaStreamSynchronize"]["ns"], 300)
        self.assertEqual(n["by_api"]["cudaMemcpy"]["calls"], 1)  # the host-to-device copy is not a D2H sync
        fr = "free_pages (/sgl-workspace/sglang/python/sglang/srt/mem_cache/kv/alloc/demand.py:12)"
        self.assertAlmostEqual(n["by_frame"][fr]["share_of_span"], 0.3)
        self.assertNotIn("cudaLaunchKernel", n["by_api"])


if __name__ == "__main__":
    unittest.main()
