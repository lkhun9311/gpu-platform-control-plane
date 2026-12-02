"""Start and stop the #719 kit's engine groups: vLLM 0.34.0 on the GPUs, or the fake engine in the offline rehearsal.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md ("Arms", "Apparatus").
Every engine runs the same flags except --kv-transfer-config, and every flag is read back from its log.
"""

import http.client
import json
import os
import signal
import subprocess
import sys
import time

BASE_PORT = 8100
SIDE_CHANNEL_BASE = 5600
# The v0.27.1-a10g profile's settings as the A10G contract records them, with --max-model-len 8192 for W2 (4,352 needed).
FLAGS = ["--dtype", "half", "--max-model-len", "8192", "--max-num-seqs", "64", "--gpu-memory-utilization", "0.90",
         "--no-enable-prefix-caching", "--max-num-batched-tokens", "512", "--scheduling-policy", "priority",
         "--no-async-scheduling", "--block-size", "16", "--served-model-name", "kit"]

# The groups, by GPU index; a role is agg, producer or consumer.
GROUPS = {
    "AGG": [("agg", 0), ("agg", 1), ("agg", 2), ("agg", 3)],
    "PD11": [("producer", 0), ("consumer", 1)],
    "PD31": [("producer", 0), ("producer", 1), ("producer", 2), ("consumer", 3)],
}


def kv_config(role, buffer_device):
    if role == "agg":
        return None
    return json.dumps({"kv_connector": "NixlConnector", "kv_role": "kv_producer" if role == "producer" else "kv_consumer",
                       "kv_load_failure_policy": "fail", "kv_buffer_device": buffer_device})


def health(hostport, timeout=2.0):
    host, port = hostport.rsplit(":", 1)
    try:
        c = http.client.HTTPConnection(host, int(port), timeout=timeout)
        c.request("GET", "/health")
        ok = c.getresponse().status == 200
        c.close()
        return ok
    except OSError:
        return False


class Group:
    """One engine group's processes; stop() always runs, so a failed start never leaves an engine holding a GPU."""

    def __init__(self, name, out_dir, mode, buffer_device="cuda", venv=None, model_dir=None, fake=None, fake_args=None):
        self.name, self.out_dir, self.mode, self.buffer_device = name, out_dir, mode, buffer_device
        self.venv, self.model_dir, self.fake, self.fake_args = venv, model_dir, fake, fake_args or {}
        self.engines = []

    def cmd(self, role, gpu, port):
        if self.mode == "offline":
            c = [sys.executable, "-I", self.fake, "--port", str(port), "--role", role]
            extra = self.fake_args.get(role, [])
            return c + list(extra), dict(os.environ)
        c = [os.path.join(self.venv, "bin", "vllm"), "serve", self.model_dir, "--host", "127.0.0.1", "--port", str(port)] + FLAGS
        kv = kv_config(role, self.buffer_device)
        if kv:
            c += ["--kv-transfer-config", kv]
        env = dict(os.environ, CUDA_VISIBLE_DEVICES=str(gpu), VLLM_NIXL_SIDE_CHANNEL_PORT=str(SIDE_CHANNEL_BASE + gpu),
                   UCX_PROTO_INFO="y", HF_HUB_OFFLINE="1")
        # Each engine on its own eight cores, so the proxy and the sender (cores 32 to 47) never compete with an engine.
        return ["taskset", "-c", f"{8 * gpu}-{8 * gpu + 7}"] + c, env

    def start(self, timeout_s):
        t0 = time.time()
        for role, gpu in GROUPS[self.name]:
            port = BASE_PORT + gpu
            log = open(os.path.join(self.out_dir, f"engine-{self.name}-{role}-gpu{gpu}.log"), "a")
            c, env = self.cmd(role, gpu, port)
            p = subprocess.Popen(c, stdout=log, stderr=subprocess.STDOUT, env=env, start_new_session=True)
            self.engines.append({"role": role, "gpu": gpu, "hostport": f"127.0.0.1:{port}", "proc": p, "log": log.name,
                                 "cmd": c})
        pending = {e["hostport"] for e in self.engines}
        while pending and time.time() - t0 < timeout_s:
            for e in self.engines:
                if e["proc"].poll() is not None:
                    return {"ok": False, "why": f"{e['role']} on GPU {e['gpu']} exited {e['proc'].returncode}",
                            "start_s": time.time() - t0}
                if e["hostport"] in pending and health(e["hostport"]):
                    pending.discard(e["hostport"])
            time.sleep(1.0)
        if pending:
            return {"ok": False, "why": f"not healthy within {timeout_s} s: {sorted(pending)}", "start_s": time.time() - t0}
        return {"ok": True, "start_s": time.time() - t0, "cmds": [e["cmd"] for e in self.engines]}

    def hostports(self, role=None):
        return [e["hostport"] for e in self.engines if role is None or e["role"] == role]

    def by_name(self):
        return {f"{e['role']}-gpu{e['gpu']}": e["hostport"] for e in self.engines}

    def stop(self):
        for e in self.engines:
            if e["proc"].poll() is None:
                try:
                    os.killpg(e["proc"].pid, signal.SIGTERM)
                except ProcessLookupError:
                    pass
        deadline = time.time() + 60
        for e in self.engines:
            try:
                e["proc"].wait(max(1.0, deadline - time.time()))
            except subprocess.TimeoutExpired:
                os.killpg(e["proc"].pid, signal.SIGKILL)
                e["proc"].wait(10)
        self.engines = []


def log_facts(path):
    """What an engine's log says about the KV layout and the UCX transport, recorded per engine and never inferred."""
    facts = {"kv_layout_lines": [], "ucx_lines": []}
    try:
        with open(path, errors="replace") as f:
            for ln in f:
                # vLLM 0.34.0's NIXL worker logs "Detected kv cache layout %s" (nixl/base_worker.py), in lower case.
                if "kv cache layout" in ln.lower():
                    facts["kv_layout_lines"].append(ln.strip()[:300])
                if "ucp_" in ln or "UCX" in ln or "cuda_ipc" in ln or "cuda_copy" in ln:
                    if len(facts["ucx_lines"]) < 40:
                        facts["ucx_lines"].append(ln.strip()[:300])
    except OSError:
        pass
    return facts
