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
The digest is over `spec.model`, `spec.image` and `spec.engine`, and the epoch is `<release id>.<number>`, so no two releases share one.
A backend that declares a weight is picked for that percent of the model's requests, and the backends that declare none take the rest in their old order.
The pick is a credit counter per model and epoch, so the candidate's picks differ from `n × weight / 100` by less than one request per gateway process and epoch.
A weight that cannot be read, or whose digest is not the object's own, is 0.
A backend at 0 gets no request, not as a fallback either, while another backend can serve.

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
A release starts only with such a proof for the candidate, so a rollout that has not finished cannot be judged by the old Pods' answers.
It starts only beside an old revision that is proven too and carries no weight of an earlier release.
A rollback needs a proof for the old revision whose answering replicas are at least those that answered when the release began.
It also needs the model to have no third backend, because the rest of the traffic would go there unproven.

**The record** is one JSON annotation on the candidate, `platform.lkhun9311.github.io/release-steps`: plan, both identities, step, phase, epoch number, phase start, verdicts with their counts.
The weight and the record change in one update guarded by the resourceVersion that was read.
The decision is a pure function of the record and the inputs, so a restart reads the record and decides again; a decision that was not written did not happen.

**Budget input for #1018:** `BudgetState(ctx, namespace, model)` returns `ok`, `spent` or `unknown`, and everything but `ok` holds.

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
| Request waiting in admission, or streaming, when the step ends | already started in its epoch; open at the verdict counts against the pass |
| Small weight, few requests | not enough evidence, unless the failures alone already exceed what `minSamples` allows |
| Old revision broken too | frozen with `rollback-target-unproven`, no switching back and forth |
| Candidate's spec changed after it was evaluated | the gateway gives it nothing at once, and the controller records a failure |
| Budget calculator down | `unknown`: held |

The changed candidate is the one case where traffic returns to the old revision without a proof.
The other choice is to serve an artifact nobody evaluated, and #1016 asks that it gets no traffic.

## What would refute it

- A run of the model check in which a weight rises without a pass on a closed epoch, a step is skipped, or the controller writes weight 0 without a valid proof.
- A share outside one request per epoch, or a pick credited to an epoch the process had left, in the gateway tests.

## Tests

- Table test of the decision, one row per rule above.
- Randomized model check: random plans, evidence (stale, partial, wrong epoch, not left), budgets, proofs and restarts, compared with a small oracle, asserting the three safety properties.
- envtest: the record and the weight change together, a stale writer loses, a restart resumes the same step.
- Gateway: share per epoch, weight 0, foreign digest, a late reply, a rescued attempt, a pick with a stale view after the epoch was left.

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
| Two releases share an epoch name | fixed: the release id is part of it |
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
| A pass seen after the grace still promotes | rejected: the cohort is closed, so the evidence is whole; the grace bounds the wait |
| A gateway that cannot speak the candidate's TLS charges the candidate | rejected: the requests picked for it fail, and that is what the verdict is about |
| A model whose policy the shared store refuses is refused with weights too | rejected: it was refused before, and the weights do not change it |

## Limits

- No latency rule: the verdict reads outcomes only.
- The decision and its store are a library; the reader of the gateway's counts, the prover that calls the served revision check, and the call that starts a release are interfaces, not wired into a binary.
- Counts live in each gateway process; every replica must be read, or the evidence is partial.
- The share bound is per gateway process, and a fallback is not a pick.
- A client that sends a failed request again is a second request.
- The weight splits the backends a request can reach; when the old revision cannot serve a request at all, the candidate takes it whatever its weight.
- The guard is one object's version, so two releases begun at the same moment on each other's object, or a third backend made while a rollback is decided, are not excluded by it; one writer per model is assumed.
- A gateway remembers the 512 epochs a model last left.
- While a model has a weighted backend its routing policy is not applied, and with a `HoldCap` backend the weights are not applied.
- The controller's and the gateway's clocks are compared for coverage; skew is not measured.
- Looking often for a failure raises the chance of a false one; that errs towards the old revision.
- Leaving a freeze is a person's edit; there is no call for it.
- The digest covers what the spec carries; a tokenizer the spec does not name is not in it, and the promotion write stays with the pipeline.
