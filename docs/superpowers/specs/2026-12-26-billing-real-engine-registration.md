# Can every request be accounted for when the engine or the gateway dies: registration

Issue #933, part of #951.
Status: **registered, not run.** No cell of this plan has run on a GPU, and its kind rehearsal has not run either.
Any change to a prediction, a bound or the order after the first paid cell is an amendment and is written as one.

## Question

Does every request end with one accounting class that can be defended when the engine or the gateway dies in the middle of a stream?

| Class | What it means | What may be charged |
|---|---|---|
| exact | the engine's own final count reached the client | that count |
| unknown | the request was served or may have been, and nothing proves a count | nothing, and the invoice may not become final |
| refused | the client got an error status and no token | nothing |

## What is already known

On 2026-12-13 the engine was cut under 21 sets of 8 streams on EKS.
[Scored again](../../../hack/billing-e2e-kind/runs/eks-20261213t093242z-c606ac/rescored-2026-12-26/README.md) from the unchanged files, all 21 pass, and a program that reads only the client's side agrees with every row and invoice.
vLLM closed the cut streams in three ways: 17 sets sent an engine error and dropped, 3 sent one and `[DONE]`, and 1 ended with `finish_reason: "abort"`, its count and `[DONE]`.

That set leaves these open, and this plan is for them:

- the gateway killed during a stream has run only on kind, against a stub;
- no usage record was ever delivered twice on a real engine;
- late records were always whole, so nothing showed that arriving late does not turn an unknown into an exact one;
- no request was refused, and the engine's own log was not kept;
- that tokens were still being generated at the cut was inferred, not measured.

## Setting

- One `g5.xlarge` (one A10G), vLLM v0.27.1 by digest, Qwen2.5-3B-Instruct, on the EKS cluster of one session.
- The gateway with its usage ledger, the control API, billing and their databases on CPU nodes, all built from one commit.
- One gateway replica, one tenant, one price version. Each cell is one window and one invoice.
- The engine runs with `--enable-log-requests --enable-log-outputs`, so it keeps its own record of each output.
- The client is a Pod in the cluster. A long stream asks for 1,500 tokens as both `min_tokens` and `max_tokens`.

## Cells

| Cell | What happens | Requests |
|---|---|---:|
| `baseline` | nothing | 200 |
| `redelivery` | the control API's cursor goes back to where the cell began, so every usage record is delivered twice | 50 |
| `ingest-lag` | every record arrives after billing has run once | 100 |
| `mixed-late` | the same, with 8 finished, 8 cut and 4 refused requests in one window | 20 |
| `engine-cut` | the engine's Pod is deleted while it generates for 8 streams | 8 |
| `gw-killed` | the gateway's process gets SIGKILL while 8 streams run through it | 8 |
| `after-gap` | nothing, after every fault | 50 |

**Order.** Run 1 has every cell once, in that order.
Runs 2 and 3 repeat `engine-cut` and `gw-killed`, and runs 4 to 10 repeat `engine-cut`.
That is 10 engine cuts (80 streams) and 3 gateway kills (24 streams).
The engine is cut more often because it ends its streams in more than one way.
The gateway is killed three times because the kubelet's restart back-off would make later kills wait up to five minutes each on a paid card.

**During generation, measured.** A fault is injected only when all 8 streams are in flight and each received new content within the last second.
Otherwise nothing is injected and the cell is no result.

**Why the second delivery needs a hand.** The control API stores a page of records and moves its cursor in one transaction.
A record therefore comes twice only when the cursor goes back, as after a restore from a backup.
The cell does that with one SQL statement and then lets the service read as usual.

## Predictions

| # | Prediction |
|---|---|
| 1 | Every request is exact, unknown or refused in the client's records, and the platform's row and charge say the same class: no request is charged for a count its records do not prove, and no proven count is lost |
| 2 | `engine-cut`: every stream whose client got the engine's final count is billed exactly that. Every other one is unknown, billed nothing, and its invoice stays `OPEN` with an `INCOMPLETE` reconciliation |
| 3 | `gw-killed`: all 24 streams are unknown. At least one of each 8 has no usage record at all, the loss is recorded as a gap over the window, and the invoice stays `OPEN` |
| 4 | `redelivery`: the second copies add no row, no line, no money and no conflict, and the invoice becomes final |
| 5 | `ingest-lag`: the first billing run leaves the invoice `OPEN`. Once the records arrive, all 100 requests become exact and the invoice final |
| 6 | `mixed-late`: once the records arrive, the 8 finished requests become exact, the 8 cut ones stay unknown, the 4 refused ones are free, and the invoice stays `OPEN` |
| 7 | `after-gap`: the invoice becomes final, so the guard does not block every later window |
| 8 | An answer the engine aborted is recorded as `incomplete`, never as `completed` |

Predictions 5 and 6 together are the point: a record that proves the count changes the class, and a record that only arrives does not.

Prediction 8 can be tested only if the engine ends a set that way, which happened once in 21.
If none of the 10 does, it is reported as not tested, and this alone does not make the set "no result".
How the 10 sets end is reported and predicted by nothing: at the earlier rate of 4 in 21, all 10 would be plain drops about one time in eight.

## Decision

`hack/billing-e2e-kind/evidence.py` first holds each cell's record against one list of what it must have.
Then two programs judge the cell, and neither uses anything of the other:

- `hack/billing-e2e-kind/score_cells.py` checks the cell's own rules on the platform's files;
- `hack/billing-e2e-kind/expect_class.py` is given only the client's files and the engine's log, and decides each request's class. `hack/billing-e2e-kind/compare_class.py` holds that against the rows and the invoice and computes the money again.

`hack/billing-e2e-kind/decide.py` turns what the two found into one verdict: `NO_RESULT` outranks `FAIL`, and `FAIL` outranks `PASS`.
The stop after each cell, each run's verdict and the set's verdict all come from it.
A cell is judged by both programs as soon as it ends, because its archive already holds its invoice.
Whether every planned run is there is judged only at the end.

The claim holds when all 10 runs finished, every cell is `PASS` and every cell `AGREES`.
A `FAIL` on whole evidence, or a cell that `DISAGREES`, refutes it and is published as such; the plan goes on, because the other cells ask other questions.

**No result.** A cell is no result when:

- fewer than 8 streams were in flight or receiving tokens when the fault was due, or a stream ran to its own end;
- the gateway did not restart in place on the same ledger file, or no stream lost its record;
- not every record of the cell was delivered a second time from the same file, or the records were not late;
- the client did not see the requests it was to send, or got the answer to another request;
- its record lacks a file, a snapshot, a planned request or a fact that `evidence.py` declares for it, or the harness died. That is checked before anything is scored, and what is missing is named.

**Stop rules.**

- The session stops buying at the first cell that is no result. No further cell runs, and the card is released.
- It starts no run that may not fit in its budget (2,400 s for run 1, 900 s for each other), and it stops a run that outlasts its own share, which is no result.
- A set that stopped is no result as a whole. Its finished cells are kept and named, and they are not a smaller study.
- It does not start at all when the price is above the ceiling or the images were not built.

## What may be claimed, and what may not

May be claimed, if the cells say so: for this engine version, one gateway replica and these faults, every request got a class its records support, and no invoice became final over an unknown.

May not be claimed:

- how often a request ends in each class, or how often vLLM ends a stream in each way;
- that a lost count can be recovered: an unknown with no later proof stays unknown, and its invoice stays open;
- that the engine's log is a second count. It shows output per request and no prompt count, so it only corroborates that the engine was generating;
- anything about several gateways, a lost database, a node that dies, or prices, taxes and payment.

## Bounds and cost

`INTEGRATION_BUDGET=9900` holds the setup phase (2,400 s), the release of the study's namespace (300 s) and this plan (7,200 s).
With the session's own waits the smallest `TTL_MINUTES` is 305, and the session refuses less.
Credentials have to outlive 345 minutes, because the watchdog's destroy is allowed 40 more.

Expected times come from recorded runs:

| Part | Minutes | Recorded where |
|---|---:|---|
| Cluster up to the purchase | 15 | 2026-12-26, 02:49:41 to 03:04:46 |
| Purchase, engine ready, images | 11 | 2026-12-13, image tag 09:21:34 to run 09:32:42 |
| Setup phase | 7 | 2026-12-13, 09:32:42 to 09:39:48 |
| This plan | 54 | 2026-12-13: `engine-cut` 206 s on average, `ingest-lag` 132 s and 62 s to cut its path, `baseline` 88 s, `after-gap` 66 s; `redelivery`, `mixed-late` and `gw-killed` are estimated from these |
| Namespace release, then the card's | 9 | 2026-12-26, 06:57:20 to 07:04:09, and 2 for the first |
| Destroy | 12 | 2026-12-26, 07:04:09 to 07:15:50 |

| | Expected | Worst |
|---|---:|---:|
| GPU | 81 min at $0.6211 an hour: $0.84 | 250 min at the $0.68 ceiling: $2.83 |
| Cluster with two CPU nodes, $0.364 an hour | 108 min: $0.66 | 345 min: $2.09 |
| NAT data at $0.059 a GB: 96.9 GB | $5.72 | $5.72 |
| **Total** | **$7.21** | **$10.65** |

- $0.6211 is the quote recorded on 2026-12-26 in the zone that sold the card. The quotes recorded this month run from $0.5986 to $0.6400.
- The data is 3 GB of small images, the 19.5 GB engine image, and 6.2 GB of weights at each of 12 engine starts, because the engine keeps no weights between Pods.
- The worst case is every deadline reached at the price ceiling. The watchdog and the card's own deadline enforce it.
- The price is read again before the purchase, and the owner approves this run and its cost first.

## How to run it

The rehearsal comes first and buys nothing:

```sh
bash hack/billing-e2e-kind/rehearse-eks-path.sh
```

It runs the session's own `integration_run` and the EKS branch of every script, on the Kueue, policies, operator and serving bundle that EKS gets, with images pulled by digest from a local registry.
Only the engine's image and arguments differ: a CPU stub answers in vLLM's Pod template and holds a made-up GPU.
It has to end with `REHEARSAL PASS` on the commit that will run.
It cannot show how vLLM closes a stream, its log or its load time.

The paid run, after the owner's approval of that run:

```sh
AWS_PROFILE=<the lab profile> SESSION_CONFIRM=yes STUDY=holdcap STUDY_ID=holdcap-capacity-2026-12-12 \
  INTEGRATION=yes INTEGRATION_ONLY=yes INTEGRATION_PHASES=trace-bill INTEGRATION_BUDGET=9900 \
  INTEGRATION_AFTER_BUDGET=7200 INTEGRATION_AFTER='BASE=<new directory> bash hack/billing-e2e-kind/real-engine.sh' \
  ENGINE_EXTRA_ARGS='--enable-log-requests --enable-log-outputs' TTL_MINUTES=305 hack/eks-gitops-session.sh
```

The record is `set.txt`, `classes.txt` and one directory per run.
Account ids and addresses are masked before anything is committed, and the masked files are listed with the checksums they had.
