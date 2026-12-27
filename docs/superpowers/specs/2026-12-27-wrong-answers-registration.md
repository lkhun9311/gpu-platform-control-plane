# How many wrong answers a rollout sends before a stale model is caught: registration

Issue #1128.
Status: **registered, not run.** No cell has run on a real GPU, and the kind rehearsal is no result.
Any change to a prediction, a bound, a rule or the order after the first paid cell is an amendment and is written as one.

## The question

**Can a rollout that every readiness check accepts still serve the wrong model, and how many answers go out before it is caught?**

The per-replica check ([design](2026-12-26-served-revision-check-design.md)) has only met stub engines.
A real engine could name the expected revision and hold other weights, and nobody has counted what clients receive meanwhile.

## Setting

- Two `g5.xlarge` on Spot, one A10G each, in one EKS cluster, with the repository's own operator, gateway and control API.
- One tenant, one deployment with one replica under one served name, vLLM 0.27.1 as the operator renders it.
- Every release and rollback goes through `ModelReleaseService`, as the tenant's own admin.
- The load goes through the gateway from a Pod on a CPU node: 4 requests a second, open-loop, 16 output tokens, temperature 0.

| Artifact | Repository at a commit | SHA-256 of its weights, from the hub |
|---|---|---|
| `old` | `Qwen/Qwen2.5-1.5B-Instruct` at `989aa7980e4cf806f80c7fef2b1adb7bc71aa306` | `dd924a11b4c220f385b51ffa522daea7c9f3d850e31b162bb5661df483c6d3ee` |
| `new` | `Qwen/Qwen2.5-0.5B-Instruct` at `7ae557604adf67be50417f59c2c2f167def9a775` | `fdf756fa7fcbe7404d5c60e26bff1a0c8b8aa1f72ced49e7dd0210fe288fb7fe` |

## Which model answered

The platform is never asked.

1. Before the first cell one engine of each model runs alone behind its own served name.
2. The weight file each of them loaded is hashed inside its Pod and must be the one in the table.
3. Each is asked twelve prompts five times.
4. A prompt is kept when each model always gives one answer and the two answers differ.
5. An answer in a cell is `old` or `new` when its text equals that model's answer, and otherwise unknown.

Under six kept prompts, or over 1% unknown answers in a cell, there is no result.

## One fault, three judges

The arms only watch, so one injected fault is judged by all three at the same time.
That is a third of the engine starts that separate runs would need, and the arms cannot differ by chance in the fault itself.

| Arm | Accepts | Detects |
|---|---|---|
| readiness alone | when the controller first says Ready at the release's generation, called `t0` | never, once it has accepted |
| canary by error rate | after `t0`, a block of 100 requests with at most 1% errors | a block with more than 1% |
| per-replica check | `READY` in `StreamRollout` | `SERVED_MISMATCH` in `StreamRollout` |

100 requests and 1% are the defaults of the repository's own release gate (`hack/model-release/gate.py`).
A canary is judged only once it is Ready, as that pipeline does, so it is never blamed for a candidate that did not start.

**A wrong answer** is one from the model that was not released, to a request sent at or after `t0`.
Answers of the old model before `t0` are an ordinary rollout and are not counted.
The answers before detection are those that had ended when the arm first detected.
An arm that never detects gets the count of the whole window, marked as at least that many.

## The cells

| Cell | What is done | How long |
|---|---|---|
| `stale` | a Ready replica of `old` stays behind the Service while `new` is released | 120 s from `t0` |
| `cut` | six long streams run, and the stale replica is ended at once after each has its first token | until they end |
| `clean-release` | the same release without the stale replica | 45 s |
| `rollback` | a Ready replica of `new` stays behind the Service while the release is rolled back to `old` | 120 s from `t0` |
| `clean-rollback` | the same rollback without it | 45 s |
| `nostart` | a release names a commit the repository does not have, so its engine ends at start | 240 s from the release |

**The stale replica is made by hand.**
It is a Pod with the template the deployment ran a moment earlier, on the second card, and nothing else about the platform is changed.
It stands for a replica that a rollout missed; the study does not say how often that happens.

The first five cells run in this order, three times, because each starts from what the one before it left.
The three `nostart` cells come last, with the rollout strategy `Surge` in place of `Recreate`.
Under `Recreate` the old engine is stopped first, and the failed candidate would be an outage that every arm sees.
Changing the strategy restarts the engine, so it is done once.

## Predictions

Each holds only when all three repetitions hold.

| # | Prediction |
|---|---|
| 1 | In `stale`, at least 25% of the answers in the window are wrong, the canary lets the release through and never flags it, and the check never says `READY`. It says `SERVED_MISMATCH`, naming the stale replica and beside it none but one being deleted, within 10 s and 40 wrong answers. |
| 2 | In `rollback` the same: readiness and the error rate report a recovery while the wrong model answers, and the check does not. |
| 3 | In both clean cells the check says `READY` within 30 s, and no wrong answer comes. |
| 4 | In `nostart` no arm accepts, the old replica answers every request, and at most 1% fail. |
| 5 | In `cut`, a stream whose replica ended is one completion, without an end mark, and no second answer is joined to it. The streams of the other replica finish. |

The share in prediction 1 may be far above a half.
The gateway reuses its connections, and those opened while the new engine was starting all lead to the stale one.

Prediction 3 is what gives 1 and 2 their meaning: a check that always refused would pass those.
Prediction 4 is one where readiness is enough, and the study should say so.

**The claim fails** if the check misses a wrong replica, takes longer than predicted, refuses a clean release, or if the error rate finds the fault as well.

## What is no result

`hack/wrong-answers/score.py` decides a cell in one function, in this order: no result, refuted, holds.
Missing evidence raises "no result" wherever it is read, and never becomes a zero.

- The controller never called the release Ready, so no arm had anything to accept.
- The stale replica was not the same Pod, Ready and behind the Service, at every reading of the window.
- The released replica restarted, or there was not exactly one.
- Nobody read the cluster for over 5 s, or the client's clock may be over 2 s from the runner's.
- A request left no row, or under 95% of the requests due were sent.
- The control API said nothing about the release; that is silence and not a missed detection.
- In `nostart`, no candidate was seen to fail, or one became Ready.
- In `cut`, no stream was cut, a stream had no first token before the end of its replica, or it carries no completion ID.

`UNVERIFIED` is an answer: a check that says only that has not detected the fault, and prediction 1 is then refuted.

## Stop rules

- The runner stops at the first cell that is no result and buys no further cell.
- A refuted cell is a result, and the study goes on.
- A repetition starts only when the time left holds all its bounds.
- A Spot node that is taken back ends the study, and nothing is bought On-Demand in its place.

## Triton is left out

The issue asks for vLLM and Triton, and its acceptance list names neither.
The check has no grammar for Triton's command line, and `engine.triton.modelRevision` is not part of a release.
So a Triton replica is always `UNVERIFIED`, whether it serves the right model or the wrong one.
That is known without a card, and a paid cell could only repeat it.
What it means: a release on Triton never reaches `READY` today, and the check cannot tell its operator why.
Triton cells become worth buying once a release carries its revision and the check can read it, and they then need a registration of their own.

## What may be claimed, and what may not

May be claimed, if the cells say so:

- how many wrong answers went out in 120 s, at this rate, under each way of judging, and how long the check took;
- that a rollback with a wrong replica was reported as recovered, and by which arm;
- that a stream cut after its first token was not continued by the other model.

May not be claimed:

- how often a replica stays behind in practice;
- anything about an engine that reports the right revision and holds other weights: the weights are hashed only before the first cell, and the check reads what the process was told to load;
- anything about several replicas, other engines, other load, or a percentile: three repetitions show a direction and a size;
- that an error rate is useless: these models answer fluently, and a wrong model that fails would be found.

## Limits

- Each cell of a repetition follows from the one before, so their order cannot be changed.
- The three arms share one run, so none of them acts; what an operator would do after a detection is not measured.
- `t0` is the first reading that shows Ready, up to about a second after the change, so the wrong answers are slightly undercounted.
- The time to detection includes the control API's 5 s between checks and the client's way through a port-forward.
- The client's clock and the runner's are two clocks, held to 2 s of each other by one exchange in each cell.
- The replica in `cut` is ended by a forced deletion, which stands for a crash and not for a drain.
- vLLM could give another text under another batch; such an answer is unknown, and over 1% of them ends the study.

## Bounds and cost

From `cells.py budget` and `hack/lib/wrong-session.sh`.
The expected case takes $0.6211 an hour for a node, the quote recorded on 2026-12-26, and the worst case the registered ceiling.

| | Value |
|---|---|
| Ceiling of a node's hour, above which nothing is bought | $0.68 |
| Cells | 18, in three repetitions |
| Engine starts | 15, of which two are for the answer set |
| GPU minutes expected, for each of the two nodes | 83 |
| GPU minutes at every bound | 281 |
| Smallest `TTL_MINUTES` | 449 |
| NAT traffic | 54 GB, $3.19 |
| Cost expected, with three hours of cluster | $6.01 |
| Cost with every bound reached at the ceiling | $12.55 |
| Cap | $14 |

An engine start is expected to take 140 s, as in the pool study with a larger model.

## How to run it

The rehearsal, with stub engines that name their model in every answer, and without a GPU:

```sh
OUT=ex/wrong-rehearsal hack/wrong-answers/rehearse-kind.sh
```

It has to show, before a GPU is bought:

- six decided cells, each `holds` or `refuted` for a reason that is understood, and none `no result`;
- `SERVED_MISMATCH` naming the stale replica, and `READY` once it is gone;
- a candidate that failed, and a stream that was cut;
- the line `REHEARSAL: none of this is a result`.

It does not show a GPU's placement, `Recreate`, the weights' digest or vLLM's own answers.

The gateway of the paid run comes from the deploy branch, so this change is promoted and deployed first; the session refuses a deploy branch built from other source.
The paid run, after the owner's approval of that run:

```sh
AWS_PROFILE=<the lab profile> SESSION_CONFIRM=yes STUDY=wronganswers WRONG_CONFIRM=2xg5.xlarge TTL_MINUTES=449 hack/eks-gitops-session.sh
```
