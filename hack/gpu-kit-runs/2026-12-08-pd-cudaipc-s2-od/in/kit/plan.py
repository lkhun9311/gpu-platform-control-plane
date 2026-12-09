"""The #719 P/D kit's sessions: the pilot and the three main seeds, as the design's "Cells, time and cost" lays them out.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md.
  python plan.py --stage pilot --out DIR --mode gpu --venv V --model-dir M --budget-s S
  python plan.py --stage main --seed 1 --registration registration.json --out DIR --mode gpu ...
The offline mode runs the same code against test/fake_engine.py with shorter windows; its numbers are never results.
"""

import argparse
import glob
import json
import os
import random
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import analysis  # noqa: E402
import engines  # noqa: E402
import metrics  # noqa: E402
import sender  # noqa: E402
import workloads  # noqa: E402

PROXY_PORT = 8000
TIMEOUT_S = 30.0
ORDER = {1: ("AGG", "PD11", "PD31"), 2: ("PD11", "PD31", "AGG"), 3: ("PD31", "AGG", "PD11")}


class Session:
    def __init__(self, a):
        self.a = a
        self.out = a.out
        self.t0 = time.time()
        self.py = sys.executable if a.mode == "offline" else os.path.join(a.venv, "bin", "python")
        os.makedirs(os.path.join(self.out, "cells"), exist_ok=True)
        self.log_f = open(os.path.join(self.out, "plan.log"), "a", buffering=1)
        self.record = {"stage": a.stage, "mode": a.mode, "seed": a.seed, "started": self.t0, "steps": []}
        self.smi = None
        # Every started group, so an exception anywhere still releases the GPUs and ports (Group.stop is idempotent).
        self.live = []
        if a.mode == "gpu":
            # GPU utilization, memory and PCIe throughput at 1 Hz for the whole session, as the design's apparatus lists.
            # dmon's t group is PCIe rx and tx in MB/s, the only per-second bus figure nvidia-smi gives.
            self.smi = subprocess.Popen(["nvidia-smi", "dmon", "-s", "umt", "-d", "1", "-o", "T"],
                                        stdout=open(os.path.join(self.out, "nvidia-smi-dmon.txt"), "a"),
                                        stderr=subprocess.STDOUT)
        if a.mode == "offline":
            # Shorter windows so the rehearsal finishes in minutes; the 150-arrival rule is kept, so p99s still exist.
            workloads.MIN_WINDOW_S = a.offline_window_s
            workloads.WARMUP_S = 2.0

    def log(self, msg):
        line = f"{time.time() - self.t0:8.1f}s {msg}"
        print(line, flush=True)
        self.log_f.write(line + "\n")

    def left(self):
        return self.a.budget_s - (time.time() - self.t0)

    def group(self, name, buffer_device="cuda"):
        fa = {}
        if self.a.mode == "offline":
            for role in ("agg", "producer", "consumer"):
                fa[role] = ["--prefill-tok-s", str(self.a.fake_prefill_tok_s), "--itl-ms", "2"]
            for spec in self.a.fault or []:
                role, f = spec.split(":")
                fa[role] = fa[role] + ["--faults", f]
        g = engines.Group(name, self.out, self.a.mode, buffer_device, self.a.venv, self.a.model_dir, self.a.fake, fa)
        r = g.start(300 if self.a.mode == "gpu" else 30)
        self.record["steps"].append({"step": f"start {name} {buffer_device}", **{k: v for k, v in r.items() if k != "cmds"}})
        self.log(f"start {name} ({buffer_device}): {r['ok']} in {r['start_s']:.1f} s {r.get('why', '')}")
        if not r["ok"]:
            g.stop()
            return None
        self.live.append(g)
        return g

    # ------------------------------------------------------------ the proxy

    def proxy(self, tag, **kw):
        logp = os.path.join(self.out, "proxy", f"{tag}.jsonl")
        os.makedirs(os.path.dirname(logp), exist_ok=True)
        c = [self.py, "-I", os.path.join(HERE, "proxy.py"), "--port", str(PROXY_PORT), "--log", logp]
        for k, v in kw.items():
            c += [f"--{k}", v]
        if self.a.mode == "gpu":
            c = ["taskset", "-c", "32-35"] + c
        p = subprocess.Popen(c, stdout=open(logp + ".out", "a"), stderr=subprocess.STDOUT)
        for _ in range(100):
            if engines.health(f"127.0.0.1:{PROXY_PORT}"):
                return p, logp
            time.sleep(0.1)
        p.kill()
        raise RuntimeError("proxy did not come up")

    @staticmethod
    def stop_proxy(p):
        p.terminate()
        try:
            p.wait(10)
        except subprocess.TimeoutExpired:
            p.kill()

    @staticmethod
    def read_jsonl(path):
        out = []
        if os.path.exists(path):
            with open(path) as f:
                for ln in f:
                    out.append(json.loads(ln))
        return out

    def snaps(self, g):
        return {k: metrics.snapshot(metrics.scrape(hp)) for k, hp in g.by_name().items()}

    def drained(self, g, wait_s=30):
        """True only when every engine answered with both gauges present and zero; a missing gauge is unknown, not idle."""
        t = time.time()
        while time.time() - t < wait_s:
            ok = True
            for hp in g.hostports():
                try:
                    gg = metrics.gauges(metrics.scrape(hp))
                except OSError:
                    ok = False
                    break
                if gg["running"] is None or gg["waiting"] is None or gg["running"] + gg["waiting"] != 0:
                    ok = False
                    break
            if ok:
                return True
            time.sleep(1)
        return False

    def proxy_args(self, g, arm, producers=None):
        if arm.startswith("AGG"):
            n = int(arm[3:]) if arm[3:] else 1
            return {"mode": "agg", "backends": ",".join(g.hostports("agg")[:n])}
        return {"mode": "pd", "producers": ",".join(producers or g.hostports("producer")),
                "consumer": g.hostports("consumer")[0]}

    # ------------------------------------------------------------ the measurements

    def sequential(self, g, tag, arm, reqs, stream=True, token_ids=False, producers=None):
        before = self.snaps(g)
        p, logp = self.proxy(tag, **self.proxy_args(g, arm, producers))
        try:
            rows = sender.sequential("127.0.0.1", PROXY_PORT, reqs, TIMEOUT_S, stream=stream, token_ids=token_ids)
        finally:
            self.stop_proxy(p)
        after = self.snaps(g)
        deltas = {k: metrics.delta(before[k], after[k]) for k in after}
        return rows, deltas, self.read_jsonl(logp)

    def idle_probe(self, g, arm, tag):
        rows, deltas, _ = self.sequential(g, f"probe-{tag}", arm, workloads.probe_prompts(tag))
        ok = [r for r in rows if analysis.completed(r, 4096, workloads.PROBE_OUTPUT) and analysis.ttft(r) is not None]
        t = [analysis.ttft(r) for r in ok]
        # R2 admits a session only with all 20 probe requests contract-valid and timed, in both arms.
        valid = len(ok) == workloads.PROBE_PROMPTS
        res = {"arm": arm, "n": len(t), "valid": valid, "ttft_p50_s": analysis.median(t) if valid else None, "ttfts": t,
               "errors": [r.get("error") for r in rows if r.get("error")]}
        self.save(f"probe-{tag}", {"summary": res, "rows": rows, "deltas": deltas})
        self.log(f"idle probe {arm}: TTFT p50 {res['ttft_p50_s']} n={res['n']}")
        return res

    def gate(self, g, name, refs):
        per = []
        for prod in g.hostports("producer"):
            rows, deltas, recs = self.sequential(g, f"gate-{name}-{prod.split(':')[1]}", "PD", workloads.gate_prompts(),
                                                 stream=False, token_ids=True, producers=[prod])
            w, facts = analysis.gate_word(rows, refs, deltas, prod, len(rows))
            per.append((w, facts))
            self.save(f"gate-{name}-{prod.split(':')[1]}", {"word": w, "facts": facts, "rows": rows, "deltas": deltas,
                                                             "proxy": recs})
        word = analysis.gate_group(per)
        self.log(f"gate {name}: {word} {[w for w, _ in per]}")
        return word, [f for _, f in per]

    def transport_guard(self, g, wait_s=15):
        """The consumer log's verdict on the GPU-to-GPU read transport, after the gate's transfers.
        UCX prints a protocol table when it first uses it, so the log is read again for a short while until one appears.
        """
        log = g.logs("consumer")[0]
        t = time.time()
        while True:
            guard = engines.transport_guard(log)
            if guard["word"] != "NO GPU READ TABLE" or time.time() - t > wait_s:
                break
            time.sleep(1)
        guard["peer_access"] = peer_access(self.py) if self.a.mode == "gpu" else None
        self.save(f"transport-guard-{g.name}", guard)
        self.log(f"transport guard {g.name}: {guard['word']} {guard.get('transports', [])}")
        return guard

    def cell(self, g, arm, block, rate, seed):
        """One W2 cell; the snapshot interval is kept so a byte delta is divided by the time it was counted over."""
        mode = "agg" if arm.startswith("AGG") else "pd"
        sched = workloads.cell(rate, seed, f"W2{block}")
        cid = f"{arm}-r{rate:g}-s{seed}"
        drain_ok = self.drained(g)
        before = self.snaps(g)
        t_before = time.time()
        p, logp = self.proxy(cid, **self.proxy_args(g, arm))
        sp = os.path.join(self.out, "cells", f"{cid}.samples.jsonl")
        sm = metrics.Sampler(g.by_name(), sp).start()
        try:
            res = sender.run("127.0.0.1", PROXY_PORT, sched["requests"], TIMEOUT_S)
        finally:
            sm.stop()
            self.stop_proxy(p)
        after = self.snaps(g)
        t_after = time.time()
        for r in res["rows"]:
            r.pop("token_ids", None)
        cell = {"id": cid, "arm": arm, "block": block, "mode": mode, "rate": rate, "seed": seed,
                "gpus": 2 if block == "A" else 4, "warmup_s": sched["warmup_s"], "window_s": sched["window_s"],
                "schedule_hash": sched["schedule_hash"], "origin_abs": res["origin_abs"], "drain_ok": drain_ok,
                "snap_interval_s": t_after - t_before, "rows": res["rows"], "proxy": self.read_jsonl(logp),
                "deltas": {k: metrics.delta(before[k], after[k]) for k in after}}
        cell["summary"] = analysis.summarize_cell(cell, slo=self.slo)
        self.save(f"cells/{cid}", cell)
        s = cell["summary"]
        self.log(f"cell {cid}: stable={s['stable']} valid={s['valid']} completed {s['completed']}/{s['sent']} "
                 f"ttft_p99={s['ttft_p99']} gap_p99={s['worst_gap_p99']} {s['invalid_because']}")
        return cell

    def save(self, name, obj):
        path = os.path.join(self.out, name + ".json")
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            json.dump(metrics.jsonable(obj), f, allow_nan=False)

    def setup_s(self):
        """The setup run.sh measured on this instance (its status line), or the design's 300 s bound if larger or absent."""
        try:
            for ln in open(os.path.join(self.out, "status.txt")):
                if ln.startswith("setup_s="):
                    return max(300.0, float(ln.split("=")[1]))
        except OSError:
            pass
        return 300.0

    def bound(self, rate):
        return 15 + workloads.WARMUP_S + workloads.window_s(rate) + TIMEOUT_S

    # ------------------------------------------------------------ the stages

    def pilot(self):
        rec = self.record
        self.slo = None
        rec["topology"] = topology(self.out) if self.a.mode == "gpu" else "offline"
        g = self.group("AGG")
        if g is None:
            return self.end("AGG group did not start")
        try:
            rows, _, _ = self.sequential(g, "slo", "AGG1", workloads.slo_prompts())
            ok = [r for r in rows if analysis.completed(r, 4096, 256) and analysis.ttft(r) is not None
                  and analysis.tpot(r) is not None]
            self.save("slo-rows", {"rows": rows})
            # The SLOs are frozen from all 20 registered requests or not at all; a partial set would set them from survivors.
            if len(ok) != len(rows):
                return self.end(f"only {len(ok)} of {len(rows)} SLO requests completed with measurable TTFT and TPOT")
            t50 = analysis.median([analysis.ttft(r) for r in ok])
            p50 = analysis.median([analysis.tpot(r) for r in ok])
            self.slo = {"ttft_s": ceil_to(3 * t50, 0.010), "tpot_s": ceil_to(2 * p50, 0.001), "ttft_p50_s": t50,
                        "tpot_p50_s": p50, "n": len(ok)}
            rec["slo"] = self.slo
            self.save("slo", {"slo": self.slo, "rows": rows})
            rows, _, _ = self.sequential(g, "refs", "AGG1", workloads.gate_prompts(), stream=False, token_ids=True)
            rec["reference_token_ids"] = {r["rid"]: (r.get("token_ids") or [])[:16] for r in rows}
            rec["probe_agg"] = self.idle_probe(g, "AGG1", "agg")
            rec["ladders"] = {}
            for arm, block, start in (("AGG2", "A", self.a.ladder_a), ("AGG4", "B", self.a.ladder_b)):
                rungs = []
                for rate in workloads.ladder(start, 5):
                    if self.left() < self.bound(rate) + 900:
                        rec.setdefault("skipped", []).append(f"{arm} rung {rate}: no time")
                        break
                    s = self.cell(g, arm, block, rate, 900)["summary"]
                    rungs.append({"rate": rate, "stable": s["stable"], "valid": s["valid"]})
                    if not (s["stable"] and s["valid"]):
                        break
                rec["ladders"][arm] = {"rungs": rungs, "knee": analysis.knee(rungs)}
        finally:
            g.stop()
        knees = {k: v["knee"] for k, v in rec["ladders"].items()}
        transport = "cuda"
        rec["gates"] = {}
        word, g = "NOT STARTED", None
        for transport in ("cuda", "cpu"):
            g = self.group("PD11", transport)
            if g is None:
                rec["gates"][f"PD11 {transport}"] = {"word": "NOT STARTED", "facts": []}
                continue
            try:
                word, facts = self.gate(g, f"PD11-{transport}", rec["reference_token_ids"])
            except Exception:
                g.stop()
                raise
            rec["gates"][f"PD11 {transport}"] = {"word": word, "facts": facts}
            if word == "PASSED":
                break
            g.stop()
            g = None
        rec["transport"] = transport if word == "PASSED" else None
        try:
            if word == "PASSED":
                rec["transfer_probe"] = self.transfer_probe(g)
                rec["probe_pd11"] = self.idle_probe(g, "PD", "pd11")
                if knees.get("AGG2"):
                    rec["pd11_rung"] = self.cell(g, "PD11", "A", knees["AGG2"][0], 900)["summary"]
        finally:
            if g:
                g.stop()
        # The fallback takes PD31's pilot time, so with the cpu transport block B has no pilot evidence (registered rule).
        if transport == "cuda" and word == "PASSED" and self.left() > 600:
            g = self.group("PD31", "cuda")
            try:
                w31, f31 = self.gate(g, "PD31-cuda", rec["reference_token_ids"]) if g else ("NOT STARTED", [])
                rec["gates"]["PD31 cuda"] = {"word": w31, "facts": f31}
                if w31 == "PASSED" and knees.get("AGG4"):
                    rec["pd31_rung"] = self.cell(g, "PD31", "B", knees["AGG4"][0], 900)["summary"]
            finally:
                if g:
                    g.stop()
        rec["go"] = go_rules(rec, self.setup_s(), self.bound)
        return self.end(None)

    def transfer_probe(self, g):
        out = []
        for q in workloads.transfer_probe():
            rows, deltas, recs = self.sequential(g, f"xfer-{q['rid']}", "PD", [q])
            c = [d for k, d in deltas.items() if k.startswith("consumer")][0]
            h, hb = c["hists"].get("vllm:nixl_xfer_time_seconds"), c["hists"].get("vllm:nixl_bytes_transferred")
            out.append({"rid": q["rid"], "prompt_len": q["prompt_len"], "ttft_s": analysis.ttft(rows[0]),
                        "xfer_time_s": h["sum"] if h else None, "xfer_count": h["count"] if h else None,
                        "bytes": hb["sum"] if hb else None, "proxy": recs[0] if recs else None})
        self.save("transfer-probe", {"rows": out})
        return out

    def main(self):
        reg = json.load(open(self.a.registration))
        self.slo = reg["slo"]
        rec = self.record
        rec["registration"] = reg
        # The GPU topology and peer-to-peer matrix, which decide whether cuda_ipc can reach a peer GPU at all.
        rec["topology"] = topology(self.out) if self.a.mode == "gpu" else "offline"
        seed = self.a.seed
        blocks = {b: v for b, v in reg["blocks"].items() if v.get("go")}
        rates = {}
        for b, v in blocks.items():
            rs = [round(0.75 * v["r"], 3), v["r"], v["r_fail"]]
            random.Random(f"order:{seed}:{b}").shuffle(rs)
            rates[b] = rs
        rec["rates_in_order"] = rates
        # Whole blocks are chosen against the time left before any group starts, so no arm runs a rate its pair cannot.
        def need(bs):
            return 3 * 150 + 120 + sum(2 * self.bound(x) for b in bs for x in rates[b])
        if need(blocks) > self.left() and "B" in blocks:
            rec.setdefault("skipped", []).append(f"block B: {need(blocks):.0f} s needed, {self.left():.0f} s left")
            del blocks["B"]
        if need(blocks) > self.left():
            return self.end(f"{need(blocks):.0f} s needed for block A, {self.left():.0f} s left")
        for name in ORDER[seed]:
            arms = {"AGG": [("AGG2", "A"), ("AGG4", "B")], "PD11": [("PD11", "A")], "PD31": [("PD31", "B")]}[name]
            arms = [(a, b) for a, b in arms if b in blocks]
            if not arms:
                continue
            g = self.group(name, reg["transport"] if name != "AGG" else "cuda")
            if g is None:
                rec.setdefault("skipped", []).append(f"{name}: did not start")
                # A P/D engine that dies on cuda_ipc leaves nothing to pair, so the session stops rather than buy AGG cells alone.
                if name != "AGG" and self.a.mode == "gpu":
                    return self.end(f"{name}: did not start")
                continue
            try:
                if name == "AGG":
                    rec["probe_agg"] = self.idle_probe(g, "AGG1", "agg")
                else:
                    word, facts = self.gate(g, f"{name}-{reg['transport']}", reg["reference_token_ids"])
                    rec.setdefault("gates", {})[name] = {"word": word, "facts": facts}
                    if self.a.mode == "gpu":
                        # The guard runs on a failed gate too, so the read tables of a transfer cuda_ipc could not carry are kept.
                        guard = self.transport_guard(g)
                        rec.setdefault("transport_guard", {})[name] = guard
                        if word != "PASSED":
                            rec.setdefault("skipped", []).append(f"{name}: gate {word}")
                            return self.end(f"{name}: gate {word}, transport guard {guard['word']}")
                        # No P/D cell is recorded over any transport but cuda_ipc, and the session stops here.
                        if guard["word"] != "CUDA_IPC":
                            return self.end(f"{name}: transport guard {guard['word']} {guard.get('transports', [])}")
                    if word != "PASSED":
                        rec.setdefault("skipped", []).append(f"{name}: gate {word}")
                        continue
                    if name == "PD11":
                        rec["probe_pd11"] = self.idle_probe(g, "PD", "pd11")
                for arm, b in arms:
                    for rate in rates[b]:
                        if self.left() < self.bound(rate) + 60:
                            rec.setdefault("skipped", []).append(f"{arm} at {rate}: no time")
                            continue
                        self.cell(g, arm, b, rate, seed)
                if name != "AGG" and self.a.mode == "gpu":
                    # The log is read again after the cells, since a table UCX first printed during the load is not in the gate's verdict.
                    after = engines.transport_guard(g.logs("consumer")[0])
                    self.save(f"transport-guard-{name}-after", after)
                    rec.setdefault("transport_guard_after", {})[name] = after
                    if after["word"] != "CUDA_IPC":
                        return self.end(f"{name}: transport guard after the cells {after['word']} {after.get('transports', [])}")
            finally:
                g.stop()
        return self.end(None)

    def end(self, why):
        # What each engine's log says about its KV layout and UCX transport, read from the logs, never inferred.
        self.record["engine_logs"] = {os.path.basename(p): engines.log_facts(p)
                                      for p in sorted(glob.glob(os.path.join(self.out, "engine-*.log")))}
        if self.smi:
            self.smi.terminate()
        self.record["ended"] = time.time()
        self.record["stopped"] = why
        self.save(f"{self.a.stage}", self.record)
        self.log(f"end: {why or 'complete'}")
        return 0 if why is None else 3


def ceil_to(x, step):
    return round(step * -(-x // step), 6)


def go_rules(rec, setup_s, bound, limit_s=3180):
    """The pilot's go/no-go per block, independently, as the third revision registers it."""
    out = {}
    knees = {k: v["knee"] for k, v in rec.get("ladders", {}).items()}
    for b, agg, pd in (("A", "AGG2", "PD11"), ("B", "AGG4", "PD31")):
        gate = None
        for k, v in rec.get("gates", {}).items():
            if k.startswith(pd) and v["word"] == "PASSED":
                gate = k
        reasons = []
        if not gate:
            reasons.append(f"{pd} gate did not pass")
        if not knees.get(agg):
            reasons.append(f"{agg} knee not bracketed")
        out[b] = {"go": not reasons, "why_not": reasons, "knee": knees.get(agg)}
    # The main session's printed schedule must end by 3,180 s; block B is the registered reduction, then nothing runs.
    starts = [st.get("start_s", 0) for st in rec.get("steps", []) if str(st.get("step", "")).startswith("start")]
    start_s = max([120.0] + starts)

    def projected(blocks):
        cells = 0.0
        for b in blocks:
            r, rf = out[b]["knee"]
            cells += 2 * sum(bound(x) for x in (round(0.75 * r, 3), r, rf))
        return setup_s + 3 * start_s + 120 + cells

    goes = [b for b in ("A", "B") if out[b]["go"]]
    proj = projected(goes)
    if goes and proj > limit_s and "B" in goes:
        out["B"]["go"] = False
        out["B"]["why_not"].append(f"the main schedule with block B is {proj:.0f} s, over {limit_s} s")
        goes = [b for b in goes if b != "B"]
        proj = projected(goes)
    if goes and proj > limit_s:
        for b in goes:
            out[b]["go"] = False
            out[b]["why_not"].append(f"the main schedule is {proj:.0f} s, over {limit_s} s")
        goes = []
    out["projected_main_s"] = projected(goes) if goes else None
    out["projection_inputs"] = {"setup_s": setup_s, "start_s": start_s, "gates_probes_s": 120, "limit_s": limit_s}
    return out


def peer_access(py):
    """What CUDA itself answers for peer access between every ordered GPU pair, recorded beside the guard's verdict."""
    code = ("import json,torch; n=torch.cuda.device_count(); "
            "print(json.dumps({f'{a}->{b}': torch.cuda.can_device_access_peer(a, b) "
            "for a in range(n) for b in range(n) if a != b}))")
    try:
        r = subprocess.run([py, "-I", "-c", code], capture_output=True, text=True, timeout=120,
                           env=dict(os.environ, CUDA_VISIBLE_DEVICES="0,1,2,3"))
        return json.loads(r.stdout.strip().splitlines()[-1]) if r.returncode == 0 else {"rc": r.returncode, "err": r.stderr[-500:]}
    except (OSError, subprocess.TimeoutExpired, ValueError, IndexError) as e:
        return {"error": str(e)}


def topology(out):
    cmds = {"topo-m": ["nvidia-smi", "topo", "-m"], "topo-p2p-r": ["nvidia-smi", "topo", "-p2p", "r"],
            "smi-q": ["nvidia-smi", "-q"]}
    res = {}
    for k, c in cmds.items():
        try:
            r = subprocess.run(c, capture_output=True, text=True, timeout=60)
            open(os.path.join(out, f"{k}.txt"), "w").write(r.stdout + r.stderr)
            res[k] = r.returncode
        except (OSError, subprocess.TimeoutExpired) as e:
            res[k] = str(e)
    return res


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--stage", choices=("pilot", "main"), required=True)
    ap.add_argument("--seed", type=int, default=0)
    ap.add_argument("--registration")
    ap.add_argument("--out", required=True)
    ap.add_argument("--mode", choices=("gpu", "offline"), required=True)
    ap.add_argument("--budget-s", type=float, required=True)
    ap.add_argument("--venv")
    ap.add_argument("--model-dir")
    ap.add_argument("--fake", default=os.path.join(HERE, "..", "test", "fake_engine.py"))
    ap.add_argument("--fault", action="append", help="offline only: role:fault for the fake engines")
    ap.add_argument("--offline-window-s", type=float, default=8.0)
    ap.add_argument("--fake-prefill-tok-s", type=float, default=100000.0)
    ap.add_argument("--ladder-a", type=float, default=0.75)
    ap.add_argument("--ladder-b", type=float, default=1.5)
    ap.add_argument("--port-base", type=int, default=8000, help="the proxy's port; engines use port-base + 100 + GPU")
    a = ap.parse_args()
    if a.stage == "main" and (a.seed not in ORDER or not a.registration):
        ap.error("main needs --seed 1, 2 or 3 and --registration")
    if a.mode == "gpu" and (a.fault or not a.venv or not a.model_dir):
        ap.error("gpu mode needs --venv and --model-dir and takes no --fault")
    global PROXY_PORT
    PROXY_PORT = a.port_base
    engines.BASE_PORT = a.port_base + 100
    s = Session(a)
    try:
        rc = s.pilot() if a.stage == "pilot" else s.main()
    except Exception as e:  # noqa: BLE001 - the record is written whatever stopped the session
        import traceback
        traceback.print_exc()
        rc = s.end(f"{type(e).__name__}: {e}") or 1
    finally:
        for g in s.live:
            g.stop()
    sys.exit(rc)


if __name__ == "__main__":
    main()
