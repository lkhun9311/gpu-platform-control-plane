"""Pins the judgements of triton_control_check.py, which a live run reaches only on the path that run happened to take.

    cd hack/eks-serve/rollback-case && python3 -m unittest test_triton_control_check
"""

import os
import tempfile
import unittest

import triton_control_check as t


def ev(t_, event, version, pid=1):
    return {"t": t_, "event": event, "version": str(version), "pid": pid}


def stream(versions=("2",), sent=0.0, first=1.0, end=6.0, outcome="complete", answered="bad"):
    return {"versions": list(versions), "sent": sent, "first_byte": first, "end": end, "outcome": outcome,
            "answered_by": answered, "text": "", "error": None}


# A run's events with the release at t=10 and the rollback at t=20, as a clean repository leaves them.
CLEAN = [ev(1, "initialize_start", 1, 73), ev(3, "initialize_end", 1, 73),
         ev(11, "initialize_start", 2, 90), ev(16, "initialize_end", 2, 90),
         ev(25, "finalize_start", 2, 90), ev(25, "finalize_end", 2, 90)]
GOOD_AFTER = [stream(versions=("1",), answered="good")] * 3
NO_ARTEFACTS = {"release": [], "rollback": []}


def g5(**kw):
    args = dict(ev=CLEAN, t_release=10, t_rollback=20, artefacts=NO_ARTEFACTS, rstatus=200, ready=["1"],
                kserve_after=GOOD_AFTER, v2_final=CLEAN[-1])
    args.update(kw)
    return t.judge_g5(**args)


class RepositoryArtefacts(unittest.TestCase):
    def layout(self, *paths):
        d = tempfile.mkdtemp()
        self.addCleanup(lambda: __import__("shutil").rmtree(d))
        for p in paths:
            full = os.path.join(d, p)
            if p.endswith("/"):
                os.makedirs(full, exist_ok=True)
            else:
                os.makedirs(os.path.dirname(full), exist_ok=True)
                open(full, "w").close()
        return d

    def test_release_layout_is_clean(self):
        d = self.layout("config.pbtxt", "1/model.py", "1/revision.json", "2/model.py", "2/revision.json")
        self.assertEqual(t.repository_artefacts(d), [])

    def test_bytecode_cache_in_a_version_directory_is_an_artefact(self):
        d = self.layout("config.pbtxt", "1/model.py", "1/revision.json", "1/__pycache__/model.cpython-312.pyc")
        self.assertEqual(t.repository_artefacts(d), ["1/__pycache__"])

    def test_parked_directory_beside_the_versions_is_an_artefact(self):
        d = self.layout("config.pbtxt", "1/model.py", "1/revision.json", ".rolled-back-2/model.py")
        self.assertEqual(t.repository_artefacts(d), [".rolled-back-2"])


class FoldGenerateChunks(unittest.TestCase):
    def test_text_and_versions_in_order(self):
        text, versions, err = t.fold_generate_chunks([
            {"model_version": "2", "text_output": " AB"}, {"model_version": "2", "text_output": "C"}])
        self.assertEqual((text, versions, err), (" ABC", ["2"], None))

    def test_a_stream_that_switched_versions_keeps_both(self):
        _, versions, _ = t.fold_generate_chunks([{"model_version": "2"}, {"model_version": "1"}])
        self.assertEqual(versions, ["2", "1"])

    def test_error_chunk_is_reported(self):
        _, _, err = t.fold_generate_chunks([{"model_version": "2", "text_output": "x"}, {"error": "unloaded"}])
        self.assertEqual(err, "unloaded")


class JudgeG4(unittest.TestCase):
    during = [{"outcome": "complete", "answered_by": "good"}] * 3
    core_v2 = [stream()]

    def test_openai_pinned_to_version_1_is_labelled_upstream(self):
        ok, label, _ = t.judge_g4(200, ["1", "2"], self.during, [{"answered_by": "good"}], self.core_v2)
        self.assertEqual((ok, label), (False, "upstream #9108"))

    def test_core_not_routing_is_labelled_triton(self):
        ok, label, _ = t.judge_g4(200, ["1", "2"], self.during, [{"answered_by": "good"}],
                                  [stream(versions=("1",), answered="good")])
        self.assertEqual((ok, label), (False, "triton"))

    def test_both_routing_to_version_2_passes(self):
        ok, _, _ = t.judge_g4(200, ["1", "2"], self.during, [{"answered_by": "bad"}], self.core_v2)
        self.assertTrue(ok)

    def test_no_request_during_the_load_is_no_measurement(self):
        ok, label, _ = t.judge_g4(200, ["1", "2"], [], [{"answered_by": "bad"}], self.core_v2)
        self.assertEqual((ok, label), (False, "no-measurement"))


class JudgeG5(unittest.TestCase):
    def test_clean_rollback_passes(self):
        self.assertEqual(g5()[:2], (True, "triton"))

    def test_reinitialised_version_1_with_a_clean_repository_is_triton(self):
        ok, label, why = g5(ev=CLEAN + [ev(21, "initialize_start", 1, 99)])
        self.assertEqual((ok, label), (False, "triton"))
        self.assertIn("two copies", why)

    def test_reinitialisation_with_an_artefact_is_blamed_on_the_harness(self):
        ok, label, why = g5(ev=CLEAN + [ev(21, "initialize_start", 1, 99)],
                            artefacts={"release": ["1/__pycache__"], "rollback": [".rolled-back-2"]})
        self.assertEqual((ok, label), (False, "harness"))
        self.assertIn(".rolled-back-2", why)

    def test_empty_event_log_is_no_measurement_not_a_pass(self):
        self.assertEqual(g5(ev=[])[:2], (False, "no-measurement"))

    def test_missing_release_initialise_is_no_measurement(self):
        self.assertEqual(g5(ev=[e for e in CLEAN if e["version"] == "1"])[:2], (False, "no-measurement"))

    def test_no_request_after_the_rollback_is_no_measurement(self):
        self.assertEqual(g5(kserve_after=[])[:2], (False, "no-measurement"))

    def test_version_2_never_finalised_fails(self):
        ok, _, why = g5(v2_final=None)
        self.assertFalse(ok)
        self.assertIn("never finalised", why)

    def test_request_served_by_version_2_after_rollback_fails(self):
        self.assertFalse(g5(kserve_after=[stream()])[0])

    def test_version_2_still_ready_fails(self):
        self.assertFalse(g5(ready=["1", "2"])[0])


class JudgeG6(unittest.TestCase):
    # The rollback is called at t=2 and returns at t=2.1, and a stream must stay open until t=4.1.
    def judge(self, streams, expected=None):
        return t.judge_g6(streams, len(streams) if expected is None else expected, 2.0, 2.1, 60, 2.0)

    def test_streams_caught_by_the_unload_pass_whatever_their_outcome(self):
        ok, label, _ = self.judge([stream(), stream(outcome="interrupted")])
        self.assertEqual((ok, label), (True, "triton"))

    def test_streams_answered_by_version_1_are_no_measurement(self):
        # The baseline run's shape: the OpenAI frontend sent the streams to version 1.
        self.assertEqual(self.judge([stream(versions=("1",), answered="good")])[:2], (False, "no-measurement"))

    def test_streams_that_ended_before_the_load_returned_are_no_measurement(self):
        self.assertEqual(self.judge([stream(end=2.05)])[:2], (False, "no-measurement"))

    def test_streams_that_ended_inside_the_idle_unload_time_are_no_measurement(self):
        # The mutation run's shape: 0.05 s chunks left every stream open 0.1 s past a load that returned in 1 ms.
        self.assertEqual(self.judge([stream(end=2.2)])[:2], (False, "no-measurement"))
        self.assertTrue(self.judge([stream(end=4.1)])[0])

    def test_streams_with_no_chunk_before_the_call_are_no_measurement(self):
        self.assertEqual(self.judge([stream(first=2.5)])[:2], (False, "no-measurement"))
        self.assertEqual(self.judge([stream(first=None)])[:2], (False, "no-measurement"))

    def test_a_missing_stream_is_no_measurement(self):
        self.assertEqual(self.judge([stream()], expected=2)[:2], (False, "no-measurement"))

    def test_a_stream_that_timed_out_fails(self):
        self.assertEqual(self.judge([stream(outcome="timeout_mid_stream")])[:2], (False, "triton"))

    def test_no_streams_is_not_a_pass(self):
        self.assertFalse(t.judge_g6([], 4, 2.0, 2.1, 60, 2.0)[0])


class JudgeG7(unittest.TestCase):
    def test_reinitialisation_is_recorded_as_a_finding(self):
        ok, _, why = t.judge_g7(CLEAN + [ev(31, "initialize_start", 1, 99)], 30, 200, True)
        self.assertTrue(ok)
        self.assertIn("FINDING", why)
        self.assertIn("initialise the serving version again (1 time(s))", why)

    def test_no_reinitialisation_is_also_recorded(self):
        ok, _, why = t.judge_g7(CLEAN, 30, 200, True)
        self.assertTrue(ok)
        self.assertIn("did not", why)

    def test_unmeasured_probe_fails(self):
        self.assertEqual(t.judge_g7([], 30, 200, False)[:2], (False, "no-measurement"))
        self.assertEqual(t.judge_g7(CLEAN, 30, 400, True)[:2], (False, "no-measurement"))


if __name__ == "__main__":
    unittest.main()
