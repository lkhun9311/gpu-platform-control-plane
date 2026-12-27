#!/usr/bin/env python3
"""Judges the traces of one trace-bill phase from the files run.sh archived, and prints the per-stage latency breakdown.

    python3 -I hack/eks-integration/judge_trace.py <phase-dir>

The first line printed is PASS or FAIL; trace-report.json beside the inputs holds every check and the breakdown.
The judge names the traces it must find from what the client sent, never from what the system under test returned,
so a trace the gateway or Jaeger dropped is a failure rather than a smaller denominator.

Assertions:
  T1  every request the client sent has a trace in Jaeger under the trace id the client chose, holding a gateway.request
      span of service gpuaas-gateway whose parent is the client's own span id.
  T2  (vllm only) the same trace holds exactly one llm_request span of service vllm, a child of that trace's
      gateway.upstream span, carrying the queue, prefill, decode, time-to-first-token and end-to-end latencies, and
      token counts equal to the usage the client read from the stream.
  T3  at least one billing trace crosses the gRPC boundary: a client span of service billing with rpc.system grpc, a
      server span of service control-api that is its child, and a PostgreSQL span of control-api under that server span.
      The answer must also hold fewer traces than the limit it was asked with (settings.json, billing_trace_limit),
      because at the limit Jaeger drops the older ones without saying so.
  T4  every row the control API stored for the run's requests carries the trace id the client chose for that request,
      and that trace resolved in Jaeger under T1.
On kind the engine is a CPU stub that emits no spans, so T2 is reported as not run and the breakdown has no engine
stages; that is a limit of the rehearsal, never a pass.
"""
import glob
import json
import os
import statistics
import sys

GATEWAY_SVC = "gpuaas-gateway"
ENGINE_SVC = "vllm"
ENGINE_SPAN = "llm_request"
LATENCIES = ("gen_ai.latency.time_in_queue", "gen_ai.latency.time_in_model_prefill",
             "gen_ai.latency.time_in_model_decode", "gen_ai.latency.time_to_first_token", "gen_ai.latency.e2e")


def read_json(path):
    with open(path) as f:
        return json.load(f)


def read_lines(path):
    with open(path, errors="replace") as f:
        return f.read().splitlines()


def tags(span):
    return {t["key"]: t.get("value") for t in span.get("tags", [])}


# The agent names these by the semantic conventions it was built with: rpc.system and db.system before the stable
# conventions, rpc.system.name and db.system.name after them; the judge accepts either rather than pin one agent build.
def rpc_system(t):
    return t.get("rpc.system", t.get("rpc.system.name"))


def db_system(t):
    return t.get("db.system", t.get("db.system.name"))


def parent_of(span):
    for r in span.get("references", []):
        if r.get("refType") == "CHILD_OF":
            return r.get("spanID")
    return None


def spans_by_service(trace):
    procs = {k: v.get("serviceName") for k, v in trace.get("processes", {}).items()}
    for s in trace.get("spans", []):
        yield procs.get(s.get("processID")), s


def load_trace(path, tid):
    """The one trace Jaeger returned for tid, or None with the reason."""
    if not os.path.exists(path):
        return None, "not fetched"
    try:
        doc = read_json(path)
    except ValueError as e:
        return None, "unreadable: %s" % e
    data = [t for t in (doc.get("data") or []) if t.get("traceID") == tid]
    if len(data) != 1:
        return None, "Jaeger returned %d traces with this id" % len(data)
    return data[0], None


def client_requests(d):
    """{index: (trace id, usage or None)} from what the client wrote, the judge's only source of what was sent."""
    raw = os.path.join(d, "client-raw", "out")
    sent = {}
    for f in glob.glob(os.path.join(raw, "trace.*")):
        for line in read_lines(f):
            parts = line.split()
            if len(parts) == 2:
                sent[int(parts[0])] = parts[1]
    out = {}
    for i, tid in sent.items():
        usage = None
        body = os.path.join(raw, "%d.body" % i)
        if os.path.exists(body):
            for line in read_lines(body):
                line = line.strip()
                if line.startswith("data:") and line[5:].strip() != "[DONE]":
                    try:
                        obj = json.loads(line[5:].strip())
                    except ValueError:
                        continue
                    if isinstance(obj, dict) and obj.get("usage"):
                        usage = obj["usage"]
        out[i] = (tid, usage)
    return out


def pct(xs, q):
    if not xs:
        return None
    xs = sorted(xs)
    return xs[min(len(xs) - 1, max(0, int(round(q * (len(xs) - 1)))))]


def summary(xs):
    if not xs:
        return None
    return {"n": len(xs), "p50": pct(xs, 0.50), "p95": pct(xs, 0.95), "p99": pct(xs, 0.99),
            "mean": round(statistics.fmean(xs), 3), "max": max(xs)}


def judge(d):
    settings = read_json(os.path.join(d, "settings.json"))
    n, prefix, trace_prefix = settings["n"], settings["request_id_prefix"], settings["trace_prefix"]
    engine = settings.get("engine")
    reasons, checks, notes = [], {}, []
    reqs = client_requests(d)

    # The client must have sent every planned request with a trace id the run chose, or nothing below is anchored.
    missing_sent = [i for i in range(n) if i not in reqs]
    bad_ids = [i for i, (tid, _) in reqs.items() if tid != "%s%016x" % (trace_prefix, i)]
    if missing_sent or bad_ids:
        reasons.append("the client's trace list is incomplete or wrong: %d unsent, %d with another id"
                       % (len(missing_sent), len(bad_ids)))

    t1_fail, t2_fail = [], []
    stages = {"gateway_total_ms": [], "gateway_own_ms": [], "upstream_minus_engine_ms": [], "engine_queue_ms": [],
              "engine_prefill_ms": [], "engine_decode_ms": [], "engine_ttft_ms": [], "engine_e2e_ms": []}
    resolved = set()
    for i in range(n):
        if i not in reqs:
            continue
        tid, usage = reqs[i]
        trace, why = load_trace(os.path.join(d, "jaeger", tid + ".json"), tid)
        if trace is None:
            t1_fail.append((i, why))
            continue
        gw_req = [s for svc, s in spans_by_service(trace) if svc == GATEWAY_SVC and s["operationName"] == "gateway.request"]
        gw_up = [s for svc, s in spans_by_service(trace) if svc == GATEWAY_SVC and s["operationName"] == "gateway.upstream"]
        if len(gw_req) != 1:
            t1_fail.append((i, "%d gateway.request spans" % len(gw_req)))
            continue
        # The client's span id is i+1, so a parent other than it means the gateway did not continue the client's trace.
        if parent_of(gw_req[0]) != "%016x" % (i + 1):
            t1_fail.append((i, "gateway.request's parent is %s, not the client's span" % parent_of(gw_req[0])))
            continue
        resolved.add(tid)
        total = gw_req[0]["duration"] / 1000.0
        stages["gateway_total_ms"].append(total)
        if len(gw_up) == 1:
            stages["gateway_own_ms"].append(total - gw_up[0]["duration"] / 1000.0)
        if engine != "vllm":
            continue
        eng = [s for svc, s in spans_by_service(trace) if svc == ENGINE_SVC and s["operationName"] == ENGINE_SPAN]
        if len(eng) != 1 or len(gw_up) != 1:
            t2_fail.append((i, "%d %s spans, %d gateway.upstream spans" % (len(eng), ENGINE_SPAN, len(gw_up))))
            continue
        e = eng[0]
        if parent_of(e) != gw_up[0]["spanID"]:
            t2_fail.append((i, "the engine span's parent is not gateway.upstream"))
            continue
        et = tags(e)
        absent = [k for k in LATENCIES if not isinstance(et.get(k), (int, float)) or et.get(k) < 0]
        if absent:
            t2_fail.append((i, "latency attributes missing or negative: %s" % ", ".join(absent)))
            continue
        if not usage or et.get("gen_ai.usage.prompt_tokens") != usage.get("prompt_tokens") or \
                et.get("gen_ai.usage.completion_tokens") != usage.get("completion_tokens"):
            t2_fail.append((i, "engine span tokens %s/%s, client usage %s" % (et.get("gen_ai.usage.prompt_tokens"),
                            et.get("gen_ai.usage.completion_tokens"), usage)))
            continue
        stages["upstream_minus_engine_ms"].append(gw_up[0]["duration"] / 1000.0 - e["duration"] / 1000.0)
        stages["engine_queue_ms"].append(et["gen_ai.latency.time_in_queue"] * 1000.0)
        stages["engine_prefill_ms"].append(et["gen_ai.latency.time_in_model_prefill"] * 1000.0)
        stages["engine_decode_ms"].append(et["gen_ai.latency.time_in_model_decode"] * 1000.0)
        stages["engine_ttft_ms"].append(et["gen_ai.latency.time_to_first_token"] * 1000.0)
        stages["engine_e2e_ms"].append(et["gen_ai.latency.e2e"] * 1000.0)

    checks["T1"] = {"want": n, "ok": n - len(t1_fail) - len(missing_sent), "failures": t1_fail[:20]}
    if t1_fail or missing_sent:
        reasons.append("T1: %d of %d requests have no complete gateway trace under the client's trace id"
                       % (len(t1_fail) + len(missing_sent), n))
    if engine == "vllm":
        checks["T2"] = {"want": len(resolved), "ok": len(resolved) - len(t2_fail), "failures": t2_fail[:20]}
        if t2_fail:
            reasons.append("T2: %d of %d gateway traces lack a complete engine span" % (len(t2_fail), len(resolved)))
        if not resolved:
            reasons.append("T2: no trace to check")
    else:
        checks["T2"] = {"not_run": "the engine is %r, which emits no spans; only the EKS run with vLLM checks T2" % engine}
        notes.append("T2 not run: engine %s" % engine)

    # T3: billing → control API over gRPC → PostgreSQL, all in one trace.
    t3 = []
    try:
        billing = read_json(os.path.join(d, "jaeger-billing.json")).get("data") or []
    except (OSError, ValueError):
        billing = []
    for trace in billing:
        spans = list(spans_by_service(trace))
        children = {}
        for svc, s in spans:
            children.setdefault(parent_of(s), []).append((svc, s))
        for svc, s in spans:
            st = tags(s)
            if svc != "billing" or rpc_system(st) != "grpc" or st.get("span.kind") != "client":
                continue
            for csvc, c in children.get(s["spanID"], []):
                if csvc != "control-api" or tags(c).get("span.kind") != "server":
                    continue
                # Any PostgreSQL span under the server span, at any depth, is the database leg of the same call.
                stack, db = [c["spanID"]], None
                while stack and db is None:
                    for gsvc, g in children.get(stack.pop(), []):
                        gt = tags(g)
                        if gsvc == "control-api" and db_system(gt) == "postgresql":
                            db = g
                            break
                        stack.append(g["spanID"])
                if db is not None:
                    t3.append({"trace_id": trace["traceID"], "client": s["operationName"], "server": c["operationName"],
                               "db": db["operationName"]})
    limit = settings.get("billing_trace_limit")
    checks["T3"] = {"billing_traces": len(billing), "limit": limit, "crossings": t3[:5]}
    if not isinstance(limit, int):
        reasons.append("T3: settings.json does not say what limit the billing traces were asked with")
    elif len(billing) >= limit:
        reasons.append("T3: Jaeger returned %d billing traces at a limit of %d, so older ones may be left out"
                       % (len(billing), limit))
    if not t3:
        reasons.append("T3: no billing trace shows billing's gRPC client span, the control API's server span under it "
                       "and a PostgreSQL span under that (%d billing traces read)" % len(billing))

    # T4: the control API's stored rows carry the request's own trace id, and it resolved.
    try:
        rows = read_json(os.path.join(d, "control-api-ledger.json"))
    except (OSError, ValueError):
        rows = None
    t4_fail = []
    mine = [r for r in (rows or []) if str(r.get("request_id", "")).startswith(prefix + "-")]
    for r in mine:
        try:
            i = int(r["request_id"][len(prefix) + 1:])
        except ValueError:
            t4_fail.append((r["request_id"], "not one of this run's request ids"))
            continue
        want = reqs.get(i, (None, None))[0]
        if r.get("trace_id") != want:
            t4_fail.append((r["request_id"], "trace_id %r, the client sent %r" % (r.get("trace_id"), want)))
        elif want not in resolved:
            t4_fail.append((r["request_id"], "its trace did not resolve under T1"))
    checks["T4"] = {"rows": len(mine), "ok": len(mine) - len(t4_fail), "failures": t4_fail[:20]}
    if rows is None:
        reasons.append("T4: control-api-ledger.json is missing or unreadable")
    elif not mine:
        reasons.append("T4: the control API stored no row for this run's requests")
    elif t4_fail:
        reasons.append("T4: %d of %d stored rows do not carry a resolving trace id" % (len(t4_fail), len(mine)))

    breakdown = {k: summary([round(x, 3) for x in v]) for k, v in stages.items()}
    report = {"pass": not reasons, "reasons": reasons, "notes": notes, "engine": engine, "checks": checks,
              "breakdown_ms": breakdown,
              "breakdown_definitions": {
                  "gateway_total_ms": "gateway.request span duration",
                  "gateway_own_ms": "gateway.request minus gateway.upstream: auth, policy, admission, routing and usage",
                  "upstream_minus_engine_ms": "gateway.upstream minus the engine's llm_request span: the hop and "
                                              "the engine's HTTP layer before arrival and after the last token",
                  "engine_queue_ms": "gen_ai.latency.time_in_queue", "engine_prefill_ms": "time_in_model_prefill",
                  "engine_decode_ms": "time_in_model_decode", "engine_ttft_ms": "time_to_first_token",
                  "engine_e2e_ms": "gen_ai.latency.e2e"}}
    with open(os.path.join(d, "trace-report.json"), "w") as f:
        json.dump(report, f, indent=1, sort_keys=True)
    return report


def main():
    if len(sys.argv) != 2:
        print("usage: judge_trace.py <phase-dir>", file=sys.stderr)
        return 2
    r = judge(sys.argv[1])
    print("PASS" if r["pass"] else "FAIL: " + "; ".join(r["reasons"]))
    for note in r["notes"]:
        print("note: " + note)
    for k, v in r["breakdown_ms"].items():
        if v:
            print("%-26s n=%-4d p50=%-9s p95=%-9s p99=%s" % (k, v["n"], v["p50"], v["p95"], v["p99"]))
    return 0 if r["pass"] else 1


if __name__ == "__main__":
    sys.exit(main())
