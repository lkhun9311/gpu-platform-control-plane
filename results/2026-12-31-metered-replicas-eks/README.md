# Three metered gateway replicas on EKS, 2026-12-31

**A gateway replica that was moved to another node got its ledger volume back and was ready 26 to 29 s after the deletion, in three moves.**
**Every request that completed was on exactly one invoice, except the 114 whose record two cells destroy or leave behind on purpose.**

All four predictions of [the registration](../../docs/superpowers/specs/2026-12-28-kind-studies-eks-registration.md) held, and the run is a PASS by its rules.

## Setting

| Part | Value |
|---|---|
| Commit | `d98898342`, `dev` at `9afa2b57e` with the record of the rehearsal added |
| Cluster | EKS, two Spot `t3.large` in one zone, no GPU |
| Volumes | EBS `gp3`, one ledger for each replica |
| Gateway | three replicas with Redis |
| Engine | the repository's CPU stub |
| Load | eight clients inside the cluster that stream answers one after another |

## The moves

The node of `gateway-1` was closed, the Pod was deleted, and the replica had to come up on the other node.

| Move | Deletion to ready | Volume seen detached | Volume seen attached | Container started |
|---|---|---|---|---|
| 1 | 29 s | 14.0 s | 16.2 s | 17 s |
| 2 | 26 s | 11.0 s | 13.0 s | 14 s |
| 3 | 27 s | 12.8 s | 15.2 s | 16 s |

The registered bound was 120 s, a guess made before any run.
The two volume columns are the times at which the reader saw the change, and it ran 0.1 to 0.9 s behind the cluster.
No request failed during the three moves, because the other two replicas went on answering.

## The cells

| Cell | Requests sent | Completed | Rows in the platform's ledger | Invoice |
|---|---|---|---|---|
| `steady` | 524 | 524 | 524 | closed by itself |
| `move-1` | 767 | 767 | 767 | closed by itself |
| `move-2` | 746 | 746 | 746 | closed by itself |
| `move-3` | 772 | 772 | 772 | closed by itself |
| `kill` | 623 | 616 | 616 | settled after the gap |
| `replace` | 703 | 703 | 703 | closed by itself |
| `volume-lost` | 1100 | 1100 | 1047 | stays open |
| `roll` | 1740 | 1740 | 1740 | closed by itself |
| `scale-down` | 1407 | 1407 | 1346 | settled after the gap |
| `after` | 528 | 528 | 528 | closed by itself |

- In `kill` seven requests got no complete answer: four were cut when the process died and three got no answer at all.
- In `volume-lost` the 53 requests without a row had been recorded only on the volume that the cell destroys, so the invoice stays open instead of closing short.
- In `scale-down` the control API is down on purpose while the replica goes, so its last 61 rows stay on a volume that nobody reads.

## Limits

- One run, and one replica moved three times under one light load, so the times are no distribution.
- Both nodes are in one zone. An EBS volume cannot follow a Pod to another zone, and the loss of a zone was not tried.
- Each node was closed and its Pod deleted in good order. A node that dies with the volume attached was not tried.
- The engine is a stub, so nothing here is about a real model.
- The client does not learn which replica answered, so a request without a row is tied to the lost volume by its time.

## Cost

The session lasted 55 minutes from the first resource to the end of the destroy.
The control plane and the two nodes come to about $0.17 at the prices the session read, which is computed and not read from a bill.
It leaves out the volumes, the network, the logs and the surplus CPU credits.
The session's own queries after the destroy found nothing left that charges.

## Evidence

| File | What it is |
|---|---|
| [run/verdict.txt](run/verdict.txt) | the scorer's verdict for each cell and prediction |
| [run/placement.json](run/placement.json) | the zone of every node and volume before the first cell |
| `run/cells.tar.xz` | the raw files of the ten cells |
| [session.log](session.log) | the session from the first resource to the end of the destroy |
| `SHA256SUMS` | the digests of the committed files |

The lab's identifiers were replaced before the digests were written: node names became `node-1` and `node-2`, and the account, the addresses and the volume IDs became placeholders.
A cell's own seal was made before that, so the committed copy cannot be scored again.
The free run on kind that the paid one needs is [20261231T094139Z](../kind-studies-eks-rehearsal/20261231T094139Z/rehearsal.txt).
