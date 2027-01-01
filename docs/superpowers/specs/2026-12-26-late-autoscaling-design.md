# When a second GPU engine comes too late for a burst: registration

Issue #1125.
Status: **registered, not run.** No cell has run on a real GPU. The kind rehearsal ran to its end once with stub engines, which shows that the runner works and is no result.
Any change to a prediction, a bound, a rule or the order after the first paid cell is an amendment and is written as one.

## The claim

**With the model already on the node's disk, a burst no longer than the measured start time of an engine misses as many first-token objectives with reactive scaling as with one fixed engine, to within 5 points, and takes at least 20% more GPU time.**

It fails if the misses of either signal differ by more than 5 points from the fixed engine at either of the two burst lengths, or if the added engine costs less than that.

## Why the question is open

One A10G read 93% busy at 3 requests a second and 95% at 8, while the first-token p99 went from 0.2 s to 3.8 s and 4.7 s ([result](../../../results/2026-12-26-observe-eks/README.md)).
So GPU use does not say when an engine is missing.
The queue and the KV cache may, and the controller already scales on both ([docs/20](../../20_SLO_AUTOSCALING.md)).
It has only been run with CPU stand-ins that start in about a second, where a scale-up cannot be late.

## Setting

- Two `g5.xlarge` on Spot, one A10G each, in one EKS cluster, with the repository's own operator and gateway.
- The engine is that of the observe study: vLLM 0.27.1, `Qwen/Qwen2.5-3B-Instruct`, 512 input and 128 output tokens, admission `Off`.
- The load goes through the gateway, open-loop, from a Pod on a CPU node: 2 requests a second for 30 s, the burst at 12, then 2 again for 240 s.
- **Why 12:** one engine held 7 and not 8, and served about 8.2 while overloaded. Two engines get 6 each, a rate one engine held.
- A request **misses** when it does not complete with all its tokens, or its first token comes more than 2,000 ms after it was due.

## Arms

Every arm is the same autoscaled deployment with other bounds, so no switch of arms restarts an engine.

| Arm | Bounds | Scales on |
|---|---|---|
| `fixed-1` | 1 to 1 | nothing: what a burst does to one engine |
| `fixed-2` | 2 to 2 | nothing: both engines kept warm |
| `queue` | 1 to 2 | more than 2 requests waiting for each engine |
| `queue-kv` | 1 to 2 | the same, or KV-cache use above the calibrated target |

The scaled arms scale up without a cooldown, give an engine back after 60 s of asking for fewer, and drain it for 60 s.

**Scaling on requests in flight is left out.**
It needs a new field in the API and a third signal in the controller, so it is not cheap.
With one request shape the KV cache holds a fixed amount for each running request, so `queue-kv` already is that signal in other units.

## The burst lengths follow from a rule

1. The start of an engine is measured first, in nine start cells: three kinds, three times each, every one set off by a burst through the same autoscaler.
2. The start time `S` is the median of the three starts with the model on the disk, from the beginning of the burst until the engine is Ready and has given a correct token.
3. The bursts last `0.5 S`, `1 S` and `3 S`, rounded to 5 s.
4. The KV-cache target is the use that 90% of the readings stay under while one engine holds 7 requests a second, rounded up to a whole percent.

`hack/autoscale-late/cells.py` holds the rules and writes the plan from the two measurements before the first cell.
It refuses to write a plan twice, and the scorer computes the plan again and refuses a run whose plan differs.

## Three starts

| Kind | What is prepared | How it is told apart afterwards |
|---|---|---|
| `disk` | the image and the weights are on the node | the kubelet found the image, and the engine's log shows no download |
| `download` | the weights are deleted from the node | the log says how long the download took |
| `node` | the node is taken out of the group, and one is asked for when a Pod finds no room | the node is younger than the Pod |

The kind is read from what happened, and a start that was not the kind prepared is no result.
The repository has no cluster autoscaler, so `hack/autoscale-late/eks-nodes.sh` stands in for one.
Its reaction, about 2 s, is faster than a real one's, so the `node` start is a lower bound.

## Where the time goes

| Phase | From | To |
|---|---|---|
| trigger | the first instant of the burst | the Pod's creation |
| node | the Pod's creation | its placement |
| image | the kubelet's `Pulling` event | its `Pulled` event |
| process | the container's start | the engine's first line about itself |
| download | the logged end less the logged duration | the logged end |
| load | `Loading model from scratch` | `Model loading took` |
| warm-up | `Model loading took` | `Application startup complete` |
| probe | `Application startup complete` | the Pod's Ready condition |

**Phases overlap and are never added.**
The download lies inside the load, and an engine can answer before its probe says so.
`hack/autoscale-late/phases.py` cuts the whole time wherever a phase begins or ends, names every phase running in each piece, and calls a piece without one unexplained.
Only the pieces add up to the whole.

Kubernetes writes whole seconds, so each border is known to about a second.
The correct token comes from a client that asks the new Pod itself every 0.5 s a question with one right answer.

## Endpoint

For each arm and burst: the share of requests that missed, from the start of the burst to the end of the load, against allocated GPU seconds over the same time.
A GPU is allocated from the Pod's placement until the Pod is gone.
The added engine is charged until its Pod is gone even when that is after the load, or a late scale-down would look free.

## Predictions

A simulation without noise (`cells.py predict 125`) gave the expectations.
It repeats the recorded overload: a queue of 196 where 178 to 200 were seen.

| # | Prediction, by the median of three repetitions | Expected for S = 125 s |
|---|---|---|
| 1 | The claim, for both signals and both `0.5 S` and `1 S` | 0 and 4 points saved, GPU time x1.8 |
| 2 | At `3 S` both signals save at least 15 points, and at least 30% of the requests still miss | 91% to about 57% |
| 3 | The signals agree: misses within 5 points and the engine asked for within 10 s, at every length | the start is minutes, the difference in the trigger is seconds |
| 4 | A scale-down ends no stream in any scaled cell, and no longer stream sooner than 85 s after the removal | the drain and the engine's own shutdown |
| 5 | `disk` is faster than `download`, which is faster than `node`, and the node and its image are at least half of the last | about 125, 165 and 500 s |

Prediction 2 has a cause worth naming: the queue stays where it is.
The second engine takes half of the new requests, and the other half goes on waiting behind the first engine's queue for minutes.

## Scale-down

A removed engine leaves the Service, sleeps 60 s in `preStop` and then gets SIGTERM.
Two defects were found while this was written, and both are fixed in the same change:

- **vLLM aborts every running stream on SIGTERM.** Its `--shutdown-timeout` is 0 by default, so the 30 s the Pod had left after the drain protected nothing.
  On the CPU build of the same release, three of three streams were cut with the default and none with 25 s ([record](../../../hack/autoscale-late/evidence/sigterm-2026-12-26/)).
  The operator now gives 25 s to every vLLM engine that drains.
- **The gateway went on sending to a removed engine.** A Service chooses an engine when a connection opens, and the gateway reused its connections.
  So an engine on its way out got requests until its last second, and an added one got few.
  A backend with several engines now gets one connection for each request, from a transport that keeps none.
  So the idle connections from the time it had one engine are not used either.

A stream that outlasts both, 85 s after the removal, is still cut.
The last cell counts them: twelve streams of three lengths run on two engines when one is removed.
A stream that reached its end with the wrong tokens is a miss and not a stream the scale-down ended.
Prediction 4 is refuted by that cell alone, because nothing recorded says which engine held a request of the load.
There the engine that stays is asked how many streams it held at the removal and how many it finished afterwards, and the ones left over may have broken on it.
Every further stream that had its first token before the removal and was cut within the 85 s was cut by the scale-down.
In the scaled cells a request that was running or sent before the engine was gone, and then was refused or cut, leaves prediction 4 without a result.
So does a stream its client gave up on with tokens coming at the removal, because it does not say who ended it.
One sent after the engine was gone, or answered 429 by the gateway, is not the scale-down's doing.

## Repetitions

Three, because the claim is about a difference in the median, and with two a disagreement could not be settled.
Three repetitions show the direction and the rough size, and no percentile.
The four arms of one repetition and length replay the same arrivals.
Each arm changes its place, and so does each length: `cells.py next` gives the order.

## What is no result

The runner stops at the first of these and buys no further cell.

- `fixed-1` misses under 20%, or `fixed-2` over 5%: then it was not a burst that two engines hold and one does not.
- One engine misses over 1% at 7 requests a second in the calibration.
- The two fixed engines did not each serve 35% to 65% of the burst.
- The added engine of a cell did not start from the disk, or took less than 0.6 or more than 1.5 times `S`.
- An engine restarted, answered wrongly, or a fixed arm's engines changed.
- An engine that was Ready in the burst has no reading of its counter within 5 s of where one is needed, or no engine's counter grew.
  Missing evidence is never a zero; only an engine that was not Ready before the burst ended served nothing without a reading.
- Nobody saw the removed engine being removed and gone, or the controller did not say for over 5 s whether it read the signals.
- Nobody read the cluster for over 5 s, a request was never sent, or over 1% were sent more than 100 ms late.
- Spot takes a node back, or gives no new one.
  The study asks before each measurement and once after the last, and a question that got no answer counts as a node that is gone.
- The time runs out before the last cell.

## Objections met beforehand

**"Two replicas and one step say little about autoscaling."**
They say nothing about policies for many replicas, about oscillation or about prediction, and the result will not.
The question is whether one added engine comes in time.
Every larger scale-up is made of such starts, and two engines are enough for this burst, so more steps would come no sooner.

**"The new engine was ready after the burst."**
For the short burst that is the prediction and not an accident.
Each scaled cell prints whether its engine came during the burst or after it, and which share of the burst it served.
The share comes from each engine's own counter: a new engine counts from zero, and the client's question to it is taken off.
What the study adds is the price of that lateness, and that at three starts, when the engine does come in time, the first engine's queue goes on missing.

**"The thresholds were chosen afterwards."**
The queue target is the product's default.
The rates come from a published result, and the lengths and the KV-cache target from the rules above.
The plan is fixed, with its hash in the log, before the first cell.

## What may be claimed, and what may not

May be claimed, if the cells say so:

- for which of three burst lengths, in units of this engine's start, reactive scaling saved first tokens here, and at what GPU time;
- how long each kind of start took here, and which phases overlapped.

May not be claimed:

- a break-even length finer than the three lengths tested;
- anything about bursts on a new node or without the weights: only their start times are measured, and no burst is sized to them;
- anything about other models, cards, prompts or rates, or about more than two engines;
- that a kept-warm GPU is wasted or saved money: in this session both nodes were rented throughout, and allocated GPU time is worth something only if another workload can use the rest.

## Limits

- The weights "on the disk" may still be in the node's page cache, which makes the start faster than after a reboot.
- vLLM's compiled graphs are not kept between Pods, so every start compiles again.
- The Service spreads requests at random and does not look at the queue; a router that did would drain the first queue sooner.

## Bounds and cost

From `cells.py time` and `hack/lib/late-session.sh`, with $0.6211 an hour for a node, the quote recorded on 2026-12-26, for the expected case, and the registered ceiling for the worst one.

| | Value |
|---|---|
| Ceiling of a node's hour, above which nothing is bought | $0.68 |
| GPU minutes expected | 456 |
| GPU minutes at every bound | 555 |
| Smallest `TTL_MINUTES` | 661 |
| NAT traffic of the repeated cold starts | 98 GB, $5.78 |
| Cost expected | $18.34 |
| Cost with every bound reached at the ceiling | $22.61 |
| Cap | $25 |

The traffic is five pulls of the 9.11 GB image, eight downloads of 6.17 GB of weights, and 3 GB of small images.
About 36 of the 661 minutes are waits for what Argo CD, the operator and the quota controller still owe after the baseline: the pinned build, the serving bundle, the engine in the tenant's quota and the objects the study works on.
They are bounded, end with the name of what is missing, and lie before the purchase, so they cost cluster time only; about four minutes of them are expected.
The credential must outlive the TTL by 40 minutes, so it has to be a fresh one of 12 hours, started at most 19 minutes earlier.

## How to run it

The rehearsal, with stub engines and simulated GPUs, about two hours:

```sh
OUT=ex/late-rehearsal hack/autoscale-late/rehearse-kind.sh
```

It has to show, before a GPU is bought:

- three starts and twelve cells, a drain check, and the scorer's last line `REHEARSAL: none of this is a result`;
- in the `node` start, a Pod that found no room, and a node younger than it;
- one added engine in each scaled cell, and no stream ended after its removal;
- a plan whose lengths follow from the measured stub start.

Its times, its exit status and its predictions say nothing.

The operator and the gateway must carry the two fixes, so this change is promoted and deployed first; the session refuses a deploy branch built from other source, waits until the cluster runs that build, and `run.sh prepare` refuses any other image before anything is bought.
The paid run, after the owner's approval of that run:

```sh
AWS_PROFILE=<the lab profile> SESSION_CONFIRM=yes STUDY=late LATE_CONFIRM=2xg5.xlarge TTL_MINUTES=661 hack/eks-gitops-session.sh
```
