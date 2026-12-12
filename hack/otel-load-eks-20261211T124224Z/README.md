# OTel export under load on EKS: eks-session-20261211T124224Z

EKS session `eks-session-20261211T124224Z`, run as `STUDY=e2e OTEL_LOAD=yes` by `hack/eks-gitops-session.sh` at commit `152a98e9a06f52289dba3759e4d684bb8fc1e7c0`.
`otel/run/provenance.txt` names that commit with `dirty_tracked_files=0`.
The engines were CPU stubs on one t3.large node; no GPU was bought.
The results page is [results/2026-12-11-otel-eks](../../results/2026-12-11-otel-eks/README.md).

## Verdicts

- The end-to-end harness scored PASS; its record is `hack/e2e-kind/runs/20261211T125813Z/`, the one name in `e2e/record.txt`.
- The OTel load check scored PASS; `otel/run/verdict.json` is the scorer's output and is the source of every figure on the results page.

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files, the AWS account ID was replaced with `<account>`, which turns the ECR registry host name in `otel/run/provenance.txt`, `otel/run/run.log`, `otel/run/placement.tsv` and `otel/console.log` into `<account>.dkr.ecr.ap-northeast-2.amazonaws.com`.
The operator's local paths were replaced: the session's working tree with `<repo>`, its scratch directory with `<tmp>`, and the home directory in the one remaining path with `<home>`.
The one node's EC2 host name was replaced with `node-a`.
The EBS volume ID and the VPC ID were replaced with `vol-redacted1` and `vpc-redacted1`, the same value always with the same placeholder.
The three `runbook-verify/*.out` files are renamed `*.out.txt`, because `.gitignore` hides `*.out`.
Private (RFC 1918) addresses, Kubernetes Pod names, trace IDs and request IDs are left as written, and nothing else was changed.
No public IPv4 address was found in the committed files; the session's own scan of `otel/` found none and removed `DO-NOT-ARCHIVE`.
`SHA256SUMS` lists every committed file other than this README and the two manifests, after those changes.

The OTel scorer, cut from `hack/otel-load-kind.sh` at this commit and run on a copy of `otel/run/` from this directory, wrote a `verdict.json`, `requests.jsonl` and `traces.jsonl` byte-identical to the committed ones.
Its inputs were this directory's files and the settled ledger values in `otel/run/provenance.txt` (`ledger_settled_max_seq=302`, `at_unix_ns=1796994258755954042`).

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256 as the session wrote it: Terraform's log, the TTL kill switch's PID, the runbook's seeded gateway key, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's.
`session.log` names a `ttl-kill-switch.log` that was not in the evidence directory.

This README was added after the session.
