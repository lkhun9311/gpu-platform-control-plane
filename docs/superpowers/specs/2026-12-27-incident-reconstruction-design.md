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

A request ID is a search key and proves nothing, because any caller may send any ID.
A handling is identified by its entry ID, which the gateway mints, and by the tenant the gateway authenticated.
The ledger and the invoice already use the entry ID as their key.
The gateway now writes it on every line of the request, so a handling with no usage row is still seen.

## Whose word counts

| Statement | Counts only from |
|---|---|
| that a handling exists, its tenant and how it ended | a line of the gateway in the gateway's namespace |
| its outcome and tokens, and its tenant again | a usage row of the control API |
| its amount | a final invoice line of billing |
| that an engine started, stopped, exited or ran out of memory | nobody: it is shown as the engine's own claim and changes no verdict |

The service and the namespace of a line come from its file's path, which the kubelet builds, and never from the line.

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

The collector tolerates the GPU nodes' taint, because the engines run there.

The platform's Pods and the engines go through two pipelines.
The platform's are listed by namespace, Pod name and container together, and no tenant can create a Pod in those namespaces.
An install under other namespaces changes that list, and lines from a namespace that is not listed are not collected.
An engine's image and output are a tenant's, so its lines are never parsed.
Each becomes one of four fixed facts, start, stop, exit or out of memory, or is dropped.

VictoriaLogs is chosen: the only question asked here is one ID across a few days, which is its cheapest query.
OpenSearch was not compared further, because its heap alone is larger than the rest of this overlay.
Retention is 7 days or 2 GiB, whichever comes first.

What requests that reach no engine, calls the control API refuses, and engines can add to those 2 GiB is bounded:

- For requests with no tenant the gateway writes at most 5 lines a second on each replica, after a burst of 50.
- For each tenant's refused requests it writes the two lines of one request every two seconds on each replica, after a burst
  of 50 requests.
  Each tenant has its own budget, so one tenant's refusals never withhold another's lines.
- A request that is handed to a backend always has its three lines.
  Its tenant's rate limit let it through, and that limit alone bounds what served requests take of the store.
- What was withheld is counted in `gpuaas_gateway_request_lines_withheld_total`, and in a line `request lines withheld` with the
  tenant and the number, written at once and then at most every ten seconds.
  A gateway killed before a held back request ended leaves no such line, and the ledger's gap over that time stands for it.
- The control API's lines for calls it refused or could not authenticate, and for valid tokens bound to no caller, lose what
  differs between them, and the repeats of ten seconds are stored as one with their number.
  The Pod's own log keeps the subject of an unbound token.
- An engine's fact is stored once in ten seconds for each Pod, with the start of those ten seconds as its time and its number.

A million lines of refused requests, each with its own random IDs, took 46 bytes a line in this store (single run, 2026-12-27).
At that size one replica's bounded lines over seven days are 140 MB for no tenant and about 31 MB for each tenant.
Some sixty tenants at their bound would fill the store, and served requests need room beside them, so an install with many
tenants or replicas needs a larger one.

While the gateway cannot read its key Secret, each request also makes an error line of the process logger.
Only that logger's own sampling, one in a hundred above a hundred a second, bounds those.

A slow store loses no line by itself: the collector's memory limit and its full queue hold the file readers back, and they read
the refused lines again.
In a trial with the limit lowered to 60 MiB, 200,000 lines were all stored, and 63,323 of them without that retry.
Three losses are left: what the collector held in memory when it was killed, the file of a Pod deleted
or rotated away while its reader was held back, and a Pod deleted before its file was opened.
Since 2026-12-28 the gateway numbers its request lines, so such a loss among them raises an alert and is named in the report ([design](2026-12-28-lost-log-lines-design.md)).
A lost line of any other service still looks like one never written.

## Who can reach the store

VictoriaLogs has one credential for reading and writing alike, so `vmauth` stands in front of it in the same Pod.
The store listens on the Pod's loopback only.

| Token | May call |
|---|---|
| writer, held by the collector | the OTLP ingestion path |
| reader, given to a person | the query path |
| none | the health path |

Both tokens are made in the cluster by hand, and the Pods wait until the Secret exists.
`vmauth` does not start with an empty token or with two equal ones.
A reader sees every tenant's lines, so the reader's token is an administrator's.
The tokens cross the Pod network without TLS.

The NetworkPolicy opens the port to the collector and to namespaces labelled for it, and is worth nothing where the cluster does
not enforce it.
So the store's Pod first asks the cluster's DNS server on two ports.
Its policy allows the metrics port, 9153, which must answer, and not the DNS port, 53, which must not.
The answer on the first shows that the server, the network and the tool work, so silence on the second is the policy's doing.
If that does not hold within 30 tries the Pod does not start, and its init container says which half failed.
Where the DNS server serves no metrics on that port the store refuses to start until `REACHABLE` and the policy name another
address.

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
2. The collector keeps an allow-list of fields of the platform's lines and deletes the rest, stack traces included.
   A line of the platform that is not JSON is stored as a fixed marker.
   Of an engine's line only one of the four facts is stored, in the collector's words.
3. What is left is scanned for a bearer token, a platform key and a JWT, and those are masked.

The request ID is the caller's own text and arrives before authentication.
An ID of up to 64 letters, digits, dots, dashes and underscores is logged as it is, and of any other only the SHA-256.
The header itself is not changed: the caller gets back and the engine receives what was sent.
The ledger holds the ID as it was sent, because it holds only authenticated requests.
An ID over 256 bytes, one that is not UTF-8, and one that begins like such a hash are kept there as the hash too, and never cut,
so no two IDs share a row's key.
Rows of gateways before this rule can hold a cut ID, so for an ID of 253 bytes or more, or one kept as a hash, a row counts only
beside a gateway line that names its entry.
The command takes the ID as the caller knows it and asks each store for the form it holds.
A secret that is itself a short plain ID is still logged, and only the patterns of rule 3 catch it.

## The command

`platformctl incident -request-id ID` prints each source's state, one timeline, and a verdict for each handling.
`-tenant` and `-entry-id` narrow the question to one tenant's handlings or to one.
Both are part of the log store's query, and `-entry-id` of the ledger's too, so another tenant's lines do not use up a limit.
`-request-id -` reads the ID from standard input, because a client chose that text and it does not belong on a command line.
Every stored value is printed quoted, so it stays on its line and cannot look like the report's own words.

A source is *answered*, *empty* or *missing*, and the last two are printed with the reason.
Empty says that the source answered and knows nothing of the request, which is not evidence that nothing happened.

The report names what was left out: that the log store or the ledger sent as much as its limit, and how many lines the gateway
withheld of the tenant, or of requests without one, from a minute before the request to a minute after it.
Any of these turns "not charged" into unknown.
A request withheld at another time was refused before any backend was asked, so it cannot have been charged.
Of the lines around the request that name none, 40 are shown and the rest are counted; they prove nothing about a charge and
change no verdict.

`incident.Decide` is the only place that makes the verdict:

- **charged**: a final invoice holds a line for the handling with an amount above zero.
- **not charged**: the ledger holds the row, a final invoice holds its line, the amount is zero, both agree on the tokens, and
  the ledger has no gap over the request, and nothing was left out.
  Unless one handling is asked for by its entry ID, the ledger was also read up to its answer and has no gap after the request began.
  Both are held against the ledger's own clock, and the report says how far the ledger was read.
- **unknown**: everything else, always with the reason.
  A handling without an authenticated tenant is unknown, and so is one for which two sources name different tenants.
- **no verdict**: handlings of more than one tenant share the request ID.
  The command names the tenants and asks for `-tenant` or `-entry-id`, because no one answer is true of all of them.

The answer as a whole is charged if any handling was, and it names the tenant.
It is not charged only if every handling was not and the log store holds the gateway's lines, because without them a killed
handling that left no row would go unseen.
A refused call with the same ID therefore turns "not charged" into unknown until the question names the tenant.
Then the refused call is left out, because a finish line always names the tenant if there was one.
A handling with neither a tenant nor an end stays in, because the line that named its tenant can be the one lost.
The ledger answers for every source it ever read, those no longer configured included, and a row of a source it does not list
is not free.
A source last read before the request's end may miss a row.
So once a gateway is taken out of the configuration, no later request is called "not charged": nothing yet records that such a
gateway had ended.
A charge on a final invoice stays a charge whatever is missing beside it.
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
The kind run in `results/2026-12-27-incident-kind` was made before the sections "Whose word counts" and "Who can reach the store"
were built, and has not been repeated.
`hack/incident-kind.sh` now also covers them, and until it runs only unit tests and `hack/incident-logs-store-check.sh` do.
The store has one replica: a lost volume loses the logs, and the command then says so.
EKS with a real engine is a separate step.
