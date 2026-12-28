# Which log lines are missing, and who says so

Date: 2026-12-28.
Issue: #1144, part of #953.
Scope: `internal/gateway` (request lines), `internal/incident`, `platformctl log-check`, `config/incident-logs`, `config/prometheus`, and `hack/log-loss`.

Status: the code and its tests are done.
The study is [registered](2026-12-28-log-loss-registration.md) and has not been run, so no figure below is a result.

## Problem

The log path of `config/incident-logs` loses lines in four known ways: with a killed collector, with a file that was rotated or deleted before it was read, with a node, and with a Pod nobody collects.
To a reader of the store a lost line looked like a line that was never written.
So `platformctl incident` could say "no handling is stored" when the truth was "the lines are gone".

## Decision

1. **The gateway numbers its request lines.**
   Each carries `log_writer`, a random ID of the process, and `line_no`, which counts from one without a break.
   A number that is missing between two stored ones is a lost line, whatever lost it.
2. **The gateway says that it lives and that it ends.**
   It writes a mark every ten seconds and one line when it stops in good order.
   A number cannot show what is missing after the last stored line, and this can: a process that went quiet without its last line has lines that may be missing.
3. **The store counts.**
   One query asks for the lowest number, the highest and how many different ones there are, for each process and each ten seconds.
   No line travels, and a line stored twice counts once.
4. **Two readers use the same function.**
   `platformctl incident` names each gap around the request among what it left out, so "not charged" becomes unknown.
   `platformctl log-check -listen` asks every 15 s and serves four gauges, which the alerts read.

| Alert | Says |
|---|---|
| `GatewayLogLinesMissing` | the numbers of a gateway have a hole |
| `GatewayLogSilent` | a gateway stopped appearing and never said that it ended |
| `GatewayLogNotChecked` | the store has not answered for over a minute |
| `GatewayLogNotStored` | a gateway writes lines, by its own metric, and the store is not known to hold one |

The last one is the only one that does not start from the store, because a store cannot name a Pod it never heard of.

A line is missed only once it is 30 s old, because batches arrive late and out of order.
The check looks ten minutes back, so its alert ends ten minutes after the loss, and the report goes on naming the gap for as long as the store keeps the lines beside it.

## What the collector already exports

It was looked at first, with the pinned image and its metrics turned on.

| Series | Why it does not answer the question |
|---|---|
| `otelcol_receiver_accepted_log_records_total` | Counts what was read, for one receiver and not for one Pod. A file rotated before it was read adds nothing, and a file read again after a restart adds its lines once more, so a loss and a repeat can cancel out. |
| `otelcol_exporter_queue_size`, `otelcol_receiver_refused_log_records_total` | Say that the path is slow now, not that a line is gone. |
| all of them | End with the collector, and two of the faults end the collector. |

They stay off, because nothing here needs them.

## Alternatives

| Alternative | Why not |
|---|---|
| Compare the gateway's count of lines with the collector's | It needs a count for each Pod, which the collector does not have, and a line read twice hides a line that was lost. |
| Compare the gateway's count with the store's | Prometheus reads the first every 15 s and the store sees the lines later, so the two never agree on a busy gateway. It also says how many and never when. |
| `vmalert` beside the store | It needs no code, but the rule would be written a second time for the report, and `promtool` could not test it. |
| Let the report compare lines with usage rows | The ledger has only requests that reached a backend, and it can be the source that is missing. |
| Number each tenant's lines | It names whose line was lost, but a counter for each tenant has a last line for each tenant, and the silence of one that sends nothing would look like a loss. |
| A persistent queue in the collector | It would lose fewer lines when a collector is killed, and says nothing about the others. It can be added when the study shows what a kill costs. |

## What it does not see

- **Whose lines are missing.** The number belongs to the process, so a gap says how many lines and when, and no tenant.
- **Lines that are not request lines.** The gateway's own errors, the control API, billing and the engines write no number, so a loss among them is still silent.
- **How many lines a lost node cost.** The report names the time of the last stored line and that the process never ended.
- **A gateway that was killed and whose lines are all stored.** It is named as silent too, because its last words cannot be told from lost ones.
- **A silent gateway in an old incident.** A replica that went silent over an hour before the request is not named, because it had most likely ended.
- **A Pod nobody collected**, once Prometheus no longer has its metric. The report cannot name it.
- An install whose gateways are older than this change gets "no numbered line" in each report, and unknown where it said "not charged" before.

The log check holds the reader's token of the store and is one more Pod.
It is a Pod of its own because one beside the store would go down with it.

## What was checked

| Check | What it shows |
|---|---|
| `internal/gateway`, `internal/incident`, `cmd/platformctl` tests | numbers without a break under concurrent requests, each kind of gap, the exit status and the metrics |
| `hack/check-gateway-monitoring.sh` | each alert fires and resolves, and stays quiet beside a healthy gateway |
| `hack/incident-logs-store-check.sh` | the shipped collector, store and query name a hole of seven lines and a silent gateway, also after every line was stored twice |
| `hack/log-loss/mutate.py` | the scorer refuses missing evidence and refutes an unnamed loss |

## Rehearsal

REHEARSAL_PLACEHOLDER
