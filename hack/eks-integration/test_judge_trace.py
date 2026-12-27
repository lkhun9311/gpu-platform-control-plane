#!/usr/bin/env python3
"""Offline tests of judge_trace.py, each breaking one link the judge must catch.

    python3 -I hack/eks-integration/test_judge_trace.py

Fixture provenance:
  - The gateway spans are a real Jaeger answer the gateway produced, hack/otel-load-kind-20261211T071808Z/jaeger/
    1da90a1349ceefd080548f913835cc52.json, with only its trace id and the root's parent rewritten to the request's.
  - The llm_request span is hand-made from vLLM v0.27.1's output_processor.do_tracing: the span name, SERVER kind, the
    gen_ai.latency.* attributes in seconds and the gen_ai.usage.* counts; no vLLM trace has been captured in this
    repository yet.
  - The billing trace is hand-made in the Java agent's shape: a gRPC client span in billing, a server span in the control
    API under it, and a JDBC span under that; the agent has not run against these services in a capture yet.
"""
import copy
import json
import os
import shutil
import sys
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import judge_trace  # noqa: E402

REAL_GATEWAY = os.path.join(HERE, "..", "otel-load-kind-20261211T071808Z", "jaeger", "1da90a1349ceefd080548f913835cc52.json")
PREFIX = "eksint-test"
TRACE = "0123456789abcdef"
N = 4


def tid(i):
    return "%s%016x" % (TRACE, i)


def tag(k, v):
    return {"key": k, "type": "float64" if isinstance(v, float) else ("int64" if isinstance(v, int) else "string"), "value": v}


def gateway_trace(i):
    doc = judge_trace.read_json(REAL_GATEWAY)
    t = copy.deepcopy(doc["data"][0])
    t["traceID"] = tid(i)
    for s in t["spans"]:
        s["traceID"] = tid(i)
        for r in s["references"]:
            r["traceID"] = tid(i)
        if s["operationName"] == "gateway.request":
            s["references"] = [{"refType": "CHILD_OF", "traceID": tid(i), "spanID": "%016x" % (i + 1)}]
    return t


def add_engine(t, prompt, completion, drop=None):
    up = [s for s in t["spans"] if s["operationName"] == "gateway.upstream"][0]
    tags = [tag("span.kind", "server"), tag("gen_ai.latency.time_in_queue", 0.002),
            tag("gen_ai.latency.time_in_model_prefill", 0.011), tag("gen_ai.latency.time_in_model_decode", 0.020),
            tag("gen_ai.latency.time_to_first_token", 0.014), tag("gen_ai.latency.e2e", 0.034),
            tag("gen_ai.usage.prompt_tokens", prompt), tag("gen_ai.usage.completion_tokens", completion)]
    tags = [x for x in tags if x["key"] != drop]
    t["processes"]["p9"] = {"serviceName": "vllm", "tags": []}
    t["spans"].append({"traceID": t["traceID"], "spanID": "e%015x" % 7, "operationName": "llm_request",
                       "references": [{"refType": "CHILD_OF", "traceID": t["traceID"], "spanID": up["spanID"]}],
                       "startTime": up["startTime"] + 500, "duration": up["duration"] - 1000, "tags": tags,
                       "processID": "p9"})


def billing_trace(server_parent=None):
    tr = "f" * 32
    return {"traceID": tr, "processes": {"p1": {"serviceName": "billing"}, "p2": {"serviceName": "control-api"}},
            "spans": [
                {"traceID": tr, "spanID": "a" * 16, "operationName": "BATCH billing-rate", "references": [],
                 "startTime": 1, "duration": 100, "tags": [tag("span.kind", "internal")], "processID": "p1"},
                {"traceID": tr, "spanID": "b" * 16, "operationName": "gpuaas.controlapi.v1.UsageService/StreamUsage",
                 "references": [{"refType": "CHILD_OF", "traceID": tr, "spanID": "a" * 16}], "startTime": 2,
                 "duration": 50, "tags": [tag("span.kind", "client"), tag("rpc.system", "grpc")], "processID": "p1"},
                {"traceID": tr, "spanID": "c" * 16, "operationName": "gpuaas.controlapi.v1.UsageService/StreamUsage",
                 "references": [{"refType": "CHILD_OF", "traceID": tr, "spanID": server_parent or "b" * 16}],
                 "startTime": 3, "duration": 40, "tags": [tag("span.kind", "server"), tag("rpc.system", "grpc")],
                 "processID": "p2"},
                {"traceID": tr, "spanID": "d" * 16, "operationName": "SELECT control_api.usage_ledger",
                 "references": [{"refType": "CHILD_OF", "traceID": tr, "spanID": "c" * 16}], "startTime": 4,
                 "duration": 10, "tags": [tag("span.kind", "client"), tag("db.system", "postgresql")], "processID": "p2"},
            ]}


class Judge(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp(prefix="judge-trace-", dir=os.environ.get("TMPDIR"))
        self.engine = "vllm"

    def tearDown(self):
        shutil.rmtree(self.d)

    def build(self, engine="vllm", traces=None, billing=None, rows=None, limit=2):
        raw = os.path.join(self.d, "client-raw", "out")
        os.makedirs(raw)
        os.makedirs(os.path.join(self.d, "jaeger"))
        with open(os.path.join(self.d, "settings.json"), "w") as f:
            json.dump({"n": N, "request_id_prefix": PREFIX, "trace_prefix": TRACE, "engine": engine,
                       "billing_trace_limit": limit}, f)
        with open(os.path.join(raw, "trace.0"), "w") as f:
            for i in range(N):
                f.write("%d %s\n" % (i, tid(i)))
        for i in range(N):
            with open(os.path.join(raw, "%d.body" % i), "w") as f:
                f.write('data: {"choices":[]}\n\ndata: {"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}\n\n'
                        'data: [DONE]\n' % (10 + i, 64))
        for i in range(N):
            t = gateway_trace(i)
            if engine == "vllm":
                add_engine(t, 10 + i, 64)
            if traces:
                t = traces(i, t)
            if t is not None:
                with open(os.path.join(self.d, "jaeger", tid(i) + ".json"), "w") as f:
                    json.dump({"data": [t]}, f)
        with open(os.path.join(self.d, "jaeger-billing.json"), "w") as f:
            json.dump({"data": [billing if billing is not None else billing_trace()]}, f)
        r = [{"request_id": "%s-%d" % (PREFIX, i), "trace_id": tid(i)} for i in range(N)]
        if rows:
            r = rows(r)
        with open(os.path.join(self.d, "control-api-ledger.json"), "w") as f:
            json.dump(r, f)
        return judge_trace.judge(self.d)

    def test_a_complete_run_passes_and_breaks_latency_down(self):
        r = self.build()
        self.assertTrue(r["pass"], r["reasons"])
        self.assertEqual(r["breakdown_ms"]["engine_prefill_ms"]["n"], N)
        self.assertEqual(r["breakdown_ms"]["engine_prefill_ms"]["p50"], 11.0)
        self.assertEqual(r["checks"]["T1"]["ok"], N)

    def test_a_trace_jaeger_never_returned_fails_t1(self):
        r = self.build(traces=lambda i, t: None if i == 2 else t)
        self.assertFalse(r["pass"])
        self.assertIn("T1: 1 of 4", " ".join(r["reasons"]))

    def test_a_gateway_that_started_its_own_root_fails_t1(self):
        def reroot(i, t):
            for s in t["spans"]:
                if s["operationName"] == "gateway.request":
                    s["references"] = [{"refType": "CHILD_OF", "traceID": t["traceID"], "spanID": "9" * 16}]
            return t
        r = self.build(traces=reroot)
        self.assertIn("T1: 4 of 4", " ".join(r["reasons"]))

    def test_an_engine_span_without_its_prefill_fails_t2(self):
        def strip(i, t):
            for s in t["spans"]:
                if s["operationName"] == "llm_request" and i == 1:
                    s["tags"] = [x for x in s["tags"] if x["key"] != "gen_ai.latency.time_in_model_prefill"]
            return t
        r = self.build(traces=strip)
        self.assertIn("T2: 1 of 4", " ".join(r["reasons"]))

    def test_engine_tokens_that_differ_from_the_clients_fail_t2(self):
        def miscount(i, t):
            for s in t["spans"]:
                if s["operationName"] == "llm_request" and i == 0:
                    for x in s["tags"]:
                        if x["key"] == "gen_ai.usage.completion_tokens":
                            x["value"] = 63
            return t
        r = self.build(traces=miscount)
        self.assertIn("T2: 1 of 4", " ".join(r["reasons"]))

    def test_an_engine_span_not_under_the_gateway_fails_t2(self):
        def orphan(i, t):
            for s in t["spans"]:
                if s["operationName"] == "llm_request":
                    s["references"] = []
            return t
        r = self.build(traces=orphan)
        self.assertIn("T2: 4 of 4", " ".join(r["reasons"]))

    def test_a_control_api_span_not_under_billings_call_fails_t3(self):
        r = self.build(billing=billing_trace(server_parent="a" * 16))
        self.assertIn("T3:", " ".join(r["reasons"]))

    def test_no_billing_trace_fails_t3(self):
        r = self.build(billing={"traceID": "e" * 32, "processes": {}, "spans": []})
        self.assertIn("T3:", " ".join(r["reasons"]))

    def test_billing_traces_that_reach_the_limit_fail_t3(self):
        r = self.build(limit=1)
        self.assertEqual(len(r["checks"]["T3"]["crossings"]), 1)
        self.assertIn("at a limit of 1", " ".join(r["reasons"]))

    def test_billing_traces_asked_with_an_unknown_limit_fail_t3(self):
        r = self.build(limit=None)
        self.assertIn("does not say what limit", " ".join(r["reasons"]))

    def test_a_stored_row_without_its_trace_id_fails_t4(self):
        def blank(rows):
            rows[3]["trace_id"] = ""
            return rows
        r = self.build(rows=blank)
        self.assertIn("T4: 1 of 4", " ".join(r["reasons"]))

    def test_no_stored_row_fails_t4(self):
        r = self.build(rows=lambda rows: [])
        self.assertIn("T4: the control API stored no row", " ".join(r["reasons"]))

    def test_the_stub_rehearsal_passes_without_engine_spans_and_says_t2_did_not_run(self):
        r = self.build(engine="stub")
        self.assertTrue(r["pass"], r["reasons"])
        self.assertIn("not_run", r["checks"]["T2"])
        self.assertIsNone(r["breakdown_ms"]["engine_prefill_ms"])

    def test_a_vllm_run_with_no_engine_spans_fails_rather_than_skipping_t2(self):
        def drop(i, t):
            t["spans"] = [s for s in t["spans"] if s["operationName"] != "llm_request"]
            return t
        r = self.build(traces=drop)
        self.assertIn("T2: 4 of 4", " ".join(r["reasons"]))


if __name__ == "__main__":
    unittest.main()
