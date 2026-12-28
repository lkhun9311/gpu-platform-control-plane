# A tenant's own deployments and audit trail

Date: 2026-12-28.
Issue: #1167, part of #914.
Builds on [the console's sign-in](2026-12-26-console-oidc-sign-in-design.md) (#903) and uses the words and components of [the playground](2026-12-28-console-playground-design.md) (#989).

## The question

What may a tenant's people see of the models that run for them and of the changes made to them, without learning that another tenant exists?

## Decision

**The control API answers two new reads for one tenant, each written field by field for that tenant, and the console's server passes them on.**

The two screens are not built yet, because the console's layout is being decided.
What this document says of the page is what they have to keep; the administrator's Audit screen already shows the real log.

| Route | Answers |
|---|---|
| `GET /api/v1/tenants/{tenant}/deployments` | the tenant's deployments: the model, whether it is ready, why it is not and what to do |
| `GET /api/v1/tenants/{tenant}/audit?before=&limit=` | the tenant's part of the audit log, newest first, a page at a time |
| `GET /api/v1/audit/recent?before=&limit=` | the whole log, newest first, for an administrator |

The third is new because the Audit screen showed an administrator example rows.
`GET /api/v1/audit` pages upwards from the oldest entry, for a program that copies the log, and it is unchanged.

An answer is built from a list of what a tenant may see.
Nothing is copied from an object and then cleaned, so a field that is added to the object or to the log later stays out until somebody decides about it.

## Alternatives

| Approach | Why, or why not |
|---|---|
| **The control API shapes an answer for a tenant** (chosen) | one place decides the tenant, its namespace and the fields, for REST and the page alike |
| The console's server reads Kubernetes and filters by namespace | it would need its own copy of who belongs to which tenant, and REST callers would get nothing |
| The person's own Kubernetes rights | people have no cluster account, and a raw object names nodes, images and the operator's own errors |
| Pass on the controller's condition message | it is written for operators: it can hold a node's name, an apiserver's error or another object's name |
| `GET /api/v1/audit?tenant=` opened to tenants | its rows hold every detail as written, and its ids count every tenant's entries |
| A page number or an offset from the newest entry | a new entry moves every older one, so a reader sees one twice or misses one |

## Who may read

| | admin | tenant-admin | viewer | usage-reader |
|---|---|---|---|---|
| A tenant's deployments | any tenant | own tenant | own tenant | no |
| A tenant's part of the audit log | any tenant | own tenant | own tenant | no |
| The whole audit log | yes | no | no | no |

A refused caller gets the same 403 whether or not the tenant exists.
The deployments use the right to read a rollout's status, which a viewer already has over gRPC.

## Whose namespace

The request names a tenant and never a namespace.
The namespace is the one the tenant's oldest GPUQuotaPolicy targets, which is the gateway's rule, and it must carry that tenant's own label.
This is the rule the release RPCs already use for a read.

A tenant without a policy, one whose namespace does not exist, and one whose policy points at a namespace labelled for somebody else all get the same answer: 404 with the code `no_namespace`.
The server's log says which it was.

The rule is checked again after the deployments were read.
A namespace that changed hands in between gives the same 404 and not the new owner's deployments.

## What a tenant sees of a deployment

| Field | Meaning |
|---|---|
| `name` | the deployment's name |
| `model` | the name a request sends as `model`; empty when there is none |
| `state` | `READY`, `STARTING`, `UPDATING`, `WAITING`, `FAILED`, `STOPPED`, `REMOVING` or `UNKNOWN` |
| `readyReplicas`, `desiredReplicas` | copies that can answer, and copies wanted; the second is null when an autoscaler sets it |
| `changedAt` | when readiness last changed, by the cluster's clock |
| `reason` | null when it is ready; otherwise a `code`, a `message` and an `action` |

| Left out | Why |
|---|---|
| the namespace | nobody needs it to call a model |
| condition messages and the controller's own reason | they can name a node, another object, a policy or an internal error |
| the image, the model's address, the engine profile, routing | they name the platform's registries and buckets, and none of them is the tenant's to change here |
| UID, generation, resource version, annotations, labels, owners | they are the platform's bookkeeping |
| GPU class, node, Pod names | they describe the machines, which are shared |

## Why it is not ready

The reason is turned into words on the server, so REST and the page say the same.

| The controller says | `state`, `code` | What the tenant reads it can do |
|---|---|---|
| a newer spec than it has looked at, or no status yet | `UPDATING` or `STARTING`, `CHANGE_NOT_PICKED_UP` | wait; ask an administrator if it lasts |
| `RolloutInProgress`, no replica ready | `STARTING`, `STARTING` | wait; a large model takes minutes to load |
| `RolloutInProgress`, some ready | `UPDATING`, `ROLLING_OUT` | nothing; the ready replicas answer |
| `CapacityBlocked` for lack of a GPU | `WAITING`, `NO_FREE_GPU` | wait; it starts by itself |
| `CapacityBlocked` for lack of quota | `WAITING`, `QUOTA_USED_UP` | stop something else of its own, or ask for more quota |
| `ProgressDeadlineExceeded` | `FAILED`, `DID_NOT_START` | roll back, or release a corrected version |
| `ModelFetchFailed`, `ModelFetchRefused` | `FAILED`, `MODEL_NOT_DOWNLOADED` | check the model's address and version in the release |
| `ScaledToZero` | `STOPPED`, `SCALED_TO_ZERO` | ask for it to be scaled up |
| being deleted, or its namespace is | `REMOVING`, `BEING_REMOVED` | move requests to another deployment |
| every other reason this API knows | `FAILED`, `PLATFORM_SETUP` | tell an administrator the deployment's name; it is not the tenant's to fix |
| a reason it does not know | `UNKNOWN`, `UNKNOWN` | the same |

`PLATFORM_SETUP` does not say which setting is wrong, because two of the reasons behind it are about other policies and other objects.

## What a tenant sees of the audit log

| Field | Meaning |
|---|---|
| `position` | the entry's number in this tenant's own log, from 1 |
| `at` | when the change was made, by the database's clock |
| `action` | `tenant.create`, `key.issue`, `key.revoke`, `usage.settle` or `release.outcome` |
| `actorKind`, `actor` | `YOU`, `MEMBER` with the account's id, or `ADMINISTRATOR` with no name |
| `target` | the key's id or the deployment's name |
| `detail` | a sentence made from the fields named below |

| Left out | Why |
|---|---|
| the log's own id | it counts every tenant's entries, so its gaps show how busy others are |
| the key snapshot's version | it counts every tenant's key changes |
| who the administrator was, and the issuer of a member's account | the first is not of this tenant, and the second can name the cluster |
| the namespace, also inside a service account's name | it can be another's or the platform's |
| a deployment's name on a call that never read one | a refused call may have named somebody else's |
| the model's address and image, UIDs, generations, the status code of a call | see the table above |
| the gateway source, the gap and the reason's text of a settlement | an administrator writes the text freely, so it can name anything |
| `release.intent` and `release.unsettled` | they are the journal of a call that `release.outcome` ends |

A test reads the sources for every action the code records and fails when one is neither shown nor on the list of those left out.

## A page that keeps its place

The cursor is the entry's `position`.
The log is append-only in the database itself, and its ids become visible in ascending order, so the nth entry of a tenant stays the nth for good.
`before=41` gives the entries below 41 whatever arrives meanwhile, and `next` in the answer is the cursor of the following page, or null at the end.

A position needs a count of the tenant's entries on each read.
The present index on `(tenant_id, at)` finds them, so no migration is needed.
On one laptop with a million entries, ten thousand of them the tenant's, a page took 19 ms, and 15 ms with a further index on `(tenant_id, id)`, which the page's query did not use.

On the screen the newest page has to reload by itself.
An older page is asked for by its fixed cursor, so its rows never move.
A release is told as asked for, because the detail says whether it was applied.
Times are shown as dates and never as "today" or "two minutes ago", because a browser's clock can differ from the server's.

## When the cluster cannot be reached

The deployments answer 503 with the code `cluster_unreachable`, and never an empty list.
The page has to say that the state is unknown and that the models may well be answering.
What was loaded before has to stay, marked stale with its time.
Each read of the cluster gives up after 2.5 seconds and is not repeated, so the answer comes before the console's own limit of 15 seconds.

503 with `deployments_unreadable` means that the cluster refused the control API itself, which an operator has to grant.

## Rights the control API needs

`list` on InferenceDeployments in each tenant's namespace, which the tenant bundle now grants with the right to read a Pod.
`list` on GPUQuotaPolicies and `get` on namespaces, cluster-wide, which the release RPCs already need.
Re-apply the bundles before the upgrade; without them the screen says `deployments_unreadable`.

## Limits

- It has not run against a cluster; the tests use a stand-in apiserver and a real Postgres.
- A member is shown by the id its issuer gave it, because the platform keeps no names.
- A release that is still running, or whose outcome nobody has settled, is not in the tenant's log yet.
- Only changes made through the control API are in the log; one made with kubectl is not.
- Two tenants that share a namespace: the one its label names sees the deployments, and the other reads `no_namespace`.
- An account that moves to another tenant sees that tenant's log from its beginning, and nothing of the earlier one.
- A deployment's or a release's own name is shown as it was typed, so a person who writes another tenant's name into one has it shown.
- Positions are counted on each read, so the cost grows with the length of one tenant's log.
