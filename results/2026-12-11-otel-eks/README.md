# OTel export under load on EKS: 300 of 300 traces in Jaeger, and the exported usage counters equal to the ledger

## What was asked

The OTel export check under load had passed on kind ([`hack/otel-load-kind-20261211T071808Z`](../../hack/otel-load-kind-20261211T071808Z/verdict.json)).
On an EKS cluster built from this repository's Terraform and Argo CD, does every traced request through the gateway reach Jaeger, and do the usage counters the gateway exports over OTLP agree with what the client saw and with the gateway's usage ledger?

## Setup

- **Where:** EKS in ap-northeast-2, built and destroyed in one session (`eks-session-20261211T124224Z`) by [`hack/eks-gitops-session.sh`](../../hack/eks-gitops-session.sh) with `STUDY=e2e OTEL_LOAD=yes`, at commit `152a98e9` with no uncommitted tracked files.
  One t3.large node in the `cpu` node group; every Pod of the run was placed there (`otel/run/placement.tsv`), and no GPU was bought.
- **Order:** the GitOps baseline, then the end-to-end harness (scored PASS, record [`20261211T125813Z`](../../hack/e2e-kind/runs/20261211T125813Z/verdict.json)), then the OTel check, which cleared what the harness had installed and installed its own Kueue, operator and gateway from the harness's images.
- **Engines:** the CPU stub (`stub://profile?tokens=16&ttft-ms=5&itl-ms=2&usage=request`), one per tenant, behind an `InferenceDeployment` the operator manages.
- **Tenants:** `otel-a` and `otel-b`, each with its own namespace, key and model.
- **Load:** 300 planned streamed chat completions at concurrency 16 from a client Pod inside the cluster, alternating tenants, with prompts of 4, 64, 400 and 1,600 characters in turn; each request carried a `traceparent` whose trace ID the client chose, and a request ID.
  Before the load, one smoke request per tenant waited for the gateway to accept that tenant.
- **Collection:** each trace read back from Jaeger by its ID (read twice, the span counts from the second read); the ledger read whole from the gateway's `/usage/records`; the last exported usage counters from the collector's file exporter, taken after the ledger stopped moving; the collector's own telemetry; the gateway's log, restart count and `/metrics`.
- **Scoring:** the scorer in [`hack/otel-load-kind.sh`](../../hack/otel-load-kind.sh) writes `verdict.json`; it is PASS only when every request was answered, every trace ID is in Jaeger, the ledger equals the client, the last OTLP counters equal the ledger, and nothing reports an export failure.

## Result

`verdict: PASS`, with no reasons.
Every number below is read from [`otel/run/verdict.json`](../../hack/otel-load-eks-20261211T124224Z/otel/run/verdict.json) of the passing session.

| What | Value | Field in `verdict.json` |
|---|---|---|
| Client: planned requests | 300 | `checks.client.planned` |
| Client: answered 200 with a usage chunk and `[DONE]` | 300 | `checks.client.answered_200_with_usage` |
| Client: HTTP status, and `wget` exit code | 200 for 300, exit 0 for 300 | `checks.client.statuses`, `checks.client.wget_exits` |
| Jaeger: trace IDs found, and missing | 300 found, 0 missing | `checks.jaeger.found`, `checks.jaeger.missing` |
| Jaeger: spans per trace | 9 in all 300 traces | `checks.jaeger.span_counts` |
| Client, `otel-a` / `model-otel-a`: requests, input tokens, output tokens | 150, 19146, 2400 | `checks.client_vs_ledger.client` |
| Ledger, the load's rows, `otel-a` / `model-otel-a` | 150, 19146, 2400 | `checks.client_vs_ledger.ledger` |
| Client, `otel-b` / `model-otel-b`: requests, input tokens, output tokens | 150, 19146, 2400 | `checks.client_vs_ledger.client` |
| Ledger, the load's rows, `otel-b` / `model-otel-b` | 150, 19146, 2400 | `checks.client_vs_ledger.ledger` |
| Ledger: rows read, load rows, other rows | 302, 300, 2 | `checks.ledger.rows_read`, `load_rows`, `other_rows` |
| Ledger: load IDs with no row, and with more than one | 0, 0 | `checks.ledger.load_ids_without_a_row`, `load_ids_with_more_than_one_row` |
| OTLP, per tenant (`completed`, `engine_final`): requests, input tokens, output tokens | 151, 19147, 2416 for each of `otel-a` and `otel-b` | `checks.otlp_vs_ledger.otlp` |
| Ledger, every row, in the counters' terms | 151, 19147, 2416 for each tenant | `checks.otlp_vs_ledger.ledger` |
| OTLP: gateway processes, temporality, overflow | 1 instance, temporality `2` (cumulative), no overflow | `checks.otlp_vs_ledger.gateway_instances`, `temporalities`, `overflow` |
| OTLP: last export against the ledger's settling | exported at 1796994259459749484 ns, ledger settled at 1796994258755954042 ns | `checks.otlp_vs_ledger.latest_export_unix_ns`, `ledger_settled_unix_ns` |
| Collector: spans and metric points it failed to send | 0 and 0 | `checks.collector.series.otelcol_exporter_send_failed_spans`, `otelcol_exporter_send_failed_metric_points` |
| Collector: refused or failed at the receiver | 0 spans refused, 0 failed; 0 metric points refused, 0 failed | `checks.collector.series.otelcol_receiver_refused_*`, `otelcol_receiver_failed_*` |
| Collector: any failure series above zero | none | `checks.collector.failure_series_above_zero` |
| Gateway: restarts | 0 | `checks.gateway.restarts` |
| Gateway: usage records lost, and export error log lines | 0, 0 | `checks.gateway.usage_records_lost_total`, `export_error_log_line_count` |

The 300 traces have the same nine operations, listed in `otel/run/traces.jsonl` in name order: `gateway.admission`, `gateway.auth`, `gateway.backend_lookup`, `gateway.body`, `gateway.policy`, `gateway.rate_limit`, `gateway.request`, `gateway.routing` and `gateway.upstream`.
The scorer, cut from the script at this commit and run on the committed copy, wrote a byte-identical `verdict.json`, `requests.jsonl` and `traces.jsonl`.

### Why the OTLP totals are one request, one input token and 16 output tokens above the client's

The two comparisons count different rows, by design.
The client-against-ledger check joins the ledger to the client by request ID, so it counts only the 300 load rows.
The OTLP-against-ledger check counts every ledger row, because the gateway's counters count every request it served.
The 2 `other_rows` are the two smoke requests, `otel-smoke-6866901d-1` (`otel-a`) and `otel-smoke-6866901d-2` (`otel-b`), each `completed`, `engine_final`, with 1 input token and 16 output tokens (`otel/run/ledger-records.jsonl`, seq 1 and 2).
So each tenant's OTLP series is its 150 load requests plus one smoke request: 151 requests, 19146 + 1 = 19147 input tokens and 2400 + 16 = 2416 output tokens, equal to the ledger's own count of every row.
The script states this split in the comment above its smoke requests.

### Two collector counts that are not the load's

- The collector sent 84 metric points and accepted 42 (`otelcol_exporter_sent_metric_points`, `otelcol_receiver_accepted_metric_points`).
  The metrics pipeline has two exporters, `debug` and `file/usage` (`otel/run/collector-config.yaml`), and the collector's telemetry shows 42 sent by each; the scorer sums the series over exporters.
- The collector accepted and sent 2818 spans, while the 300 load traces hold 300 × 9 = 2700.
  The operator also exports its traces to this collector (the script sets `OTEL_EXPORTER_OTLP_ENDPOINT` on it), and the two smoke requests went through the traced gateway; in the failed first attempt below, with no load request sent, the collector still accepted 88 spans.
  The scorer reads Jaeger only by the 300 load trace IDs, so the other 118 spans are not itemised here: they are consistent with those two sources, and not attributed further.

## The first attempt failed, and why that is not fully explained

An earlier session the same day, `eks-session-20261211T120545Z` at commit `2cdea8a1`, failed the OTel check with 0 of 300 requests answered and 300 of 300 trace IDs not found; its end-to-end harness scored PASS.
The client script ran to its end without sending a request: its output directory holds only the `done` marker, and no per-worker exit file, which it writes for every plan line it reads.
At that commit the plan and the client script went into the client Pod through `kubectl exec -i` stdin.
In the same run, the trace-ID list pushed the same way to the probe Pod arrived as an empty file, while the 280-byte fetcher script did arrive.
**Why the stdin pushes delivered nothing was not established.**
Commit `152a98e9` pushes the plan and the client script as base64 pieces in exec arguments, checks each by sha256 inside the Pod, and counts the plan's lines there before any request is sent; the passing session ran at that commit and logged `the client Pod holds all 300 planned requests and the client script, both checked by sha256`.
In both archived sessions the trace-ID list and the fetcher still went to the probe Pod through stdin; in the passing one the list arrived whole (300 lines in `otel/run/jaeger/ids`), and an empty list would have ended in a FAIL, because the scorer counts the trace files that arrived, not the fetcher's own count of what is missing.
**Changed after the archived runs:** commit `bcef5a31` pushes the trace-ID list and the fetcher to the probe Pod the same checked way, and refuses a list whose line count in the Pod is not the number of planned requests.
No EKS session has run at that commit yet.
Its stand-in test, [`hack/test/check-otel-load-push.sh`](../../hack/test/check-otel-load-push.sh), runs the two push functions against a fake `k` (the script's `kubectl` wrapper) that records each exec, and sees a corrupted piece, a push that delivers nothing and an empty list each refused.

Three other launches that day were refused before anything was built, each with only `session.log` and `tool-versions.txt`: `120232Z` (`OTEL_LOAD=yes needs kustomize`), `120248Z` (`the credential expires in 43 minutes and the session needs 190`) and `124133Z` (`the working tree has uncommitted changes, and the harness runs only a commit`).
They are not archived.

## What this does not show

- **No GPU engine.**
  The engines were CPU stubs sending 16 tokens each; a vLLM engine's timing, usage reporting and failure modes are not exercised.
- **No real traffic.**
  300 requests from one in-cluster client at concurrency 16 (`load from 2026-12-11T13:04:08.406Z to 2026-12-11T13:04:11.348Z`, `otel/console.log`); not a capacity or export-backpressure figure.
- **One run.**
  One passing session, one gateway replica and process, one node; nothing here is a rate.
- **Not billing.**
  The ledger and the counters are request metering; `usage-report.json` itself says it is not a billing record.
- **The usage counters are compared at their last export only**, not at every export during the load.
- Dollar cost was not recorded; the session's residue check found nothing of its own left that charges (`session.log`).

## Raw record

- The passing session: [`hack/otel-load-eks-20261211T124224Z/`](../../hack/otel-load-eks-20261211T124224Z/README.md), with `SHA256SUMS`, `NOT-COMMITTED.sha256` and a README saying what was redacted.
- The failed first session: [`hack/otel-load-eks-20261211T120545Z/`](../../hack/otel-load-eks-20261211T120545Z/README.md).
- The end-to-end harness record of the passing session: [`hack/e2e-kind/runs/20261211T125813Z/`](../../hack/e2e-kind/runs/20261211T125813Z/verdict.json); the account ID, the local working-tree path and the node's host name are replaced there by `<account>`, `<repo>` and `node-a`, and its scorer, re-run on the committed copy, wrote a byte-identical `verdict.json`.
