# OTel collector outage cell: registration

Registered before any run of this cell.
The values are in [`contract.json`](contract.json); the scorer is [`score.py`](score.py), and [`test_score.py`](test_score.py) breaks each gate once.

## Question

When the trace collector goes away under steady load and comes back, is the loss of traces detected by the gateway itself, is its effect on serving bounded, and do traces and usage counters recover?
The pass is "loss is detected and its serving impact is bounded and explained", never "lossless".

## Run

One installation of [`hack/otel-load-kind.sh`](../../hack/otel-load-kind.sh), one gateway replica, tracing and usage export on.
The registered run is on EKS from `STUDY=observe` ([`hack/eks-serve/observe-study/README.md`](../../hack/eks-serve/observe-study/README.md)) with `ENGINE=vllm`: tenant `otel-a` is the pinned vLLM engine on one A10G, with `max_tokens` 16 on every request, and `otel-b` the CPU stub.
kind with two stubs is its rehearsal only, and the scorer calls any run whose `target`, `engine` or `max_tokens` differ from `contract.json` a rehearsal.
The judged quantities live in the gateway's exporter and the collector, which the GPU does not change; the real engine is in the path so that the spans and latencies are those of a real stream.
`BLOCKS="control graceful abrupt control graceful abrupt control graceful abrupt"`, `PACE_RPS=10`, `BLOCK_S=210`, `FAULT_AT_S=30`, `FAULT_HOLD_S=90`, `SETTLE_S=180`, `C=64`.
- **control:** the collector is left alone.
- **graceful:** the collector Deployment is scaled to 0 (SIGTERM, its own shutdown flush; its log to the end is kept as `collector-old.log`), held at 0 until 90 s after the fault began, scaled back to 1.
- **abrupt:** the collector process is sent SIGKILL from the reader sidecar, which shares its process namespace, and the Deployment is scaled to 0 after, so no shutdown of its own begins and whatever it held in memory is lost; then held and restored as graceful is.
  A force-delete with grace 0 was the first design and is not abrupt: the kubelet still sends SIGTERM, and on kind the collector logged `Shutdown complete.` within a millisecond of it (rehearsal 2).
After each block the run waits until the gateway's span counters read the same on two scrapes 5 s apart.
The client is paced: request j of a block is meant to start at j/10 s; its start and end are recorded in centiseconds of the client's uptime, mapped to host time by a bracketed reading before the block.

Why these values: at 10 req/s the gateway ends about 90 spans a second, and an export call that cannot reach the collector gives up after the exporter's 10 s timeout with at most 512 spans, so the 2048-span queue fills within the outage and both mechanisms, errored calls and queue drops, are exercised.
The block leaves at least 30 s of load after the collector is back and the fault window has closed.

## Gates

The fault window of a block is [fault start − 10 s, collector Ready + 30 s] on the client's clock, widened by the clock bracket.
A trace is complete when Jaeger holds all nine registered gateway operations for it.

| Gate | Holds when |
|---|---|
| A1 control | every request of every control block answered 200 with usage, every trace complete, and the block's counters show no errored or dropped span |
| A2 fault applied | every fault block stamps the fault no later than its 30 s schedule plus the 15 s log-follower wait bound, and the fault plus its 90 s hold fits within the block; the collector is gone for ≥ 30 s and a new collector Pod (new UID) replaces it; the old collector's tab-separated zap log ends in `Shutdown complete.` for graceful and not for abrupt, which also stamps its SIGKILL |
| A3 serving bounded | every request of every fault block answered; end-to-end p99 of requests meant to start in the fault window ≤ 1.5 × the pooled control p99 + 50 ms |
| A4 detected | in every fault block with a missing span, the block's own `export_error` or inferred drop (ended − exported − export_error) is > 0 |
| A5 associated | every incomplete trace of a fault block is meant to start inside its fault window |
| A6 recovered | Ready ≤ 60 s after the restore; ≥ 200 requests over ≥ 30 s after the window; all of their traces complete |
| A7 totals recovered | each answer equals its own ledger row by tenant, model and tokens, every load id with exactly one ledger row; the last usage counters, exported after the ledger settled, equal the ledger; one gateway process |

Validity (INVALID, not FAIL): every planned request sent, ≤ 1% of a block's requests more than 100 ms late, every block settled with its counters read, ≥ 100 requests in each fault window, the gateway and Jaeger never restarted and each the same Pod in every block.
Mechanism: if no fault block shows `export_error` > 0, the verdict is INCONCLUSIVE.
Any setting other than the registered ones makes the verdict REHEARSAL-*.

## Reported, not gated

Per fault block: missing spans and traces, the gateway's ended, exported, errored and inferred-dropped spans, and the spans missing that the gateway's counters do not cover (lost after the collector accepted them, or partly accepted calls counted as errors).

## Not claimable

- Lossless telemetry, or any loss rate outside these settings.
- A hung collector that accepts connections and never answers; this cell's collector is absent, not stalled.
- More than one gateway replica, or a real vLLM engine's spans.
- Independent repetitions: the nine blocks share one installation and one gateway process.
