# GPU case on EKS, 2026-12-06: routing P1 to P4 met, verdict incomplete; Open WebUI passed; Triton failed at startup

The paid session of #776, planned in [`../2026-12-04-gpu-case/README.md`](../2026-12-04-gpu-case/README.md), run with `STUDY=gpucase` from `main` at `1398dcdb` on two g5.xlarge Spot instances.
This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256` (Terraform's log, the three API keys, the TTL watchdog's PID and the 72 MB harness binary, whose hash `prefix-route-study/benchharness.sha256` also records).
`SHA256SUMS` lists every committed file the session wrote; this README was added after.

## Outcome

| phase | outcome | why |
|---|---|---|
| routing, four cells | **incomplete**: P1, P2 and P4 held in both blocks and P3 in `shared-942`, but the cell `shared-942-LeastQueue` fails the study's sample gap rule | a sampler defect left gaps in that cell's load samples: 56 against 84 to 85 in the others (#789) |
| Open WebUI | 23 of 23 checks passed | |
| Triton against vLLM | **failed**, no numbers | vLLM exited at startup on `VLLM_PORT=tcp://...`, injected by its own Service (#790) |

Two earlier attempts the same morning (`eks-session-20261206T020623Z`, `...T021632Z`) refused to start because the session lease could not be armed; they created nothing.

## Routing: the predictions, and why the verdict is still incomplete

From `gpu-case/routing-verdict.txt`, and re-derived from `raw.jsonl`, the traces and the engine scrapes by a separate script that shares no code with the scorer; every figure matched.

| prediction | `shared-941` | `shared-942` |
|---|---|---|
| P1 hit ratio H, PrefixAffinity against LeastQueue | PASS 0.8201 against 0.5576 | PASS 0.8191 against 0.5310 |
| P2 TTFT p99 without compulsory misses | PASS 1005.3 against 2015.7 ms | PASS 1115.0 against 1840.9 ms |
| P3 tail set by cold misses (registered for `shared-942` only) | | PASS 5 of 5 in both arms |
| P4 goodput, TTFT at most 2000 ms | PASS 0.809 against 0.796 req/s | PASS 0.789 against 0.781 req/s |
| P5 full p99, reported and not judged | lower: 1315.7 against 2039.4 ms | lower by 3.0 ms: 3150.6 against 3153.6 ms |

Every one of the 1,934 requests succeeded; 77 of each trace's requests are compulsory misses.
`shared-942`'s PrefixAffinity p99 without compulsory misses equals run 2's 1115.0 ms after rounding; the rows differ (1114.99 against 1115.03 ms).

**The verdict is incomplete, not met.** The study's own completeness line requires the counted load samples to leave no gap over 15 s, and `shared-942-LeastQueue` has 56 samples with gaps of 59.0, 51.9, 35.0 and 15.5 s, against 84 to 85 samples and at most 9.6 s in the other three cells.
The gaps are a harness defect, not an engine event: the sampler printed a second line when an engine metrics read failed, its sample writer crashed on `'-\n-'` and `'1.0\n-'` (five tracebacks in `gpu-case/run.log`), and the sample was left out of `samples.jsonl`.
Why the reads failed in that cell is not in the evidence: they left nothing in `sampler.err`.
The rule is kept as registered; P1 to P4 are reported above and are not a verdict.

## Triton against vLLM: why it failed

`gpu-case/triton/round1-vllm-failed.log` shows vLLM 0.31.0 downloading the weights in 38 s, loading them, sizing the KV cache at 387,552 tokens, and then exiting:

```
ValueError: VLLM_PORT 'tcp://172.20.232.198:8000' appears to be a URI. This may be caused by a Kubernetes service discovery issue
```

`triton.sh` named both the Pod and its Service `vllm`, so the kubelet gave the container the Service's link variable `VLLM_PORT=tcp://<cluster IP>:8000`, which vLLM reads as its own setting; the same log warns about `VLLM_SERVICE_HOST` and `VLLM_PORT_8000_TCP*`.
So image pull, model download, node placement, GPU visibility and resource requests worked; the readiness probe never saw a server.
The Pod had `restartPolicy: Never` and stayed Failed from 04:00:03, while `kubectl wait` ran its full 1,500 s to 04:17:01 on both cards.
Not shown: whether the Triton Pod would have started (it was never waited on), and its Pod status and events (only the vLLM log's last 200 lines were kept).

## Cost

An estimate, not a bill (`billing-after-destroy.txt` showed nothing yet).
Cards: two g5.xlarge Spot from 02:35:49 to at most 04:23:44 at most $0.6447 an hour, at most $2.32.
Cluster: 02:19 to 04:37 at $0.26 an hour, about $0.60.
NAT data was not measured; every download the plan lists for the phases that ran is about 115 GB, at most about $6.8.
**About $10 at most**; teardown confirmed nothing left that charges (`session.log`, `tagged-after-destroy.txt`).

## What was fixed after, at no cost

- #789: the sampler writes exactly one load value per read and one line per tick; `score.py` still drops a sample with a failed read before the gap rule and now says how many there were.
- #790: `enableServiceLinks: false` on every Pod of the Triton phase; the readiness wait stops at a terminated container; a failed wait saves the Pod's YAML, `describe`, events and full log.
