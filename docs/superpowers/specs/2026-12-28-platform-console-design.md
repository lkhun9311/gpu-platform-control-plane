# One console for the platform

Date: 2026-12-28.
Builds on [the console's sign-in](2026-12-26-console-oidc-sign-in-design.md), [the playground](2026-12-28-console-playground-design.md) and [a tenant's own screens](2026-12-28-tenant-screens-design.md).

## The question

How does an administrator get from an alarm to the request that failed, and to the change made before it, without leaving one page set?

## Decision

**One shell with one menu, and links that carry the time range from the alarm to the logs and to one request.**

| Page | Who | What it answers |
|---|---|---|
| Home | administrators, a tenant's people | the most urgent alarm and its graph, four figures, recent changes; for a tenant its own deployments, usage and changes |
| Chat | who may spend the tenant's budget | the playground, under its new name |
| Deployments | administrators, a tenant's people | every deployment, or the tenant's own through the tenant's own read |
| Alarms, one alarm | administrators | what needs somebody now, its graph against its limits, requests cut short and changes in the hour before |
| Metrics | administrators | the former Latency screen |
| Logs | administrators | stored lines, and how many there were over time |
| Requests, one request | administrators | why it ended, whether it was charged and what changed before it |
| Usage and cost | everyone | the former Usage screen |
| Audit log | administrators, a tenant's people | every entry, or the tenant's own |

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
There is no page and no tile for them.
GPUs, queues and API keys have [reads of their own](2026-12-28-console-platform-reads-design.md) by now.

## Limits

- The operations pages were written against the server's contract and tested with example answers, not against a running platform.
- The audit log cannot be asked for a time, so the hour before an alarm is read back from the newest entry, at most five pages; the page says when that was not enough.
- An alarm that began long ago can therefore show no changes.
- A request's report quotes its sources in their own words, and only the parts needed to draw it are read from that text.
- The search looks up pages, loaded alarms, a deployment's name and a request ID in the logs, and nothing else.
