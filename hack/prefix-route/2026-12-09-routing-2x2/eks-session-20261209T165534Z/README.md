# Routing 2×2 on EKS, 2026-12-09: the evidence of `eks-session-20261209T165534Z`

The paid session registered in [`../README.md`](../README.md), sections 2 to 7, run with `STUDY=gpucase` and the `routing2x2` phase on two g5.xlarge Spot instances.
The session's scripts and scorer ran from `main` at `6166607a` with no dirty files (`gpu-case/tooling-commit.txt`, `gpu-case/run.log` line 2); Argo synced the cluster's gateway and operator from the same commit (`runbook-apply/resolved-revision.txt`).
The result is section 11 of [`../README.md`](../README.md), and the [results page](../../../../results/2026-12-09-routing-2x2/README.md) summarises it.

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`: Terraform's log, the two files holding API keys, the TTL watchdog's PID, the harness binary, whose hash `prefix-route-study/benchharness.sha256` also records, and the two `tagged-*-destroy.txt` inventories, left out as the 2026-12-08 archive left them out.
In the committed files, the AWS account ID was replaced with `<account>`, the operator's home directory with `~`, the three node names with `node-a`, `node-b` and `node-c`, the two GPU instance IDs with `i-redacted1` and `i-redacted2`, and the VPC ID with `vpc-redacted1`.
Private (RFC 1918) pod, node and service addresses, Kubernetes UIDs and AWS operation IDs are left as written, and nothing else in the logs was changed.
The change touched 24 files: `session.log`, `gpu-instances.txt`, `vpc-id.txt`, and under `prefix-route-study/` the `run.log`, `cpu-capacity.txt`, `identity-start.json`, both trace manifests, and each cell's `identity-after.json` and `manifest.yaml`.

Each cell's own `SHA256SUMS`, written by the study, covers 17 of its files, two of which are `identity-after.json` and `manifest.yaml`.
Those two lines in each of the eight lists were rewritten to the changed files' hashes, as the 2026-12-08 archive's lists were, so every cell's list verifies; the other 15 lines are as the study wrote them.
`score_routing.py` at `6166607a`, given `prefix-route-study/`, prints `prefix-route-study/verdict.txt` byte for byte after that change (checked on 2026-12-10), and `gpu-case/routing-verdict.txt` is the same file.
`SHA256SUMS` lists every committed file the session wrote, after that change, and not the cells' own lists; this README was added after.
