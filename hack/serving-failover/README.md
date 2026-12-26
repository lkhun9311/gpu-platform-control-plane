# Serving failover between two A10Gs: registration

**Status: registered on 2026-12-26 as protocol 2, and not run under it yet.**
Protocol 1 ran on EKS on 2026-12-13, and its result was `NOT PASS`.
That run, its verdict and the scorer that gave it are in [runs/eks-session-20261213T065635Z](runs/eks-session-20261213T065635Z/README.md).
Nothing here changes that verdict.

## What is asked

A health signal says that the card under a real vLLM engine is faulty.
Does the platform move the engine to the other card, when do clients get right answers again, and what did the move cost them?
What happens to the same engine, under the same signal, when the platform's recovery is switched off?

## The fault is an injected health signal

`dcgmi test --inject` writes Xid 79 into the DCGM cache of one node.
The operator reads that value as it would read a real one.
The card itself keeps working and the old engine keeps answering.
So this study says "injected health signal", never "GPU failure".

This decides what the baseline can show.
With recovery off, clients are expected to lose nothing, because nothing broke.
What the baseline shows is that the engine stays on the flagged card for as long as it is watched.
What the treatment shows is that it leaves, and what leaving costs.
Whether leaving was worth that cost depends on how often a flagged card then really fails, which is not measured here.

## What the platform does

With `--gpu-fault-source=dcgm --gpu-fault-evict-serving` the operator taints the node (`platform.lkhun9311.github.io/gpu-fault`, NoSchedule) and moves every Deployment-owned GPU Pod off it.

- A single-replica Deployment that surges is rolled, so the new engine is Ready on another card before the old one goes.
- A surge that has not finished in 10 minutes is followed by an eviction.
- Every other Deployment's Pod is evicted through the Eviction API.
- A GPU Pod no Deployment owns is reported and left.

## Switching the recovery off

The operator has a flag for it, so no change to it was needed.
The baseline runs the same operator image with `--gpu-fault-evict-serving` left out and every other flag the same.
Detection and the taint stay on in both, and that is deliberate.
The taint then proves that the signal reached the operator, so an engine that stays is not an engine whose fault was never seen.
Plain Kubernetes has neither the detection nor the taint.
Its outcome for the engine is the same: NoSchedule does not touch a Pod that already runs, and nothing else in Kubernetes reads DCGM.

## The repetitions

| arm | recovery | rollout | signal | what it is |
|---|---|---|---|---|
| N | on | Recreate | none | the healthy baseline |
| B | on | Recreate | one single-bit ECC error (field 310) | a benign value must move nothing |
| C | **off** | Recreate | Xid 79 (field 230) | the recovery baseline for E |
| E | on | Recreate | Xid 79 | eviction, with an outage of one cold start |
| D | **off** | Surge | Xid 79 | the recovery baseline for S |
| S | on | Surge | Xid 79 | make before break |

Order, registered: `N1 B1 C1 E1 E2 C2 C3 E3 D1 S1 S2 D2 D3 S3`.

C and E are three pairs, and so are D and S.
The two halves of a pair run one after the other and differ in the recovery flag alone.
The order inside the pairs alternates (off-on, on-off, off-on), so a drift over the session does not favour one side.
The two rollouts are two blocks because changing the rollout restarts the engine.
E is therefore compared with C and S with D, and a comparison of E with S also carries the time between the blocks.
The faulted node is always the one the engine is on.

**What stays fixed.**
Two Spot g5.xlarge nodes of the `gpu` group, the same two for the whole study, by UID.
One operator image and one vLLM image, both by digest, one model revision and one engine profile (`hack/eks-serve/release-study/releases-surge/v1.yaml`).
The vLLM image is on both nodes before the first repetition, so no recovery contains an image pull.
The model is not cached: every engine start downloads the weights into an empty volume, in every arm.
So the model load here is a download and a load, and a cluster with cached weights would be faster.

**The traffic.**
A client Pod sends one chat completion through the gateway every 0.5 s, on a fixed schedule, whatever happened to the earlier ones.
Each request ends within 30 s.
The load starts 35 s before the signal and stops only after the signal is cleared and the node has run a GPU job, so it never stops while the fault is on.
Each request asks a sum with one right answer.
Before the first repetition the healthy engine is asked each of 12 sums three times, and only those it gets right each time are used.
Fewer than four stops the study.

## How each request is counted

`load.py` writes the raw facts of every request, and `score.py` puts each one in exactly one class.

| class | what the client saw |
|---|---|
| complete | HTTP 200, one whole answer, and the right one |
| wrong | one whole answer that is not the right one |
| interrupted | HTTP 200, then a break the client was told of: an error event, a reset, or the 30 s deadline |
| failed | no HTTP 200: refused, an error status, or nothing before the deadline |
| truncated | HTTP 200 and a stream that simply ended, without its finish reason, its usage or its `[DONE]` |
| duplicated | more than one answer in one response, or one answer or request ID given to two requests |

Only `complete` is a success.
A request the engine ran twice but answered once looks complete to the client, and this study does not see it.

## The recovery timeline

Each part runs from the end of the one before it.
All times are when the event reached the runner's host, so each is an upper bound.

| part | ends when |
|---|---|
| detection | the faulted node carries the taint |
| displacement | the new engine Pod exists |
| scheduling | it is bound to a node |
| container start | its container runs |
| model load | it is Ready |
| first correct answer | a client has the first right answer to a request sent after the old engine Pod was deleted |
| sustained recovery | the first request ends from which on every request succeeds for 120 s |

Kubernetes Ready is one step of this and never its end.
A request is credited to the new engine only when it was sent after the old Pod was deleted, by more than the clocks may be apart.
Leaving the endpoints is not enough, because the gateway's open connections can still reach an engine that is draining.

## Pass and fail

`score.py` decides every rule from the files of a repetition.
`test_score.py` takes a passing repetition of each arm and bends it for each rule.

E and S, each repetition:

- **P1** The taint is seen within 10 s of the injection.
- **P2** Within 900 s the old engine Pod is deleted and a new one is Ready on the other node.
  No other engine Pod is placed on the faulted node until its taint is seen to be gone.
- **P3** (EKS) The new engine runs on the other node's card, by UUID.
  Between two readings of its own success counter, both after the old Pod was gone and inside the window, it counted at least as many answers as the client got from it.
- **P4** Sustained recovery begins within 900 s of the injection, by the end of its first request, and holds for 120 s.
- **P5** Writing zero takes the taint off within 10 s, and a one-GPU job that the scheduler places on that node has ended well 120 s after the zero was written (CUDA vectorAdd on EKS).
- **P6** Inside the window no other Pod is deleted outside the runner's namespace, and the other node is never tainted.
- **P7** (S only) The new engine is Ready before the old one is deleted, and every request from the injection to the end of the window is complete.

E reports its lost requests and does not bound them, because one replica with Recreate is down for a cold start.

C and D, each repetition:

- **Q1** The taint is seen within 10 s.
- **Q2** For the whole 600 s the engine Pod is neither deleted nor moved, and the operator records no displacement.
- The taint part of P5.

N and B, each repetition, over 120 s: no taint (**N1**), no displacement (**N2**) and every request complete (**N3**).

A repetition is INVALID, which is neither a pass nor a fail, when its evidence cannot carry a verdict:

- **V0** its record is unfinished, unreadable, or not that of the registered repetition its directory names;
- **V1** the injection or the zero was not accepted, or the value was not read back within five tries;
- **V2** in the 30 s before the injection a request was not complete, the engine was not one Ready Pod on the node to be faulted, or a node was tainted or not seen;
- **V3** the load is not the registered schedule, a request has no record, one was sent more than 1 s late, or the load ended before the window did;
- **V4** a watch does not cover the window: it began late, ended early, reported an error, or was cut inside an event that had begun by then;
- **V5** the two GPU nodes are not, by UID, the two the session began with;
- **V6** the client's clock, read before the first request and after the last, is known to worse than 1 s;
- **V7** (B) the operator's reading of the faulted card did not change to the benign value after the injection;
- **V8** (E and S on EKS) the two GPU readings are missing, ambiguous, of another Pod, or outside the window.

What was seen to go wrong fails a repetition even when the end of its evidence was lost.
What was never seen fails it only when the evidence covers the time in which it should have been seen.
V0, V1, V2, V5, V6 and a load off its schedule come before every rule, because without them a failure has no known cause.

An arm is PASS when each of its registered repetitions is there and passes, FAIL when a valid one fails, and otherwise UNJUDGED.
A repetition cannot be replaced by another.
The study is PASS when every arm is and the repetitions ran in the registered order.

## What changed from protocol 1

These were chosen after seeing the run of 2026-12-13, so they are named here.

- P4 used to start its 120 s at the first success after the handoff, in the order requests were sent.
  In all three E repetitions one request that the gateway had held succeeded while later ones still failed, and P4 failed.
  Now the first right answer and the sustained recovery are two times, and P4 is about the second.
- S had no baseline of its own; D is new.
- The control watched for 300 s, and now watches for 600 s.
- An answer only had to be whole, and now it has to be right.

## What a PASS may claim, and what it may not

It may claim, for this engine on two A10Gs on EKS and three repetitions of each arm:
an injected Xid 79 was detected in the measured time;
with recovery on, the engine moved to the other card, right answers came back in the measured time and stayed for 120 s;
with recovery off, the engine stayed on the flagged card for the 600 s it was watched;
under Surge no request of this stream was lost;
the cleared node ran a CUDA job again.

While an injected value stands, and for about 32 minutes after a zero is written, DCGM shows that value and not a real one.
A real fault on a card would then be seen by the clients and not by the operator.

It may not claim:

- a recovery from a failed GPU, or that anything here was faster or safer for clients than doing nothing;
- that Surge loses nothing when the old card is really gone, because here the old engine answered until it was replaced;
- a reaction of the NVIDIA device plugin or the kubelet, which see no injected value;
- more than one replica, more than two nodes, a Spot reclaim, or a warm model cache;
- another load, another model, or a request the engine ran twice;
- a distribution of any time: three values in one session are reported as three values.

## Time and cost

Every wait of the runner has a bound, and `lib.sh` adds them up.
From the runner's start to the end of its cleanup the bounds are 28,620 s (7 h 57 min).
With the node wait, the plugin wait, the margin, the steps before the cards and the scale-down, the session needs `TTL_MINUTES` of at least 574, which it computes from the same sum.

| | expected | worst case |
|---|---|---|
| runner | about 2 h 15 min | 7 h 57 min |
| two g5.xlarge on Spot | 2.5 h at 0.63 USD each: 3.2 USD | 9.6 h at the ceiling of 0.68 USD each: 13.0 USD |
| EKS control plane, 0.10 USD an hour | 3.1 h: 0.3 USD | 10.2 h: 1.0 USD |
| two t3.large, 0.104 USD an hour each | 3.1 h: 0.6 USD | 10.2 h: 2.1 USD |
| NAT gateway, 0.059 USD an hour | 3.1 h: 0.2 USD | 10.2 h: 0.6 USD |
| **total** | **about 4.3 USD** | **about 16.8 USD** |

The expected time is an estimate.
It takes the measured times of the run of 2026-12-13 for the preparation and for each kind of repetition, and adds 5 minutes to each control and three more controls.
The worst case has the cards on for the whole TTL and the rest for the TTL and the 40 minutes a destroy may take.
Traffic, storage and taxes are not in it.
Spot prices move; the session refuses to buy above 0.68 USD.

## Running it

On EKS only through the session, which buys the cards, sets their deadline and takes them down:

```
SESSION_CONFIRM=yes FAILOVER_STUDY_CONFIRM=yes STUDY=failover TTL_MINUTES=574 AWS_PROFILE=<profile> \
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
- On a signal, a stop or the end, the same cleanup runs.
  It writes zero over each value the run left, reads it back and waits for the taint to go before it takes the fault path away.
  A reading the run did not write is reported and never overwritten.
- What could not be undone is named in `CLEANUP-INCOMPLETE`, and the run then exits 1 even with a passing score.

A repetition that would not fit before the deadline is not begun and is listed in `not-run.txt`.

## The rehearsal on kind

```
flock ~/workspace/temp/tmp-disk/kind.lock bash hack/serving-failover/rehearse-kind.sh
```

Two nodes with one simulated GPU each, a stub engine and a simulated DCGM.
Its scores are labelled `REHEARSAL` and no number from it is a result.
Before a card is bought it has to show, at the commit that will run:

1. exit 0, with `SERVING FAILOVER: PASS (REHEARSAL)` and all 14 repetitions PASS;
2. `interrupted: the cluster is as it was before the run`, after a run stopped by SIGTERM while its fault was on;
3. `run: the cluster is as it was before the run`, after the whole study;
4. in `run/verdict.json`, every part of `timeline_s` filled in for each E and S, and six usable pairs;
5. lost requests in each E, and none in any S, C, D, N or B;
6. `dirty_files=0` in `provenance.txt`.

It cannot show what only EKS has: the real exporter and `dcgmi`, Argo CD's sync being turned off and on, the two GPU readings of P3, the image pull, the weights' download, and whether the model answers the sums.
