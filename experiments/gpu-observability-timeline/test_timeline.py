"""Offline tests of the GPU timeline scorer: a clean cell is VALID, and each validity check fails on evidence built to break it."""

import datetime
import json
import os
import shutil
import sys
import tempfile
import unittest

import timeline

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(HERE, "..", "gateway-sustained-capacity"))
import test_ladder  # noqa: E402 -- the stage fixture is shared, so both cells' rows are built one way

CONTRACT = os.path.join(HERE, "..", "gateway-sustained-capacity", "contract.json")
T0 = 1_800_000_000.0
POD = {"metadata": {"namespace": "serve-a", "name": "observe-abc", "uid": "u1"},
       "spec": {"nodeName": "n1", "containers": [{"resources": {"requests": {"nvidia.com/gpu": "1"}}}]},
       "status": {"containerStatuses": [{"restartCount": 0, "state": {"running": {"startedAt": "2027-01-15T07:00:00Z"}}}]}}


def contract():
    c = timeline.load(CONTRACT)
    c["timeline"]["phase_s"] = 30
    return c


def tick(t, util, kv, count, pod="observe-abc", uuid="GPU-1"):
    ident = {"UUID": uuid, "gpu": "0", "namespace": "serve-a", "pod": pod, "container": "engine"}
    return {"t": t, "engine": {"vllm:num_requests_waiting": 0.0, "vllm:num_requests_running": 1.0, "vllm:kv_cache_usage_perc": kv,
                               "vllm:time_to_first_token_seconds_count": count, "vllm:time_to_first_token_seconds_sum": count * 0.1},
            "dcgm": {k: [dict(ident, v=v)] for k, v in (("DCGM_FI_DEV_GPU_UTIL", util), ("DCGM_FI_DEV_FB_USED", 20000.0),
                                                       ("DCGM_FI_DEV_FB_FREE", 2000.0), ("DCGM_FI_DEV_POWER_USAGE", 60.0 + util))}}


class TimelineTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.c = contract()

    def tearDown(self):
        shutil.rmtree(self.tmp)

    def build(self, mutate=lambda s: s, pod=POD, tail=0):
        tl = self.c["timeline"]
        samples, t, count = [], T0, 0.0
        for k, order in enumerate(tl["orders"]):
            od = os.path.join(self.tmp, f"order{k + 1}")
            phases = []
            for name in order:
                rate = tl["rates_rps"][name]
                lasted = tl["phase_s"] + (tail if rate else 0)
                phases.append({"name": name, "start": t, "end": t + lasted, "rate_rps": rate})
                for i in range(tl["phase_s"]):
                    count += rate
                    samples.append(tick(t + i + 0.2, {0: 0.0, 3: 40.0, 8: 95.0}[rate], rate / 10, count))
                for i in range(tl["phase_s"], lasted):
                    samples.append(tick(t + i + 0.2, 0.0, 0.0, count))
                if rate:
                    test_ladder.write_stage(os.path.join(od, name), self.c, [(name, rate, tl["phase_s"])])
                    self.started(os.path.join(od, name), t)
                t += lasted
            os.makedirs(od, exist_ok=True)
            with open(os.path.join(od, "phases.json"), "w") as f:
                json.dump(phases, f)
        samples = mutate(samples)
        with open(os.path.join(self.tmp, "samples.jsonl"), "w") as f:
            for s in samples:
                f.write(json.dumps(s) + "\n")
        with open(os.path.join(self.tmp, "engine-pod.json"), "w") as f:
            json.dump(pod, f)
        return timeline.score(self.c, self.tmp)

    def started(self, stage, t):
        """Stamps a stage's start as capacityrun does, with nanoseconds and a Z."""
        meta = timeline.load(os.path.join(stage, "meta.json"))
        meta["startedUtc"] = datetime.datetime.fromtimestamp(t, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%f") + "000Z"
        with open(os.path.join(stage, "meta.json"), "w") as f:
            json.dump(meta, f)

    def reasons(self, out, prefix):
        return [r for r in out["reasons"] if r.startswith(prefix)]

    def test_clean_cell_is_valid(self):
        out = self.build()
        self.assertEqual(out["verdict"], "VALID", out["reasons"])
        self.assertTrue(all(o["rises_with_load"] for o in out["observations"] if o["order"] == "order1"))
        steady = [p for p in out["phases"] if p["phase"] == "steady"][0]
        self.assertAlmostEqual(steady["engine_ttft"]["mean_ms"], 100.0)
        self.assertEqual(steady["reserved_gpu_s"], self.c["timeline"]["phase_s"])
        self.assertIn("not reported", out["per_tenant"])

    def test_a_boundary_scrape_without_its_sum_is_passed_over(self):
        # Each phase has 30 ticks, so every thirtieth is the last one before a boundary.
        def drop(samples):
            for x in samples[29::30]:
                del x["engine"]["vllm:time_to_first_token_seconds_sum"]
            return samples
        out = self.build(drop)
        steady = [p for p in out["phases"] if p["phase"] == "steady"][0]
        self.assertAlmostEqual(steady["engine_ttft"]["mean_ms"], 100.0)

    def test_a_gap_is_invalid(self):
        out = self.build(lambda s: [x for i, x in enumerate(s) if not 40 <= i < 45])
        self.assertTrue(self.reasons(out, "V1"), out["reasons"])

    def test_a_gap_alone_is_invalid(self):
        # Long phases, so four lost ticks stay above the coverage bound and only the gap rule can see them.
        self.c["timeline"]["phase_s"] = 100
        out = self.build(lambda s: [x for i, x in enumerate(s) if not 40 <= i < 44])
        self.assertTrue([r for r in out["reasons"] if "gap" in r], out["reasons"])
        self.assertFalse([r for r in out["reasons"] if "ticks of" in r], out["reasons"])

    def test_thin_coverage_alone_is_invalid(self):
        # Every tenth tick lost: no gap over the bound, and coverage below it.
        self.c["timeline"]["phase_s"] = 100
        out = self.build(lambda s: [x for i, x in enumerate(s) if i % 10 != 5])
        self.assertTrue([r for r in out["reasons"] if "ticks of" in r], out["reasons"])
        self.assertFalse([r for r in out["reasons"] if "gap" in r], out["reasons"])

    def test_a_failed_scrape_is_invalid(self):
        def m(s):
            for x in s[10:20]:
                x["dcgm"] = {"error": "timeout"}
            return s
        self.assertTrue(self.reasons(self.build(m), "V1"))

    def test_out_of_range_is_invalid(self):
        def m(s):
            s[5]["engine"]["vllm:kv_cache_usage_perc"] = 87.0
            return s
        self.assertTrue(self.reasons(self.build(m), "V2"))

    def test_another_pods_device_is_invalid(self):
        def m(s):
            s[7]["dcgm"]["DCGM_FI_DEV_GPU_UTIL"][0]["pod"] = "other"
            return s
        self.assertTrue(self.reasons(self.build(m), "V3"))

    def test_two_devices_are_invalid(self):
        def m(s):
            s[7]["dcgm"]["DCGM_FI_DEV_POWER_USAGE"][0]["UUID"] = "GPU-2"
            return s
        self.assertTrue(self.reasons(self.build(m), "V3"))

    def test_a_counter_reset_is_invalid(self):
        def m(s):
            for x in s[100:]:
                x["engine"]["vllm:time_to_first_token_seconds_count"] = 1.0
            return s
        self.assertTrue(self.reasons(self.build(m), "V4"))

    def test_a_restarted_container_is_invalid(self):
        pod = json.loads(json.dumps(POD))
        pod["status"]["containerStatuses"][0]["restartCount"] = 1
        self.assertTrue(self.reasons(self.build(pod=pod), "V4"))

    def test_a_replacement_pod_is_invalid(self):
        for state in ({"running": {"startedAt": datetime.datetime.fromtimestamp(T0 + 40, datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")}}, {}):
            pod = json.loads(json.dumps(POD))
            pod["status"]["containerStatuses"][0]["state"] = state
            out = self.build(pod=pod)
            self.assertEqual(out["verdict"], "INVALID")
            self.assertTrue(self.reasons(out, "V4 the engine container has run since"))

    def test_the_drain_and_the_copy_after_a_load_are_left_out(self):
        clean = [p["util_weighted_gpu_s"] for p in self.build()["phases"]]
        shutil.rmtree(self.tmp)
        os.makedirs(self.tmp)
        out = self.build(tail=60)
        self.assertEqual(out["verdict"], "VALID", out["reasons"])
        self.assertEqual([p["seconds"] for p in out["phases"]], [self.c["timeline"]["phase_s"]] * 6)
        for got, want in zip([p["util_weighted_gpu_s"] for p in out["phases"]], clean):
            self.assertAlmostEqual(got, want, places=3)

    def test_a_stage_from_another_time_is_refused(self):
        self.build()
        self.started(os.path.join(self.tmp, "order1", "steady"), T0 - 5000)
        with self.assertRaises(timeline.Refused):
            timeline.score(self.c, self.tmp)

    def test_a_short_phase_is_refused(self):
        self.build()
        p = os.path.join(self.tmp, "order1", "phases.json")
        ph = timeline.load(p)
        ph[0]["end"] -= 5
        with open(p, "w") as f:
            json.dump(ph, f)
        with self.assertRaises(timeline.Refused):
            timeline.score(self.c, self.tmp)


if __name__ == "__main__":
    unittest.main()
