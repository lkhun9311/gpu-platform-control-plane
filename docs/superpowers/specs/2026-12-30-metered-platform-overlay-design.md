# Metered platform overlay: the whole request path installed from Git

Date: 2026-12-30.
Issue: part of #1146, first stage.
Scope: one overlay under `config/platform-metered`, a second Argo CD root under `config/argocd-metered`, an install and a request check under `hack/platform-metered`, one workflow.
The gateway, the control API, billing and the default Argo CD root are not changed.

## Question

Can one command install the operator, the metered gateway replicas, the control API, billing, their databases and the shared rate-limit store on an empty cluster, and can a check then follow a request from an API key to a final invoice with the exact amount?

## State

| Part | State |
|---|---|
| The overlay renders, and the render keeps its rules | checked on every change, no cluster needed |
| The install and the request check run to their exit codes | checked against stand-ins for `kubectl`, `kind` and `docker` |
| The install on a real kind cluster | run once on 2026-12-30: 4 requests, 517 input and 128 output tokens, on a final invoice with the exact amount |
| Argo CD syncing the second root | written, **not run yet** |
| A bad revision reverted through Git | not built |

The kind install is the only result here that came from a cluster, and it is one run.

## The one command

```
bash hack/platform-metered-kind.sh
```

It needs Docker, kind, kubectl, jq, Python 3 with PyYAML, openssl and Java 21.
It makes its own cluster named `platform-metered`, and deletes only that cluster at the end.
It refuses a dirty tree, a cluster name that is taken, too little free memory, and a render that breaks a rule, all before it builds anything.

| Setting | Default | Meaning |
|---|---|---|
| `OUT` | `results/platform-metered-kind/<time>` | where the record goes; it must not exist |
| `MIN_AVAIL_GIB` | 8 | free memory it asks for before it starts |
| `ALLOW_OTHER_KIND` | unset | 1 lets it start beside another kind cluster |
| `MAX_SECONDS` | 3600 | the run ends itself after this long and still removes its cluster |
| `KEEP` | unset | 1 leaves the cluster up |
| `REQUESTS` | 4 | how many requests are followed |

| Exit | Meaning |
|---|---|
| 0 | every request is on a final, reconciled invoice with the exact amount |
| 1 | the chain was followed and is wrong, or the run could not remove its cluster |
| 2 | no result: a refusal, a failed setup, or a record without a verdict |

Expected cost is 15 to 30 minutes and about 5 GiB of memory.
That is an estimate from the billing rehearsal plus two gateway replicas and the store, not a measurement.

## What is installed

| Step | What | From |
|---|---|---|
| 1 | Kueue, the CRDs, the operator | `config/kueue-controller`, `config/crd`, `config/operator` |
| 2 | Secrets | `hack/platform-metered/create-secrets.sh` |
| 3 | both databases, the rate-limit store, the control API, three gateway replicas, billing | `config/platform-metered-kind` |

Step 1 takes Kueue and the CRDs from the directories the default root deploys.
The default root deploys the operator from `config/operator-webhook`; the kind command uses `config/operator`, so the operator runs without its admission webhook there.
Step 3 is the overlay with one change: the three locally built images take the tag `platform-metered` in place of a registry digest.
`hack/platform-metered/render.py same` fails when the two forms differ in anything else.

The overlay copies no manifest.
It takes `config/gateway-ha-metered` and `services/control-api/deploy` as bases and adds only the store, the image pins, the namespace of one role and the sync waves.

## Order and health

Every object carries a sync wave, and a wave starts only after the wave before it is healthy.

| Wave | Objects | Why here |
|---|---|---|
| -2 | namespaces | everything else lives in them |
| -1 | both Postgres, the rate-limit store and its NetworkPolicy | a user of a store must not start before the store |
| 0 | the control API | it migrates its schema at start and is ready only after that |
| 1 | the gateway replicas, billing's CronJob | traffic and rating start after the schema they depend on exists |

Billing migrates its own schema at the start of each run, so it needs no earlier wave of its own.
Argo CD honours waves with health only inside one Application, so the overlay is one Application and not one per service.
On kind, `hack/platform-metered/apply.sh` applies the same waves in the same order and waits for each rollout.
The render check fails when an object has no wave, when a namespace comes after an object in it, when a store comes at or after its user, or when the gateway comes at or before the control API.

The five volume claims name the StorageClass `queuelab-gp3`, which `config/storage` declares and the root deploys, because the EKS cluster has no default class.
Its reclaim policy is `Delete`, so deleting a claim deletes the ledger or the database on it, and nothing here makes a backup.
The kind form names no class and takes the default one that kind makes.

## The two roots

| Root | Path | Deploys |
|---|---|---|
| `gpu-platform-root` | `config/argocd` | what it deployed before; nothing is changed |
| `gpu-platform-metered-root` | `config/argocd-metered` | the same children, without `gpu-platform-gateway`, `gpu-platform-serving` and `gpu-platform-samples`, plus `gpu-platform-metered` |

The second root takes `config/argocd` whole and removes four Applications by patch, its root among them, so a child added to the default root later reaches the metered root too.
`gpu-platform-metered` replaces `gpu-platform-gateway` because both deploy a gateway into the same namespace.
`gpu-platform-serving` and `gpu-platform-samples` are left out because their engines use HoldCap, which counts in one process, and gateways that share their counts in Redis answer 503 for them.
The metered root therefore deploys no engine; a tenant's engine is created beside it with an admission mode the shared gateway accepts.
A cluster runs one root or the other, never both.
`hack/platform-metered/render.py roots` fails when the two roots differ in any other way.

## Secrets

No secret value is in Git, and the render holds no Secret object.
The overlay refers to eight objects by name, and `hack/platform-metered/secrets.tsv` lists them.

| Namespace | Object | Holds |
|---|---|---|
| `gpu-platform-control-plane-system` | Secret `gateway-api-keys` | nothing at install; the control API writes the keys |
| `gpu-platform-control-plane-system` | Secret `gateway-usage-token` | the token that reads a replica's ledger |
| `control-api` | Secret `control-api-db` | the database password |
| `control-api` | Secret `usage-token` | the same ledger token |
| `control-api` | Secret `control-api-config` | users, the token issuer, the replicas to read |
| `control-api` | Secret `control-api-grpc-tls` | the gRPC certificate and key |
| `billing` | Secret `billing-db` | the database password |
| `billing` | ConfigMap `control-api-ca` | the certificate authority billing trusts |

The one way to make them is:

```
REPLICAS=3 bash hack/platform-metered/create-secrets.sh <context> <new private directory>
```

It makes each value as a file only the caller can read and passes files, never values, to `kubectl`.
It refuses when any of the eight objects already exists, so it never replaces a credential in use.
The render check fails on a Secret object, on a credential written as a literal, and when the list and the render's references differ.

## What a Git revert does to migrations

A revert changes the image the cluster runs.
It does not change the database.
Both services use Flyway with versioned, forward-only migrations, and neither has a down migration.

The table is from reading the migration files.
No revert was run.

| Service | Version | What it does | After a revert to the version before |
|---|---|---|---|
| control API | V2, V4 | adds a column | the column stays; older code does not read it |
| control API | V3, V7 | adds indexes | the indexes stay |
| control API | V5, V8, V9 | adds a table; V8 adds triggers; V9 seeds rows | the tables, triggers and rows stay |
| control API | V6 | rewrites rows: clears catch-up marks and records gaps | the rewrite stays; it cannot be undone from Git |
| billing | V2 | adds the batch tables | the tables stay |
| billing | V3 | adds a column and a constraint | both stay and still bind older code's writes |
| billing | V4 | adds an index | the index stays |
| billing | V5 | replaces status constraints, adds triggers and a table | all stay and still bind older code's writes |

So a revert is safe only when the older code works against the newer schema.
That has to be decided per migration, before the migration merges, and this stage does not check it.
Whether older code starts at all against a schema with newer versions depends on Flyway's handling of versions it does not know; that was not run either.

## The request check

`hack/platform-metered/follow-request.sh` runs against a kind cluster that has the overlay.
It runs once per install: it refuses a cluster that is not kind, a control API that already has a tenant, and a billing database that already holds a price, a rate or an invoice.
The price and the exchange rate it seeds are made up, and on a platform in use they would bill every tenant.
It creates a tenant and a key through the control API, sends the requests through the gateway Service, reads every replica's ledger, waits until the control API has read every replica past the window's end, runs billing once, and archives what each hop holds.
The verdict is the billing rehearsal's own scorer, `hack/billing-e2e-kind/score.py`, on that archive.

It exits 0 only when the scorer exits 0, the verdict file says PASS, and the invoice is final and reconciled.
No invoice, an open invoice, a wrong amount, a missing line, an unread replica and a failed job are each exit 1.
A cluster that could not be asked is exit 2 with the reason written down, and no verdict.
It creates its objects and never applies over one, so an object of the same name ends the check with exit 2 and stays as it was.
The credentials reach the client Pod on stdin, so no `kubectl exec` argument holds one.

## The shared rate-limit store

The gateway replicas share one Redis for rate limits.
With that store the gateway refuses the hold-cap and prefix-affinity backends and any admission mode other than off.
The overlay therefore does not show those features, and a tenant that needs them cannot use this profile yet.
The store keeps nothing on disk, because the gateway refuses a store that does.

## Checks

| Check | What it holds |
|---|---|
| `hack/test/check-platform-metered.sh` | the four renders against the rules; each rule broken once |
| `hack/platform-metered/test_render.py` | the rules as unit tests |
| `hack/test/check-platform-metered-kind.sh` | the four scripts against stand-ins, with one defect per scenario; each guard removed once |
| `hack/test/check-kind-scripts-spare-clusters.sh` | the install never deletes a cluster it did not make |
| `.github/workflows/platform-metered.yml` | the checks above on path changes, and the kind install with its record as an artifact |

The workflow's kind job reads the record itself and fails without a PASS verdict and a final invoice.

## Limits

- The kind install passed once, on one machine; how often it passes is not known.
- The kind command runs the operator without its admission webhook, so it does not show the webhook admitting what the check creates.
- Argo CD is not installed by the kind command, so sync, prune, self-heal and a revert through Git are not shown.
- No workflow publishes the control API and billing images, so the second root cannot pull them on a real cluster until one does.
- The images of the overlay are placeholders on `dev` and `main`, as for the operator and the gateway, and only the deploy branch holds digests.
- The check uses a CPU stub engine, one tenant, one model, one price version and one window.
- The chain is judged by the billing rehearsal's scorer, so a blind spot of that scorer is a blind spot here.
- The study scripts under `hack/` still install their own copies of the platform and do not start from this overlay.
- Hold-cap, prefix affinity and gateway admission modes are not available with the shared store.
