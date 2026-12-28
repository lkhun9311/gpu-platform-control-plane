# One console for the platform

Date: 2026-12-28.
Builds on [the console's sign-in](2026-12-26-console-oidc-sign-in-design.md), [the playground](2026-12-28-console-playground-design.md) and [a tenant's own screens](2026-12-28-tenant-screens-design.md).

## The question

How does an administrator get from an alarm to the request that failed, and to the change made before it, without leaving one page set?

## Decision

**One shell with one menu, and links that carry the time range from the alarm to the logs and to one request.**

| Page | Who | What it answers |
|---|---|---|
| Home | administrators, a tenant's people | the most urgent alarm and its graph, figures of the served models and of the GPUs, recent changes; for a tenant its own |
| Chat | who may spend the tenant's budget | the playground, under its new name |
| Models | a tenant's people | the model names a request can use, and what answers them |
| Deployments, one deployment | administrators, a tenant's people | every deployment, or the tenant's own through the tenant's own read; one deployment's engine, release and scaling for an administrator |
| GPU nodes | administrators | every GPU, the tenant that holds it, and the nodes with a fault |
| Queues | administrators, a tenant's people | use against quota, what is borrowed, and what waits and why |
| Training jobs | administrators, a tenant's people | how far each job has come, and what holds it up |
| Quotas, Quota | administrators, a tenant's people | the GPUs and the request rate each tenant may use |
| Alarms, one alarm | administrators | what needs somebody now, its graph against its limits, requests cut short and changes in the hour before |
| Metrics | administrators | the former Latency screen |
| Logs | administrators | stored lines, and how many there were over time |
| Requests, one request | administrators | why it ended, whether it was charged and what changed before it |
| Recovery tests | administrators | whether the platform came back from a fault caused on purpose |
| Tenants | administrators | who is registered, with links to what belongs to each |
| API keys | administrators, a tenant's people | which keys work; it changes none |
| Usage and cost | everyone | the former Usage screen |
| Invoices, one invoice | administrators, a tenant's people | what was charged for a time window, and whether it can still change |
| Usage records | administrators | whether the records behind the invoices are complete |
| Audit log | administrators, a tenant's people | every entry, or the tenant's own |

The menu is in groups, and an item has the same place and icon for every role that has it.

The menu shows a page only to those the server would answer.
The server is what refuses; the menu only spares a person a refused page.
Old addresses `#/playground` and `#/latency` open the renamed pages.

## Rules every page keeps

- A value nobody has is "—" or "missing" and never 0.
- A source that did not answer is said, and is never drawn as an empty list.
- What was loaded before a failure stays, with the time it was loaded.
- A change before an alarm is a place to look first, and the page says that it is not proof of the cause.
- Every time is in UTC, because the logs, the alarms and the ledger are.
- A graph has a unit and numbers on both axes, a number on its latest value and on its limit, a reading of every point by pointer or keyboard, and a table.
- A line is broken where a value is missing.
- A line is a smooth curve through every reading, and between two readings it stays between their values, so it shows no peak that was not measured.
- Each part of a stack has its own curve and the curves are added, so no part can have less than no thickness.
- The tooltip and the table hold the readings and never a value of the curve.
- A graph has a point a minute for up to 500 minutes, which covers 2 and 6 hours, and a point every 10 minutes for 3 days.
- A total needs every value it adds, so a list that was cut or a value that is missing leaves it unknown.
- A card on a node that takes no new work is not counted as free.
- Money is shown as the decimal text the server sent, because a number in the browser would round it.
- Only parts that add up to their total are stacked: the causes of a loss, the ends of requests, log lines, tokens and cost.
- The windows of one alarm are the same share over different times, so they are never stacked; percentiles are not either.
- A cause has one colour in every graph.
- When the causes are not known the total is drawn alone and the page says so.
- Red is for a bad state only; a client that left is not one.

## Look

| Choice | Why |
|---|---|
| Cloudscape components 3.0.1442 for the bar, search, menus, buttons and icons | they are open source, tested for keyboards and screen readers, and pinned |
| Our own frame, tables and graphs | they are small, and native elements keep their meaning |
| Dark by default, light as a setting kept in the browser | the owner's choice |
| The theme as a style sheet that is built beforehand | the server's content security policy allows no inline style element |
| Fonts bundled as files | no page asks another host for anything |
| Each page loaded when it is opened | nobody waits for the code of pages they may not see |

`src/design/cloudscape-theme.css` is made from `cloudscape-theme.ts` by its test; run `npx vitest run -u src/design` after a change to it.

## Left out, because nothing answers it yet

Requests per second, a history behind each figure on Home and a "charged" column in the request list.
For each deployment of a tenant: the time to the first text, the engine, the GPUs, the requests, the cost and the price.
The price of a model.
There is no page, no column and no tile for them.
GPUs, queues and API keys have [reads of their own](2026-12-28-console-platform-reads-design.md) by now.

## Limits

- The operations pages were run with the real console server, Prometheus with our rules and VictoriaLogs.
- In that run the metrics and log lines were generated, and sign-in, the control API, the cluster, traces and billing were stand-ins.
- The GPU, queue, training, quota, recovery, deployment, tenant, key, invoice and record pages were run with the real console server, control API, billing service, Postgres and Kubernetes API server.
- In that run sign-in was a stand-in, no controller was running, and the states of nodes, queues, jobs and tests were written by hand.
- The usage records and the prices behind the invoices were made up, and billing's own job rated them.
- Each of these pages was seen filled, with a source missing and with the control API down, and each page whose list has a limit was seen with a list that was cut.
- No page has been run against a whole platform in a cluster, so the rights the console has there and the states real controllers write are not proven.
- The audit log cannot be asked for a time, so the hour before an alarm is read back from the newest entry, at most five pages; the page says when that was not enough.
- An alarm that began long ago can therefore show no changes.
- A request's report quotes its sources in their own words, and only the parts needed to draw it are read from that text.
- The search looks up pages, loaded alarms, a deployment's name and a request ID in the logs, and nothing else.
