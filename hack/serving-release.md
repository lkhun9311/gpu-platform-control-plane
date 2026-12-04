# Serving release on a CPU stub: verify a candidate, restore the last known good spec

`hack/serving-release.sh` deploys an `InferenceDeployment` candidate in kind, checks it through the gateway, and
when it fails puts back the CR spec that last passed the same check.
`.github/workflows/serving-release.yml` runs it.

## What this claims, and what it does not

It claims a **CPU-stub release pipeline**: deploy, verify through the gateway, restore by re-applying a saved CR
spec, verify the restore the same way.
The backend is the benchharness stub (`Dockerfile.benchharness`), whose latency and readiness are configuration.

It does not claim:

- vLLM deployment automation. No vLLM image runs here, and nothing about a GPU engine's start-up or latency is
  measured. A controller-rendered vLLM engine answered through the gateway once, on EKS on 2026-10-12
  (`hack/eks-serve/runs/20261012T095840Z/README.md`), and that is a separate, single record.
- GitOps rollback. The restore is `kubectl replace` of a saved spec, not an Argo revert.
- Zero downtime. A never-Ready candidate leaves the old Pod serving only because of the Deployment's rolling
  update defaults, and nothing here measures the gap.
- A restore time for real engines. CPU stub timings say nothing about GPU restore times.

The controller does not roll back by itself, on purpose: with Argo `selfHeal` on, a controller that reverted
specs would fight the reconciler that applied them.

## How one release is judged

The same check runs on v1, on each candidate and on each restore:

1. **Ready at its own generation.** `status.observedGeneration` reaches the generation the replace produced,
   `phase` is `Ready`, the Deployment renders `--model <name> --model-path <storageUri>` from this spec, and its
   replicas, updated replicas and ready replicas all equal the target.
   The wait is bounded at 180 s (`WAIT_S`), well under the 600 s `ProgressDeadlineSeconds` the controller sets,
   so `Degraded` is never what decides it.
2. **A gateway smoke** (`hack/serving-release/smoke.py`), three streamed requests as tenant `tenant-a`: HTTP
   200, every data chunk's `model` is the spec's `model.name`, the stream ends with `[DONE]`, and the first
   content chunk arrives within 1000 ms (`TTFT_BOUND_MS`).

The model check is what catches a never-Ready candidate on the wire: the old Pod keeps answering through the
rolling update, so its responses are 200 and fast, but they name the old release's model.
It works because each release serves its own model name and the stub now puts `--model` into every chunk.

v1 is saved as last known good only after it passes this check, because a running release is not by that fact
a good one.
A restore counts only when the restored spec passes the same check.

## Modes

| mode | candidates | green when |
|---|---|---|
| `self-test` (PRs touching serving paths) | `healthy`, `ttft-regression` (the CPU stub delays its first content chunk 2.5 s), `never-ready` (`/health` 503 for an hour) | the healthy one passes, both bad ones fail, and every restore passes |
| `self-test` with `CORRUPT_LKG=1` | the same, after the saved spec is rewritten to a stub profile that delays the first content chunk 2.5 s | never; the workflow job asserts exit 1, then its own `check_summary.py --expect corrupted-lkg` must see the three candidates for their reasons and three restores that applied, became Ready and failed on TTFT alone |
| `gate` (`workflow_dispatch`, input `candidate`) | one spec file | the candidate passes; a failed candidate stays red even when its restore passes |

In the self-test every candidate starts from v1, so a healthy candidate is reset to the saved spec too.
In a gate a passing candidate is the new release and stays.
A gate's `summary.json` separates `candidate-failed-restored` from `candidate-failed-restore-failed`.
A setup failure exits 2 with `verdict: setup-failed`, apart from a verdict's 1, so the must-fail job cannot pass
on a broken cluster.
With `CORRUPT_LKG=1` the script exits 1 only when its own `--expect corrupted-lkg` check also passes; a red run
for any other reason, or a green one, exits 3, so a local exit 1 means the corrupted restore was caught.

## Who decides the verdict

The script records evidence, not verdicts: per candidate and per restore, `evidence.json` says whether the
spec applied, the generation, the last poll of the wait (`result` ready, timeout or read-error, the observed
generation, whether this spec's rendering was seen, whether the replicas converged), and the smoke's requests
with fixed cause codes.
`hack/serving-release/check_summary.py` holds the candidate table and judges that evidence:

| candidate | counts only when |
|---|---|
| `healthy` | applied, Ready at its generation, three requests 200 with `[DONE]` and no cause |
| `ttft-regression` | applied, Ready at its generation, every failing request is 200 with `[DONE]`, the right model and `ttft` as its only cause |
| `never-ready` | applied, the wait timed out after it saw the new generation and its rendering, the replicas did not converge, a Pod of the new rendering ran without becoming Ready, and every request was a whole 200 stream from the old v1 Pod |

Each name must appear exactly once; a missing, duplicate or extra candidate, a broken summary, an `apply-failed`
spec, an API read error or a smoke that crashed is red, in the normal and the corrupted-LKG check alike.
The row's own fields cannot vouch for it, because the rows carry no expected result.

Each smoke has one monotonic budget (`SMOKE_BUDGET_S`, 90s) over connect, headers, body, error body, the 404
retry and its sleep, and a timer interrupts a blocked read when it runs out.
The partial raw bytes and the timeout are kept, and the script goes on to the restore.

A gate candidate must be `InferenceDeployment serving/stub` and use an image already loaded on the kind node
(`benchharness:serving-release`); this is a stub pipeline, not a registry pull.

## Artifacts

Each run writes, under `OUT`: `log.txt`, `summary.json`, `last-known-good.json`, `v1/`, and per candidate
`before.yaml`, `candidate.yaml` (the file as given), `candidate-cr.yaml` (the CR as the API server held it),
`after.yaml`, and for both the candidate and the restore `wait.json`, `smoke.json`, `smoke-raw.txt` (every
response byte the gateway sent) and `evidence.json`.
`summary.json` holds the evidence rows, the checker's `judgement` and its `verdict`.

## Running it

```
hack/serving-release.sh                                   # self-test
CORRUPT_LKG=1 hack/serving-release.sh                     # must exit 1
MODE=gate CANDIDATE=hack/serving-release/candidates/ttft-regression.yaml hack/serving-release.sh
```

It builds the operator, gateway and stub images, creates a throwaway kind cluster with the gateway on host port
31090, and deletes it afterwards unless `KEEP=1`.
The cluster is named per run (`serving-release-<time>-<pid>`) unless `CLUSTER` is set, and a name that already
exists is a setup failure: the script deletes only a cluster its own `kind create` made.
Create runs with `--retain`, because without it kind deletes by name when provisioning fails, and the nodes
would be those of a run that took the same name meanwhile.
The node mounts an empty directory unique to the run, and its container ID is adopted only from a `docker
inspect` that shows that mount, so a same-named container that replaced it is never adopted.
Teardown removes that one container by ID with `docker rm`; it never deletes by name, because `kind delete` looks
the nodes up by name again.
The run writes its kubeconfig to a new `OUT/kubeconfig.XXXXXX` and never touches the caller's.
A node that started before `kind create` failed, or before a signal interrupted it, is removed the same way,
by its mark and ID.
A gate copies `CANDIDATE` before it writes anything and refuses one inside `OUT`.
The script supports the docker provider only, and `WAIT_S`, `TTFT_BOUND_MS` and `SMOKE_BUDGET_S` must be positive
whole numbers; anything else is a setup failure before the build.
A gate's checker is given the model and storage URI its candidate file names, and the workflow reads both from
the file; the wait must have seen the Deployment rendered from them.
`hack/test/check-serving-release-cluster.sh` checks that with a kind stand-in.
