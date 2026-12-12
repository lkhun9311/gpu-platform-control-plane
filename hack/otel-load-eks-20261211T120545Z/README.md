# OTel export under load on EKS, first attempt: eks-session-20261211T120545Z

EKS session `eks-session-20261211T120545Z`, run as `STUDY=e2e OTEL_LOAD=yes` by `hack/eks-gitops-session.sh` at commit `2cdea8a121bac853a7cc24b21db3b056da8887ef`.
`otel/run/provenance.txt` names that commit with `dirty_tracked_files=0`.
The engines were CPU stubs on one t3.large node; no GPU was bought.
It is kept because it failed, and the failure is what the fix in `152a98e9` answers.
The passing session is `../otel-load-eks-20261211T124224Z/`, and the results page is [results/2026-12-11-otel-eks](../../results/2026-12-11-otel-eks/README.md).

## Verdicts

- The end-to-end harness scored PASS (`session.log`), as record `20261211T122230Z`.
  That record is not in this repository: it was not in the working tree when this archive was made.
- The OTel load check scored FAIL.
  `otel/run/verdict.json` gives two reasons: `0 of 300 requests were answered 200 with a usage chunk and [DONE]` and `300 of 300 trace ids were not found in Jaeger`.

## What the files show

- `otel/run/client-raw/out/` holds only the client script's `done` marker: no response, no header file and no per-worker exit file.
  The client script writes an exit file for every plan line it reads, so it ran to its end without reading a line, which is what an empty plan in the Pod would do.
  The Pod's copy of the plan was not read back, so this is not confirmed.
- `otel/run/jaeger/ids`, the copy of the trace-ID list the probe Pod held, is 0 bytes, while `otel/run/plan.tsv`, from which it was cut, has 300 lines.
  That list also went in through `kubectl exec -i` stdin, so a second stdin push in the same run left an empty file.
  The fetcher, reading an empty list, printed `traces still missing from Jaeger: 0`; the scorer checks each planned trace ID against the files that arrived and counted all 300 as missing.
- `otel/run/jaeger/fetch.sh` (280 bytes), pushed the same way to the same Pod, arrived whole.
- The ledger holds 2 rows, the two smoke requests (`otel-smoke-88c1a95e-1` and `-2`), and the collector accepted 88 spans with no load request sent.

Why the stdin pushes delivered nothing was not established.
Commit `152a98e9` pushes the plan and the client script in base64 pieces passed as exec arguments, checks each by sha256 in the Pod, and counts the plan's lines there before any request is sent.
It did not change the push of the trace-ID list and the fetcher to the probe Pod; a later commit on this branch, made after both archived sessions (named on the results page), moves those to the same checked push and also counts the list's lines in the Pod.

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files, the AWS account ID was replaced with `<account>`, which turns the ECR registry host name in `otel/run/provenance.txt`, `otel/run/run.log`, `otel/run/placement.tsv` and `otel/console.log` into `<account>.dkr.ecr.ap-northeast-2.amazonaws.com`.
The operator's local paths were replaced: the session's working tree with `<repo>`, its scratch directory with `<tmp>`, and the home directory in the one remaining path with `<home>`.
The one node's EC2 host name was replaced with `node-a`.
The EBS volume ID and the VPC ID were replaced with `vol-redacted1` and `vpc-redacted1`, the same value always with the same placeholder.
These placeholders are this session's own: `node-a` here is not the node of the passing session.
The three `runbook-verify/*.out` files are renamed `*.out.txt`, because `.gitignore` hides `*.out`.
Private (RFC 1918) addresses, Kubernetes Pod names, trace IDs and request IDs are left as written, and nothing else was changed.
No public IPv4 address was found in the committed files.
`SHA256SUMS` lists every committed file other than this README and the two manifests, after those changes.

The OTel scorer, cut from `hack/otel-load-kind.sh` at `152a98e9` (whose scorer is the same as at `2cdea8a1`) and run on a copy of `otel/run/` from this directory, wrote a `verdict.json` byte-identical to the committed one.

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256 as the session wrote it: Terraform's log, the TTL kill switch's PID, the runbook's seeded gateway key, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's.
`session.log` names a `ttl-kill-switch.log` that was not in the evidence directory.

This README was added after the session.
