# Serving failover between two A10Gs: registration

**Status: registered on 2026-12-26 as protocol 3, and not run under it yet.**
Protocol 1 ran on EKS on 2026-12-13, and its result was `NOT PASS`.
That run, its verdict and the scorer that gave it are in [runs/eks-session-20261213T065635Z](runs/eks-session-20261213T065635Z/README.md), and nothing here changes them.
Protocol 2 was never run: its fault broke nothing, so it could not show whether recovery helps.

## What is asked

A vLLM engine stops answering, and at the same moment a health signal says its card is faulty.
How many requests do clients lose when Kubernetes handles that alone, and how many when the platform's serving recovery does?

## The fault

The fault is a **coordinated application stall with a synthetic GPU health signal**.
Two things are done side by side, within 5 s:

- every process of the engine's container is stopped with SIGSTOP;
- `dcgmi test --inject` writes Xid 79 into the DCGM cache of the engine's node.

It is not a GPU failure.
The card keeps working, and nothing in the engine's software fails.
The two are tied together by this study: nothing here says how often a real Xid 79 comes with a stall, or a stall with an Xid.

**Proof that inference stopped.**
A repetition counts only when all of this is recorded:

1. before the fault, a direct request to the engine, with no gateway between, gives a token;
2. every process of the container reads as stopped;
3. after the freeze, the same direct request gives nothing for 10 s, and that is silence and not a refused connection;
4. when the window ends, no process of that container is running again.

On EKS the direct request is made inside the engine's container.
The tenant's NetworkPolicy lets only the gateway reach an engine, so from anywhere else a blocked packet would look like a stall.

**How it is stopped.**
The engine's server is PID 1 of its container, and the kernel drops a SIGSTOP that comes from inside that PID namespace.
So a Pod on the node sends it, with `hostPID: true`, the engine's own user, no capability, no privilege and no host path (`stall.py`, `stopper_manifest` in `lib.sh`).
It signals only the processes whose cgroup path names the engine's container ID.
The freeze is in the journal before it is made, and the thaw is its undo.

## What Kubernetes does alone, read from the probes

The operator renders these probes for a vLLM engine (`internal/controller/inference_engine.go`), and this study does not change them.

| probe | setting | with every process stopped |
|---|---|---|
| startup, `GET /health` | every 10 s, 90 failures | has already succeeded, and never runs again |
| readiness, `GET /health` | every 5 s, 1 s timeout, 3 failures | the connection opens and no answer comes; the third failure is 11 to 16 s after the freeze |
| liveness | **none** | nothing |

So Kubernetes takes the engine out of the Service after 11 to 16 s, and then does nothing more.
Nothing restarts the container, and the Deployment does not replace a Pod that is only not Ready.
**With these probes the expected result of the baseline is no recovery at all**, and nearly every request of the window lost.

This limits what a good result means, and it is said before the run.
A win over this baseline is a win over an engine that has no liveness probe.
It is not a win over the cheapest alternative, which is to add one.
With the Kubernetes defaults (every 10 s, 1 s, 3 failures) a kill would begin 21 to 31 s after the freeze.
A stopped process does not act on SIGTERM, so the container would end 30 s later and restart in the same Pod, 51 to 61 s after the freeze.
Its weights are still in the Pod's volume, so it would load without a download, while a moved engine downloads them.
Such a restart could well lose fewer requests than either of the platform's ways.
This study does not measure it.

## The arms

| arm | fault | recovery | rollout | repetitions |
|---|---|---|---|---|
| H | none | on | Recreate | 1 |
| K | stall and signal | **off** | Recreate | 4 |
| E | stall and signal | on | Recreate | 4 |
| S | stall and signal | on | Surge | 4 |
| F | signal alone, engine healthy | on | Recreate | 1 |
| G | signal alone, engine healthy | on | Surge | 1 |

Order, registered: `H1 K1 E1 S1 E2 K2 S2 K3 S3 E3 S4 K4 E4 F1 G1`.
K, E and S come in four blocks of three, each block in another order, and no arm comes twice in a row.

Recovery off is the same operator image with `--gpu-fault-evict-serving` left out and every other flag the same.
The operator still reads the signal and taints the node in K; NoSchedule does not touch a Pod that already runs.

F and G are the price of a false alarm: what moving an engine that was fine costs its clients.
They are one repetition each and are reported, not judged.
H is 120 s, long enough to show that the harness itself loses nothing.

**What stays fixed.**
Two Spot g5.xlarge nodes of the `gpu` group, the same two by UID for the whole study.
One operator image and one vLLM image by digest, one model revision and one engine profile (`hack/eks-serve/release-study/releases-surge/v1.yaml`).
The vLLM image is on both nodes before the first repetition.
The model is not cached: a new Pod downloads the weights, in every arm.
An engine that was frozen is replaced before the next repetition, so each one begins with an engine that was never stopped.

**The traffic.**
A client Pod sends one chat completion through the gateway every 0.5 s, on a fixed schedule, whatever happened to the earlier ones.
Each request ends within 30 s, and each asks a sum with one right answer.
Before the first repetition the healthy engine is asked each of 12 sums three times, and only those it gets right each time are used; fewer than four stops the study.

## What is measured

**The window** is the 600 s from the start of the fault, in every arm.
It holds the requests sent in it and those in flight when it began.

**Primary endpoint: requests lost in the window.**
`score.py` puts each request in one class.

| class | what the client saw | lost |
|---|---|---|
| failed | no HTTP 200: refused, an error status, or nothing within 30 s | yes |
| interrupted | HTTP 200, then an error event, a reset, or the 30 s limit | yes |
| truncated | HTTP 200 and a stream that simply ended, without its finish reason, its usage or its `[DONE]` | yes |
| wrong | HTTP 200 and a whole answer that is not the right one | no, counted beside it |
| duplicated | more than one answer in one response, or one answer or request ID given to two requests | no, counted beside it |
| complete | HTTP 200 and one whole, right answer | no |

**Secondary: time to sustained recovery.**
It is when the first request ended from which on every request was complete for 120 s, all inside the window.
A repetition without one is reported as not recovered by the end of the window.
Only requests sent after the freeze was complete are asked, by more than the clocks may be apart.
A stopped engine gives no token, so whoever answers then is an engine that works, moved or restarted in place, and the rule is the same for every arm.
Kubernetes Ready is never the end of a recovery.

**Secondary: wrong answers behind an HTTP 200.**

For E and S the time is also cut into detection, displacement, scheduling, container start, model load, first correct answer and sustained recovery, each from the end of the one before.
These are times at which the event reached the runner's host, so they are upper bounds.

## How the arms are compared, registered before any run

E is compared with K, and S with K, on the primary endpoint and on the time to sustained recovery.

- **better**: the largest of the arm's four values is below the smallest of K's four.
- **worse**: the smallest of the arm's four values is above the largest of K's four.
- **not told apart**: anything else.

If the arms did not differ, one comparison would come out "better" by chance once in 70, and one of the two arms at most twice in 70.
No repetition is dropped for how it came out: one in which the platform did not move the engine counts with everything it lost.

**The result that would speak against the platform.**
Kubernetes alone loses fewer requests than E or S, or recovers sooner.
Either is "worse" above, and it is a complete study with exit 0.
**The result is published either way**, with every repetition.

What should have held besides is checked and named, and never changes a comparison: the taint within 10 s, the engine on the other node and on its card by UUID, no engine Pod placed on the faulted node, the new engine Ready before the old one goes (S and G), no other Pod deleted, the other node never tainted, and in K the engine left where it was.

## When a repetition has no value

A repetition is INVALID when its evidence cannot be trusted, whatever it shows:

- **V0** its record is unfinished, unreadable, not that of its directory, or has another window;
- **V1** the signal was not accepted or not read back, or the signal and the stall were more than 5 s apart;
- **V2** in the 30 s before the fault a request was not complete, the engine was not one Ready Pod, or a node was tainted or not seen; or the healthy arm lost a request;
- **V3** the load is not the registered schedule, a request has no record, one was sent more than 1 s late, or it ended before the window;
- **V4** a watch does not cover the window;
- **V5** the two GPU nodes are not, by UID, the two the session began with;
- **V6** the client's clock is known to worse than 1 s;
- **V9** the stall was not proven, as above.

A comparison needs all four repetitions of both arms, and otherwise says "not judged".
A repetition cannot be replaced by another.
The study is COMPLETE when all 15 are valid and ran in the registered order.

## What the study may claim, and what it may not

It may claim, for this engine on two A10Gs on EKS under this load and this fault, how many requests each arm lost, when clients were served again, and which of the comparisons came out better, worse or not told apart.

It may not claim:

- a recovery from a GPU failure, or how a card with a real Xid 79 behaves;
- that the platform beats Kubernetes where the engine has a liveness probe;
- that detecting the stall is the platform's doing: it acts on the health signal, and a stall without the signal gets nothing from it;
- a reaction of the NVIDIA device plugin or the kubelet to the signal, which they do not see;
- more than one replica, more than two nodes, a Spot reclaim, or a warm model cache;
- another load or another model, or a request the engine ran twice;
- a distribution of any time: four values in one session are reported as four values.

While an injected value stands, and for 22 minutes after a zero is written, DCGM shows that value and not a real one.
A real fault on a card would then be seen by the clients and not by the operator.

## Time and cost

Every wait of the runner has a bound, and `lib.sh` adds them up.
From the runner's start to the end of its cleanup the bounds are 32,430 s (9 h 1 min).
With the node wait, the plugin wait, the margin, the steps before the cards and the scale-down, the session needs `TTL_MINUTES` of at least 637, which it computes from the same sum.

| | expected | worst case |
|---|---|---|
| runner | about 3 h 45 min | 9 h 1 min |
| two g5.xlarge on Spot | 4.0 h at 0.63 USD each: 5.0 USD | 10.6 h at the ceiling of 0.68 USD each: 14.4 USD |
| EKS control plane, 0.10 USD an hour | 4.6 h: 0.5 USD | 11.3 h: 1.1 USD |
| two t3.large, 0.104 USD an hour each | 4.6 h: 1.0 USD | 11.3 h: 2.4 USD |
| NAT gateway, 0.059 USD an hour | 4.6 h: 0.3 USD | 11.3 h: 0.7 USD |
| **total** | **about 6.7 USD** | **about 18.6 USD** |

The expected time is an estimate from the run of 2026-12-13: about 12 minutes for each of the 14 repetitions with a fault, and 11 engine starts of about 3 minutes between them.
The worst case has the cards on for the whole TTL, and the rest for the TTL and the 40 minutes a destroy may take.
Traffic, storage and taxes are not in it.
Spot prices move; the session refuses to buy above 0.68 USD.

## Running it

On EKS only through the session, which buys the cards, sets their deadline and takes them down:

```
SESSION_CONFIRM=yes FAILOVER_STUDY_CONFIRM=yes STUDY=failover TTL_MINUTES=637 AWS_PROFILE=<profile> \
  bash hack/eks-gitops-session.sh
```

Without `FAILOVER_STUDY_CONFIRM=yes` the session refuses before it creates anything, and so does `run.sh`.
The session runs `preflight-cpu.sh` before the cards are bought.

The runner reads the whole cluster before it changes anything, and refuses one that is not the study's.
It then changes the cluster only through `changes.py`, which writes each change down before making it.

- What it creates carries the run's label, and is deleted by UID and only while it carries that label.
  An object that is already there is refused and kept.
- What it changes, it changes one field at a time, and puts back only while the field still holds the run's own value.
  The GitOps engine is scaled to 0 and back, and is not deleted.
- What it freezes, it thaws, unless that very container has ended.
- On a signal, a stop or the end, the same cleanup runs.
  It writes zero over each value the run left, reads it back and waits for the taint to go before it takes the fault path away.
  A reading the run did not write is reported and never overwritten.
- What could not be undone is named in `CLEANUP-INCOMPLETE`, and the run then exits 1 even when the study is complete.

A repetition that would not fit before the deadline is not begun and is listed in `not-run.txt`.

## The rehearsal on kind

```
flock ~/workspace/temp/tmp-disk/kind.lock bash hack/serving-failover/rehearse-kind.sh
```

Two nodes with one simulated GPU each, a stub engine, a simulated DCGM and a window of 360 s.
Its scores are labelled `REHEARSAL` and no number from it is a result.
Before a card is bought it has to show, at the commit that will run:

1. exit 0, with `SERVING FAILOVER: COMPLETE (REHEARSAL)`, all 15 repetitions VALID and `checks: all held`;
2. `interrupted: the cluster is as it was before the run`, after a run stopped by SIGTERM while its engine was frozen;
3. `run: the cluster is as it was before the run`, after the whole study;
4. in each K, E and S, a `freeze.json` with `"running": 0`;
5. in each K, `restarted_in_place` of 1 and a recovery time;
6. `dirty_files=0` in `provenance.txt`.

Point 5 is where kind differs from EKS.
The stub is rendered with a liveness probe, so on kind the kubelet does restart it, and K recovers.
That rehearses the scorer on a baseline that recovers, and not what the vLLM engine will do.

It cannot show what only EKS has: the real exporter and `dcgmi`, Argo CD's sync being turned off and on, the engine's card, a frozen process tree that holds a GPU, the image pull, the weights' download, and whether the model answers the sums.
