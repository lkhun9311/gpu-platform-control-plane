"""Engine /metrics for the #719 P/D kit: label-aware snapshots, the deltas the ledger and the gate read, and a 1 Hz sampler.

Design: docs/superpowers/specs/2026-11-29-pd-disaggregation-design.md ("Apparatus", "Metrics").
"""

import http.client
import json
import re
import threading
import time

LINE = re.compile(r'^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{[^}]*\})?\s+(\S+)')
LABEL = re.compile(r'(\w+)="([^"]*)"')

# The NIXL series vLLM 0.34.0 exports (vllm/distributed/kv_transfer/kv_connector/v1/nixl/stats.py).
NIXL_HISTS = ("vllm:nixl_xfer_time_seconds", "vllm:nixl_post_time_seconds", "vllm:nixl_bytes_transferred")
NIXL_COUNTERS = ("vllm:nixl_num_failed_transfers_total", "vllm:nixl_num_kv_expired_reqs_total")


def parse(text):
    """Every sample as (name, frozenset of labels) -> value, so a series is never summed with another by accident."""
    out = {}
    for ln in text.splitlines():
        if not ln or ln.startswith("#"):
            continue
        m = LINE.match(ln)
        if not m:
            continue
        try:
            v = float(m.group(3))
        except ValueError:
            continue
        lab = frozenset(LABEL.findall(m.group(2) or ""))
        out[(m.group(1), lab)] = out.get((m.group(1), lab), 0.0) + v
    return out


def total(p, name, **want):
    """The sum of every series of `name` whose labels include `want`; None when no series of that name exists at all."""
    seen, s = False, 0.0
    for (n, lab), v in p.items():
        if n != name:
            continue
        d = dict(lab)
        if all(d.get(k) == w for k, w in want.items()):
            seen = True
            s += v
    return s if seen else None


def hist(p, name):
    """A histogram as {"count", "sum", "buckets": [(le, cumulative count)]}, None when the engine exported none."""
    count = total(p, name + "_count")
    if count is None:
        return None
    b = {}
    for (n, lab), v in p.items():
        if n == name + "_bucket":
            le = dict(lab).get("le")
            b[le] = b.get(le, 0.0) + v
    # The +Inf bucket keeps its Prometheus spelling, so every saved record is strict JSON (no bare Infinity).
    buckets = [((k if k == "+Inf" else float(k)), c) for k, c in b.items()]
    buckets.sort(key=lambda x: float("inf") if x[0] == "+Inf" else x[0])
    return {"count": count, "sum": total(p, name + "_sum") or 0.0, "buckets": buckets}


def hist_delta(a, b):
    """after - before for one histogram; None when either side had none, so a missing series is never read as zero."""
    if a is None or b is None:
        return None
    ab = dict(a["buckets"])
    return {"count": b["count"] - a["count"], "sum": b["sum"] - a["sum"],
            "buckets": [(le, c - ab.get(le, 0.0)) for le, c in b["buckets"]]}


def hist_quantile_bound(h, q):
    """The upper bucket bound that holds the q-quantile: a bound, never an interpolated value, as the design says."""
    if not h or h["count"] <= 0:
        return None
    need = q * h["count"]
    for le, c in h["buckets"]:
        if c >= need:
            return le
    return "+Inf"


def snapshot(text):
    """The counters, gauges and histograms the kit reads, from one scrape."""
    p = parse(text)
    return {
        "prompt_tokens": total(p, "vllm:prompt_tokens_total"),
        "generation_tokens": total(p, "vllm:generation_tokens_total"),
        "success_length": total(p, "vllm:request_success_total", finished_reason="length"),
        "success_any": total(p, "vllm:request_success_total"),
        "by_source_external": total(p, "vllm:prompt_tokens_by_source_total", source="external_kv_transfer"),
        "by_source_local": total(p, "vllm:prompt_tokens_by_source_total", source="local_compute"),
        "preemptions": total(p, "vllm:num_preemptions_total"),
        "nixl_failed": total(p, NIXL_COUNTERS[0]),
        "nixl_expired": total(p, NIXL_COUNTERS[1]),
        "hists": {n: hist(p, n) for n in NIXL_HISTS + ("vllm:inter_token_latency_seconds",)},
    }


def delta(before, after):
    """after - before per field; a field missing on either side stays None rather than becoming 0."""
    out = {}
    for k, v in after.items():
        if k == "hists":
            out[k] = {n: hist_delta(before["hists"].get(n), h) for n, h in v.items()}
        elif v is None or before.get(k) is None:
            out[k] = None
        else:
            out[k] = v - before[k]
    return out


def jsonable(x):
    """A copy with every infinite or NaN float spelled as a string, for json.dump(..., allow_nan=False)."""
    if isinstance(x, float) and (x != x or x in (float("inf"), float("-inf"))):
        return "+Inf" if x > 0 else ("-Inf" if x < 0 else "NaN")
    if isinstance(x, dict):
        return {k: jsonable(v) for k, v in x.items()}
    if isinstance(x, (list, tuple)):
        return [jsonable(v) for v in x]
    return x


def scrape(hostport, timeout=3.0):
    host, port = hostport.rsplit(":", 1)
    c = http.client.HTTPConnection(host, int(port), timeout=timeout)
    try:
        c.request("GET", "/metrics")
        return c.getresponse().read().decode()
    finally:
        c.close()


def gauges(text):
    p = parse(text)
    return {"running": total(p, "vllm:num_requests_running"), "waiting": total(p, "vllm:num_requests_waiting"),
            "kv": total(p, "vllm:kv_cache_usage_perc")}


class Sampler:
    """Scrape every engine's load gauges at `hz` into a JSON-lines file until stopped; a missed scrape is a recorded gap."""

    def __init__(self, engines, path, hz=1.0):
        self.engines, self.path, self.period = engines, path, 1.0 / hz
        self.stop_ev = threading.Event()
        self.t = threading.Thread(target=self._run, daemon=True)

    def _run(self):
        with open(self.path, "a") as f:
            while not self.stop_ev.is_set():
                t0 = time.time()
                for name, hp in self.engines.items():
                    try:
                        d = {"t": time.time(), "engine": name, **gauges(scrape(hp, timeout=self.period))}
                    except Exception as e:  # noqa: BLE001
                        d = {"t": time.time(), "engine": name, "error": f"{type(e).__name__}: {e}"}
                    f.write(json.dumps(d) + "\n")
                f.flush()
                self.stop_ev.wait(max(0.0, self.period - (time.time() - t0)))

    def start(self):
        self.t.start()
        return self

    def stop(self):
        self.stop_ev.set()
        self.t.join(5)
