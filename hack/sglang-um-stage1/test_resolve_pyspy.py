"""Offline checks of resolve_pyspy.py on a synthetic source tree.

Run: python3 hack/sglang-um-stage1/test_resolve_pyspy.py
"""

import os
import subprocess
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
KV_SRC = "class ChainAllocator:\n    def usage(self):\n        x = 1\n        return x\n"
OTHER_SRC = "class Other:\n    def usage(self):\n        return 2\n"


class Resolve(unittest.TestCase):
    def run_on(self, files, stacks):
        with tempfile.TemporaryDirectory() as d:
            for rel, text in files.items():
                p = os.path.join(d, "py", rel)
                os.makedirs(os.path.dirname(p), exist_ok=True)
                open(p, "w").write(text)
            src, dst = os.path.join(d, "in.txt"), os.path.join(d, "out.txt")
            open(src, "w").write("".join(s + "\n" for s in stacks))
            r = subprocess.run([sys.executable, os.path.join(HERE, "resolve_pyspy.py"), os.path.join(d, "py"), src, dst],
                               capture_output=True, text=True, check=True)
            return open(dst).read().splitlines(), r.stdout

    def test_tail_resolves_to_the_kv_path(self):
        out, stats = self.run_on({"sglang/srt/mem_cache/kv/alloc/chain.py": KV_SRC},
                                 ["main (scheduler.py:10);ChainAllocator.usage (kv/alloc/chain.py:3) 5"])
        self.assertEqual(out, ["main (scheduler.py:10);ChainAllocator.usage (sglang/srt/mem_cache/kv/alloc/chain.py:3) 5"])
        self.assertIn("kv_resolved=5", stats)

    def test_a_line_outside_the_function_stays_unresolved(self):
        out, stats = self.run_on({"sglang/srt/mem_cache/kv/alloc/chain.py": KV_SRC},
                                 ["ChainAllocator.usage (kv/alloc/chain.py:40) 2"])
        self.assertEqual(out, ["ChainAllocator.usage (kv/alloc/chain.py:40) 2"])
        self.assertIn("kv_base_unmatched=2", stats)

    def test_a_tail_that_also_fits_another_file_is_ambiguous_and_left_alone(self):
        out, stats = self.run_on({"sglang/srt/mem_cache/kv/storage.py": OTHER_SRC, "sglang/srt/other/storage.py": OTHER_SRC},
                                 ["Other.usage (storage.py:2) 3"])
        self.assertEqual(out, ["Other.usage (storage.py:2) 3"])
        self.assertIn("ambiguous=3", stats)


if __name__ == "__main__":
    unittest.main()
