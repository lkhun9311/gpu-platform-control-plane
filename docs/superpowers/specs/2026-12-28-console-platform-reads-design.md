# The console's reads of the platform

Date: 2026-12-28.
Builds on [one console for the platform](2026-12-28-platform-console-design.md) and [a tenant's own screens](2026-12-28-tenant-screens-design.md).

## The question

How do pages for nodes, queues, training jobs, quotas, keys and invoices get their data without a browser that can steer a read of the cluster, or see what is another tenant's?

## Decision

**The server asks fixed questions and answers with fields it names one by one.**

| Read | Who | Where it comes from |
|---|---|---|
| GPU nodes, queues, waiting workloads, training jobs, quotas, recovery tests, one deployment | administrators | the Kubernetes API through the console's read-only path |
| training jobs, queues, quota of one tenant | that tenant's people, administrators | the control API, which finds the namespace itself |
| tenants, API keys, usage gaps, settlements | that tenant's people, administrators | the control API |
| key snapshot, usage sources | administrators | the control API |
| invoices of one tenant | that tenant's people, administrators | billing |

## Rules every read keeps

- It is a GET, and an unknown or repeated parameter is refused, because a dropped filter would read as an applied one.
- The access check runs on every request, before anything else is asked.
- No object is passed on. A Pod, a Workload or a deployment holds commands, images and environment values, and a test plants a marker in them and looks for it in every answer.
- A source that did not answer is named, its list is empty and its figures are null.
- A list that only sums are made of counts as missing when it was cut, because a sum over a part is too low and looks right.
- A list says when it was cut.
- A tenant's person gets no administrator's account or settlement reason, no gateway source and no number that counts every tenant's changes.
  The control API and billing keep the same rule for a caller that asks them directly.

## Choices

| Choice | Alternative | Why |
|---|---|---|
| The console checks the tenant before it asks billing | leave it to billing | the console asks billing with one account that may read every tenant |
| Billing lists the windows that have an invoice | let the page guess days | an invoice is found only by its exact window |
| A tenant's training job says itself that it waits | read Kueue's Workloads for the tenant | a Workload carries the whole Pod template, and the control API then needs no right to it |
| A tenant reads its waiting reason in our words, with what to do | pass Kueue's message on | the message can name other queues and their use |
| The use of a quota comes only from an object that the policy owns | match by name | an object of the same name that somebody made counts something else |

## Rights

| Who | Right | Where |
|---|---|---|
| the control API | `list` on `mltrainingjobs` and `localqueues`, `get` on `resourcequotas` | each tenant's namespace, from the tenant bundle |
| whoever runs the console's read path | `list` on nodes, pods, resourcequotas, `nodehealths`, `gpuquotapolicies`, `mltrainingjobs`, `workloadruns`, `clusterqueues`, `localqueues`, `workloads`; `get` on `inferencedeployments` | the cluster |

Neither needs a right to Secrets.
The repository has no manifest for the console's own account, so the second row is what an operator grants.

## Limits

- The tests use stand-ins for the apiserver, the control API and billing, and a real Postgres for the Java and Kotlin services.
- The routes also answered the console's pages from a real API server, control API and billing service, with states written by hand and no controller running.
- It has not run against a cluster, so what the console's own account may read there is not proven.
- At most 2000 objects of one kind are read for one answer, 500 rows are shown to an administrator and 200 to a tenant.
- A tenant's list that was cut holds the first 200 by name and not the newest.
- A tenant sees the one namespace that its oldest quota policy names.
- No route gives a model's price.
