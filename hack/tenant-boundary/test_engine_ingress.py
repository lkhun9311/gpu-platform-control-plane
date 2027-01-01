#!/usr/bin/env python3
import json
import os
import subprocess
import sys
import unittest

import engine_ingress

HERE = os.path.dirname(os.path.abspath(__file__))


def policy(name, selector, types=("Ingress",)):
    return {"metadata": {"name": name}, "spec": {"podSelector": selector, "policyTypes": list(types)}}


ENGINES = {"matchLabels": engine_ingress.ENGINE}
NOT_ENGINES = {"matchExpressions": [{"key": "app.kubernetes.io/name", "operator": "NotIn", "values": ["inferencedeployment", "endpoint-picker"]}]}


class EngineIngress(unittest.TestCase):
    def test_every_policy_that_selects_an_engine_for_ingress_is_named(self):
        got = engine_ingress.isolating([
            policy("default-deny", {}, ("Ingress", "Egress")),
            policy("allow-dns", {}, ("Egress",)),
            policy("allow-engine-egress", ENGINES, ("Egress",)),
            policy("allow-gateway-to-engines", ENGINES),
            policy("allow-gateway-to-pickers", {"matchLabels": {"app.kubernetes.io/name": "endpoint-picker"}}),
            policy("allow-picker-to-engines", ENGINES),
            policy("allow-same-namespace", NOT_ENGINES, ("Ingress", "Egress")),
            {"metadata": {"name": "no-types"}, "spec": {"podSelector": {}}},
        ])
        self.assertEqual(got, ["default-deny", "allow-gateway-to-engines", "allow-picker-to-engines", "no-types"])

    def test_each_operator_of_a_selector_is_read(self):
        def one(op, values=()):
            return engine_ingress.selects({"matchExpressions": [{"key": "app.kubernetes.io/name", "operator": op, "values": list(values)}]}, engine_ingress.ENGINE)

        self.assertTrue(one("In", ["inferencedeployment"]))
        self.assertFalse(one("In", ["other"]))
        self.assertFalse(one("NotIn", ["inferencedeployment"]))
        self.assertTrue(one("Exists"))
        self.assertFalse(one("DoesNotExist"))
        self.assertFalse(engine_ingress.selects({"matchLabels": {"tier": "x"}}, engine_ingress.ENGINE))

    def test_no_such_policy_is_an_error(self):
        r = subprocess.run([sys.executable, "-I", os.path.join(HERE, "engine_ingress.py")], input=json.dumps({"items": []}), capture_output=True, text=True, check=False)
        self.assertEqual(r.returncode, 1)
        self.assertIn("nothing to remove", r.stderr)


if __name__ == "__main__":
    unittest.main()
