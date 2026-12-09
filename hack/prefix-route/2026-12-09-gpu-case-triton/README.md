# GPU case on EKS, Triton against vLLM: eks-session-20261209T033640Z

Paid EKS session `eks-session-20261209T033640Z`, run with `STUDY=gpucase` on two g5.2xlarge Spot instances (`session.log`).
It ran two rounds of three sweeps each, at concurrency 1, 4 and 16.
The session's tooling commit, from `gpu-case/tooling-commit.txt`, is `ff6de5b8da3609369fcbb4b3bfa3c08bd8410a10`.

## Verdict

The first line of `gpu-case/verdict.txt`, which ends in a space:

```
gpu case: triton: both rounds ran; 
```

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files, the operator's home directory was replaced with `~`, and the three node names with `node-a`, `node-b` and `node-c`.
The two EC2 instance IDs, the VPC ID and one network interface ID were replaced with `i-redacted1`, `i-redacted2`, `vpc-redacted1` and `eni-redacted1`, the same value always with the same placeholder within this session.
The AWS account ID and the operator's public IPv4 address did not appear in the copied files, so neither placeholder occurs.
Private (RFC 1918) addresses are left as written, and nothing else was changed.
Seven files changed: `session.log`, `vpc-id.txt`, `gpu-instances.txt`, `prefix-route-study/cpu-capacity.txt`, `gpu-case/run.log`, `gpu-case/triton/gpu-nodes.txt` and `gpu-case/triton/triton.log`.
No per-cell result file (`gpu-case/triton/round*-s*-*-c*.json` and `.txt`) and neither `triton-table.txt` nor `verdict.txt` changed.
The `*.json` files keep their `generated_texts`.
No file was over 2 MB, so none was gzipped.
`runbook-verify/*.out` are renamed `*.out.txt`, which the repository's ignore rules admit.
`SHA256SUMS` lists every other committed file after those changes.

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256: Terraform's log, the TTL watchdog's PID, the seeded API key, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's.

This README was added after the session.
