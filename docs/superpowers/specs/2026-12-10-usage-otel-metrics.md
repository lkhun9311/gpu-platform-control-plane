# Usage as OpenTelemetry metrics over OTLP

Date: 2026-12-10.
Status: implemented in `internal/gateway/usageotel.go` and `cmd/gateway/usageotel.go`.

This is a feed of the usage ledger, not a second ledger.
The SQLite ledger stays the record; the OTLP counters let a pipeline that takes usage as OTel metrics read the same counts without polling `/usage/records`.

## Turning it on

`--usage-otlp-endpoint` together with `--usage-ledger-path`; setting the endpoint is what turns export on, and it is empty by default.
`--usage-otlp-ca-file` optionally names a PEM file of the certificates an `https://` collector is verified against, in place of the system roots.
The export interval is `OTEL_METRIC_EXPORT_INTERVAL` (SDK default 60 s), and the resource takes `OTEL_RESOURCE_ATTRIBUTES` and `OTEL_SERVICE_NAME`; those only pace and label the export.

### Usage metrics ignore `OTEL_EXPORTER_OTLP_*`

No `OTEL_EXPORTER_OTLP_*` variable affects usage export: not the endpoint, TLS, certificate, headers, compression, timeout or temporality.
One of them is refused outright: with `--usage-otlp-endpoint` set, a non-empty `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` stops startup.
The exporter still reads it before the gateway's connection takes over, and the SDK prints a malformed value to stderr, credentials included; the gateway exports no other metrics, so the variable has no use here.
The variables exist for the traces, and review kept finding ways the exporter's reading of them could send usage somewhere other than the checked address, or without the TLS the operator asked for: a malformed metrics endpoint skipped for the generic one, a scheme-less metrics endpoint inheriting the generic endpoint's plain text, an insecure variable overriding https, and a shared certificate making a plain-text endpoint use TLS.
So the gateway builds the gRPC connection itself and hands it to the exporter with `WithGRPCConn`:

- the target is `dns:///HOST:PORT`, so a host named `unix` or `passthrough` is still a DNS name;
- the transport is plain text for `http://` and TLS 1.2 or later for `https://`, against the system roots or the CA file;
- the proxy is off, so `HTTPS_PROXY` does not route it either.

With a connection given, the exporter's `newClient` dials nothing and none of its endpoint, TLS or certificate settings reaches the wire, since they exist only as dial options of the connection it would have made (in the otlpmetricgrpc v1.47.0 module: newClient in client.go, NewGRPCConfig in internal/oconf/options.go).
Headers and the export timeout are applied per call rather than through the connection, so they are set as options, which apply after the environment: no headers, and a 10 s timeout.
The exporter does not close a connection it was given, so the exit step closes it after the flush.
`TestUsageOTLPRoundTripPlainText` sends through the real exporter to an in-process OTLP metrics server while every `OTEL_EXPORTER_OTLP_*` variable points elsewhere, asks for TLS or adds a header, and the server receives the counts with no header; `TestUsageOTLPRoundTripTLS` does the same over TLS verified by the CA file, and is refused without it.

This opt-in supports no authentication headers.
A collector that needs a bearer token has to be reached through one that does not, such as a sidecar collector on the pod network.

`OTEL_SDK_DISABLED` and `OTEL_METRICS_EXPORTER` are not read either: the flag is the only switch, and an operator who sets the endpoint has asked for export.

### The one accepted endpoint form

`http://HOST:PORT` or `https://HOST:PORT`, where HOST is a DNS name of valid labels (letters, digits and inner hyphens, at most 63 bytes each, the last not all digits) or an IP address, an IPv6 one in brackets, and PORT is a decimal integer from 1 to 65535.
The scheme is required, so TLS is always what the value says and never inferred.

This is deliberately narrower than what the exporter and grpc-go accept, and several of the forms they accept send somewhere other than the value seems to say:

- a host without a port gets port 443 from grpc-go's DNS resolver;
- an empty host (`http://:4317`) means localhost;
- `dns://collector:4317` names the DNS server and no endpoint, so startup succeeds and every export fails;
- `passthrough:`, `unix:` and other resolver schemes each have their own reading.

Usage export is a new opt-in with no existing configurations to keep working, so it takes the one form whose destination and TLS can be read off the value.
A refusal, and a failure to build the exporter, names the flag and the reason, never the value, which can carry credentials.

### Refused settings

The gateway refuses to start when any of these holds:

- `--usage-otlp-endpoint` or `--usage-otlp-ca-file` without `--usage-ledger-path`, because the counters are moved by ledger inserts and would never move;
- `--usage-otlp-ca-file` without `--usage-otlp-endpoint`, or with an `http://` one;
- a CA file that cannot be read or holds no PEM certificate;
- an endpoint not in the accepted form above.

Setting `OTEL_EXPORTER_OTLP_ENDPOINT` for traces does not start usage export.
Without the endpoint the gateway makes no connection, exporter or meter provider (pinned by `TestUsageOTLPMetricsOffMakesNoExporter`).

The meter provider is the gateway's own and is not installed as the global provider, so nothing else in the process starts exporting metrics because of this flag.

## Instruments

All three are monotonic `Int64Counter`s under the instrumentation scope `github.com/lkhun9311/gpu-mlops-platform-control-plane/internal/gateway/usage`.

| Name | Unit | Counts |
|---|---|---|
| `gpuaas.usage.requests` | `{request}` | ledger rows inserted |
| `gpuaas.usage.input_tokens` | `{token}` | `input_tokens` of those rows |
| `gpuaas.usage.output_tokens` | `{token}` | `output_tokens` of those rows |

The names sit under `gpuaas.usage`, not `gpuaas.gateway.usage`.
A collector converting to Prometheus would turn `gpuaas.gateway.usage.requests` into `gpuaas_gateway_usage_requests_total`, the name of the series `/metrics` already serves, and a backend receiving both would add them together.

Token counters are moved only by a positive count, as the Prometheus series are.
A refused or estimated record, or one whose response carried no usage, adds one request and no token data point.
The ledger keeps tokens only for `engine_final` and `engine_partial` records (a schema CHECK), so an estimated record's `content_events` are not exported as tokens.
Cost is not exported: the ledger row carries `cost_usd` and its `price_source`, and a pipeline that prices from tokens has no use for a second price.

## Attributes

Every data point carries exactly `tenant`, `model`, `outcome`, `accuracy` (pinned by `TestUsageOTLPCountersReconcileWithTheLedger`).
The one exception is the overflow data point described below, which the SDK marks `otel.metric.overflow=true`.

| Attribute | Values | Where it comes from |
|---|---|---|
| `tenant` | one per tenant in the api-keys Secret | resolved from the API key, never from the request body |
| `model` | one per model an InferenceDeployment serves, or `""` | `""` for every `refused` record |
| `outcome` | `completed`, `cut_short`, `incomplete`, `refused`, `failed` | `usage.Outcome*` |
| `accuracy` | `engine_final`, `engine_partial`, `estimated`, `unknown` | `usage.Accuracy*` |

The resource carries `service.name=gpuaas-gateway` and a random `service.instance.id` per process start.
`OTEL_RESOURCE_ATTRIBUTES` overrides either, and `OTEL_SERVICE_NAME` the name.
The instance id is what keeps the replicas' cumulative counts as separate series.

## Cardinality

The attribute values a caller chooses are kept out.
A refused request's model is whatever its body named, so refused records are labelled with an empty model, as the Prometheus series already were.
A record with any other outcome was handed to a backend, which happens only after `resolveBackend` found an InferenceDeployment for the model, so its model is one an operator deployed.
The tenant is the value stored in the api-keys Secret, which the operator writes.
`outcome` and `accuracy` are closed sets enforced by the ledger's CHECK constraints.

So each instrument holds at most tenants × (deployed models + 1) × 5 × 4 series per process, every factor set by the operator.

That can still be large for a big fleet, so the meter provider is built with a cardinality limit of 2,000 data points per instrument (`usageMetricCardinalityLimit`).
The SDK default is also 2,000 today; it is set in code so an SDK upgrade cannot move it.
Past the limit the SDK adds new series into one `otel.metric.overflow=true` data point: the totals stay whole and only the per-tenant split of the excess is lost (pinned by `TestUsageOTLPMetricsOverflowKeepsTheTotal`).
A billing consumer should alert on any overflow data point, since a tenant's usage in it cannot be attributed.

## Temporality: cumulative

Cumulative is fixed in code with `WithTemporalitySelector`, applied after the environment, so even `OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta` does not change it (pinned by `TestUsageOTLPExporterIgnoresADeltaPreference`).

Under delta, each export carries only what happened since the last one, and an export the collector never receives is usage gone for good.
Under cumulative, the next successful export carries the whole count again, so a dropped export only delays the numbers.
A restart starts a new series (new `service.instance.id`, new start time), which is the reset a cumulative consumer already handles.
A consumer that wants deltas can derive them in the collector (the contrib `cumulativetodelta` processor), where the loss risk is the consumer's own choice.

## Where the counters move, and the reconciliation contract

The counters move in `gateway.ObserveUsageWritten`, the recorder's `onWritten` hook, which is also where the Prometheus usage series move.
The recorder calls it once for each row its insert created (`Recorder.settle` with the `written` slice).

Not at `usageTrace.finish`, where the handler submits the record, because a submitted record can still fail to become a row:

- the queue is full (`Submit` counts it lost);
- the store refuses it for a CHECK it violates (counted lost, never retried);
- every attempt to write it fails on the in-memory queue (counted lost);
- the ledger already holds its `entry_id`, as after a spool replay (inserted nothing, so not counted again).

Counting at submit would report all four as billed usage; counting at the hook counts none of them.
`TestUsageOTLPCountersReconcileWithTheLedger` writes a mix (completed, cut_short, failed, two refused, estimated, one record the store refuses and one duplicate entry) through a real store and checks each OTLP series against the rows the ledger holds.

The contract, for one gateway process (one `service.instance.id`):

1. The final cumulative value of `gpuaas.usage.requests` for an attribute set equals the number of ledger rows that process inserted with those values, the model read as `""` for refused rows.
2. The same holds for the token counters against the sums of `input_tokens` and `output_tokens`.
3. Summed over every process that wrote a ledger file, the counts equal the rows of that file, before retention deletes any.
   A spool replay is counted by the process that inserts it, which is the process whose start time the row was written after.

Where the two can differ, the ledger is right:

- A process killed without its exit steps (SIGKILL, OOM) loses whatever it counted since its last **successful** export; the rows are in the ledger.
  While exports succeed that is at most one export interval of rows.
  When the collector has been unreachable, it is everything since the collector was last reached, which has no bound but the outage: a gateway killed after a 30-minute collector outage loses 30 minutes of counts.
  So a reconciliation window must not be sized from the export interval alone; it has to cover the longest collector outage a process can outlive, and the gap is read from `/usage/records`.
  With a clean exit the flush runs after the ledger closes, so the rows the close writes are in the last export (pinned by `TestUsageOTLPMetricsExportsWhatTheLedgerWrote`).
- A startup that fails after the ledger started (tracing setup or a listener) runs the ledger's exit steps and the metrics flush before exiting (`startListening`, pinned by `TestUsageExitStepsRunWhenStartupFailsAfterTheLedger`).
  A spooled recorder starts writing the previous process's records as soon as it is made, and a row written then and never exported would be missing from OTLP for good, because the next start finds it present and counts nothing.
- An export that fails for longer than the exporter's retry window is caught up by the next one, because the values are cumulative; one that fails until the process exits is lost.
- Retention deletes ledger rows; the counters are not moved by deletion.

So the OTLP counts are never above the ledger's for the same process, and a consumer reconciling the two can treat any shortfall as missed exports and read the gap from `/usage/records`.
