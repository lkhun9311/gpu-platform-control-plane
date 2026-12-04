#!/usr/bin/env python3
"""Offline tests of the diagnostics card the Open WebUI filter renders; Open WebUI and pydantic are not needed.

  python3 -I hack/eks-serve/gpu-case/test_owui_filter.py
"""
import importlib.util
import os
import sys
import types
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))


def load_filter():
    # The filter imports pydantic only for its valves, so a stand-in lets the card be tested where pydantic is absent.
    if "pydantic" not in sys.modules:
        stub = types.ModuleType("pydantic")
        stub.BaseModel = object
        stub.Field = lambda default=None, **_: default
        sys.modules["pydantic"] = stub
    spec = importlib.util.spec_from_file_location("owui_filter", os.path.join(HERE, "owui", "gateway_diagnostics_filter.py"))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


F = load_filter()
ENTRY = {"tenant": "team-a", "backend": "prefix-route/qwen-b", "routingPolicy": "PrefixAffinity", "routingReason": "prefix_match",
         "firstContentMs": 182.4, "admissionWaitMs": 0.011, "status": 200, "traceId": "4bf92f3577b34da6a3ce929d0e0e4736"}


class Card(unittest.TestCase):
    def test_plain_labels_and_units(self):
        card = F.render_card(ENTRY, 246, "http://traces.example/trace/{trace_id}")
        for label in ("Gateway diagnostics", "Tenant", "Replica", "Routing", "Gateway first content", "Admission wait", "Output tokens", "View trace"):
            self.assertIn(label, card)
        self.assertIn("182 ms", card)
        self.assertIn("`qwen-b`", card)
        self.assertIn("http://traces.example/trace/4bf92f3577b34da6a3ce929d0e0e4736", card)

    def test_never_ttft(self):
        for e in (ENTRY, dict(ENTRY, firstContentMs=None, traceId="")):
            self.assertNotIn("ttft", F.render_card(e).lower())

    def test_unreached_stage_is_not_zero(self):
        card = F.render_card(dict(ENTRY, firstContentMs=None))
        self.assertIn("not reached", card)
        self.assertNotIn("| 0 ms", card)

    def test_inlet_tags_the_gateway_field_and_leaves_user_alone(self):
        body = {"model": "team-a.m", "user": "end-user"}
        out = F.Filter.inlet(F.Filter.__new__(F.Filter), body, {"message_id": "abc"})
        self.assertEqual(out["gpuaas_correlation_id"], "owui-abc")
        self.assertEqual(out["user"], "end-user")

    def test_card_reaches_the_structured_output_the_screen_renders(self):
        msg = {"content": "hi", "output": [{"type": "message", "content": [{"type": "output_text", "text": "hi"}]}]}
        F.append_to_output(msg, "CARD")
        self.assertEqual(msg["output"][0]["content"][0]["text"], "hi\nCARD")
        plain = {"content": "hi"}
        F.append_to_output(plain, "CARD")
        self.assertNotIn("output", plain)

    def test_tenant_keys(self):
        self.assertEqual(F.tenant_keys("team-a=k1; team-b=k2;bad"), {"team-a": "k1", "team-b": "k2"})


if __name__ == "__main__":
    unittest.main()
