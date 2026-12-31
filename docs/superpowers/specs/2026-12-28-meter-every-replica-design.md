# Metering every gateway replica

Date: 2026-12-28.
Issue: #1145.
Scope: `config/gateway-ha-metered`, `cmd/gateway` (one start-up line), `services/control-api` (which ledgers are read and
which hold an invoice), and the kind rehearsal in `hack/meter-replicas`.
No CRD, no ledger schema in the gateway and no change in billing.

Status: the code and its tests are done.
Its cells ran on kind on 2026-12-29, in [the rehearsal of the EKS run](2026-12-28-kind-studies-eks-registration.md#the-rehearsal-a-paid-run-needs), and that record passed.
A rehearsal is not a result, so no figure below is one.

## Question

Can usage from every gateway replica reach one correct invoice while replicas are killed, replaced and rolled?

## What was there

- `config/gateway-ha` runs three replicas and sets no `--usage-ledger-path`, and the gateway started that way without a word.
- The replicas are Pods of a Deployment, so a new Pod has a new name, a new address and no volume of its own.
- The control API read a list of names and URLs, and a window was complete once every listed source had been read past its end.
  Taking a source off the list also took away its hold, so rows left on its volume were never missed.

## Decision

1. **A StatefulSet with a headless Service.**
   `config/gateway-ha-metered` turns the Deployment of `config/gateway-ha` into a StatefulSet by a patch, so limits, drain
   and spread stay in one place.
   Replica `i` is `gateway-<i>`, at `gateway-<i>.gateway-replicas`, with its own claim for the ledger and the spool.
   Claims are kept when the set is scaled down or deleted.
   The price is that a rolling update serves from two replicas at a time, because a surged Pod would need the volume of the
   one it replaces.
2. **One source per replica**, from one `replicated-sources` entry that names the StatefulSet and its replica count.
3. **The count may be wrong, and an invoice may not be wrong with it.**
   - A replica above the count is found by its DNS name, recorded before any ledger is read in that pass, and read.
   - A replica that is gone holds every window after its last read until an administrator retires it with the time it stopped.
     The span between the two becomes a gap, which needs a settlement like any other.
   - A retirement is refused while the source is configured or has an address, and when a row of it ended at that time or later.
     A replica that comes back takes its retirement back.
4. **A gateway without a ledger says so at start-up**, whatever its replica count, because it cannot see how many run beside it.

## Alternatives

| Alternative | Why not |
|---|---|
| Keep the Deployment and give each Pod a volume | A generic ephemeral volume is deleted with its Pod, and with it every row that nobody had read. |
| Keep the Deployment and find Pods through the API server | The control API would need to list Pods, and a replaced Pod is a new source each time, so every rollout leaves sources behind that hold invoices. |
| One ledger that all replicas write | SQLite needs one writer, and a shared database would put a network write, and its outage, on the request path. |
| Replicas push their rows to the control API | The gateway would need its address and credentials and a queue for its outages. The spool and the cursor already do that without the gateway knowing a reader. |
| A sidecar that ships the ledger | It is a second process that has to be alive for the last rows of the first one, which is the case that matters. |
| Let a source leave the configuration and stop holding | It is what the code did, and it closes an invoice over rows that exist. |
| Retire a removed replica automatically | Nothing the control API can see tells a replica that is gone for good from one that will be back with its volume. |

## What the platform cannot account for

| Request | Why | What the invoice does |
|---|---|---|
| In flight when a process is killed | Its record is written when its response ends, and the process ended first. | Held: the next start of that replica writes a loss row for the span. |
| Recorded on a volume that is lost, or on a removed replica's volume, after its last read | The only copy is on that volume. | Held by the gap from the last read to the new file's first mark or to the stop time. |
| Written to the spool less than `--usage-spool-fsync-interval` before a node or power loss | The page cache went with the node. A killed process alone loses nothing it had written. | Held: the exit was unclean. |
| Refused before it reached a replica, or sent to one that was already gone | No gateway saw it. | Nothing: it was not served. |
| Served by a gateway without a ledger | It was never recorded. | **Nothing.** Only the start-up line says so, so a leftover Deployment has to be deleted when this profile is applied. |
| Served by a Pod behind the replicas' Service that has no replica's name | Its ledger cannot be told from another's. | Held: no source is read until the Pod is gone or its name is found, up to 100 names above the last one known. |
| Served by a replica that started during a pass, before the next pass meets it | The pass had already listed the replicas. | Held from the next pass on. An invoice that closes in between, for a window that ends in the same moment, misses it. |

The gap says which replica and which span, and not how many requests or whose, so every tenant's invoice for the window is
held and an administrator decides for each.

Adding a replica opens a gap too: its file was created inside some window, and nothing before it can be vouched for.
The first invoice after a scale-up to a new ordinal therefore needs one decision per tenant.
An ordinal that ran before keeps its volume and needs none.

A force-deleted Pod can still be running when its successor opens the same volume, and then two processes write one ledger.
The rehearsal deletes with a second of grace instead.

## Acceptance

`hack/meter-replicas/score.py` registers the cells, and missing evidence is NO RESULT, never a pass or a zero.

| Acceptance | Cell | What has to hold |
|---|---|---|
| Every completed request is on exactly one invoice, with no fault | `steady`, `after` | One row, one line and the client's own token counts for each, and an invoice that closes by itself. |
| A killed replica that keeps its volume loses no recorded request | `kill`, `replace` | The same. After `kill` the invoice is held for the span of the kill until it is settled. A replaced Pod may leave a gap or none, and the invoice then follows it. |
| A lost volume leaves the invoice open and names the span | `volume-lost` | Rows are lost on purpose, the invoice stays open, and the gap names the replica and covers the loss. |
| A rolling update with the control API down loses nothing recorded | `roll` | Every Pod is new, no ledger was read meanwhile, no gap, and an invoice that closes by itself. |
| The runs state what cannot be accounted for, and why | every cell | Requests with no row are counted by reason, and an answer that was cut outside every gap is a failure. |

`scale-down` goes beyond the issue: it lowers the configured count first, then the replicas, and follows the removed one
from holding the invoice to its retirement.

## Result

One kind run on 2026-12-28 at 11f652444 passed all seven cells.

| Cell | Requests sent | Completed | Rows in the platform's ledger | Invoice |
|---|---|---|---|---|
| `steady` | 520 | 520 | 520 | closed by itself |
| `kill` | 554 | 548 | 548 | settled after the gap |
| `replace` | 581 | 581 | 581 | closed by itself |
| `volume-lost` | 856 | 856 | 797 | stays open |
| `roll` | 1376 | 1376 | 1376 | closed by itself |
| `scale-down` | 977 | 977 | 922 | settled after the gap |
| `after` | 528 | 528 | 528 | closed by itself |

- In the five cells that lose no volume, the client's token counts equal those of the replicas' ledgers, and no request is there twice.
- In `kill` six requests got no complete answer. Four were cut when the process died and two got no answer at all.
- In `volume-lost` the 59 requests without a row were completed and had been recorded only on the volume that the cell destroys.
- In `scale-down` the control API is down on purpose while the replica goes, so its last 55 rows stay on a volume that nobody reads.
  A removal that waits until the control API has read the replica was not measured.
- An earlier run at 3f681c6bb passed the same seven cells, before the control API compared the Service's addresses with the replicas it found.
- Two runs before that stopped in the setup and measured nothing: Redis was started with saving to disk, which the gateway refuses, and a request reached the old control API while it stopped.
- These checks came after the run.
  The scorer now compares every invoice line's tokens with its copied row and every copied request ID with the replica's row, and this run passes with both.
  A source named like a replica stops the start, and a Service without any address stops the pass; only tests cover these two.

## Limits

- The client does not learn which replica answered, so a lost request is tied to the lost volume by its time and not by name.
- kind runs the three replicas on one node with a CPU stub engine, so a lost node, a volume bound to one zone and a real
  engine are not covered.
  A move to another node with its volume ran on EKS on 2026-12-31 and is [a result of its own](../../../results/2026-12-31-metered-replicas-eks/README.md).
- `hack/meter-replicas` reuses the setup of `hack/billing-e2e-kind.sh`, so its prices and rates are rehearsal values.
