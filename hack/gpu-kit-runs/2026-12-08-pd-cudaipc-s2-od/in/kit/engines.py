"""Start and stop the #719 kit's engine groups: vLLM 0.34.0 on the GPUs, or the fake engine in the offline rehearsal.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md ("Arms", "Apparatus").
Every engine runs the same flags except --kv-transfer-config, and every flag is read back from its log.
"""

import http.client
import json
import os
import re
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


def visible_devices(role, gpu, n=4):
    """CUDA_VISIBLE_DEVICES for one engine: its own GPU alone for agg, every GPU with its own first for producer and consumer.
    The engine still runs on its own GPU, which is device 0 inside the process either way.
    A P/D engine also sees its peers, because cuda_ipc maps the peer's memory and cannot reach a GPU the process cannot see.
    """
    if role == "agg":
        return str(gpu)
    return ",".join(str(i) for i in [gpu] + [j for j in range(n) if j != gpu])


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
        env = dict(os.environ, CUDA_VISIBLE_DEVICES=visible_devices(role, gpu),
                   VLLM_NIXL_SIDE_CHANNEL_PORT=str(SIDE_CHANNEL_BASE + gpu), UCX_PROTO_INFO="y", HF_HUB_OFFLINE="1")
        if role != "agg":
            # UCX 1.23 turns cuda_ipc reads off when NVML reports no NVLink, and NIXL's KV pull is a read.
            env["UCX_CUDA_IPC_ENABLE_GET_ZCOPY"] = "y"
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

    def logs(self, role):
        return [e["log"] for e in self.engines if e["role"] == role]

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


# One line of a UCX log: its "[time] [host:pid :thread]" prefix, then the text.
# Every line of one UCX_PROTO_INFO table carries the same prefix, so a table is the lines sharing one.
UCX_LINE = re.compile(r"^(\[\d+\.\d+\] \[[^\]]+\])\s+(.*)$")
# One data row of a protocol table: a size range, a description and the transport ("Config") column.
# UCX prints a range with unit suffixes such as 1K..inf or 8K..64K, so the range is digits followed by any letters.
UCX_ROW = re.compile(r"^\|\s*(\d[0-9A-Za-z]*(?:\.\.(?:\d[0-9A-Za-z]*|inf))?)\s*\|\s*([^|]*?)\s*\|\s*([^|]*?)\s*\|$")


def gpu_read_tables(path):
    """Every UCX protocol table in one engine log for a read from GPU memory into GPU memory, with its transports."""
    groups = {}
    with open(path, errors="replace") as f:
        for ln in f:
            m = UCX_LINE.match(ln.rstrip("\n"))
            if m:
                groups.setdefault(m.group(1), []).append(m.group(2).strip())
    tables = []
    for key, lines in groups.items():
        titles = [t for t in lines if "remote memory read by ucp_get" in t and "into cuda" in t and "from cuda" in t]
        if not titles:
            continue
        rows, unparsed = [], []
        for t in lines:
            # A whole one-cell line is a title and the Range line is the header; any other line in cells must parse as a row.
            # Such a line that does not parse, a row cut by another process's output included, makes its table unverified.
            title = t.count("|") == 2 and t.endswith("|")
            if not t.startswith("|") or title or t.strip("| ").startswith("Range "):
                continue
            r = UCX_ROW.match(t)
            if r:
                rows.append({"range": r.group(1), "how": r.group(2), "transport": r.group(3)})
            else:
                unparsed.append(t)
        tables.append({"at": key, "title": titles[0].strip("| "), "rows": rows, "unparsed": unparsed})
    return tables


def transport_guard(path):
    """CUDA_IPC only when the log has at least one GPU-to-GPU read table and every row of every such table is cuda_ipc.
    NOT CUDA_IPC names a parsed row over another transport; UNVERIFIED a table with no row or a row that did not parse.
    Every word but CUDA_IPC refuses, and only NOT CUDA_IPC says which transport the reads took.
    """
    try:
        tables = gpu_read_tables(path)
    except OSError as e:
        return {"word": "NO LOG", "log": path, "why": str(e), "tables": []}
    if not tables:
        return {"word": "NO GPU READ TABLE", "log": path, "tables": []}
    seen = sorted({r["transport"] for t in tables for r in t["rows"]})
    if any(not ("cuda_ipc" in r["transport"] and "tcp" not in r["transport"]) for t in tables for r in t["rows"]):
        word = "NOT CUDA_IPC"
    elif any(not t["rows"] or t["unparsed"] for t in tables):
        word = "UNVERIFIED"
    else:
        word = "CUDA_IPC"
    return {"word": word, "log": path, "transports": seen, "tables": tables}
