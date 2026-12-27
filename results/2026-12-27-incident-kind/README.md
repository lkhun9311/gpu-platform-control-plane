# A failed request was explained after its gateway and engine Pods were deleted, on kind

After both Pods were gone, one command said why each request ended and whether it was charged, and it agreed with billing's own tables in all four windows.
The engine was a stub, so this shows the chain and says nothing about what a real engine prints.

**This run was made before later changes and has not been repeated.**
Since then the collector treats engine output as untrusted, the store wants a token, the command judges only authenticated handlings,
and the script has steps for request IDs that others reuse and for access to the store.
The numbers and files here are of the earlier code, and none of them is evidence for those changes.

Run on 2026-12-27 at `881d49cd7` with `hack/incident-kind.sh`, one node, about 45 minutes.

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

## When the alerts reached the receiver

Seconds after the fault, at a webhook receiver behind Alertmanager.

| Window | Alert | Arrived | Resolved |
|---|---|---:|---:|
| engine | `GatewayResponsesCutShort` | 36 | 156 |
| gateway | `GatewayRestartedInPlace` | 41 | 311 |
| ingest | `GatewayUsageNotCollected` | 162 | 282 |
| control | none | | |

One run gives one reading of each time, so these are examples and no distribution.

## What it does not show

- A real engine, a GPU or EKS.
- Whether the NetworkPolicies hold; this run did not test them.
- More than one node, or a node that is lost together with its logs before they were read.

## Files

`score.txt` holds the 20 checks, `events.tsv` the times of the faults, and the four `.text` files are what the command printed.
