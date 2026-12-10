"""Pins the judgements of triton_control_check.py, which a live run reaches only on the path that run happened to take.

    cd hack/eks-serve/rollback-case && python3 -m unittest test_triton_control_check
"""

import json
import os
import shutil
import struct
import tempfile
import threading
import time
import unittest
import unittest.mock
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import triton_control_check as t


def ev(t_, event, version, pid=1):
    return {"t": t_, "event": event, "version": str(version), "pid": pid}


def stream(versions=("2",), sent=0.0, first=1.0, end=6.0, outcome="complete", answered="bad", remaining=4.0):
    return {"versions": list(versions), "sent": sent, "first_byte": first, "end": end, "outcome": outcome,
            "answered_by": answered, "text": "", "error": None, "remaining_s": remaining}


# A run's events with the release at t=10 and the rollback at t=20, as a clean repository leaves them.
CLEAN = [ev(1, "initialize_start", 1, 73), ev(3, "initialize_end", 1, 73),
         ev(11, "initialize_start", 2, 90), ev(16, "initialize_end", 2, 90),
         ev(25, "finalize_start", 2, 90), ev(25, "finalize_end", 2, 90)]
GOOD_AFTER = [stream(versions=("1",), answered="good")] * 3
OPENAI_GOOD = [{"outcome": "complete", "answered_by": "good"}] * 3
NO_ARTEFACTS = {"release": [], "rollback": []}


def g5(**kw):
    args = dict(ev=CLEAN, t_release=10, t_rollback=20, artefacts=NO_ARTEFACTS, rstatus=200, ready=["1"],
                kserve_after=GOOD_AFTER, v2_final=CLEAN[-1], openai_after=OPENAI_GOOD)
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

    def test_a_malformed_chunk_is_an_error_not_an_exception(self):
        for chunk in (None, 7, "x", {"model_version": "2", "text_output": 7}, {"model_version": "2", "text_output": 0},
                      {"model_version": "2", "text_output": False}, {"model_version": "2", "text_output": []},
                      {"model_version": "2", "text_output": None}, {}, {"text_output": "x"},
                      {"model_version": None, "text_output": "x"}, {"model_version": "", "text_output": "x"},
                      {"model_version": True, "text_output": "x"}):
            _, _, err = t.fold_generate_chunks([{"model_version": "2", "text_output": " A"}, chunk])
            self.assertIn("malformed chunk", err, chunk)

    def test_error_and_version_only_chunks_are_not_malformed(self):
        for chunk in ({"error": "unloaded"}, {"model_version": "2"}, {"model_version": 2, "text_output": "x"}):
            self.assertFalse(t.malformed_chunk(chunk), chunk)

    def test_error_chunk_is_reported(self):
        _, _, err = t.fold_generate_chunks([{"model_version": "2", "text_output": "x"}, {"error": "unloaded"}])
        self.assertEqual(err, "unloaded")


class JudgeG4(unittest.TestCase):
    during = [{"outcome": "complete", "answered_by": "good"}] * 3
    core_v2 = [stream()]
    good = {"outcome": "complete", "answered_by": "good"}
    bad = {"outcome": "complete", "answered_by": "bad"}

    def test_openai_pinned_to_version_1_is_labelled_upstream(self):
        ok, label, _ = t.judge_g4(200, ["1", "2"], self.during, [self.good], self.core_v2)
        self.assertEqual((ok, label), (False, "upstream #9108"))

    def test_openai_failures_are_not_blamed_on_the_pin(self):
        for after in ([{"outcome": "timeout_no_first_byte", "answered_by": "neither"}],
                      [{"outcome": "http_status", "answered_by": "neither"}],
                      [{"outcome": "complete", "answered_by": "neither"}],
                      [self.good, {"outcome": "interrupted", "answered_by": "neither"}]):
            ok, label, _ = t.judge_g4(200, ["1", "2"], self.during, after, self.core_v2)
            self.assertEqual((ok, label), (False, "openai-frontend"), after)

    def test_core_not_routing_is_labelled_triton(self):
        ok, label, _ = t.judge_g4(200, ["1", "2"], self.during, [self.good],
                                  [stream(versions=("1",), answered="good")])
        self.assertEqual((ok, label), (False, "triton"))

    def test_kserve_transport_failures_are_no_routing_decision(self):
        # A refused connection leaves a record with no version, which once read as Triton routing to the wrong one.
        refused = stream(versions=(), outcome="reset_before_headers", answered="neither")
        ok, label, _ = t.judge_g4(200, ["1", "2"], self.during, [self.good], [refused])
        self.assertEqual((ok, label), (False, "no-measurement"))

    def test_a_failure_seen_only_through_the_openai_frontend_is_not_blamed_on_the_core(self):
        for during in ([{"outcome": "reset_before_headers", "answered_by": "neither"}], [self.bad]):
            ok, label, _ = t.judge_g4(200, ["1", "2"], during, [self.good], self.core_v2)
            self.assertEqual((ok, label), (False, "openai-frontend"), during)

    def test_an_unanswered_index_is_no_measurement_not_a_readiness_failure(self):
        ok, label, _ = t.judge_g4(200, None, self.during, [self.bad], self.core_v2)
        self.assertEqual((ok, label), (False, "no-measurement"))

    def test_both_routing_to_version_2_passes(self):
        ok, _, _ = t.judge_g4(200, ["1", "2"], self.during, [self.bad], self.core_v2)
        self.assertTrue(ok)

    def test_no_request_during_the_load_is_no_measurement(self):
        ok, label, _ = t.judge_g4(200, ["1", "2"], [], [self.bad], self.core_v2)
        self.assertEqual((ok, label), (False, "no-measurement"))

    def test_an_unanswered_load_is_no_measurement_not_a_refusal(self):
        ok, label, _ = t.judge_g4(None, None, [], [self.good], self.core_v2)
        self.assertEqual((ok, label), (False, "no-measurement"))

    def test_a_refused_load_is_reported_before_the_empty_window_it_causes(self):
        ok, label, why = t.judge_g4(500, ["1"], [], [self.good], self.core_v2)
        self.assertEqual((ok, label), (False, "triton"))
        self.assertIn("500", why)


class LoadingWindow(unittest.TestCase):
    def test_only_requests_inside_the_load_before_version_2_initialised(self):
        recs = [{"sent": 9.0, "end": 9.5}, {"sent": 10.5, "end": 11.0}, {"sent": 14.0, "end": 16.5},
                {"sent": 16.0, "end": 16.2}]
        # The load is called at 10 and version 2 finishes initialising at 15.
        self.assertEqual(t.loading_window(recs, 10.0, 15.0), [recs[1]])

    def test_no_initialise_of_version_2_leaves_nothing(self):
        self.assertEqual(t.loading_window([{"sent": 10.5, "end": 11.0}], 10.0, None), [])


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

    def test_an_unanswered_rollback_is_no_measurement(self):
        self.assertEqual(g5(rstatus=None, ready=None)[:2], (False, "no-measurement"))
        self.assertEqual(g5(rstatus=500)[:2], (False, "triton"))

    def test_a_refused_rollback_load_is_measured_even_when_the_index_fails(self):
        self.assertEqual(g5(rstatus=500, ready=None)[:2], (False, "triton"))

    def test_an_unanswered_index_after_the_rollback_is_no_measurement(self):
        self.assertEqual(g5(ready=None)[:2], (False, "no-measurement"))

    def test_version_2_still_ready_fails(self):
        self.assertFalse(g5(ready=["1", "2"])[0])

    def test_openai_path_failing_after_the_rollback_fails(self):
        failed = [{"outcome": "http_status", "answered_by": "neither"}] * 3
        self.assertEqual(g5(openai_after=failed)[:2], (False, "openai-frontend"))
        self.assertEqual(g5(openai_after=[])[:2], (False, "openai-frontend"))

    def test_a_load_whose_layout_was_never_seen_is_no_measurement(self):
        self.assertEqual(g5(artefacts={"release": []})[:2], (False, "no-measurement"))


class JudgeG6(unittest.TestCase):
    # The rollback is called at t=2 and returns at t=2.1, and a stream must have work left until t=4.
    def judge(self, streams, expected=None, rstatus=200, v2_final=CLEAN[-1], returned=2.1):
        return t.judge_g6(streams, len(streams) if expected is None else expected, 2.0, returned, 60, 2.0, rstatus,
                          v2_final)

    def test_streams_caught_by_the_unload_pass_whatever_their_outcome(self):
        ok, label, _ = self.judge([stream(), stream(outcome="interrupted")])
        self.assertEqual((ok, label), (True, "triton"))

    def test_streams_answered_by_version_1_are_no_measurement(self):
        # The baseline run's shape: the OpenAI frontend sent the streams to version 1.
        self.assertEqual(self.judge([stream(versions=("1",), answered="good")])[:2], (False, "no-measurement"))

    def test_streams_with_too_little_work_left_are_no_measurement(self):
        # The mutation run's shape: 0.05 s chunks left every stream 0.1 s of work past the call.
        self.assertEqual(self.judge([stream(remaining=0.1, end=2.1)])[:2], (False, "no-measurement"))
        self.assertTrue(self.judge([stream(remaining=3.0)])[0])

    def test_streams_the_unload_cut_at_once_are_measured_as_cut(self):
        # Cut within a millisecond of the call, so they ended long before the overlap the old rule demanded.
        for cut in (stream(end=2.05, outcome="interrupted", answered="neither"),
                    stream(end=2.05, answered="neither")):
            ok, label, why = self.judge([cut])
            self.assertEqual((ok, label), (True, "triton"), cut)
            self.assertIn("'cut': 1", why)
            self.assertEqual(t.stream_fate(cut, 2.1), "cut")

    def test_streams_the_load_waited_for_are_measured_as_drained(self):
        ok, label, why = self.judge([stream(end=5.0)], returned=5.5)
        self.assertEqual((ok, label), (True, "triton"))
        self.assertIn("'drained_before_the_load_returned': 1", why)

    def test_streams_that_finished_after_the_load_returned_say_so(self):
        _, _, why = self.judge([stream(end=5.0)])
        self.assertIn("'finished_after_the_load_returned': 1", why)

    def test_a_stream_of_malformed_data_is_no_measurement_and_no_cut(self):
        bad = stream(outcome="malformed_stream", answered="neither")
        self.assertEqual(self.judge([bad])[:2], (False, "no-measurement"))
        self.assertEqual(t.stream_fate(bad, 0.0), "unmeasured_malformed")

    def test_a_malformed_stream_does_not_hide_another_streams_timeout(self):
        bad = stream(outcome="malformed_stream", answered="neither")
        late = stream(outcome="timeout_mid_stream", answered="neither", end=61.0)
        self.assertEqual(self.judge([bad, late])[:2], (False, "triton"))

    def test_a_stream_that_ended_before_the_call_is_no_measurement(self):
        # It disconnected after its first chunk, before any unload, so reading it as cut would blame the unload.
        self.assertEqual(self.judge([stream(end=1.5, outcome="interrupted", answered="neither")])[:2],
                         (False, "no-measurement"))

    def test_streams_with_no_chunk_before_the_call_are_no_measurement(self):
        self.assertEqual(self.judge([stream(first=2.5)])[:2], (False, "no-measurement"))
        self.assertEqual(self.judge([stream(first=None)])[:2], (False, "no-measurement"))

    def test_a_missing_stream_is_no_measurement(self):
        self.assertEqual(self.judge([stream()], expected=2)[:2], (False, "no-measurement"))

    def test_a_stream_that_timed_out_fails(self):
        self.assertEqual(self.judge([stream(outcome="timeout_mid_stream")])[:2], (False, "triton"))

    def test_no_streams_is_not_a_pass(self):
        self.assertFalse(t.judge_g6([], 4, 2.0, 2.1, 60, 2.0, 200, CLEAN[-1])[0])

    def test_zero_streams_asked_for_is_no_measurement(self):
        self.assertEqual(self.judge([], expected=0)[:2], (False, "no-measurement"))

    def test_no_unload_is_no_measurement(self):
        # Slow streams outlive the overlap whether or not an unload happened, so they alone prove nothing.
        self.assertEqual(self.judge([stream()], rstatus=400)[:2], (False, "no-measurement"))
        self.assertEqual(self.judge([stream()], v2_final=None)[:2], (False, "no-measurement"))


# A probe whose control load is called at 30, its probe load at 32 and its cleanup load at 34.
LOADS = {"control": (30, 200), "probe": (32, 200), "cleanup": (34, 200)}


def g7(extra=(), ready=("1",), loads=LOADS, base=CLEAN, trigger=t.G7_PROBES[0][0]):
    return t.judge_g7(base + [ev(t_, "initialize_start", 1, pid) for t_, pid in extra], trigger, list(ready), loads)


class JudgeG7(unittest.TestCase):
    def test_reinitialisation_by_the_probe_is_recorded_as_a_finding(self):
        ok, label, why = g7([(32.5, 99)])
        self.assertEqual((ok, label), (True, "triton"))
        self.assertIn("FINDING", why)
        self.assertIn("initialise the serving version again (1 time(s))", why)
        self.assertIn("removing it then did not", why)

    def test_no_reinitialisation_is_also_recorded(self):
        ok, _, why = g7()
        self.assertTrue(ok)
        self.assertIn("did not make Triton", why)

    def test_a_reinitialisation_by_the_cleanup_is_not_the_probes(self):
        ok, _, why = g7([(34.5, 99)])
        self.assertTrue(ok)
        self.assertIn("did not make Triton initialise the serving version again; removing it then did make", why)

    def test_the_trigger_is_named_in_the_finding(self):
        _, _, why = g7([(32.5, 99)], trigger=t.G7_PROBES[1][0])
        self.assertIn("a new file in version 1's directory made Triton", why)

    def test_a_control_load_that_reinitialised_leaves_the_probe_unattributed(self):
        # The previous probe's leftovers, or anything else Triton had not dated, would show here first.
        self.assertEqual(g7([(30.5, 98), (32.5, 99)])[:2], (False, "no-measurement"))

    def test_a_version_not_serving_before_the_probe_is_no_measurement(self):
        # A first load of version 1 inside the probe window would otherwise read as a reload.
        first_load = [e for e in CLEAN if e["version"] == "2"]
        self.assertEqual(g7([(32.5, 99)], base=first_load)[:2], (False, "no-measurement"))
        self.assertEqual(g7([(32.5, 99)], ready=())[:2], (False, "no-measurement"))

    def test_unmeasured_probe_fails(self):
        for k in LOADS:
            loads = dict(LOADS, **{k: (LOADS[k][0], 400)})
            self.assertEqual(g7(loads=loads)[:2], (False, "no-measurement"), k)


class ProbeG7(unittest.TestCase):
    def test_a_probe_file_already_there_is_neither_overwritten_nor_deleted(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        os.makedirs(os.path.join(d, "1"))
        path = os.path.join(d, t.G7_PROBES[0][1])
        with open(path, "w") as f:
            f.write("an operator's swap file\n")
        loads = []
        (ok, label, why), ev = t.probe_g7(d, *t.G7_PROBES[0], lambda: loads.append(1) or (0, 200),
                                          lambda: ["1"], lambda: CLEAN, settle_s=0)
        self.assertEqual((ok, label, loads), (False, "no-measurement", []))
        with open(path) as f:
            self.assertEqual(f.read(), "an operator's swap file\n")

    def test_a_probe_file_that_appears_after_the_first_look_is_left_alone(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        os.makedirs(os.path.join(d, "1"))
        path = os.path.join(d, t.G7_PROBES[1][1])

        def ready():
            # Another writer creates the file between the existence check and the probe's own write.
            with open(path, "w") as f:
                f.write("someone else's\n")
            return ["1"]
        (ok, label, _), _ = t.probe_g7(d, *t.G7_PROBES[1], lambda: (0, 200), ready, lambda: CLEAN, settle_s=0)
        self.assertEqual((ok, label), (False, "no-measurement"))
        with open(path) as f:
            self.assertEqual(f.read(), "someone else's\n")

    def test_a_probe_it_created_is_removed_and_judged(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        os.makedirs(os.path.join(d, "1"))
        clock = iter([30, 32, 34])
        (ok, _, _), ev = t.probe_g7(d, *t.G7_PROBES[1], lambda: (next(clock), 200), lambda: ["1"],
                                    lambda: CLEAN, settle_s=0)
        self.assertTrue(ok)
        self.assertFalse(os.path.exists(os.path.join(d, t.G7_PROBES[1][1])))


class ReadyIn(unittest.TestCase):
    def test_only_an_index_answer_is_a_ready_set(self):
        self.assertEqual(t.ready_in(200, [{"name": t.MODEL, "version": 1, "state": "READY"}]), ["1"])
        self.assertEqual(t.ready_in(200, []), [])
        for status, body in ((None, "URLError: refused"), (500, "boom"), (200, "not an index"), (200, None)):
            self.assertIsNone(t.ready_in(status, body), (status, body))
        other = {"name": "other", "version": 3, "state": "READY"}
        for body in ([other, "qwen 1 READY"], [other, {"name": t.MODEL, "state": "READY"}]):
            self.assertIsNone(t.ready_in(200, body), body)
        self.assertEqual(t.ready_in(200, [other, {"name": t.MODEL, "state": "UNAVAILABLE"}]), [])
        for v in (None, "", True, [1], 1.5):
            self.assertIsNone(t.ready_in(200, [{"name": t.MODEL, "version": v, "state": "READY"}]), v)
        self.assertEqual(t.ready_in(200, [{"name": t.MODEL, "version": 2, "state": "READY"},
                                          {"name": t.MODEL, "version": "1", "state": "READY"}]), ["1", "2"])


class StubModel(unittest.TestCase):
    """Runs kind-model/model.py against stand-ins for the Python backend, whose request dies when execute returns."""

    def setUp(self):
        import importlib.util
        import sys
        import types

        class Arr(list):
            def reshape(self, _):
                return self

        class Tensor:
            def __init__(self, name, arr):
                self.name, self.arr = name, arr

            def as_numpy(self):
                return Arr(self.arr)

        class Response:
            def __init__(self, output_tensors=None, error=None):
                self.output_tensors, self.error = output_tensors, error

        def get_input(request, name):
            if not request.alive:
                raise RuntimeError("the request was released when execute returned")
            return Tensor(name, [request.prompt.encode()])

        pb = types.SimpleNamespace(Tensor=Tensor, InferenceResponse=Response, TritonError=str,
                                   TRITONSERVER_RESPONSE_COMPLETE_FINAL=1, get_input_tensor_by_name=get_input)
        np = types.SimpleNamespace(array=lambda x, dtype=None: list(x), object_=object)
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        os.makedirs(os.path.join(d, "1"))
        with open(os.path.join(d, "1", "revision.json"), "w") as f:
            json.dump({"revision": "good", "chunk_delay_s": 0}, f)
        src = os.path.join(os.path.dirname(os.path.abspath(t.__file__)), "kind-model", "model.py")
        with unittest.mock.patch.dict(sys.modules, {"numpy": np, "triton_python_backend_utils": pb}), \
                unittest.mock.patch.dict(os.environ, {"ROLLBACK_EVENTS_FILE": os.path.join(d, "ev", "e.jsonl")}):
            spec = importlib.util.spec_from_file_location("rollback_stub_model", src)
            self.mod = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(self.mod)
        self.model = self.mod.TritonPythonModel()
        self.model.initialize({"model_version": "1", "model_repository": d})

    def test_the_prompt_is_read_before_execute_returns(self):
        prompt, code = t.canary.prompts()[0]
        sent = []

        class Sender:
            def send(self, response=None, flags=0):
                sent.append((response, flags))

            def is_cancelled(self):
                return False

        class Request:
            alive = True

            def get_response_sender(self):
                return Sender()

        req = Request()
        req.prompt = prompt
        started = []

        class Deferred:
            # The worker starts only after execute has returned and the request is gone, the order a busy host allows.
            def __init__(self, target, args, daemon):
                self.run = lambda: target(*args)

            def start(self):
                started.append(self)

        with unittest.mock.patch.object(self.mod.threading, "Thread", Deferred):
            self.model.execute([req])
        req.alive = False
        for th in started:
            th.run()
        errors = [r.error for r, _ in sent if r is not None and r.error]
        text = "".join(r.output_tensors[0].arr[0].decode() for r, _ in sent if r is not None and not r.error)
        self.assertEqual((errors, text, sent[-1][1]), ([], " " + code, 1))


class Server:
    """A local HTTP server whose POST handler is the test's, for the client paths no fixture of Triton reaches."""

    def __init__(self, handler):
        cls = type("H", (BaseHTTPRequestHandler,), {"do_POST": handler, "log_message": lambda *a: None})
        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), cls)
        self.srv.daemon_threads = True
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"

    def close(self):
        self.srv.shutdown()
        self.srv.server_close()


class KserveStream(unittest.TestCase):
    def serve(self, handler):
        s = Server(handler)
        self.addCleanup(s.close)
        return s.url

    def test_a_non_200_answer_has_every_key_the_gates_format(self):
        def h(self):
            self.send_error(404)
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual((rec["outcome"], rec["answered_by"]), ("http_status", "neither"))

    def test_a_resolver_that_never_answers_is_cut_at_the_total_deadline(self):
        def hang(*a, **kw):
            time.sleep(10)
        t0 = time.monotonic()
        with unittest.mock.patch.object(t.openloop.socket, "getaddrinfo", hang):
            rec = t.kserve_stream("http://triton.invalid:8000", timeout_s=0.5)
        self.assertLess(time.monotonic() - t0, 2)
        self.assertEqual(rec["outcome"], "timeout_no_first_byte")

    def test_a_null_chunk_ends_the_stream_as_malformed_not_the_check(self):
        def h(self):
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(b'data: {"model_version": "2", "text_output": " A"}\n\ndata: null\n\n')
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual((rec["outcome"], rec["answered_by"]), ("malformed_stream", "neither"))

    def test_an_error_status_survives_a_body_that_is_reset(self):
        def h(self):
            self.send_response(503)
            self.send_header("Content-Length", "100")
            self.end_headers()
            self.wfile.flush()
            time.sleep(0.3)
            # A zero linger closes with a reset, which is what makes the body read raise rather than end.
            self.connection.setsockopt(t.socket.SOL_SOCKET, t.socket.SO_LINGER, struct.pack("ii", 1, 0))
            self.connection.close()
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual((rec["status"], rec["outcome"]), (503, "http_status"))
        self.assertIn("body unread", rec["error"])

    def test_an_empty_object_after_a_chunk_is_a_malformed_stream_not_a_cut(self):
        def h(self):
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(b'data: {"model_version": "2", "text_output": " A"}\n\ndata: {}\n\n')
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual(rec["outcome"], "malformed_stream")

    def test_an_unparsable_first_chunk_is_a_malformed_stream_not_a_reset(self):
        def h(self):
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(b"data: {not json\n\n")
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual(rec["outcome"], "malformed_stream")
        self.assertIn("malformed chunk", rec["error"])

    def test_a_close_delimited_stream_is_read(self):
        prompt, code = t.canary.prompts()[0]

        def h(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            for part in (" " + code[:4], code[4:]):
                self.wfile.write(b"data: " + json.dumps({"model_version": "1", "text_output": part}).encode()
                                 + b"\n\n")
            self.close_connection = True
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual((rec["outcome"], rec["versions"], rec["answered_by"]), ("complete", ["1"], "good"))

    def test_content_length_with_connection_close_completes(self):
        # The response closes its socket on reading the declared length, which the reader once touched again.
        prompt, code = t.canary.prompts()[0]

        def h(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            body = b"data: " + json.dumps({"model_version": "1", "text_output": " " + code}).encode() + b"\n\n"
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Connection", "close")
            self.end_headers()
            self.wfile.write(body)
        rec = t.kserve_stream(self.serve(h), timeout_s=5)
        self.assertEqual((rec["outcome"], rec["answered_by"]), ("complete", "good"))

    def test_a_line_that_never_ends_is_cut_at_the_total_deadline(self):
        def h(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            # Fragments of one line with no newline, never silent for long, so no single read times out.
            self.wfile.write(b"data: {")
            for _ in range(200):
                try:
                    self.wfile.write(b"x")
                    self.wfile.flush()
                except OSError:
                    return
                time.sleep(0.1)
        t0 = time.monotonic()
        rec = t.kserve_stream(self.serve(h), timeout_s=1.5)
        self.assertLess(time.monotonic() - t0, 4)
        self.assertTrue(rec["outcome"].startswith("timeout"), rec["outcome"])

    def test_a_chunk_size_line_that_never_ends_is_cut_at_the_total_deadline(self):
        import test_openloop
        line = b"data: " + json.dumps({"model_version": "2", "text_output": "x"}).encode() + b"\n\n"

        def h(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            test_openloop.trickle_chunk_size(self, line)
        t0 = time.monotonic()
        rec = t.kserve_stream(self.serve(h), timeout_s=1.5)
        self.assertLess(time.monotonic() - t0, 4)
        self.assertEqual(rec["outcome"], "timeout_mid_stream")

    def test_a_stream_that_never_ends_is_cut_at_the_total_deadline(self):
        def h(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            self.send_response(200)
            self.send_header("Connection", "close")
            self.end_headers()
            # Never silent for long, so only a total deadline can end it.
            for _ in range(200):
                try:
                    self.wfile.write(b"data: {\"model_version\": \"2\", \"text_output\": \"x\"}\n\n")
                    self.wfile.flush()
                except OSError:
                    return
                time.sleep(0.1)
        t0 = time.monotonic()
        rec = t.kserve_stream(self.serve(h), timeout_s=1.5)
        self.assertLess(time.monotonic() - t0, 4)
        self.assertEqual(rec["outcome"], "timeout_mid_stream")


class CheckedArmLayout(unittest.TestCase):
    """The trial's ArmT, with the load call stubbed, leaves nothing in the model directory when each load is sent."""

    def test_release_and_rollback_leave_the_model_directory_clean_and_spare_a_foreign_directory(self):
        root = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, root)
        repo = os.path.join(root, "models")
        os.makedirs(os.path.join(repo, t.MODEL, "1"))
        for f in (t.CONFIG, *(os.path.join("1", v) for v in t.VERSION_FILES)):
            open(os.path.join(repo, t.MODEL, f), "w").close()
        # Another run's directory under the name the old staging deleted.
        foreign = os.path.join(root, "staging-2")
        os.makedirs(foreign)
        src = os.path.join(os.path.dirname(os.path.abspath(t.__file__)), "kind-model")
        stage = t.stage_revision(root, src, "bad", 0, 0)
        arm = t.CheckedArm("http://unused", repo, stage)
        vdir = os.path.join(repo, t.MODEL, "2")
        sent = []
        # A fake clock that staging, renames, the load and cleanup each move by a different amount, so the windows
        # can be checked exactly: copy 100, rename 1, load 10, cleanup 1000.
        clock = [1000.0]

        def advancing(fn, by):
            def wrapped(*args, **kw):
                clock[0] += by
                return fn(*args, **kw)
            return wrapped

        def load(*args, **kw):
            sent.append((clock[0], os.path.isdir(vdir)))
            clock[0] += 10
            return 200, None

        rd = t.release_driver
        with unittest.mock.patch.object(rd, "http_json", side_effect=load), \
                unittest.mock.patch("time.time", side_effect=lambda: clock[0]), \
                unittest.mock.patch.object(rd.shutil, "copytree", advancing(shutil.copytree, 100)), \
                unittest.mock.patch.object(rd.shutil, "rmtree", advancing(shutil.rmtree, 1000)), \
                unittest.mock.patch.object(rd.os, "rename", advancing(os.rename, 1)):
            arm.prepare()
            self.assertEqual(arm.release()["status"], 200)
            self.assertTrue(os.path.isdir(os.path.join(repo, t.MODEL, "2")))
            self.assertEqual(arm.rollback()["status"], 200)
        self.assertFalse(os.path.exists(os.path.join(repo, t.MODEL, "2")))
        self.assertEqual(arm.artefacts, [[], []])
        # The gate windows are the API call's own: the release window opens after the copy, the rename and the
        # staging cleanup, and the rollback window closes before the park is removed.
        self.assertEqual(sent, [(2101.0, True), (2112.0, False)])
        self.assertEqual(arm.calls, [(2101.0, 2111.0), (2112.0, 2122.0)])
        self.assertTrue(os.path.isdir(foreign))
        # Nothing of the arm's own is left in the repository root either.
        self.assertEqual(os.listdir(repo), [t.MODEL])


if __name__ == "__main__":
    unittest.main()
