# Pooled against dedicated on EKS, 2026-12-23: the evidence of `eks-session-20261223T1327Z`

The paid session registered in [the registration](../../../../../docs/superpowers/specs/2026-12-12-pooled-vs-dedicated-registration.md), run with `STUDY=gpucase` and the `pool` phase on two g5.xlarge Spot instances.
The session's scripts and scorer ran from `main` at `7454c0be2` with no dirty files (`pool-study/tooling-commit.txt`, `pool-study/run.log` line 1).
Argo CD deployed the gateway and the operator from the `deploy` branch at `b5d543f10`, which pins the images built from that same `main` commit (`runbook-apply/deployed-revisions.txt`).
The [results page](../../../../../results/2026-12-23-pooled-vs-dedicated/README.md) summarises it.

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files these identifiers were replaced, each value always by the same name:

- the AWS account ID with `<account>`, Amazon's EKS image registry account ID with `<eks-registry-account>` and the operator's home directory with `~`;
- the node names with `node-a`, `node-b` and `node-c`, the two GPU instance IDs with `i-redacted1` and `i-redacted2`, and the VPC ID with `vpc-redacted1`;
- every IPv4 address except `0.0.0.0` and `127.0.0.1` with `<ip-N>`.

Kubernetes UIDs, image digests and AWS operation IDs are left as written, and nothing else was changed.
Each cell's `raw.jsonl` is kept as `raw.jsonl.gz`, and `runbook-verify/*.out` are renamed `*.out.txt`.
Each cell's `SHA256SUMS`, written by the study, keeps its list and order; the sums of the files changed above were recomputed, and the `raw.jsonl` entry is the sum of the uncompressed rows, which no replacement touched.
`score_pool.py` at `7454c0be2`, given `pool-study/`, prints `pool-study/verdict.txt` byte for byte after those changes.
`SHA256SUMS` in this directory lists every committed file under it except itself.

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256: Terraform's log, the TTL watchdog's PID, the two files holding API keys, the harness binary (its sha256 is also in `pool-study/benchharness.sha256`), the warm-up's scratch prompts, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag and not only this session's.
None of the keys' values appears in any committed file.

This README was added after the session.
