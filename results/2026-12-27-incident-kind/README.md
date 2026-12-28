# A failed request was explained after its gateway and engine Pods were deleted, on kind

After both Pods were gone, one command said why each request ended and whether it was charged, and it agreed with billing's own tables in all four windows.
The engine was a stub, so this shows the chain and says nothing about what a real engine prints.

Run on 2026-12-27 at `d1955d2dc` with `hack/incident-kind.sh`, one node, about 50 minutes.
An earlier run at `881d49cd7`, before request identities, the store's tokens and the network test were added, gave the same verdict in each window.

## What was asked

Four windows of the same kind ran one after another, each with four streams at once.
Then the gateway Pod and the engine Pod were deleted, and `platformctl incident` was asked for one request of each window.

| Window | What was done | Why it ended, by the command | Charged |
|---|---|---|---|
| control | nothing | it finished | charged |
| engine | the engine Pod was force-deleted during the streams | the response had started and was cut short: `upstream_aborted` | unknown |
| ingest | the control API lost its path to the usage ledger, and got it back | it finished | charged |
| gateway | the gateway's process got SIGKILL during the streams | accepted, and no end is stored | unknown |

For the killed gateway the command names the gap in the usage ledger and stays at unknown.
It never says "not charged" there, because the record that would prove it was lost with the process.

The gateway's gaps come after the other three windows, so the command also says there that a later handling of the same request ID could be missing.
That changes no verdict here, and it would turn a "not charged" into unknown unless one handling is asked for by its entry ID.

## Request IDs that others use again, and access to the store

- An engine that printed lines in the gateway's format, and a call without a valid key, both used the killed request's ID.
  The request stayed unknown, and nothing the engine wrote was stored.
- A second tenant used another of the killed gateway's IDs for a call of its own.
  Without a tenant the command gave no verdict; asked for each, it said unknown for the first and charged for the second.
- From a namespace without the readers' label no path of the store answered.
  With the label, only the health path and a read with the reader's token did; no token, the collector's token, and a write with the reader's token were refused.

## When the alerts reached the receiver

Seconds after the fault, at a webhook receiver behind Alertmanager.

| Window | Alert | Arrived | Resolved |
|---|---|---:|---:|
| engine | `GatewayResponsesCutShort` | 23 | 143 |
| gateway | `GatewayRestartedInPlace` | 23 | 323 |
| ingest | `GatewayUsageNotCollected` | 177 | 267 |
| control | none | | |

The earlier run read 36, 41 and 162 for the arrivals, so these are examples and no distribution.

## What it does not show

- A real engine, a GPU or EKS.
- More than one node, or a node that is lost together with its logs before they were read.

## Files

`score.txt` holds the 36 checks, `events.tsv` the times of the faults, and the four `.text` files are what the command printed.
