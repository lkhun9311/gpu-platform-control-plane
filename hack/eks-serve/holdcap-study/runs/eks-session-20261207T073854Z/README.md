# HoldCap on EKS: eks-session-20261207T073854Z

Paid EKS session `eks-session-20261207T073854Z`, study `holdcap-product-split-2026-12-07-r2`.
The study's tooling commit, from `holdcap-study/tooling-commit.txt`, is `3e807e6732ff035f4036a8335072d305b14f07e8`.

## Verdict

The study stopped before scoring, so this session has no `holdcap-study/verdict.txt`.
`holdcap-study/STOPPED` reads:

```
cell 852-Off: no fresh engine in mode Off within 1200s
```

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files, the AWS account ID was replaced with `<account>`, Amazon's EKS image registry account ID with `<eks-registry-account>`, the operator's home directory with `~`, and the four node names with `node-a` to `node-d`.
The EC2 instance, launch template and VPC IDs were replaced with numbered placeholders such as `i-redacted1`, `lt-redacted1` and `vpc-redacted1`, the same value always with the same placeholder within this session.
The operator's public address, where a log line held it, was replaced with `<operator-ip>`.
Private (RFC 1918) addresses, the public EKS AMI ID, Kubernetes UIDs and image digests are left as written, and nothing else was changed.
Each cell's `raw.jsonl` is kept as `raw.jsonl.gz`, and `runbook-verify/*.out` are renamed `*.out.txt`.
Each cell's `SHA256SUMS`, written by the study, keeps its list and order; the sums of the files changed above were recomputed, and the `raw.jsonl` entry is the sum of the uncompressed rows.
`SHA256SUMS` in this directory lists every other committed file after those changes.

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256: Terraform's log, the TTL watchdog's PID, the three files holding API keys, the harness binary (its sha256 is also in `holdcap-study/benchharness.sha256`), the warm-up's two scratch prompts, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's.

This README was added after the session.
