# Model release pipeline: versioned reference, canary beside stable, metric gate, promote or roll back

Date: 2026-12-11.
Status: implemented in `hack/model-release/` and `config/model-release/`; unit-tested; rehearsed on kind, with two
runs archived under `hack/model-release/runs/`.

## Intent

A model version should reach serving the way code does: as a reviewed, versioned reference, tried on a share of
real traffic beside the version it replaces, and kept or removed by a rule a reader can re-run.
`hack/serving-release.md` says what the existing pipeline is not: "GitOps rollback" and "zero downtime".
This design closes the part of that gap that can be closed on CPU stubs:

1. a model version is a file in the repository, naming its weights by a sha256 manifest;
2. a canary `InferenceDeployment` for the new version runs beside the stable one, and the gateway splits traffic
   between them;
3. a gate reads what the gateway exports over a bounded window and decides promote, roll back, or refuse;
4. a promotion is a change to the one manifest an Argo CD Application would sync, and a rollback removes the canary
   and leaves the stable object untouched;
5. every decision is a JSON record holding the inputs it was computed from, and `release.py recheck` recomputes it.

## What exists and is reused

| piece | where | how it is used |
|---|---|---|
| `InferenceDeployment` and its controller | `api/v1`, `internal/controller` | stable and canary are two objects; no CRD change |
| Several deployments serving one model | `internal/gateway/router.go` `backendsFor` | stable and canary serve the same `spec.model.name`, so both are candidates for it |
| `spec.routing.policy: RoundRobin` | `internal/gateway/routing.go` | both name it, so requests alternate between the two |
| `X-Routing-Backend` | `internal/gateway/routing.go` | names `namespace/name` of the backend each request was routed to |
| Diagnostics ring, `--diagnostics-requests` | `internal/gateway/diagnostics.go` | per request: status, backend, gateway first-content time, cut-short |
| Gateway `/metrics` on :8081 | `internal/gateway/metrics.go` | `requests_total` and `backend_fallbacks_total` for the tenant and model, before and after the window |
| CPU stub engine, `stub://profile?...` | `cmd/benchharness` | the stable and canary engines; a profile with `ttft-ms=2500` is the regressed version |
| Throwaway kind cluster with ownership by mount | `hack/serving-release.sh` | copied into `hack/model-release/rehearse-kind.sh` |
| Ready-at-generation wait and the gateway smoke | `hack/serving-release.sh`, `hack/serving-release/smoke.py` | the same wait facts; the smoke is not reused because its alarm timer is single-threaded |

Nothing in the gateway changes.
The controller changes in one place, found by the rehearsal: it now drains a replaced Pod of an InferenceDeployment
without an engine (see the rehearsal findings below).

## Approaches considered

**A. Two InferenceDeployments under one model name, RoundRobin, gate on the diagnostics ring (chosen).**
The split is what the gateway already does when every deployment serving a model names the same policy.
The ring attributes each request to the backend it was routed to and carries the gateway's own first-content time,
so the two arms can be compared from data the platform produced rather than from the client alone.
The cost: the split is fixed at one request in two, not a small weighted share, and the ring's backend is the one
routing chose, which a fallback can make wrong (see the gate's fallback rule).

**B. A weight field on `spec.routing` (for example 10% canary).**
Closer to a production canary, and it would keep a bad version's blast radius small.
It needs a CRD change, regenerated manifests and a new routing policy with its own tests, all for a split ratio the
gate does not need to demonstrate promote and roll back.
Not chosen now; it is the first thing to add if the share matters.

**C. A distinct model name for the canary, reached only by a canary tenant or header.**
Supported today with no routing at all, but no ordinary request ever reaches the canary, so the gate would judge
synthetic traffic only.
Not chosen.

**D. Argo Rollouts with an AnalysisTemplate.**
The usual tool for this, but it drives a Deployment or ReplicaSet, and here the controller renders the Deployment
from the `InferenceDeployment`, so a Rollout would fight the controller for it.
Not used, and nothing here claims to be Argo Rollouts.

## The pieces

- `config/model-release/models/stub-chat/r1.json` (one file per model and revision): the model reference.
  `name` is the served model name, `revision` the version, `storageUri` what the engine is started with, and
  `files` lists each artifact file under `artifactRoot` with its sha256 and size.
  `manifestSha256` is the sha256 of `files` serialised as sorted-key compact JSON, sorted by path, so one digest
  names the whole set.
  The lab's artifacts are small placeholder files; no weights are stored, and the stub engine reads only
  `storageUri`.
  Each revision's `storageUri` names the revision in its path (`stub://profile/stub-chat/r2?...`), which the stub
  ignores, so two revisions with one latency profile still render different container arguments.
  Without that, a promotion changed only annotations, the controller does not copy those into the Pod template, and
  the stable Deployment never rolled.
- `config/model-release/serving/stable.yaml`: the stable `InferenceDeployment`, the file an Argo CD Application
  would sync.
  Its annotations carry the revision, the manifest digest and the reference path.
  No Application is added to `config/argocd`, because that app-of-apps deploys to the EKS cluster.
- `hack/model-release/release.py`: `verify-ref`, `make-ref`, `render`, `settle`, `scrape`, `load`, `decide`,
  `recheck`, `action`, `guard`, `guard-check`, `rollout-check`.
- `hack/model-release/rehearse-kind.sh`: one promote and one roll-back end to end on kind, or one candidate.
- `.github/workflows/model-release.yml`: unit tests on pull requests; the kind release on `workflow_dispatch`,
  which uploads a promotion patch instead of pushing it.

## The flow

1. Copy the stable and candidate references, and the serving manifest, into the run once, and `verify-ref` the
   copies; a digest that does not match refuses the release.
   Every later step reads only the copies, so a file edited during the build cannot be served unverified.
   The record names each reference by its repository path and by the sha256 of the copy that was used.
2. Render the canary (`<stable name>-canary`, same served model name, the candidate's `storageUri`, `RoundRobin`)
   and apply it; wait until it is Ready at its own generation, as `serving-release.sh` waits.
3. Send single requests until the gateway has routed one to each arm (`settle`), because its cache learns of the
   canary after the canary is Ready.
   Then scrape the gateway's `/metrics` (`before`), send the window's traffic, read each request's diagnostics entry
   by the `X-Request-Id` the client set, and scrape again (`after`).
   The entries are read before the second scrape because the gateway adds an entry only after it has counted the
   request, so every counted request of the window is in the second scrape.
4. `decide` writes the release record, and `action` turns it into what happens next: `promote` only for a promote
   record that `recheck` reproduces from its input files, and `remove-canary` for everything else, a failed or
   crashed recheck included.
5. Promote: render `stable.yaml` for the candidate, apply it (the kind stand-in for an Argo sync), wait Ready at its
   new generation, and check with `rollout-check` that the stable Deployment's generation advanced, its Pod template
   now renders the candidate, and Pods of a template hash that did not exist before are Ready; then delete the
   canary.
   The promotion is also written as a patch against the committed `stable.yaml`.
   Roll back or refuse: delete the canary; the stable object is not written.
6. During step 5 a guard load runs through the gateway; every request routed to the stable backend must succeed,
   and the rehearsal fails if one did not.
   A failed request the gateway answered without naming a backend fails it too, because it may have been meant for
   stable; no archived guard had one.
   The guard must also have run the whole time: it fails if its own deadline ran out before the action ended, and
   `guard-check` requires a successful stable request sent no later than the action's start and one sent no earlier
   than its end, which for a promotion is after `rollout-check` and the canary's removal.
   For a roll-back, the stable object's generation and spec must be identical before the canary and after the
   removal.

## The gate rule

The gate (`hack/model-release/gate.py`) is a pure function of the rows, the window, the two scrapes, the two
backend names, the decision time and the thresholds; all of them are in the record.

A row is one request: the client's status, whether the stream ended with `[DONE]`, the routed backend from the
response header, and the gateway's diagnostics entry for its request id.
A row is an error when the gateway's status is not 200, the stream did not end with `[DONE]`, the entry has no
first-content time, or the entry says the stream was cut short.
TTFT is the entry's `firstContentMs`, the gateway's own handler-entry-to-first-content time; p99 is nearest-rank.

**Refuse** (no promotion; the pipeline removes the canary) when any of these holds:

| code | condition |
|---|---|
| `window-invalid` | the window's end is not after its start, or ends after the decision |
| `stale` | the decision is more than `maxStalenessS` after the window ended |
| `row-outside-window` | a row was sent before the window opened or ended after it closed |
| `metrics-missing` | a scrape is absent, empty, or holds no `gpuaas_gateway_` sample |
| `metrics-not-bracketing` | the `before` scrape is later than the window's start, the `after` scrape earlier than its end, or `after` more than `maxStalenessS` past the end |
| `counter-reset` | a counter is lower after than before, so the gateway restarted inside the window |
| `request-count-mismatch` | the gateway's `requests_total` for the tenant and model moved by a different number than there are rows, so other traffic was mixed in or rows were lost |
| `fallback-in-window` | `backend_fallbacks_total` moved: a request routed to one backend was answered by another, so the ring's attribution is wrong for it |
| `diagnostics-missing` | a row has no diagnostics entry |
| `status-disagrees` | the client's status and the gateway's differ |
| `unattributed` | a row's backend is neither the stable nor the canary name, or the header and the entry name different backends |
| `insufficient-samples` | either arm has fewer than `minSamplesPerArm` rows |
| `stable-errors` | the stable arm had an error, so the baseline itself is broken and the canary cannot be judged against it |

**Roll back** when none of those holds and either:

| code | condition |
|---|---|
| `canary-error-rate` | canary errors divided by canary rows is greater than `maxErrorRate` |
| `canary-ttft-regression` | canary TTFT p99 is greater than stable p99 times `ttftRatio` plus `ttftSlackMs`, or greater than `ttftSloMs` |

**Promote** otherwise.

The driver adds three refusals of its own, outside the gate, because each means the window never measured a split:
`model-name-differs` (the two references serve different model names, so no route is shared),
`canary-not-ready` (the canary did not become Ready at its generation within `WAIT_S`), and `split-not-seen` (the
gateway did not route a request to each arm within 60 s of the canary being Ready).
`release.py recheck` recomputes `model-name-differs` too; the other two have no window to recompute.

The default thresholds are settings, not measurements: `minSamplesPerArm` 100, `maxErrorRate` 0.01, `ttftRatio`
1.25, `ttftSlackMs` 50, `ttftSloMs` 1000 (the bound `serving-release` already uses), `maxStalenessS` 300.
The slack exists because a CPU stub's first content arrives in a few milliseconds, where a ratio alone would turn
scheduling noise into a regression; whether 50 ms is the right slack for a GPU engine is unknown.
They are written into every record, so a record judged under other thresholds says so.

## Running it

Unit tests, no cluster: `python3 -I -B -m unittest discover -s hack/model-release -t hack/model-release -p 'test_*.py'`,
which `hack/python-ci.sh` also runs.
Cluster ownership with stubbed kind, docker, make and kubectl: `bash hack/test/check-model-release-cluster.sh`.

The kind rehearsal, run by the owner, one at a time:

```
OUT=<run dir> hack/model-release/rehearse-kind.sh                     # promote r2, then roll back r3
MODE=release CANDIDATE=config/model-release/models/stub-chat/r2.json OUT=<run dir> hack/model-release/rehearse-kind.sh
```

It builds the operator, gateway and stub images, creates a kind cluster named `model-release-<time>-<pid>` with the
gateway on host ports 31096 (chat) and 31097 (metrics), and removes that cluster's node by container ID afterwards
unless `KEEP=1`.
It refuses a `CLUSTER` that already exists, and every other ownership rule is `hack/serving-release.sh`'s.
The gateway is started with `--diagnostics-requests=20000`; the tenant's rate limit is 12000 a minute with a burst
of 600, so a 429 is not what the window measures.

What a passing rehearsal leaves under `OUT`:

| file | what it holds |
|---|---|
| `summary.json` | `result` pass, and per scenario the verdict and the driver's checks |
| `promote/release-record.json` | verdict `promote`, both arms' rows, errors and p99, the scrapes' readings, the thresholds, the input files' sha256, and `driver` (action, guard summary, recheck line) |
| `promote/promotion.patch` | the change to `config/model-release/serving/stable.yaml` that a commit would make |
| `rollback/release-record.json` | verdict `rollback` with reason `canary-ttft-regression`, and `driver.stableUntouched` true |
| `*/rows.jsonl`, `*/window.json`, `*/metrics-before.json`, `*/metrics-after.json` | the gate's inputs, which `release.py recheck` reads |
| `*/guard-rows.jsonl`, `*/guard.json`, `*/guard-metrics-*.json` | the guard load during the action, which ends only once the replaced Pods are gone, and the gateway scrapes around it; `stableFailures` and `unroutedFailures` must be 0, `covered` true, `maxStableGapMs` at most `maxStableGapSettingMs`, and `attribution` exact |
| `*/baseline.json`, `*/baseline-*.json` | whether the live stable was the scenario's stable reference, converged, before anything was deployed, and the Deployment and Pods it was read from |
| `promote/rollout.json` | `rollout-check`'s facts; `rolled` and `drained` must be true |
| `*/gateway.log`, `*/events.json` | the gateway's log and the serving namespace's events, kept to explain a failed request afterwards |
| `refs/` | the frozen copies of every reference the run read, and under `refs/artifacts/` of the files they list, which each decision verifies again |
| `log.txt` | every command and its output |

The exit status is 0 when both scenarios pass, 1 when either does not, and 2 on a setup failure.

## Findings

### A one-replica rolling update cut stable requests

The rehearsal on ae6cffcf found that 2 of 42 stable requests failed with 502 during a one-replica rolling update.
Evidence: the archive `hack/model-release/runs/20261211T153526Z/`, in `promote/guard-rows.jsonl` (`promote-g000081`,
`promote-g000083`), `promote/guard.json` and `promote/stable-*-pods.json`.
That id is the commit the run used before the branch was rebased onto `origin/dev`.
The roll-back scenario of the same run passed with 0 stable failures.

What the files establish:

- The stable Deployment had one replica, the apiserver's default RollingUpdate of 25% surge and 25% unavailable
  (for one replica, a surge of one and none unavailable), no preStop hook and the default 30 s grace.
- The new Pod was created at 15:36:53 and its container started at 15:36:54 (UTC, to the second), and the action
  began at 15:36:53.45.
- The first failed request was sent 1.5 s after the action began and the second 0.2 s later.
  The other 40 stable requests were all sent before them, and all succeeded.
- Each failed request ended 30.0 s after it was sent.
  The guard's two workers were each held by one of them, so it sent nothing more, and its coverage was false.
- The canary request sent between the two succeeded.

What was measured outside the cluster:

- The stub server had no signal handling, so Go's default ended it on SIGTERM.
  Run locally with a stream open, it exited 3 ms after SIGTERM and the client got an empty reply.

The mechanism this supports: the old Pod was signalled as soon as the new one was Ready, its process exited at once,
and the Service still sent requests toward it while the endpoint's removal propagated.
The 30 s matches the gateway transport's dial timeout and response-header timeout, which are both 30 s.
Not established: why the code was 502 and not the 504 that either timeout produces.
Run locally, a dial to an address that never answers ended after 30 s, and the gateway fell back to the healthy
backend and answered 200.
That run kept neither the gateway's log nor the namespace's events, which is why the rehearsal now keeps both.

What changed:

- The operator renders a preStop sleep of 30 s (`surgeDrainSeconds`) on an InferenceDeployment without an engine,
  with a grace of 60 s, as it already did for an engine that surges.
  An engine's rendering is unchanged.
- The stub drains on SIGTERM: it stops accepting and finishes the responses it has open, within 20 s.
- `rollout-check` refuses a rolled Deployment without a drain by name (`drained` false).
- The rehearsal ends the action only once the replaced Pods are gone, so the guard covers the drain and the exit.

What the next rehearsal should show: `promote/rollout.json` with `drained` true, `drainSeconds` 30 and
`graceSeconds` 60; `promote/guard.json` with `stableFailures` 0 and `covered` true; and an action that lasts at least
the 30 s drain.

The rehearsal on 5843a583, after the fix, showed that: the archive `hack/model-release/runs/20261211T160515Z/` has
`promote/rollout.json` with `drained` true, `drainSeconds` 30 and `graceSeconds` 60, and `promote/guard.json` with
`stableFailures` 0 of 998 stable rows and `covered` true.
Its roll-back scenario had 0 stable failures of 632.
The action lasted 66.7 s (`actionEnd` less `actionStart` in `promote/guard.json`).
Like the failing run's id, 5843a583 is the commit before the rebase.

### Coverage did not see a gap inside the action

`covered` asks only for a stable success at or before the action's start and one at or after its end, so a stable
backend that went quiet in between and recovered before the end would pass it.
`guard-check` now also reports `maxStableGapMs`: the longest time between the sends of consecutive successful stable
requests, from the last one at or before the start to the first at or after the end.
Without a success after the end, the series ends at the last moment the guard saw anything.

It fails above `maxStableGapSettingMs`, 5,000 ms, which is a setting and not a measurement.
It follows from how the guard sends: two workers, each waiting for its whole answer and then pausing 0.1 s, split one
in two between the arms.
When nothing fails, the stable gap is at most one worker cycle on the other arm, and the slowest healthy arm here is
the r3 canary, configured with a 2,500 ms first token, so about 2.6 s.
The setting is about twice that.

The gate code run on the archived rows, which are not rewritten:

| run | scenario | `maxStableGapMs` | within 5,000 ms |
|---|---|---|---|
| 20261211T153526Z | promote | 30,341.2 | no |
| 20261211T153526Z | rollback | 419.1 | yes |
| 20261211T160515Z | promote | 115.6 | yes |
| 20261211T160515Z | rollback | 2,607.4 | yes |

The failing run's promote fails the gap as well as coverage; the passing run passes it in both scenarios.

### Artifact files were checked once and then read from the working tree

The references were copied before the build, but the files under their `artifactRoot` were only verified there.
They are now copied with the references, only the files each manifest lists, into `refs/artifacts/`, and the copy is
verified; `decide` verifies both references against that copy again and writes no record if either no longer matches.
A copy was chosen over recording digests and re-hashing the working tree before each use, because the referenced
files total 702 bytes: copying them costs less than hashing them again, and it removes the window between a check and
a use rather than narrowing it.
A reference whose `artifactRoot` is not a relative path inside the repository is refused when it is read.

### A fallback answers under the first backend's name

The guard attributes a row to the backend in its `X-Routing-Backend` header, which names the backend the gateway chose
first.
A request whose connection to that backend fails falls back to the other one under the same header, so during a
rollout a canary answer could be counted as a stable success.
The gateway gives no per-request sign of a fallback: no response header, nothing in the diagnostics entry, and its
`upstream request failed` log line, written for every failed attempt, carries the backend's host but no request id.
It does count them, in `gpuaas_gateway_backend_fallbacks_total`.
So the rehearsal now scrapes the gateway right before and right after the guard, and `guard-check` passes only when
the scrapes bracket every guard row, the request counter shows no restart, and no fallback happened between them
(`attribution` exact).
A guard with a fallback is refused as a whole, because its rows cannot say which of them fell back.

The archived runs had no scrapes around their guards, so they were re-checked from what they kept:

- The promote guard ran between promote's `metrics-after.json` and rollback's `metrics-before.json`, which bracket
  its rows.
  In the failing run, 20261211T153526Z, `backend_fallbacks_total` went from absent to 1 across that interval, so one
  request was answered by a backend other than its header names, and the 40 stable successes may include it.
  In the passing run, 20261211T160515Z, and in the run at b0422bb8 that was not archived, the counter stayed absent,
  so no request in those promote guards fell back.
- No scrape follows a roll-back guard, so those were re-checked from `gateway.log`, which in both passing runs starts
  before the first scenario's load.
  It has no `upstream request failed` line, and a fallback needs a failed attempt, which writes one.
  So no request in those roll-back guards fell back either.

The 0-failure results of the passing runs therefore stand with exact attribution.

### A failed step could still pass, or leave the canary serving

- A failed `action` after a successful recheck cleared the decision without failing the scenario, so a promote
  verdict could still pass.
  It now fails the scenario, and the action that ran must also be the one the expected verdict calls for.
- A failed load or decide returned before the canary was removed, so with `KEEP=1` an unjudged canary kept serving.
  Both now write a refused record (`load-failed`, `decide-failed`) and go on to the canary's removal.
- The roll-back scenario assumed r2 was serving because the promote scenario was meant to put it there.
  Each scenario now reads the live stable first and compares its storage URI, revision and manifest digest with the
  scenario's stable reference.
  On a mismatch nothing is deployed, and the record is refused with `baseline-differs` and names the live baseline.
- A matching spec was not enough: a promotion whose wait timed out has already written the new revision into the
  spec while Pods of the old one may be the only ones serving.
  The baseline is now accepted only once the object has observed its spec and is Ready, its Deployment renders the
  reference and is converged (the test `await_ready` makes), and every Pod runs the reference and is ready, with no
  Pod of another revision and none terminating.
  Otherwise the record is refused with `baseline-not-converged`.
  The release record keeps the comparison under `driver.baseline`.

`release_one` is tested by running it with every cluster call stubbed, for each of these paths.

## What this does not claim

- No GPU, no vLLM, no real weights.
  The engines are the benchharness CPU stub, the TTFT the gate compares is a configured delay, and no latency from a
  rehearsal says anything about a GPU engine.
- Not Argo CD in the loop.
  The promotion is a manifest change and a patch; in kind the new manifest is applied with `kubectl`, which stands in
  for the sync.
  No commit is pushed by the pipeline.
- Not Argo Rollouts, not a weighted canary.
  The split is RoundRobin, one request in two, so a bad canary sees half the traffic for the window.
- Not zero downtime in general.
  The rehearsal checks that the stable backend failed no request while the canary was removed or the stable object
  was updated, over the guard load it sent, in one kind cluster.
- An erroring candidate is covered by the gate's unit tests only.
  The stub has no error-injection profile, so the kind rehearsal exercises promote and the TTFT roll-back.
- One gateway replica.
  The ring and `/metrics` are per process, so with more replicas each would have to be read.
- No latency is reported here.
  The only figures are the request counts, times and gaps in Findings, read from the two archived rehearsals' files.

## Weak points that remain

- Why the failing run's two requests ended with 502 and not 504 is not established.
  Both of the gateway's 30 s bounds produce 504, and that run kept no gateway log; it stays open until a run's
  `gateway.log` shows the error.
- The drain is 30 s, a setting.
  The time an endpoint's removal takes to reach every node's proxy has not been measured, so a slower cluster could
  still send an old Pod requests after its drain ends.
- The gap setting is tied to this guard and these arms.
  A scenario whose healthy arm answers more slowly than 2.5 s, or a guard with other workers or pause, needs the
  setting derived again.
- Attribution is per guard, not per row.
  One fallback fails the whole guard; a gateway that named the serving backend on each response would let the guard
  attribute rows one by one.
- Copying artifacts suits files under a kilobyte.
  Real weights would need the storage URI to name immutable, content-addressed objects rather than a copy per run.
