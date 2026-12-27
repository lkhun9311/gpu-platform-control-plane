# Explain a failed request after its Pods are gone, and say whether it was charged

Date: 2026-12-27.
Issue: #1132, part of #953.
Scope: `internal/gateway` (request lines), `internal/incident` and `platformctl incident`, one read-only route in each of
`services/control-api` and `services/billing`, `config/incident-logs`, and `hack/incident-kind.sh`.
No CRD and no controller changes.

## Problem

Container logs are deleted with their Pod.
The trace, the usage ledger and the invoice survive, but nothing joins them to a log line.
So a cut stream can be seen on an invoice, or missing from one, and nobody can say why.

## What each source can prove

| Source | Proves | Cannot prove |
|---|---|---|
| Gateway log lines | the request arrived, which backend it went to, how the gateway ended it | anything after the last line; a line never collected looks like a line never written |
| Trace (Jaeger) | which step took the time, and that a step failed | a killed gateway's root span, which is exported only when it ends; an unsampled request |
| Usage row (control API) | the outcome and the engine's token count of one handling | why it failed; a row lost with a killed process |
| Ledger gaps and mark (control API) | from when to when rows may be missing | which requests they were |
| Invoice line (billing) | the amount of one handling, and whether the invoice is final | why; anything before the window is rated |

One request ID can name several handlings, because a client may retry with the same ID.
Each handling has its own entry ID, which the gateway mints and the ledger and the invoice already use as their key.
The gateway now writes it on every line of the request, so a handling with no usage row is still seen.

## The log path

The collector is the OpenTelemetry Collector the tracing overlay already uses, in its `k8s` distribution, because the core
one has no file receiver.
It runs as a DaemonSet of its own, reads `/var/log/pods`, and takes the namespace, Pod and container from the file path.
It therefore needs no Kubernetes API permission at all, and its ServiceAccount has no token.

| Store | For | Against |
|---|---|---|
| **VictoriaLogs, one binary** | indexes every field, so a request ID needs no label design; takes OTLP; bounds retention by days and by bytes | one replica, one volume |
| Loki, one binary | widely known | a request ID must not be a label, so each lookup scans the window; retention needs the compactor |
| Files written by the collector | no server | no query, and the command would need the node or the volume |

VictoriaLogs is chosen: the only question asked here is one ID across a few days, which is its cheapest query.
OpenSearch was not compared further, because its heap alone is larger than the rest of this overlay.
Retention is 7 days or 2 GiB, whichever comes first.

## Names every service uses

`request_id`, `trace_id`, `tenant`, `entry_id`, beside `ts`, `level`, `msg`.
The gateway writes them from one logger put in the request's context.
The JVM services rename Micrometer's `traceId` and write `request_id` and `tenant` from the MDC.
The operator handles no request, so it has none of the first four; its lines are found by time.

The request lines are `request accepted`, `request handed to backend` and `request finished`.
They are written only with `--request-log`, and they go past the process logger, because that logger samples: it keeps one
in a hundred repeats of a message above a hundred a second, and a dropped line would read as a request that never came.

## What is never stored

A credential, a prompt and generated text.
Three rules hold this, each on its own:

1. The gateway's request lines carry a fixed set of fields, none of them read from the body.
   The model is the exception, and it is written only after a deployment serving that name was found.
2. The collector keeps an allow-list of fields and deletes the rest, stack traces included.
   A line that is not JSON, which is every engine line, is stored as a fixed marker unless it matches a short list of
   lifecycle messages, because an engine may print a prompt.
3. What is left is scanned for a bearer token, a platform key and a JWT, and those are masked.

The request ID is the caller's own text, so a caller who puts a secret there stores it; it is cut to 256 bytes, as the ledger
does.

## The command

`platformctl incident -request-id ID` prints each source's state, one timeline per handling, and a verdict.

A source is *answered*, *empty* or *missing*, and the last two are printed with the reason.
Empty says that the source answered and knows nothing of the request, which is not evidence that nothing happened.

`incident.Decide` is the only place that makes the verdict:

- **charged**: a final invoice holds a line for the handling with an amount above zero.
- **not charged**: the ledger holds the row, a final invoice holds its line, the amount is zero, and both agree on the tokens.
  A request refused before a tenant was known has no row by design; it is not charged only if the gateway's finish line says
  so and the ledger answered with no row.
- **unknown**: everything else, always with the reason.

The request as a whole is charged if any handling was.
It is not charged only if every handling was not and the log store answered, because without the logs a killed handling
that left no row would go unseen.
A line in an invoice that is not final is unknown: billing can still change it.

So a gateway killed during a stream gives unknown, and stays so.
The ledger records a gap over it, and billing never finalizes a window with a gap.
That is the honest answer, not a defect of the command.

## Alerts

Two of the three faults had no rule: `GatewayRestartedInPlace` and `GatewayUsageNotCollected` are new.
The engine fault gets `GatewayResponsesCutShort`, because a stream cut after its 200 is not in the 5xx series.
`GatewayUsageNotCollected` counts reads of the usage export at the gateway, because the control API serves no metrics.
It cannot fire while the gateway itself is down.

## What this does not show

The kind run uses a stub engine, so it says nothing about what a real engine prints.
The store has one replica: a lost volume loses the logs, and the command then says so.
EKS with a real engine is a separate step.
