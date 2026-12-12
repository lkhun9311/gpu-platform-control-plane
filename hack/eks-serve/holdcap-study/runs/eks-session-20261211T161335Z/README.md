# GPU-hours saved on EKS: eks-session-20261211T161335Z

Paid EKS session `eks-session-20261211T161335Z`, study `gpu-hours-saved-2026-12-12`, registered in [the registration](../../../../../docs/superpowers/specs/2026-12-12-gpu-hours-saved-registration.md).
The study's tooling commit, from `holdcap-study/tooling-commit.txt`, is `55de3e6095314ddd803f656acbd050b04dff4928`.

## Verdict

The first line of `holdcap-study/verdict.txt`, written by `score_saved.py` during the session:

```
verdict: consolidation held
```

`score_saved.py` was later extended to print a reported section, "reported, not judged", after the verdict's lines.
Its headline, the second line, was also reworded after the session to say that the dedicated count is stipulated.
Run on this directory, it prints the archived `verdict.txt` above that section unchanged but for that line, whose numbers are the same.

## What was changed

This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256`.
In the committed files, the AWS account ID was replaced with `<account>`, Amazon's EKS image registry account ID with `<eks-registry-account>`, the operator's home directory with `~`, and the two node names with `node-a` and `node-b`.
The EC2 instance, launch template and VPC IDs were replaced with `i-redacted1`, `lt-redacted1` and `vpc-redacted1`; the session had one of each.
No public IPv4 address appeared in the copied files.
Private (RFC 1918) addresses, the public EKS AMI ID, Kubernetes UIDs and image digests are left as written, and nothing else was changed.
Each cell's `raw.jsonl` is kept as `raw.jsonl.gz`, and `runbook-verify/*.out` are renamed `*.out.txt`.
Each cell's `SHA256SUMS`, written by the study, keeps its list and order; the sums of the files changed above (`manifest.json`, `identity-after.json` and `cell.json` in every cell) were recomputed, and the `raw.jsonl` entry is the sum of the uncompressed rows.
`holdcap-study/traces/` holds the six dedicated traces the runner derived; the scorer derives them again from the frozen full traces and does not read these copies.
`SHA256SUMS` in this directory lists every committed file under it except itself, after those changes: the nine cells' own `SHA256SUMS`, `NOT-COMMITTED.sha256` and this README included.

## What was not committed

`NOT-COMMITTED.sha256` lists each excluded file with its sha256: Terraform's log, the TTL watchdog's PID, the three files holding API keys, the harness binary (its sha256 is also in `holdcap-study/benchharness.sha256`), the warm-up's two scratch prompts, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's.
None of the three key files' values appears in any committed file.

This README was added after the session.
