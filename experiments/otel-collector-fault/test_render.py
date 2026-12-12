"""Exercises the load script's offline vLLM renderer and breaks every registered property."""

import copy
import os
import re
import subprocess
import tempfile
import unittest

import yaml


HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
SCRIPT = os.path.join(ROOT, "hack", "otel-load-kind.sh")
REFERENCE = os.path.join(ROOT, "hack", "eks-serve", "observe-study", "engine.yaml")


class VllmRenderTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.render_dir = tempfile.TemporaryDirectory()
        env = dict(os.environ, ENGINE="vllm")
        subprocess.run(["bash", SCRIPT, "--render-vllm", cls.render_dir.name], check=True, env=env)
        with open(os.path.join(cls.render_dir.name, "manifests.yaml")) as f:
            cls.docs = list(yaml.safe_load_all(f))
        with open(os.path.join(cls.render_dir.name, "run.sh")) as f:
            cls.client = f.read()
        with open(REFERENCE) as f:
            cls.reference = yaml.safe_load(f)
        with open(SCRIPT) as f:
            source = f.read()
        cls.declared_image = re.search(r"^VLLM_IMAGE=(\S+)$", source, re.MULTILINE).group(1)

    @classmethod
    def tearDownClass(cls):
        cls.render_dir.cleanup()

    def assert_registered_render(self, docs, client):
        by_kind = {doc["kind"]: doc for doc in docs}
        quota = by_kind["GPUQuotaPolicy"]["spec"]
        engine = by_kind["InferenceDeployment"]["spec"]
        self.assertRegex(engine["image"], r"@sha256:[0-9a-f]{64}$")
        self.assertEqual(engine["image"], self.declared_image)
        self.assertEqual(engine["image"], self.reference["spec"]["image"])
        self.assertEqual((quota["gpuClass"], quota["limits"]["gpuCount"]), ("a10g", 1))
        self.assertEqual((engine["gpuClass"], engine["gpuCount"]), ("a10g", 1))
        self.assertEqual(engine["port"], 8000)
        self.assertEqual(engine["engine"]["vllm"]["profile"], "v0.27.1-a10g")
        self.assertRegex(engine["engine"]["vllm"]["modelRevision"], r"^[0-9a-f]{40}$")
        self.assertIn(r'\"max_tokens\":16', client)
        self.assertNotIn("MAXTOK", client)

    def test_registered_render(self):
        self.assert_registered_render(self.docs, self.client)

    def test_each_render_assertion_rejects_a_mutation(self):
        mutations = {}

        def tagged(docs, client):
            docs[1]["spec"]["image"] = "vllm/vllm-openai:v0.11.0"
            return docs, client
        mutations["digest"] = tagged

        def two_gpus(docs, client):
            docs[0]["spec"]["limits"]["gpuCount"] = 2
            docs[1]["spec"]["gpuCount"] = 2
            return docs, client
        mutations["gpu"] = two_gpus

        def wrong_port(docs, client):
            docs[1]["spec"]["port"] = 8080
            return docs, client
        mutations["port"] = wrong_port

        def no_startup_profile(docs, client):
            del docs[1]["spec"]["engine"]["vllm"]["profile"]
            return docs, client
        mutations["startup"] = no_startup_profile

        def placeholder(docs, client):
            return docs, client.replace(r'\"max_tokens\":16', "MAXTOK")
        mutations["max_tokens"] = placeholder

        for name, mutate in mutations.items():
            with self.subTest(name=name):
                docs, client = mutate(copy.deepcopy(self.docs), self.client)
                with self.assertRaises((AssertionError, KeyError)):
                    self.assert_registered_render(docs, client)


if __name__ == "__main__":
    unittest.main()
