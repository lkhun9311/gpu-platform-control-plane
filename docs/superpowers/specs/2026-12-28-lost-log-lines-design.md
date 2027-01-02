# Which log lines are missing, and who says so

Date: 2026-12-28.
Issue: #1144, part of #953.
Scope: `internal/gateway` (request lines), `internal/incident`, `platformctl log-check`, `config/incident-logs`, `config/prometheus`, and `hack/log-loss`.

Status: the code and its tests are done.
The study is [registered](2026-12-28-log-loss-registration.md), and [its first run](#the-first-registered-run) refuted one prediction.
What it found was changed, and the second and third runs are no result.
In [the fourth](#the-fourth-registered-run) every prediction held, after the scorer was corrected once more.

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
   That line waits for every request to finish, and is left out when the drain runs out of time first, because a cut request may still owe its last line.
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
A process lived at the beginning or the end of a time when something of it is stored from beyond that edge.
A living gateway writes a mark every ten seconds, so the report reads 30 s further on both sides than the minute around the request.
A hole at an edge then lies between two stored numbers like any other, and no loss is let pass because it is near an edge.
Where no line is stored in those 30 s either, the report looks further for the nearest line on that side and names it as the end of the gap.
A report on a request that ended under a minute ago says that the last lines cannot be judged yet, so "not charged" becomes unknown there too.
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

**This is no result.**
Each cell ran once on kind, on one machine, with stub engines.
It shows that the runner, the numbers and the alerts work together, and it says nothing about how much another run or EKS would lose.

The catch-up times of the first two rehearsals are withdrawn.
They compared all stored lines with the old ones, so new lines could stand for old ones that were still missing.

The first rehearsal used a fault of 90 s.

| Cell | Tenant | Lines sent | Stored | Lost | Stored twice | Caught up after | Alerts that fired |
|---|---|---:|---:|---:|---:|---:|---|
| `healthy` | `team-a` | 10,800 | 10,800 | 0 | 0 | | none |
| `healthy` | `team-b` | 10,800 | 10,800 | 0 | 0 | | none |
| `rotate` | `team-a` | 54,000 | 54,000 | 0 | 0 | | none |
| `rotate` | `team-b` | 54,000 | 54,000 | 0 | 0 | | none |
| `flood` | `team-a` | 10,800 | 10,800 | 0 | 0 | | none |
| `flood` | `team-b`, the flooder | 587,673 | 587,673 | 0 | 0 | | none |
| `store` | `team-a` | 10,800 | 10,800 | 0 | 0 | 5.9 s | `GatewayLogNotChecked` |
| `store` | `team-b` | 10,800 | 10,800 | 0 | 0 | 5.9 s | `GatewayLogNotChecked` |
| `collector` | `team-a` | 10,800 | 10,800 | 0 | 1,785 | 2.0 s | none |
| `collector` | `team-b` | 10,800 | 10,800 | 0 | 1,785 | 2.0 s | none |
| `collector-kill` | `team-a` | 10,800 | 10,764 | 36 | 0 | 0.7 s | `GatewayLogLinesMissing` |
| `collector-kill` | `team-b` | 10,800 | 10,764 | 36 | 0 | 0.7 s | `GatewayLogLinesMissing` |
| `rotate-stopped` | `team-a` | 54,000 | 31,524 | 22,476 | 0 | 3.4 s | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `rotate-stopped` | `team-b` | 54,000 | 31,524 | 22,476 | 0 | 3.4 s | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `node` | `team-a` | 1,725 | 1,725 | 0 | 0 | | `GatewayLogSilent` |
| `node` | `team-b` | 1,725 | 1,725 | 0 | 0 | | `GatewayLogSilent` |

- Both cells that lost lines raised an alert, and the report named the span.
  The numbers showed 72 missing lines where the client's record showed 72, and 44,959 where it showed 44,952.
  The marks are numbered too, and the client knows nothing of them.
- The healthy cell, the rotated one and the flood raised no alert and named no gap.
- **Two predictions were refuted**: no alert fired in `collector`, and no line was lost in `node`.
  [The registration](2026-12-28-log-loss-registration.md#changed-after-the-rehearsal) says what was changed for it.
- The store grew by 18.3 bytes for each line, which is 0.051 GiB for a million requests.
  Stub requests are alike and compress well, so real ones will cost more.

The second rehearsal ran the four cells that the change touches, with a fault of 180 s, once each.
No prediction as it is now registered was refuted.
The scorer calls it no result, because four cells are not in it.

| Cell | Tenant | Lines sent | Stored | Lost | Stored twice | Caught up after | Alerts that fired |
|---|---|---:|---:|---:|---:|---:|---|
| `store` | `team-a` | 16,200 | 16,200 | 0 | 0 | 2.3 s | `GatewayLogNotChecked` |
| `store` | `team-b` | 16,200 | 16,200 | 0 | 0 | 2.3 s | `GatewayLogNotChecked` |
| `collector` | `team-a` | 16,200 | 16,200 | 0 | 1,794 | 3.5 s | `GatewayLogSilent` |
| `collector` | `team-b` | 16,200 | 16,200 | 0 | 1,794 | 3.5 s | `GatewayLogSilent` |
| `rotate-stopped` | `team-a` | 81,000 | 30,162 | 50,838 | 0 | 3.3 s | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `rotate-stopped` | `team-b` | 81,000 | 30,162 | 50,838 | 0 | 3.3 s | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `node` | `team-a` | 1,731 | 1,731 | 0 | 0 | | `GatewayLogSilent` |
| `node` | `team-b` | 1,731 | 1,731 | 0 | 0 | | `GatewayLogSilent` |

In `rotate-stopped` the numbers showed 101,693 missing lines and the client's record 101,676.

The third rehearsal ran all eight cells once, with the rules as they are registered now, and no prediction was refuted.

| Cell | Tenant | Lines sent | Stored | Lost | Stored twice | Caught up after | Alerts that fired |
|---|---|---:|---:|---:|---:|---:|---|
| `healthy` | `team-a` | 16,200 | 16,200 | 0 | 0 | | none |
| `healthy` | `team-b` | 16,200 | 16,200 | 0 | 0 | | none |
| `rotate` | `team-a` | 81,000 | 81,000 | 0 | 0 | | none |
| `rotate` | `team-b` | 81,000 | 81,000 | 0 | 0 | | none |
| `flood` | `team-a` | 16,200 | 16,200 | 0 | 0 | | none |
| `flood` | `team-b`, the flooder | 815,199 | 815,199 | 0 | 0 | | none |
| `store` | `team-a` | 16,200 | 16,200 | 0 | 0 | 26.1 s | `GatewayLogNotChecked` |
| `store` | `team-b` | 16,200 | 16,200 | 0 | 0 | 26.1 s | `GatewayLogNotChecked` |
| `collector` | `team-a` | 16,200 | 16,200 | 0 | 1,790 | 3.3 s | `GatewayLogSilent` |
| `collector` | `team-b` | 16,200 | 16,200 | 0 | 1,790 | 3.3 s | `GatewayLogSilent` |
| `collector-kill` | `team-a` | 16,200 | 16,188 | 12 | 0 | 1.7 s | `GatewayLogLinesMissing` |
| `collector-kill` | `team-b` | 16,200 | 16,188 | 12 | 0 | 1.7 s | `GatewayLogLinesMissing` |
| `rotate-stopped` | `team-a` | 81,000 | 30,049 | 50,951 | 0 | 1.5 s | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `rotate-stopped` | `team-b` | 81,000 | 30,048 | 50,952 | 0 | 1.5 s | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `node` | `team-a` | 1,728 | 1,728 | 0 | 0 | | `GatewayLogSilent` |
| `node` | `team-b` | 1,728 | 1,728 | 0 | 0 | | `GatewayLogSilent` |

- In `collector-kill` the numbers and the client's record both showed 24 missing lines.
  In `rotate-stopped` the numbers showed 101,920 and the client's record 101,903.
- The rule for the catch-up mattered in `store`.
  On the same record the first rule says 2.1 s, when 432 old lines were still missing, and the last 48 of them came at 26.1 s.
  In the other three cells both rules give the same time.
- The store grew by 18.3 bytes for each line, which is 0.051 GiB for a million stub requests.

## The first registered run

Three repetitions of all eight cells on kind, at 3eb3029fe, on 2026-12-29.
**Verdict: refuted.**
In `flood` the quiet tenant lost lines in every repetition, and the report that was asked for did not name them.
No other cell refuted a prediction.

Lines lost in each repetition:

| Cell | Tenant | Lines sent in each | First | Second | Third |
|---|---|---:|---:|---:|---:|
| `healthy`, `store`, `collector` | each | 16,200 | 0 | 0 | 0 |
| `rotate` | each | 81,000 | 0 | 0 | 0 |
| `flood` | `team-a` | 16,200 | **540** | **146** | **960** |
| `flood` | `team-b`, the flooder | 1,006,155 to 1,096,350 | 35,123 | 8,919 | 64,996 |
| `collector-kill` | each | 16,200 | 12 | 36 | 12 |
| `rotate-stopped` | each | 81,000 | 52,926 | 51,657 | 52,989 |
| `node` | each | 1,728 to 1,731 | 0 | 0 | 0 |

- `GatewayLogLinesMissing` fired in every cell that lost a line.
  The numbers showed 35,664, 9,065 and 65,958 missing lines in `flood`, where the client's record showed 35,663, 9,065 and 65,956.
- The store caught up 50.7 s, 49.7 s and 53.3 s after it came back in `store`, and in 5 s or less in the other cells that have such a time.
- The store was killed at its memory limit during each flood, by the study's own question.
  [The amendment](2026-12-28-log-loss-registration.md#amended-after-the-first-registered-run) has the cause, how it was checked and what was changed.

`flood` and `rotate-stopped` were then rehearsed once with the changes, which is no result.
The flood lost none of 1,112,445 lines and the store was not killed.
`rotate-stopped` lost 36,333 of 81,000 lines of each tenant.

## The third registered run

Three repetitions of all eight cells on kind, at fbb2c4417, on 2026-12-30.
Every prediction held with the scorer of that day.
Scored with [the rules of the fourth run](2026-12-28-log-loss-registration.md#amended-before-the-fourth-registered-run) it is no result, so its figures are not used.

## The fourth registered run

Three repetitions of all eight cells on kind, at f373aadf5, on 2027-01-01.
**Verdict: every prediction held, with one correction of the scorer after the run.**
The scorer as it was registered gave no result, because of one scrape from 0.449 s before one of the 24 cells.
[The amendment](2026-12-28-log-loss-registration.md#amended-after-the-fourth-registered-run) has the cause and what was changed.

Lines lost in each repetition:

| Cell | Tenant | Lines sent in each | First | Second | Third | Alerts |
|---|---|---:|---:|---:|---:|---|
| `healthy` | each | 19,800 | 0 | 0 | 0 | none |
| `rotate` | each | 99,000 | 0 | 0 | 0 | none |
| `flood` | `team-a` | 19,800 | 0 | 0 | 0 | none |
| `flood` | `team-b`, the flooder | 1,160,445 to 1,324,077 | 0 | 0 | 0 | none |
| `store` | each | 19,800 | 0 | 0 | 0 | `GatewayLogNotChecked` |
| `collector` | each | 19,800 | 0 | 0 | 0 | `GatewayLogSilent` |
| `collector-kill` | each | 19,800 | 24 | 36 | 24 | `GatewayLogLinesMissing` |
| `rotate-stopped` | each | 99,000 | 34,812 | 32,712 | 33,735 | `GatewayLogLinesMissing`, `GatewayLogSilent` |
| `node` | each | 5,328 to 5,331 | 0 | 0 | 0 | `GatewayLogSilent` |

- **The quiet tenant lost no line in any flood**, where the first run lost 540, 146 and 960.
- Lines are still lost when a collector is killed and when files rotate while no collector runs.
  An alert fired in each of those six cells.
- In `rotate-stopped` the numbers showed 69,635, 65,435 and 67,481 missing lines, where the client's record showed 69,624, 65,424 and 67,470.
- `collector` stored 5,391 to 5,393 lines of each tenant twice, and no line was lost.
- In `node` 885, 1,046 and 1,013 requests around the fault are unsettled, and whether a line of them was lost is not known.

## Limits

- The fourth run is three repetitions on one machine.
- The scorer refuses a record that is missing, cut or of another shape.
  It does not detect a record that somebody forged.
- A cell with several losses is judged by the first one: the report has to name that one.
- **A reader's question can still kill the store**, because the store has no bound on the memory of one question, and then the lines of the last second or more are lost.
  The alert and the report name them.
- After the store was away, old lines went on arriving for up to 53 s.
  A report made in that time can name lines as missing that are still on their way.
- A log path that is broken for under two minutes and loses nothing may raise no alert.
- The flood was limited by 32 connections to stub engines on one machine.
  A faster gateway can fill a file sooner than the collector reads it.
- On kind the client, the nodes and the store share one clock.
  On EKS they do not, and that runner does not exist yet.
