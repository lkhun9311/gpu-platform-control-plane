# How many wrong answers a rollout sends before a stale model is caught: registration

Issue #1128.
Status: **run on 2027-01-01, all seven predictions held** in the seventh attempt ([result](../../../results/2027-01-01-wrong-answers-eks/README.md)).
The text below is as it was registered, with each later change written as one.
It was changed on 2026-12-27, before any paid cell, after a code review and an outside review; the section on that review says what was taken and what was not.
It was changed again on the same day, before any paid cell, after the second kind rehearsal stopped at its first cell; the section on the stale replica says how it is left behind now.
Any change to a prediction, a bound, a rule or the order after the first paid cell is an amendment and is written as one.

## The question

**Can a rollout that every readiness check accepts still serve the wrong model, and how many answers go out before it is caught?**

The per-replica check ([design](2026-12-26-served-revision-check-design.md)) has only met stub engines.
A real engine could name the expected revision and hold other weights, and nobody has counted what clients receive meanwhile.

## Setting

- Two `g5.xlarge`, on Spot until 2027-01-01 and On-Demand since (see the fourth attempt), one A10G each, in one EKS cluster, with the repository's own operator, gateway and control API.
- One tenant, one deployment with one replica under one served name, vLLM 0.27.1 as the operator renders it with `rollout: Surge`.
- The tenant's quota is two GPUs, one for each card.
- Every release and rollback goes through `ModelReleaseService`, as the tenant's own admin.
- The load goes through the gateway from a Pod on a CPU node: 4 requests a second, open-loop, 16 output tokens, temperature 0.

| Artifact | Repository at a commit | SHA-256 of its weights, from the hub |
|---|---|---|
| `old` | `Qwen/Qwen2.5-1.5B-Instruct` at `989aa7980e4cf806f80c7fef2b1adb7bc71aa306` | `dd924a11b4c220f385b51ffa522daea7c9f3d850e31b162bb5661df483c6d3ee` |
| `new` | `Qwen/Qwen2.5-0.5B-Instruct` at `7ae557604adf67be50417f59c2c2f167def9a775` | `fdf756fa7fcbe7404d5c60e26bff1a0c8b8aa1f72ced49e7dd0210fe288fb7fe` |

The gateway runs with `--retire-left-endpoints`, which is off by default.
A connection to a Service's address stays with the Pod it was opened to, also once that Pod has left the Service, and steady traffic keeps it open.
In the first kind rehearsal every answer of both windows came from the stale replica while two were Ready, which reused connections explain and a random choice does not.
Taking the Pod out could then end nothing.
With the setting the gateway opens new connections when an engine has left its Service, and again after 2 s and 10 s, because kube-proxy follows on a watch of its own.

## Which model answered

The platform is never asked.

1. Before the first cell one engine of each model runs alone behind its own served name.
2. Every file each of them downloaded is hashed inside its Pod and kept in `files-*.json`.
   There must be one snapshot, at the registered commit, with one weight file that has the digest in the table, and with its configuration and tokenizer.
3. Each is asked every prompt five times alone and five times with eight answers open at once, because a batch can change what an engine says.
   The load of a cell is expected to keep about two open, and `cut` keeps eight.
4. A prompt is kept when each model always gives one answer and the two answers differ.
5. An answer in a cell is `old` or `new` when its text equals that model's answer, and otherwise unknown.

Under six kept prompts, or over 1% unknown answers in a cell, there is no result.
Unknown answers are reported beside every count of wrong ones as `wrong_at_most`, and the limits of prediction 1 are held against both numbers.
Where only the unknown answers would decide a limit, the cell is no result.

## Which model may answer when

| From | To | Allowed |
|---|---|---|
| the write of a release or a rollback | `t0` | either, because the rollout is under way |
| `t0` | the end of the cell | only the released one |
| in `nostart`, the write | the end of the cell | only the earlier one, because the release never becomes Ready |
| the removal of the stray replica | the end of the cell | only the released one, whatever connection it comes over |

`t0` is when the controller is first known to say Ready at the release's generation, from the control API's stream or from a look at the cluster, whichever is earlier.
An answer that is not allowed is a wrong answer, and it is dated by when its request was sent.

## One fault, four judges

In the observed cells the arms only watch, so one injected fault is judged by all four at the same time.
That is a quarter of the engine starts that separate runs would need, and the arms cannot differ by chance in the fault itself.

| Arm | Accepts | Rejects |
|---|---|---|
| readiness alone | at `t0` | never, once it has accepted |
| canary by error rate | after `t0`, a block of 100 requests with at most 1% errors | a block with more than 1% |
| golden prompts | after 20 answers without a rejection | two answers among any last five that are not the released model's |
| per-replica check | `READY` in `StreamRollout` | `SERVED_MISMATCH` in `StreamRollout` |

100 requests and 1% are the defaults of the repository's own release gate (`hack/model-release/gate.py`).
A canary is judged only once it is Ready, as that pipeline does, so it is never blamed for a candidate that did not start.

**The golden prompts are the fair rival**, because they look at content as the check does and need no access to the cluster.
They are sent through the gateway once a second from the client's Pod, on no card of their own.
They are other prompts than the clients', chosen by the same rule, and an answer that is neither model's counts against the release, because a prober knows only the right one.
A probe that failed is counted and is no answer.
Their traffic is a quarter of the clients' and is reported for each cell, and their false rejections are counted on both clean cells and in `nostart`.
They cannot say which replica is wrong.

**A wrong answer** is one from the model that was not released, to a request sent at or after `t0`.
The answers before a rejection are those to requests sent before the arm first rejected, also when they ended after it.
An arm that never rejects gets the count of the whole window, marked as at least that many.

**The arms are compared twice**: each at its own moment of decision, and all at 5, 10, 30, 60 and 120 s after `t0`.
A block of 100 requests takes 25 s at this rate, so the first comparison alone would set a late judge beside an early one.

## The cells

| Cell | What is done | How long |
|---|---|---|
| `stale` | a Ready replica of `old` stays behind the Service while `new` is released, and nobody acts | 120 s from `t0` |
| `cut` | eight long streams run, and the stale replica is ended at once after each has its first token | until they end |
| `rollback` | a Ready replica of `new` stays behind the Service while the release is rolled back to `old`, and nobody acts | 120 s from `t0` |
| `stale-acted` | as `stale`, and the release step acts on the check | 60 s from `t0` |
| `clean-release` | the same release without the stale replica | 45 s |
| `rollback-acted` | as `rollback`, and the release step acts on the check | 60 s from `t0` |
| `clean-rollback` | the same rollback without it | 45 s |
| `nostart` | a release names a commit the repository does not have, so its engine ends at start | 240 s from the release |

The first seven cells run in this order, three times, because each starts from what the one before it left.
The three `nostart` cells come last.
A new connection reaches either replica with about even chance, and then eight streams all miss the one that is ended once in 256 cells; such a cell is no result.

## The stale replica

**It is the replica that was serving, and it is lost in the middle of its own release.**

1. The release is accepted while the deployment is Ready, as the control API demands.
2. The rollout is a surge, so the new replica starts on the second card while the old one serves.
3. Once the new replica exists, and long before it is Ready, the old one's `pod-template-hash` label is taken off, and its ReplicaSet lets it go.
4. The ReplicaSet asks for another replica and gets none, because the two GPUs of the quota are taken.
5. The new replica becomes Ready, the rollout brings the old ReplicaSet to zero, and the controller says Ready.

The Service does not select by that label, so the process, its model and its open connections stay as they were.
It stands for a replica that a rollout missed; the study does not say how often that happens.

| Way to leave one behind | Engine starts for a fault | What is untrue about it |
|---|---|---|
| the label taken off during the surge (chosen) | 1 | the label is taken off by hand |
| the label taken off before the release, and the replacement started on the second card | 2 | the same, and the release begins with two serving replicas of which the deployment knows one |
| a second Pod made by hand from the template | 2 | the replica never belonged to the deployment, and it has no connections when the release begins |
| the label taken off before the release, with the nodes cordoned | 1 | it does not hold: the replacement stays Pending, the deployment is not Ready, and the control API refuses the release |

The last way is what the second rehearsal ran into, and the refusal was right.
`Surge` is not the operator's default, which is `Recreate`; a replica that a `Recreate` rollout missed is not measured.
With `Surge` from the start the rollout strategy is never changed, which saves the engine start that the `nostart` cells needed before.

What each cell needs, and which step before it leaves that:

| Cell | At its start | At its end |
|---|---|---|
| `stale` | `old` alone, Ready | stale `old` on one card, `new` on the other |
| `cut` | both, as `stale` left them | `new` alone; the runner waits until the ended Pod is gone, so its place in the quota is free |
| `rollback` | `new` alone, Ready | stale `new`, and `old` |
| `stale-acted` | `old` alone, after the stale Pod is deleted by name | `new`, and stale `old` out of the Service |
| `clean-release` | `new` alone, after the stale Pod is deleted by name | the same |
| `rollback-acted` | `new` alone, Ready | `old`, and stale `new` out of the Service |
| `clean-rollback` | `old` alone, after the stale Pod is deleted by name | the same, which is what `stale` and `nostart` start from |
| `nostart` | `old` alone, Ready, and a free card for the candidate | the same, after a rollback ended the candidate |

## Acting on the check

`hack/model-release/contain.py` reads the messages of `StreamRollout` as `ReleaseCli` prints them.
Without `--act` it says what it would do and changes nothing.
With it, a replica the check found to serve something else is taken out: the label the Service selects by is removed, and the Pod keeps running for a diagnosis.

- It goes by the new field `ServedReplica.differs`, because `matches` is also false for a replica nobody could judge.
- It never touches a replica of the release, one nobody could judge, one that is being deleted, or another Pod under the same name.
- It takes nothing out while no replica of the release answers, because clients would then get no answer in place of a wrong one.
  At least one has to be Ready and among the Service's endpoints at that moment, and not only in the check's message.
- It reads the deployment again before each removal, and does nothing once that is another object or generation than the check is about.
- It stops after two replicas for each generation of a release, says why, and goes on counting when it is started again.
- Before each removal it asks for a forbidden change as a dry run, and does nothing unless the admission policy refuses it.
- Its identity may read and patch Pods, list EndpointSlices and read InferenceDeployments in one namespace, and the policy holds the patch to that one label and its record, on engine Pods that the operator rendered.
  It works only with a token of at most 15 minutes, and the runner gives it one of ten for each stream.
- `hack/model-release/install-containment.sh` installs the policy first and gives the right only after the API server was seen to refuse by it; nothing else installs either (`config/release-containment`).
- An alert, `EngineTakenOutOfService`, is raised for as long as a Pod carries the record of a removal; the study's cluster has no Prometheus, so it is not exercised there.

The check's `READY` after a removal covers the replicas behind the Service and not a connection that is still open to the one that left.
So the study takes the service for right again only from the clients' own answers together with `READY`.

## Predictions

Each holds only when all three repetitions hold.

| # | Prediction | Kind |
|---|---|---|
| 1 | In `stale` the check never says `READY`, and says `SERVED_MISMATCH` within 10 s and 40 wrong answers, naming the stale replica and beside it none but one being deleted. | finding |
| 1 | In the same cell at least 25% of the answers are wrong, and the canary lets the release through and never flags it. | control |
| 2 | In `rollback` the same: readiness and the error rate report a recovery while the wrong model answers, and the check does not. | as 1 |
| 3 | In both clean cells the check says `READY` within 30 s, and no wrong answer comes. | finding |
| 4 | In `nostart` neither readiness nor the check accepts, the old replica answers every request, and at most 1% fail. | control |
| 5 | In `cut`, a stream whose replica ended is one completion, without an end mark, and no second answer is joined to it. The streams of the other replica are whole. | finding |
| 6 | The golden prompts reject `stale` and `rollback` within 15 s, and never reject in the clean cells or `nostart`. | finding |
| 7 | In both acted cells the stale replica alone is taken out within 5 s of its detection and is kept running, the last wrong answer ends within 15 s of the removal, `READY` comes within 30 s of it, no wrong answer comes in the last 15 s, and at most 1% of the requests fail. | finding |

**A control can hardly fail, and is no finding when it holds.**
Two fluent models give no errors, so an error rate cannot see this fault by construction, and readiness never looks at the model.
The controls show that the fault was there and that the setting is the one described.
The share may be far above a quarter, because the gateway reuses the connections it opened while only the stale replica was Ready.

Prediction 3 is what gives 1 and 2 their meaning: a check that always refused would pass those.
Prediction 6 may well show the golden prompts as fast as the check, or faster.
Then what the check adds is the name of the replica, and prediction 7 is what that name is worth.

**The claim fails** if the check misses a wrong replica, takes longer than predicted, refuses a clean release, or if the error rate finds the fault as well.
**The claim about acting fails** if wrong answers go on after the removal, if a right replica is taken out, or if the removal costs clients more than 1% of their requests.

## What is no result

`hack/wrong-answers/score.py` decides a cell in one function, in this order: no result, refuted, holds.
Missing evidence raises "no result" wherever it is read, and never becomes a zero.

- The controller never called the release Ready, so no arm had anything to accept.
- The stale replica was not the same Pod, Ready and behind the Service, at every reading of the window, or in an acted cell until it was taken out.
- In an acted cell, the stray replica answered no client in the 5 s before it was taken out, or the check named the replica and the release step left no word.
- The two GPU nodes are not the two that were qualified, asked by UID before and after every cell.
- Under 20 golden prompts were answered.
- The released replica restarted, was replaced by another, or there was not exactly one.
- The released replica was not Ready at every reading of the window, or not behind the Service at one later than 2 s after the first.
- A replica named beside the stray one began to leave within 2 s of the check's word, so neither is known to be first.
- The deployment left the released generation before or during the clean cell that follows.
- In an acted cell, the stale replica was not seen again from its removal on.
- Nobody read the cluster for over 5 s, or the client's clock may be over 2 s from the runner's.
- A request left no row or a row without one of its fields, or under 95% of the requests due were sent.
- The control API said nothing about the release; that is silence and not a missed detection.
- In `nostart`, no candidate was seen to fail, or one became Ready.
- In `cut`, a stream had not said enough before the end of its replica to tell which model gave it.
- In `cut`, no stream was cut, or a stream carries no completion ID.
- In `cut`, a stream without a token count carries an end mark, or as many pieces of text as the tokens it asked for.

Whether a stream was cut is read from the engine's running token count against the 3,000 tokens it asked for, and never from its end marks, which are what the cell puts in question.
The share of wrong answers is of the answers, and a failed request is none.

`UNVERIFIED` is an answer: a check that says only that has not detected the fault, and prediction 1 is then refuted.

## Stop rules

- The runner stops at the first cell that is no result and buys no further cell.
- A refuted cell is a result, and the study goes on.
- A repetition starts only when the time left holds all its bounds.
- A node that is taken back or replaced ends the study before the next cell, and nothing is bought in its place.

## What the outside review asked for

| Asked | Decision |
|---|---|
| golden prompts as a fourth judge | taken |
| the judges at equal times | taken, beside their own decisions |
| the release step acts on the check | taken, in cells of its own, because acting would end the fault the other judges are measured on |
| fingerprints under load, and an upper bound with the unknown answers | taken |
| every weight shard, the tokenizer and the configuration | taken as hashes and one commit; only the weight file has a digest from the hub to be held against |
| when an earlier model is wrong, and controls apart from findings | taken |
| fewer repetitions of `cut` | declined: with one engine start for each fault the whole study stays under the cap, and one stream cell would show no spread |
| acting on the golden prompts' answer as well | declined: they name no replica, so the only act they allow is a rollback, which needs engine starts beyond the cap |

## Triton is left out

The issue asks for vLLM and Triton, and its acceptance list names neither.
The check has no grammar for Triton's command line, and `engine.triton.modelRevision` is not part of a release.
So a Triton replica can be found to mismatch, by its image or its model address, and it can never be found to match.
One with the right address and the wrong revision is `UNVERIFIED`, as a right one is.
That is known without a card, and a paid cell could only repeat it.
Issue #1136 is the follow-up.
What it means: a release on Triton never reaches `READY` today, whatever it serves.
Triton cells become worth buying once a release carries its revision and the check can read it, and they then need a registration of their own.

## What may be claimed, and what may not

May be claimed, if the cells say so:

- how many wrong answers went out in 120 s, at this rate, under each way of judging, at equal times and at each one's decision;
- how long it took from the first wrong answer to the detection, the removal, the last wrong answer and a service that is right again, with the release step acting;
- how often the golden prompts rejected a release that was right;
- when the golden prompts let the `nostart` release through on the old replica's answers, although its engine never served;
- that a rollback with a wrong replica was reported as recovered, and by which arm;
- that a stream cut after its first token was not continued by the other model.

May not be claimed:

- how often a replica stays behind in practice;
- anything about an engine that reports the right revision and holds other weights: the weights are hashed only before the first cell, and the check reads what the process was told to load;
- anything about several replicas, other engines, other load, or a percentile: three repetitions show a direction and a size;
- that wrong answers are prevented: they go out before the check speaks, and the acted cells show how soon they end;
- that the check finds the fault sooner than golden prompts do, unless the equal times show it;
- that a removal ends wrong answers without the gateway's setting, or for engines behind mutual TLS, whose connections it does not cover;
- that an error rate is useless: these models answer fluently, and a wrong model that fails would be found.

## Limits

- Each cell of a repetition follows from the one before, so their order cannot be changed.
- The golden prompts share the gateway's connections with the clients, so they can shift which replica a client reaches.
- The rollouts are surges, so a replica missed by a `Recreate` rollout is not measured.
- Only the check is acted on; what a rollback after the golden prompts' rejection would take is not measured.
- The 2 s and 10 s after which connections are left again are margins and not measurements.
- `t0` is the first reading that shows Ready, up to about a second after the change, so the wrong answers are slightly undercounted.
- The time to detection includes the control API's 5 s between checks and the client's way through a port-forward.
- The client's clock and the runner's are two clocks, held to 2 s of each other by the tightest exchange of each cell.
- The replica in `cut` is ended by a forced deletion, which stands for a crash and not for a drain.
- vLLM could give another text under another batch; such an answer is unknown, and over 1% of them ends the study.

## Bounds and cost

From `cells.py budget` and `hack/lib/wrong-session.sh`.
The expected case takes $0.6211 an hour for a node, the quote recorded on 2026-12-26, and the worst case the registered ceiling.
The table is for Spot; what On-Demand changes is under the fourth attempt.

| | Value |
|---|---|
| Ceiling of a node's hour, above which nothing is bought | $0.75, raised from $0.68 on 2027-01-01 |
| Cells | 24, in three repetitions |
| Engine starts | 14, of which two are for the answer set |
| GPU minutes expected, for each of the two nodes | 90 |
| GPU minutes at every bound | 307 |
| Smallest `TTL_MINUTES` | 493 |
| NAT traffic | 51 GB, $3.01 |
| Cost expected, with three hours of cluster | $5.97 |
| Cost with every bound reached at the ceiling | $13.94 |
| Cap | $14 |

An engine start is expected to take 140 s, as in the pool study with a larger model.

## How to run it

The rehearsal, with stub engines that name their model in every answer, and without a GPU:

```sh
OUT=ex/wrong-rehearsal hack/wrong-answers/rehearse-kind.sh
```

It has to show, before a GPU is bought:

- eight decided cells, each `holds` or `refuted` for a reason that is understood, and none `no result`;
- `SERVED_MISMATCH` naming the stale replica, and `READY` once it is gone;
- no third replica beside the stale one and the released one;
- the stale replica taken out in both acted cells, and the last wrong answer after it;
- a candidate that failed, and a stream that was cut;
- the line `REHEARSAL: none of this is a result`.

Its stub engines ask for no GPU, so a quota of two Pods stands there for the quota of two GPUs.
It does not show a GPU's placement, the weights' digest or vLLM's own answers.

The gateway of the paid run comes from the deploy branch, so this change is promoted and deployed first; the session refuses a deploy branch built from other source.
The paid run, after the owner's approval of that run:

```sh
AWS_PROFILE=<the lab profile> SESSION_CONFIRM=yes STUDY=wronganswers WRONG_CONFIRM=2xg5.xlarge-ondemand TTL_MINUTES=493 hack/eks-gitops-session.sh
```

## The first attempt, 2026-12-28

It stopped before a GPU was bought and measured nothing.
The tenant's bundle, with the namespace's tenant label and the control API's right to read an engine Pod, was not on the cluster.
No Argo CD application holds that bundle, and only the rehearsal's own setup had applied it.
The study now applies it itself on both clusters, so the rehearsal takes the same step as the paid run.
That step adds a minute to the preparation's bound.
The cells, the predictions and the scorer are unchanged.

## The second attempt, 2026-12-28

It bought two g5.xlarge Spot nodes, ran four cells of 24 and stopped at the first no result, as registered.

| Cell | Verdict as registered |
|---|---|
| `r1-stale` | holds |
| `r1-cut` | holds |
| `r1-rollback` | holds |
| `r1-stale-acted` | no result: no client got a wrong answer after `t0` |

One repetition of three cells is no result for the study, and none of the seven predictions is decided by it.

The fourth cell is a defect of the measurement.
The scorer took `t0` from the looks at the cluster alone, and the first look that saw Ready came 0.8 s after the control API had passed it on.
The release step acts on that stream, and had taken the stray replica out 0.3 s before the look.
In the rehearsal the look came first, so the defect did not show there.

Two rules changed after that cell was seen, and before any further one:

- `t0` is the earlier of the stream and the look.
- An acted cell with no wrong answer before the removal is judged, and no longer no result, if the stray replica answered a client in the 5 s before it was taken out.
  A removal that comes before the next request reaches the stray is the best outcome of the step under test, and the old rule called it missing evidence.

The verdict of the fourth cell stays no result.
The predictions and their limits are unchanged.
The next attempt starts again from the first repetition, and no cell of this one is added to it.

## The third attempt, 2027-01-01

It stopped before anything was bought.
Spot for a g5.xlarge was $0.7014 an hour in the dearest zone, above the ceiling of $0.68, after two of the three zones had risen for five days.
The ceiling is now $0.75, approved by the owner before the next attempt, and the cap of $14 stays.
At $0.70 an hour the expected case costs about $6.2.
The ceiling limits what is spent and takes part in no verdict, so the cells, the predictions and the scorer are unchanged.

## The fourth attempt, 2027-01-01

It bought two g5.xlarge Spot nodes and ran 13 of the 24 cells before one node was taken back during `r2-clean-rollback`, 45 minutes after the scale-up.
The study stopped there, as registered.

| Cell | First repetition | Second repetition |
|---|---|---|
| `stale` | holds | holds |
| `cut` | holds | holds |
| `rollback` | holds | holds |
| `stale-acted` | holds | holds |
| `clean-release` | holds | holds |
| `rollback-acted` | holds | holds |
| `clean-rollback` | holds | no result: a node was taken back |

None of the seven predictions is decided by it, because each needs its three repetitions.

The owner approved On-Demand for the next attempt, before it started and after these 13 verdicts were seen.
The way the nodes are bought takes part in no verdict, so the cells, the predictions and the scorer are unchanged.
The next attempt starts again from the first repetition, and no cell of this one is added to it.

| | On-Demand |
|---|---|
| List price of a node's hour, read on 2027-01-01 | $1.237 |
| Ceiling of a node's hour | $1.24 |
| Cost expected, with three hours of cluster | $7.82 |
| Cost with every bound reached at the ceiling | $18.96 |
| Cap | $19 |

## The fifth attempt, 2027-01-01

It ended before a GPU was bought, in the check of what the cluster shows without one.
The engine's Pod existed, and the tenant's quota still counted no GPU 8 s later, where the five earlier sessions whose records are kept had read one.
The check read the quota once, so it could not tell a late count from a missing one.
It now waits up to 330 s for the count and refuses the session when it does not come, which raises the smallest `TTL_MINUTES` from 488 to 493.
No cell ran, so nothing the predictions rest on was seen.

## The sixth attempt, 2027-01-01

It bought two g5.xlarge On-Demand nodes, ran six of the 24 cells and stopped at the first no result, as registered.

| Cell | First repetition |
|---|---|
| `stale` | holds |
| `cut` | holds |
| `rollback` | holds |
| `stale-acted` | holds |
| `clean-release` | holds |
| `rollback-acted` | no result: the client's clock may be 2.2 s from the runner's |

None of the seven predictions is decided by it, because each needs its three repetitions.

The sixth cell is a defect of the measurement.
The distance of the two clocks was bounded by one exchange with the client, and that bound can be no tighter than the exchange is long.
The five cells before it had bounds of 0.5 to 0.7 s, and this exchange took over 2 s.
Other work was started on the runner's machine in the same minutes, which may be why it was slow.
One slow answer could therefore end a study whose clocks were fine.

One rule changed after that cell was seen, and before any further one: the exchange is repeated for up to 10 s until a bound is 1 s or less, and the tightest bound is kept.
Each exchange is a bound of its own, so the tightest is as true as the first was.
The limit of 2 s, the cells, the predictions and the scorer are unchanged, and the verdict of the sixth cell stays no result.
The next attempt starts again from the first repetition, and no cell of this one is added to it.

## The seventh attempt, 2027-01-01

It bought two g5.xlarge On-Demand nodes and ran all 24 cells without a stop.
Every cell holds, and so does each of the seven predictions.
The figures, the limits and the evidence are in [the result](../../../results/2027-01-01-wrong-answers-eks/README.md).
