# How long an engine stays on a node that stopped answering

Date: 2026-12-28.
Issue: #1150.
Scope: the native backend of `InferenceDeployment` with `spec.engine`, so vLLM and Triton alike.
Status: the field and the condition are built and tested, and the kind rehearsal passed once on 2026-12-28 with a stub engine.
Nothing has run on a real GPU or a managed cluster.

## Decision

The owner says how long, in seconds, with `engine.silentNodeSeconds`, between 30 and 3600.
Kubernetes moves the engine; the operator only renders the wait and reports it.

With the field, the engine's Pod tolerates `node.kubernetes.io/not-ready` and `node.kubernetes.io/unreachable` with effect `NoExecute` for that many seconds.
Without it nothing is rendered, the API server gives the Pod its own 300 s, and an existing object gets no new Pod template and so no rollout.
Setting, changing or removing the field is a new template, so it rolls the engines by `engine.rollout`.
Set it before a node is lost: under `Recreate` a rollout waits until the old Pod is gone, and a Pod on a silent node does not go.

## What the wait is counted from

Kubernetes first waits for its own grace period before it calls a node silent: 50 s by default since 1.32, and 40 s before.
Only then does it mark the node with the `NoExecute` taint, and the engine's wait begins.
So an engine without a spare is replaced after the grace period, the wait, and the time a new engine takes to load its weights.

| Bound | Reason |
|---|---|
| at least 30 s | a node that is back must have time to say so: its kubelet reports every 10 s and Kubernetes looks every 5 s, so a mark can outlive the silence by about 15 s, and 30 s is twice that |
| at most 3600 s | after an hour the node is better replaced than waited for, and a larger number is more likely a wrong unit |

A silence shorter than the grace period never reaches the wait, whatever the field says.

## What each choice costs

A short wait brings a lost engine back sooner.
It also throws away the loaded weights of an engine whose node would have come back, and the new engine has to load them again.
A long wait keeps the weights and leaves a deployment with one replica serving nothing for as long.
With two replicas the other engine serves meanwhile, so waiting costs capacity and not availability.

The default stays at Kubernetes' 300 s.
Another default would change the Pod template of every existing engine and so roll them all at once.
The rehearsal shows what a shorter wait gains with an engine that starts in 20 s, and not what a real engine pays to load its weights again.

## When most nodes go silent

The platform has no limiter of its own, because Kubernetes' node lifecycle controller already has one and a second would have to agree with it.
These are its defaults, read in the source of v1.35.8 and v1.36.2.

- It marks at most one node every 10 s in a zone.
- When three or more nodes of a zone, and at least 55% of them, are not Ready, it marks no further node in a zone of 50 nodes or fewer, and one every 100 s in a larger one.
- When every node of the cluster is not Ready, it takes all the marks away.
- When one whole zone of several is not Ready, it keeps the normal rate, so the engines of that zone do move.

Two limits follow.
A node that was marked before the threshold was crossed stays marked, so one or two engines may still move at the start of a large failure.
A cluster with fewer than three silent nodes gets only the rate limit.
A managed control plane may set other values, and nothing here reads them.

## What the status says

The condition `EngineOnSilentNode` appears once an engine has been on a node that is not Ready.

| Status | Reason | Read from |
|---|---|---|
| True | `WaitingForNode` | the node is marked; the message gives the wait the Pod itself carries and when it ends |
| True | `EvictionNotStarted` | the node is not Ready and not marked, so no wait has begun; the message counts the nodes that are not Ready |
| False | `EngineMoved` | Kubernetes recorded on the Pod that it deleted it for a taint; the message says when, and what the engine had waited for; it is not claimed for an engine that was never seen on a silent node, nor while the node carries another taint that evicts it |
| False | `NothingWaiting` | an engine was waiting, and none is now |

It says what the cluster shows and not why.
A node that is off, frozen or cut off looks the same from here, so the message says that it has not answered.
A Pod deleted by a rollout or a person is not called moved.
`EvictionNotStarted` also appears for a moment in an ordinary failure, between the node's change and its mark.
A move can be missed when the node returns and the old Pod goes between two looks, 10 s apart; the condition then says `NothingWaiting`.

## Which engines take the field

| With | Answer |
|---|---|
| `engine.vllm`, `engine.triton` | rendered |
| `admission.mode: HoldCap` | rendered: Kubernetes already moves such an engine after 300 s, so the field changes when and not whether |
| `endpointSelection: Delegated` | rendered for the engines; the endpoint picker is another Pod and keeps Kubernetes' 300 s |
| `backend: KServe` | refused: KServe owns the predictor's Pods, and the operator does not follow them to their nodes, so it could not say what an engine waits for |
| no `engine` | the field does not exist there |

## When the node comes back

The Pod of a moved engine stays on the silent node, already marked for deletion, until its kubelet returns and stops it.
It is out of the Service's ready endpoints by then, so new connections do not reach it.
A connection opened before the silence may, and the rehearsal opens a new one for each request, so it does not measure that.

## The rehearsal

`hack/silent-node/rehearse-kind.sh` builds a kind cluster of its own with four workers, freezes workers with `docker pause`, and deletes the cluster.
The operator and the load client run on the control plane, which is never frozen.
`hack/silent-node/score.py` registers the cases and judges the evidence.

| Case | Replicas | Wait | Silence | What must hold |
|---|---|---|---|---|
| `short-1`, `short-2` | 1, 2 | 60 s | 30 s | no engine starts or moves |
| `under-1`, `under-2` | 1, 2 | 60 s | 80 s | the node is marked, and no engine starts or moves |
| `over-1`, `over-2` | 1, 2 | 60 s | 200 s | the engine moves after its wait, and its replacement is Ready within the start time after that |
| `most-3` | 3 | 60 s | 200 s, on three of five nodes | at least one node is never marked, its engine stays, and the status says so |
| `default-1` | 1 | absent | 430 s | as `over-1`, with 300 s |

Every case also requires that no moved engine answers clients after its node came back, that it stops answering at its own address, and that the case ends with one engine for each replica.
Each records the failed requests, the longest time without an answer, the time without a Ready engine and the engines started.

A case whose evidence is missing, cut short, or does not show its situation is `NO RESULT`, and one such case leaves the whole rehearsal without a verdict.

### Result

One run on 2026-12-28 at ae29ca2cc, on Kubernetes v1.35.8 in kind: all eight cases passed.
The rule that ties a reported move to its own engine came after that run and is covered by the envtest specs only.
The recorded evidence was scored again with the scorer of this branch, with the same result.

| Case | Engines moved | Longest stretch in which every request sent failed | Time without a Ready engine | Failed of the requests sent after the freeze |
|---|---:|---:|---:|---:|
| `short-1` | 0 | 26.2 s | 0 s | 52 of 222 |
| `short-2` | 0 | 3.0 s | 0 s | 33 of 222 |
| `under-1` | 0 | 78.2 s | 31.5 s | 160 of 322 |
| `under-2` | 0 | 3.5 s | 0 s | 53 of 322 |
| `over-1` | 1 | 135.7 s | 90.5 s | 275 of 562 |
| `over-2` | 1 | 4.0 s | 0 s | 40 of 562 |
| `most-3` | 1 of 3 | 133.7 s | 85.4 s | 270 of 563 |
| `default-1` | 1 | 375.2 s | 330.5 s | 754 of 1022 |

- One client sent a request every 0.5 s and gave each up to 5 s.
  Its answer can end that much after the stretch does.
- Both waits ended when they should: 60.0 s and 300.0 s after the mark.
  The replacement was Ready about 30 s later, with a stub that takes 20 s to start.
- With one engine, a wait of 60 s instead of 300 s cut that stretch from 375.2 s to 135.7 s.
  The two silences had different lengths, 200 s and 430 s, and both outlasted the move.
- A second engine cut it to 4.0 s, which no wait can do.
  It does not prevent failures: until the silent node reads as not Ready, its engine still gets a share of the requests.
- When three of five nodes went silent, one node was marked and one engine moved, and Kubernetes held the other two back.

Each case ran once, so the figures have no spread.

What it does not show: a real engine's start time, a GPU, the gateway's own retries, or a node that is really lost.
A frozen node's kernel still accepts connections, so a client waits for its timeout where a dead node may refuse at once.
