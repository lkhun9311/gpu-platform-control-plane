# HoldCap on EKS: eks-session-20261207T053855Z

Paid EKS session `eks-session-20261207T053855Z`, study `holdcap-product-split-2026-12-07-r1`.
The study's tooling commit, from `holdcap-study/tooling-commit.txt`, is `2a30a65b17c89bfcbd69254fec9010dd14fe5cc1`.

## Verdict

The first line of `holdcap-study/verdict.txt`:

```
verdict: inconclusive
```

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files, the AWS account ID was replaced with `<account>`, Amazon's EKS image registry account ID with `<eks-registry-account>`, the operator's home directory with `~`, and the two node names with `node-a` and `node-b`.
The EC2 instance, launch template and VPC IDs were replaced with numbered placeholders such as `i-redacted1`, `lt-redacted1` and `vpc-redacted1`, the same value always with the same placeholder within this session.
The operator's public address, where a log line held it, was replaced with `<operator-ip>`.
Private (RFC 1918) addresses, the public EKS AMI ID, Kubernetes UIDs and image digests are left as written, and nothing else was changed.
Each cell's `raw.jsonl` is kept as `raw.jsonl.gz`, and `runbook-verify/*.out` are renamed `*.out.txt`.
Each cell's `SHA256SUMS`, written by the study, keeps its list and order; the sums of the files changed above were recomputed, and the `raw.jsonl` entry is the sum of the uncompressed rows.
`SHA256SUMS` in this directory lists every other committed file after those changes.

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256: Terraform's log, the TTL watchdog's PID, the three files holding API keys, the harness binary (its sha256 is also in `holdcap-study/benchharness.sha256`), the warm-up's two scratch prompts, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's.

This README was added after the session.
