# Weighted release steps: what may promote, freeze or roll back without a person

Date: 2026-12-29.
Issue: #1016.
Scope: `internal/gateway` (the split and its counts) and a new package `internal/releasesteps` (the decision and its record).

## Question

With replies in flight and observations arriving late, what may promote, freeze or roll back a release without a person?

## What exists

| Piece | Where | What it leaves open |
|---|---|---|
| Candidate beside stable, one request in two | `hack/model-release`, gateway `RoundRobin` | no weight, one window, a bad candidate sees half the traffic |
| The promotion decision | `hack/model-release/gate.py`, once, from client rows | nothing looks after the promotion |
| Release and rollback of one object | `services/control-api` | the rollback restores the kept revision unasked |
| Served revision per replica (#959), capacity conditions (#968), owned fields (#961) | gateway, controller, admission policy | used here as inputs, not changed |

## Decision

**The weight lives on the candidate and the gateway applies it.**
The annotation `platform.lkhun9311.github.io/traffic-weight` on the candidate `InferenceDeployment` is `<percent>/<artifact digest>/<epoch>`.
The digest is over `spec.model`, `spec.image` and `spec.engine`, and the epoch is `<release id>-<candidate>.<number>`, where the middle part is eight characters made from the candidate object's UID, so no two releases share one.
A backend that declares a weight is picked for that percent of the model's requests, and the backends that declare none take the rest in their old order.
The pick is a credit counter per model and epoch, so the candidate's picks differ from `n × weight / 100` by less than one request per gateway process and epoch.
A weight that cannot be read, or whose digest is not the object's own, is 0.
A backend at 0 gets no request, not as a fallback either, while another backend can serve.
An annotation on a deployment without the release owner's label is 0 as well, and nothing else of it is read.
It does not make the model a weighted one and it names no epoch: both are taken from the oldest backend whose weight a release gave.
A model whose only annotations are of that kind is routed as if it had none.

**Each pick belongs to one epoch, and a closed epoch takes no more.**
The gateway counts picks per backend and epoch: started, ok, failed, unjudged.
A pick is counted as started when it is made, before admission, and keeps its epoch until the request ends.
`failed` is a failed attempt on the picked backend, also one a fallback rescued, a 5xx it answered, and a reply it cut or left idle.
A reply the client left, a request the gateway refused or never sent, and the fallback's own outcome are unjudged or not counted.
Each process remembers the epoch it credits for a model and moves on when a pick or a scrape sees a new one in its cache.
From then on it credits nothing to the old epoch, and the scrape that says so carries the counts, read under one lock.
The series are `gpuaas_gateway_release_step_picks_total{namespace,name,uid,epoch,outcome}` and `gpuaas_gateway_release_step_epoch{namespace,model,epoch}`.
A request admitted to the candidate is not ended by a step to another weight, and is ended by a step to 0.

**A step is judged on a closed cohort.**
A step has a fixed observation time.
When it ends the controller writes a new epoch at the same weight.
The verdict is read from the old epoch, once every gateway process has reported that it left it.
The controller waits for that no longer than a fixed grace.
A closed cohort only settles, so a reading that passes is a pass whenever the controller gets to look at it.

| Verdict | Rule, with `finished = ok + failed` and `open = started − finished − unjudged` |
|---|---|
| fail | `failed × 1000 > maxErrorPermille × max(finished, minSamples)`, at any time before the weight moves, on the open or the closed epoch; or the candidate's UID or digest is not the recorded one |
| pass | the closed epoch, left by every process, counts that cover it from its start, `finished ≥ minSamples` and `(failed + open) × 1000 ≤ maxErrorPermille × (finished + open)` |
| not enough evidence | neither, at the first look after the grace |

A request still open at the verdict counts against a pass and never for a failure.
Counts that do not cover the whole epoch (a gateway that started after it, a replica that did not answer, a counter that went back) can show a failure and never a pass.
A pass or a freeze, once written, is never judged again; only a failure may follow a pass that is held.

**What each verdict may do.**

| Verdict | Then |
|---|---|
| pass, budget `ok` | next weight, or completed after the watch step |
| pass, budget `spent` or `unknown` | held at this weight; goes on when the budget is `ok` |
| not enough evidence | frozen at this weight until a person acts; no rollback |
| fail, old revision proven | weight 0 for the candidate, once |
| fail, old revision not proven | frozen at this weight with the reason; rolls back once if the proof arrives |

The last step is 100 percent and its observation time is the watch period, so a failure after 100 percent is the same rule.
No write lowers a weight except the one rollback, and none leaves `rolled back`, `completed` or a freeze for want of evidence.

**Proof of a revision** is an answer from each of its replicas, not a condition.
It names the object's UID and digest, the artifact the answering replicas reported, how many answered with it, how many differed or could not be asked, whether every way to the object was covered, and when.
It holds when the object is the recorded one, the artifact is the one recorded at the start, nothing differed, everything was covered, and it is no older than `proofMaxAge`.
A replica that answers and names no artifact counts with those that differ, and a release does not start beside an old revision whose artifact has no name.
The gateway asks a Pod at each of its addresses, and the proof counts the Pod once.
The artifact's name is the address the engine loaded, with `@` and `%` escaped, and then `@` and the revision when the engine reports one.
A release starts only with such a proof for the candidate, so a rollout that has not finished cannot be judged by the old Pods' answers.
It starts only beside an old revision that is proven too and carries no weight of an earlier release.
A rollback needs a proof for the old revision whose answering replicas are at least those that answered when the release began.
It also needs the model to have no third backend, because the rest of the traffic would go there unproven.
A step that passed is held while there is one, so a release neither goes on nor completes beside a deployment nobody judged.
**A step is left only on whole readings of both watched epochs.**
The picks made after a cohort is closed are in the open epoch, and they are judged by the look for a failure alone.
That look finds nothing in counts that were lost.
So the next weight, and the end of the release, need one look in which every gateway replica answered and both the closed and the open epoch were read whole.
This holds from a pass straight on and from a hold alike; a pass beside a reading that is not whole is written down and held with `evidence-unread`.

A reading is whole when all of these hold.

| Part | Why |
|---|---|
| no replica unread, and every process on record among those read | a process that is gone took its counts with it |
| every process read is older than the step | a younger one took the place of a process nobody can ask |
| each process whose failures are on record reports at least as many | the reader's memory of earlier counts ends with the controller |
| the epoch is not on record as lost | later picks raise a count past what went missing |

The record keeps three witnesses for this, for the epochs watched now, and drops them when the step is left.
`gateways` names every process seen in the step, and now also those first seen during a hold.
`failures` is the most failed picks each of those processes ever reported, by epoch.
`lost` names an epoch once a process reported fewer than before, the reader saw any of its counts go back, or every process together reported fewer failures than the cohort passed with.
A look that would write nothing else writes these by themselves, also a look whose clock is behind the record and one whose counts cannot be.
A replica that gives no answer adds a name only when the record names no process of its Pod.

**The record** is one JSON annotation on the candidate, `platform.lkhun9311.github.io/release-steps`: plan, both identities, step, phase, epoch number, phase start, verdicts with their counts, and the three witnesses above.
A record without `failures` and `lost`, as the version before them wrote it, is read as one that has seen none yet.
The weight and the record change in one update guarded by the resourceVersion that was read.
The decision is a pure function of the record and the inputs, so a restart reads the record and decides again; a decision that was not written did not happen.

**Budget input for #1018:** `BudgetState(ctx, namespace, model)` returns `ok`, `spent` or `unknown`, and everything but `ok` holds.
The driver reads it from a file that holds one of the three words, and a file that is missing or holds anything else is `unknown`.

**Who may write the weight and the record.**
Both annotations are held by the admission policy `release-owned-fields` (`config/policy`), next to the fields that say what a deployment serves.
On an object that carries `platform.lkhun9311.github.io/release-owner=control-api`, only the release identity adds, changes or removes either of them.
The gateway reads a weight only from such an object, and one on any other object counts as zero.
No object is created with them, or given the label while it carries them, by anybody: a weight that was there before the hand-over says nothing of who wrote it.
A release starts only when the candidate and the old revision both carry the label, so every weight the gateway applies in a release was written under the rule.
The gateway reads an epoch only in the form the driver writes, `<release id>-<candidate>.<number>`, and a weight with any other epoch is 0. A pick made under such a weight is counted nowhere.

**The evidence is read from every gateway process, and a cohort is held to the processes on its record.**
The driver lists the gateway's Pods whose container runs and reads each one's metrics port.
A process is named by its Pod's UID and its start time, so a restarted container is another process.
When a step opens, the record takes the names of the processes that were read.
Each look adds the ones that are new, while the step is observed and while its cohort settles.
A replica that is listed and gives no answer goes on record by its Pod, and only a process of that Pod read at the verdict stands for it.
A process has left a cohort when it credits a later epoch of the same model's release; another model's epoch says nothing.
A cohort passes only when every process on its record is read again at the verdict, and every process read has left the epoch.
A replica that cannot be read, one that restarted and one that was replaced each leave the cohort without a pass, so it ends as not enough evidence.
A release starts only when every gateway replica could be read.

| Reading | Outcome for the cohort |
|---|---|
| every recorded process read, all left the epoch | judged by the counts |
| a replica gives no answer | no pass |
| a recorded process is gone, or its start time changed | no pass |
| a replica that gave no answer in an earlier look is gone | no pass |
| a process credits a later epoch of another model only | no pass |
| a count is lower than the same process gave before | no pass |
| two replicas answer as one process | the reading is refused |

**The served revision check is the proof, before a rollback and before a weight goes up.**
The driver asks the gateway's route `GET /v1/gpuaas/deployments/{name}/served-revision` with the tenant's key, and the gateway asks every replica of the deployment by address.
The answer is a proof only when it names the object and generation the driver read, lists nothing it could not cover, carries no refusal, and every replica that is not on its way out answered with one artifact.
A rollback asks it of the old revision, as before.
A step that passed asks it of the candidate before the next weight is written, and without it the release is held at its weight with `candidate-unproven` and asked again at the next look.
So a candidate whose replicas were replaced by something else during a step is not given more requests on the strength of the step's counts.

**A deployment at weight 0** is given no request while another deployment of the model can serve.
The served revision check says so: its answer carries the refusal `traffic_weight_zero`, with the replicas' answers beside it.
A refusal is no proof, so a deployment at weight 0 can be neither the old revision of a release nor the thing a rollback returns traffic to.
After a rollback the candidate stays at weight 0 for as long as it exists, and what its replicas serve is still shown.
Its owner deletes it; the record of a rollback is not cleared in place.

**The driver runs in `platformctl`, under the release identity.**
`platformctl release-steps run` is a loop that reads every record each round and writes at most one decision per release.
It runs as a Deployment (`config/release-steps`) under the ServiceAccount the admission policy names as the release identity.
`start`, `abort`, `close` and `status` are the same binary, run by a person or a pipeline under that identity.

| Home | For | Against |
|---|---|---|
| `platformctl` under the release identity (chosen) | no new identity may write what a deployment serves; the policy's binding is unchanged; the binary existed and carries no controller | one more Deployment |
| the operator's manager | a reconciler and a cache are there already | its ServiceAccount would be named a release writer, and would then hold every release-owned field on every handed-over object beside its rights on Nodes, Pods and quotas |

| Right added to the release identity | Why |
|---|---|
| `inferencedeployments`: get, list, update, cluster-wide | read the two objects, find the records and count a model's deployments, write the weight with its record |
| `pods`: list, in the gateway's namespace | find the gateway processes to read |

The tenants' gateway keys are mounted from a Secret, one file per namespace, so the identity holds no right on Secrets.
A test on a real API server takes each of these rights away in turn and sees the start refused, and sees that the identity cannot delete or create a deployment, read one Pod by name, or list Pods or Secrets elsewhere.

**Start, resume, abort, close.**

| Call | Does | Refused when |
|---|---|---|
| start | writes the first weight and the record in one update | either object lacks the label, carries a record or a weight, the candidate is not the younger, the model has a third deployment, either object asks for `HoldCap` admission, either proof does not hold, or a gateway replica could not be read |
| run, after a restart | goes on from the record; holds nothing else | either object no longer carries the label: nothing is written until it does |
| abort | rolls back once the old revision is proven, and until then freezes with the rollback owed | the release is over, or owes a rollback already |
| close | removes the weight and the record of a completed release | the release did not complete, or the model has another deployment |

A second release of a model is refused while one runs.
Its candidate is the same object, which carries a record; or another object, which is the model's third deployment; or the old revision, which is not the younger of the two.
The candidate must be the younger deployment because the gateway orders a model's deployments by age, and it means that of two starts that name each other's object only one can be accepted.

## Rejected

- **A weight field in `spec.routing`.** It needs regenerated manifests, and a weight change would then change the spec the weight is bound to.
- **Binding the weight to the generation.** A change of the replica count or the admission would take the candidate's traffic away.
- **The record in the control API's database or in controller memory.** A second copy can disagree with the weight; one object and one update cannot.
- **Judging from a time window over Prometheus rates.** A reply that ends after the window is credited to the next step, and a reset reads as a low rate.
- **A fixed wait for the gateway to see the new epoch.** A gateway that lags longer keeps adding to a cohort already judged.
- **Counting open requests as neither.** A candidate that hangs would pass.
- **Rolling back on not enough evidence.** Missing metrics would move traffic.
- **The old Deployment's Ready condition as proof.** It says nothing of what it serves, and an autoscaler may have shrunk it while it had no traffic.

## Failure cases

| Case | Outcome |
|---|---|
| Controller killed between decision and write | nothing changed; the next run decides from the record |
| Two controllers | one update wins, the other reads again |
| Observation of an earlier epoch or release arrives late | refused: the epoch differs |
| Gateway restarts in a step | counts no longer cover the epoch: no pass, so frozen at the end of the grace |
| Gateway restarts, joins or leaves during a hold | the process goes on record; the hold does not end, and waits with `evidence-unread` until a person aborts |
| A counter starts again in its process, with the controller replaced at the same time | the process reports fewer failures than the record holds: the epoch is lost, and the step is not left |
| The open epoch cannot be read when the closed cohort passes | the pass is recorded and the step is held until both are read whole |
| A deployment no release owns carries a weight annotation | weight 0 beside a release, ordinary routing without one; it never names the epoch |
| Request waiting in admission, or streaming, when the step ends | already started in its epoch; open at the verdict counts against the pass |
| Small weight, few requests | not enough evidence, unless the failures alone already exceed what `minSamples` allows |
| Old revision broken too | frozen with `rollback-target-unproven`, no switching back and forth |
| Candidate's spec changed after it was evaluated | the gateway gives it nothing at once, and the controller records a failure |
| Budget calculator down | `unknown`: held |
| Either deployment asks for `HoldCap` admission during a release | the gateway applies no weight: a step that passed is held with `weights-set-aside` until neither asks for it, and an abort still rolls back |

The changed candidate is the one case where traffic returns to the old revision without a proof.
The other choice is to serve an artifact nobody evaluated, and #1016 asks that it gets no traffic.

## What would refute it

- A run of the model check in which a weight rises without a pass on a closed epoch, a step is skipped, or the controller writes weight 0 without a valid proof.
- A share outside one request per epoch, or a pick credited to an epoch the process had left, in the gateway tests.
- A trace of the lost-failure check in which a step is left while a failure that happened in it is in no gateway's counts.

## Tests

- Table test of the decision, one row per rule above.
- Randomized model check: random plans, evidence (stale, partial, wrong epoch, not left), budgets, proofs and restarts, compared with a small oracle, asserting the three safety properties.
- Lost-failure check: random sequences of picks, restarts, Pods that join and leave, replicas that give no answer, counters that start again and a replaced controller, run through the real reader; its oracle is the failures that happened against those the gateways still hold when a step is left.
- A record written by the version before the witnesses loads and is held to the new rules.
- envtest: the record and the weight change together, a stale writer loses, a restart resumes the same step.
- Gateway: share per epoch, weight 0, foreign digest, a late reply, a rescued attempt, a pick with a stale view after the epoch was left.
- Admission, on a real API server: each of the two annotations added, changed and removed by the owner, a tenant and the release identity; creation and hand-over with them.
- Evidence reader: a replica unread, restarted, replaced, unlisted, and a count that went back, each ending without a pass.
- Prover: every way an answer falls short of a proof, and the gateway's answer for weight 0 read by the driver's own code.
- Driver on a real API server under the shipped rights: start, a release finished by a second process, abort with and without a proven old revision, close, and a second release refused in each of its three shapes.
- `hack/weighted-release/rehearse-kind.sh` runs five scenarios on kind and judges each from the client's rows, the record and the weight as the API server had it; its checks have their own tests.

## What a kind and an EKS run would have to show

- kind, stub engines: every acceptance case of #1016 through the real gateway; the measured share per step; the time from the failing reply to weight 0 against a bound declared before the run; the affected requests from the record equal to the client's rows.
- EKS, real engines: the failure after 100 percent and the broken old revision, with streams long enough to be open when the step ends, and the old revision scaled down by its autoscaler during the watch.

## Review

The design and the diff were each read by a second engine that was asked to refute them, and every finding was checked against the code.

| Finding | Outcome |
|---|---|
| The old Pods of an unfinished rollout pass the candidate's gate | fixed: a release starts only with a proof of the candidate |
| A gateway that lags keeps adding to a judged cohort; a request waiting in admission is not counted yet | fixed: a process leaves an epoch for good, and a pick is counted when it is made |
| A proof with an endpoint nobody asked; a third backend takes the rest | fixed: `Covered`, and no rollback or start with a third backend |
| Two releases share an epoch name | fixed: the release id and the candidate object are part of it |
| A changed candidate returns traffic without a proof | kept, and named above |
| A proof stamped after the driver read its clock is refused for ever | fixed: the clock is read again after asking |
| Rows returned beside a reader's error could pass | fixed: an error drops them |
| A client that leaves, or the gateway's own lease, counted as the candidate's failure | fixed: both are unjudged |
| A stale view picks at its old weight, or reopens an epoch whose counts were dropped | fixed: the current weights are used, and names outlive counts |
| A scrape that listed before a release began drops its counts | fixed: the list is read under the lock |
| An old revision that still carries a weight starves the candidate | fixed: the start is refused |
| A cohort read twice is counted twice in the affected requests | fixed |
| A record edited into `held` promotes | fixed: a record must carry the pass its phase claims |
| A request that read the old epoch is routed after the process learnt of the new one, and reopens the old | fixed: the epoch is read again under the lock that counts the pick |
| The gateway's own 502 after it lost its lease counted as the candidate's | fixed: unjudged |
| A slow reading starts the next step in the past | fixed: the clock is read after the sources answered |
| A record edited to judge an earlier step's cohort | fixed: the judged epoch is the one just closed |
| A failure in one cohort leaves the other's failures off the record | fixed: both readings are recorded |
| A weight written by somebody else than the driver is applied | fixed: admission holds both annotations for the release identity, and a release runs only on handed-over objects |
| A gateway replica that was replaced inside a cohort takes its counts with it | fixed: the cohort is held to the processes on its record |
| A candidate whose replicas changed during a step is promoted on the step's counts | fixed: the candidate is asked again before each higher weight |
| Two releases started on each other's object | fixed: the candidate must be the younger deployment, and neither object may carry a record |
| Two models released under one release id close each other's cohort | fixed: a cohort is left by its own model's epoch |
| A replica that names no artifact proves an empty one | fixed: it counts with those that differ, and the start is refused |
| A release goes on after an operator took the object back | fixed: every look checks the label on both objects first |
| A process first seen while a cohort settles vanishes before the next look | fixed: it goes on record, as does a replica that gave no answer |
| A count that went back across a look that failed is compared with nothing | fixed: the earlier count is kept |
| The first step is stamped before the gateways were read | fixed: the clock is read after every source answered |
| A Pod with two addresses counts as two replicas of the old revision | fixed: a Pod is counted once, and an answer that names no Pod counts with those that differ |
| An address that ends in `@v2` reads like another address at revision `v2` | fixed: the address is escaped in the artifact's name |
| The reader keeps the counts of releases that are over | fixed: the loop drops them when a release ends or its candidate is gone |
| Which annotation makes a model weighted and names its epoch | fixed: only a weight a release gave does either |
| A hold ends after a gateway restart, or beside a process that came and went | fixed: processes seen in a hold go on record, and a step is left only on whole readings of both epochs |
| A pass goes on without a reading of the open epoch | fixed: the same rule, from a pass and from a hold |
| A count that went back is mended by the picks that follow, or forgotten with the controller | fixed: failures are on record by process, and a loss once seen stays |
| A pass seen after the grace still promotes | rejected: the cohort is closed, so the evidence is whole; the grace bounds the wait |
| A gateway that cannot speak the candidate's TLS charges the candidate | rejected: the requests picked for it fail, and that is what the verdict is about |
| A model whose policy the shared store refuses is refused with weights too | rejected: it was refused before, and the weights do not change it |

## Limits

- No latency rule: the verdict reads outcomes only.
- Counts live in each gateway process; every replica must be read, or the evidence is partial.
- A gateway process is known to a cohort from the first look that reads it; the driver looks every two seconds.
- A Pod that joins and leaves between two looks is seen by none, and neither are its counts.
- A counter that starts again before any look read what it held looks like a process that served nothing.
- A counter that starts again and climbs past its old value between two looks looks like one that never did; a loss is seen only by a look that falls in between.
- The decision takes the reader's word that every process on record was read; another reader has to say `Partial` the same way.
- One reader serves one driver loop; two looks that overlap on one reader could take the older answer for a count that went back.
- A decision that was not written recorded nothing, so failures read only by a controller that died before its write are known to nobody.
- A hold or a step that saw a gateway restart, join or leave cannot go on: it waits or freezes, and the release is aborted and started again.
- A request still open in the open epoch when a step is left is not followed any further.
- The record holds one number per gateway process and watched epoch, for at most 64 processes.
- Until its release starts, a candidate is an ordinary second deployment of the model and is reached as the routing policy says.
- A candidate that cannot be proven before a higher weight is held, not rolled back; its requests are judged by the counts only.
- The control API does not call the driver yet: a release in steps is started and aborted with `platformctl` under the release identity.
- The budget is a file the driver reads; the calculator that writes it is #1018.
- The kind rehearsal passed all five scenarios (`results/2026-12-30-weighted-release-kind`), on stub engines, so nothing here is shown for a real engine.
- The share bound is per gateway process, and a fallback is not a pick.
- A client that sends a failed request again is a second request.
- The weight splits the backends a request can reach; when the old revision cannot serve a request at all, the candidate takes it whatever its weight.
- The guard is one object's version, so a third deployment made while a start or a rollback is decided is seen at the next look and not by the write itself.
- A gateway remembers the 512 epochs a model last left.
- While a model has a weighted backend its routing policy is not applied, and with a `HoldCap` backend the weights are not applied.
- `HoldCap` admission is looked for on the two objects at each look; one that was turned on and off again between two looks is not seen, and the step then rests on the requests its cohort did get.
- The controller's and the gateway's clocks are compared for coverage; skew is not measured.
- Looking often for a failure raises the chance of a false one; that errs towards the old revision.
- A freeze for want of evidence is left by an abort only; there is no call that takes it forward.
- The digest covers what the spec carries; a tokenizer the spec does not name is not in it, and the promotion write stays with the pipeline.
