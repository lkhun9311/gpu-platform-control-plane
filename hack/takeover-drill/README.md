# Controller takeover drill

Leader election (`--leader-elect` in `config/manager/manager.yaml`) only says that some replica becomes leader.
This drill checks the harder claim: when the leader dies at the worst moment, after a side effect and before the
status write that records it, the next leader neither repeats the side effect nor gets stuck.

```
bash hack/takeover-drill/drill.sh                                   # 5 scenarios x 3, then the mutation
SCENARIOS="mltj-restart" REPEAT=1 MUTATIONS="" bash hack/takeover-drill/drill.sh
```

It creates and deletes its own kind cluster `takeover-drill` (one node), refuses to start if one of that name exists,
and writes evidence to `hack/takeover-drill/<date>-run<N>/`: `results.tsv`, `log.txt`, and one folder per run.

## How the leader is killed

A failpoint compiled in only with the `takeoverdrill` build tag (`internal/controller/takeover_failpoint_on.go`).
Without the tag, `takeover_failpoint_off.go` makes the call an empty function, so the shipped manager has no code
path that can kill it and no flag or variable that could arm one.

The failpoint sits right after the three creates whose result status records later:
`syncOwnedChild` (MLTrainingJob's Job, InferenceDeployment's Deployment and Service), `prepareAttempt` (a restart
attempt's Job) and `ensureRendezvousServiceFor` (a distributed job's Service).
It fires only when `TAKEOVER_DRILL_FAILPOINTS=on` and the owner's annotation
`takeover-drill.lkhun9311.github.io/crash-after` names the point (`create-job`, `create-job-attempt-2`, ...).
Before exiting it creates a ConfigMap `fuse-<owner uid>-<point>` in the manager namespace, which makes it fire once
across processes and carries the crash time and the UID of the child the dead leader created.
Then `os.Exit(3)`: no deferred cleanup, no lease release, as with a leader that is killed.

Killing the Pod from outside at an observed point was not used: the window between a create and the status write is
one reconcile, a few milliseconds, and an outside kill lands before or after it rather than in it.

## What a run checks

| check | FAIL when |
|---|---|
| the failpoint fired | no fuse within 120s: the run is VOID, never PASS |
| takeover | the lease holder does not change within 120s |
| adoption | the live child's UID is not the one the dead leader created |
| no duplicate | more than one child of a kind (per attempt) over every 0.25s sample, found by owner UID, not by name |
| convergence | status does not reach what it would have said without the crash, then the finished phase |
| no stuck finalizer | the owner, its children or its rank Pods are still there 90s after delete |
| every read answered | any read the drill acts on failed during the run, even once and even if a later one succeeded (`read-errors.txt`) |

"Gone" means the API server answered NotFound, and "no children" or "no Pods" means a list that succeeded came back
empty; a failed read is never taken for either.
Inside a wait every request is bounded by the time left (`--request-timeout` and `timeout`), and a condition that only
holds after the deadline is a timeout; a read outside a wait is bounded at 30s, and any other kubectl call at 240s.

Before every run the drill waits up to 180s for a live leader and a standby with no restarts (`ready_standby`).
Its reads are bounded by what is left of the 180s and recorded when they fail or return a document jq cannot parse,
so a run that starts after a failed readiness read can no longer PASS; running out of time makes the drill VOID (exit 2).

`crash_to_lease_s` is the dead leader's fuse time to the new holder's `acquireTime`; `crash_to_converged_s` is the
fuse time to the first sample where status records the child.
Both clocks are the host's, which the kind node shares.

No Kueue controller runs: only the Workload CRD is installed, and the drill un-suspends a Job itself, as Kueue would
on admission, after the convergence check.

## Mutations

`mutations/*.patch` break a property on purpose; the drill applies each to a copy of the tree, builds it, runs
the scenario named beside it in `MUTATIONS` once, and requires FAIL for the reason in `MUT_EXPECT`.
A FAIL with a failed read, a missing takeover or another reason is reported as a drill failure, not as detection.

| patch | scenario | what it breaks | check that must catch it |
|---|---|---|---|
| `memory-idempotency` | infd-deployment | which child was created is kept in process memory and the create uses a generated name: correct while one leader lives, a second Deployment once another process takes over | adoption, no duplicate |
| `status-only-by-creator` | mltj-job | only the pass that created the Job initialises status, so a leader finding the Job already there writes nothing | convergence |
| `finalizer-kept` | mltj-job | the deletion branch never removes the finalizer | no stuck finalizer |

`test/fake-kubectl/kubectl` breaks the drill's own reads instead; put first on PATH, every mode must end DRILL FAIL.
`FAKE_KUBECTL_MODE=drop-delete` drops the owner's delete and refuses every later read; `transient-owner` fails one owner
read and lets the rest succeed; `hang-owner` makes owner reads hang from the `FAKE_N`-th on.
`transient-standby`, `garbage-standby` and `hang-standby` do the same to the readiness gate's list of manager Pods
(garbage is the real answer followed by a broken document); hang must end VOID within the gate's 180s rather than FAIL.
`2026-12-04-run2/standby-read-proof/` has the three modes with `FAKE_N=1` against the fixed drill and the one before it:
the old drill passed the first two and never returned from the third (killed by a 900s watchdog).

```
REAL_KUBECTL=$(command -v kubectl) FAKE_KUBECTL_STATE=$(mktemp -d) PATH=$PWD/hack/takeover-drill/test/fake-kubectl:$PATH \
  SCENARIOS=mltj-job REPEAT=1 MUTATIONS="" bash hack/takeover-drill/drill.sh   # must end DRILL FAIL
```

## Not covered

- Kueue is installed as CRDs only; the drill un-suspends Jobs itself.
- Crashes are injected after creates only: not after the restart stop barrier's Job delete, and not in the NodeHealth or GPUQuotaPolicy controllers.
