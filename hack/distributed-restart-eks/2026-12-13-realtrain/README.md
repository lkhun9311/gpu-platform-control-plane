# Paid distributed-restart session, `realtrain` stage, 2026-12-13 (UTC)

The restart apparatus with a real training workload: a small GPT trained by two CUDA ranks on two g5.xlarge (one A10G each) in an EKS cluster in ap-northeast-2a, checkpointing to an EFS volume (`session/restart/provenance.txt`, `nodes-before.json`).
Session `eks-session-20261213T021612Z`.
`session/restart/` is the session's restart directory as the runner wrote it, less the changes listed below; the rest of the session directory is not part of this archive.

## Verdicts

From `session/restart/verdict.txt`: 12 of 12 cases `ACCEPTED`, 0 `FAILED`, 0 `VOID`, 0 `NOTRUN`.

| kind | class | accepted | recovery median | range | lost steps |
|---|---|---|---|---|---|
| rank-kill | same-nodes | 3 of 3 | 11.7 s | 11.4 to 12.2 s | 10, 10, 10 |
| hang | same-nodes | 3 of 3 | 71.2 s | 70.8 to 71.5 s | 9, 9, 9 |
| terminate-wait | replacement | 3 of 3 | 386.7 s | 382.0 to 386.9 s | 10, 10, 10 |

`reference`, `reference-2` and `no-rng-control` were also accepted; the two references reached the same validation loss.

## Provenance

- Runner and scorer commit: `e9f4570782a186e59d97bac3fb8fa657b1f1abe2`, a clean tree, with the approved `train.py` (`session/restart/provenance.txt`).
- The scorer is `experiments/distributed-restart/score_eks.py` at that commit.
  That commit is not on `dev`, nor on GitHub, when this archive is added.

## What was changed after the run

- The AWS account ID was replaced with `<account>` and Amazon's EKS image registry account ID with `<eks-registry-account>`.
- The six node names, which embed private IP addresses, were replaced with `node-a` to `node-f`, in their short and long forms.
- The six EC2 instance IDs were replaced with `i-redacted1` to `i-redacted6`, the two launch template IDs with `lt-redacted1` and `lt-redacted2`, and the EFS file system ID with `fs-redacted1`.
  The same value always has the same placeholder within this archive, so a node or instance that recurs is still recognisable.
- On 2026-12-24, before this archive reached `dev`, each IPv4 address in 80 files was replaced with `<ip-N>`, the same address always with the same name.
  The scorer named above then printed `verdict.txt` byte for byte again.
- Public AMI IDs, Kubernetes UIDs and image digests are left as written.
- The 12 status timelines are committed as `timeline.jsonl.xz`, which the scorer reads in place of `timeline.jsonl`.
- No file was removed, and no measured row was changed.
- `session/NOT-COMMITTED.sha256` holds the sha256 of each of the 97 masked files as the run wrote it, before masking and compression.

## Reproduction from the committed files

Run in a clean `git worktree add --detach` at the commit that added `session/restart/` (tree `4ab492b3`), with the scorer taken from `e9f45707` by `git archive`, Python 3.14:

```
python3 <e9f45707>/experiments/distributed-restart/score_eks.py hack/distributed-restart-eks/2026-12-13-realtrain/session/restart
```

It exited 0, and its 34 lines of output are byte-identical to the committed `session/restart/verdict.txt`, including the three medians above.
The masked instance IDs still pass the termination check that matches a node's `providerID` against the terminated instance.
As a check that the compressed timelines are read, removing `terminate-wait-1/timeline.jsonl.xz` turned that case `VOID` and moved the `terminate-wait` median to 384.4 s over 2.
