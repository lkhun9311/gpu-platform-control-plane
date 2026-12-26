# GPU serving failover on EKS, 2026-12-13

The paid run of the serving failover study: a vLLM engine on two g5.xlarge Spot nodes (one A10G each) in EKS, with a simulated Xid 79 injected through the DCGM exporter (`run/instance-type.txt`, `run/capacity.txt`, `run/provenance.txt`).
Session `eks-session-20261213T065635Z`.
`run/` is the runner's output directory as it was written, less the changes listed below.

## Verdict

From `run/verdict.txt`: `NOT PASS (RESULT)`.

| arm | what it is | runs | verdict |
|---|---|---|---|
| N | no fault | 1 | PASS |
| B | a benign ECC value | 1 | PASS |
| C | Xid 79 with eviction off, the control | 3 | PASS |
| E | Xid 79, eviction with Recreate | 3 | FAIL |
| S | Xid 79, eviction with Surge | 3 | PASS, 0 failed requests in each |

Arm E failed P4 in all three runs: serving resumed 193.080, 172.954 and 172.883 s after the fault (`serving_again_s`), and the 120 s after the first success were not all successes.
Arm S moved the engine to the other card in 184.3 to 195.1 s with no failed request.

## Provenance

- Runner and scorer commit: `de16c8ac30ec3299b77cd40e43d8359c4801e36a`, a clean tree (`run/provenance.txt`).
- Engine image: `vllm/vllm-openai@sha256:0a51ea5b…` (`run/provenance.txt`).
- The scorer is `hack/serving-failover/score.py` at that commit, and the arms are registered in `hack/serving-failover/README.md` there.
  That commit is not on `dev` when this archive is added; GitHub serves it by SHA.

- `score.py` beside this file is that scorer with the comments and the rules it had on `dev` on 2026-12-26.
  The study was registered again after this run, so `hack/serving-failover/score.py` refuses these repetitions, and `test_score.py` checks that the kept scorer still gives the published verdicts.

## What was changed after the run

- `run/saved/key`, an API key the runner saved for the session's cluster, was removed.
  The key appears in no other file.
- The AWS account ID was replaced with `<account>`, in `run/provenance.txt` and two saved operator Deployments.
- The three node names, which embed private IP addresses, were replaced with `node-a` to `node-c`, the same name always with the same placeholder.
- The operator's home directory was replaced with `~`, in `run/run.log`.
- Kubernetes UIDs, GPU UUIDs and image digests are left as written, and no measured row was changed.
- `NOT-COMMITTED.sha256` holds the sha256 of the removed key and of each of the 74 masked files as the run wrote it, before masking.

## Reproduction from the committed files

Run in a clean `git worktree add --detach` at the commit that added `run/` (tree `c4209e85`), with the scorer taken from `de16c8ac` by `git archive`, Python 3.14, as `run.sh` calls it:

```
python3 -I <de16c8ac>/hack/serving-failover/score.py hack/serving-failover/runs/eks-session-20261213T065635Z/run/reps --json <scratch>/verdict.json
```

It exited 1, the exit code of a result that is not `PASS`.
Its output is byte-identical to the committed `run/verdict.txt`, and the JSON it wrote is byte-identical to `run/verdict.json`, with the masked node names in every watch stream.
