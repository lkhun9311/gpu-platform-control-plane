# Observe study on EKS, 2026-12-26: the evidence of `eks-session-20261226T0249Z`

The paid session registered in [the study's README](../../README.md), run as `STUDY=observe` in its full variant on one g5.xlarge Spot instance.
The study's scripts and scorers ran from `main` at `8b3a513d6` with none of its files modified (`observe-study/tooling-commit.txt`, `observe-study/run.log` line 1).
Argo CD deployed the gateway and the operator from the `deploy` branch at `3ea48e60e`, which pins the images built from that same commit (`runbook-apply/deployed-revisions.txt`).
The [results page](../../../../../results/2026-12-26-observe-eks/README.md) summarises it.

## What was changed

This directory is the session's evidence directory less the files listed in `NOT-COMMITTED.sha256`.
The account ID, resource IDs, host names, addresses and home directory were replaced by `hack/lib/redact-identifiers.sh`.
Kubernetes UIDs, the device UUID and image digests are left as written.
Every `raw.jsonl`, `trace.jsonl` and `samples.jsonl` is gzipped, and `runbook-verify/*.out` are renamed `*.out.txt`.
No replacement touched a `raw.jsonl` or a `trace.jsonl`.
In the `samples.jsonl` files only the host name was replaced.

The scorers read plain files, so `rescore.sh` unpacks the rows into a scratch copy, scores them and compares all 18 verdict files byte for byte:

```
bash hack/eks-serve/observe-study/rescore.sh hack/eks-serve/observe-study/runs/eks-session-20261226T0249Z
```

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256:

- Terraform's log, the TTL watchdog's PID and the three files holding API keys;
- the two `tagged-*-destroy.txt` inventories, which list every resource in the region with the project's tag;
- the study's pinned tooling, whose sources are the files of `8b3a513d6`, and the binary built from them;
- each `raw.live.jsonl`, which holds the same rows as the `raw.jsonl` beside it in another order.

None of the keys' values appears in any committed file.
`otel-fault/` holds the images' build log and the clearing of the cluster only, because the fault cell did not run.

This README was added after the session.
