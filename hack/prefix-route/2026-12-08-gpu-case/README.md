# GPU case on EKS, 2026-12-08: routing predictions held; Open WebUI passed; Triton served nothing

The third paid session of #776, planned in [`../2026-12-04-gpu-case/README.md`](../2026-12-04-gpu-case/README.md), run with `STUDY=gpucase` on two g5.xlarge Spot instances.
The session's scripts and scorers ran from `dev` at `03d688e9`; Argo synced the cluster's gateway and operator from `main` at `c6f929ae` (`runbook-apply/resolved-revision.txt`).
This directory is the session's evidence directory as it was written, less the files listed in `NOT-COMMITTED.sha256` (Terraform's log, the three files holding API keys, the TTL watchdog's PID, the harness binary, whose hash `prefix-route-study/benchharness.sha256` also records, and the two `tagged-*-destroy.txt` inventories, which list every resource in the region carrying the project's tag, not only this session's).
In the committed files, the AWS account ID was replaced with `<account>`, the operator's home directory with `~`, the three node names with `node-a`, `node-b` and `node-c`,
and the EC2, VPC and KMS resource IDs and the EKS control plane's hostname with numbered placeholders such as `vpc-redacted1`.
Private (RFC 1918) pod, node and service addresses, Kubernetes UIDs and AWS operation IDs are left as written, and nothing else in the logs was changed.
`score_routing.py` reads one of the changed files (`prefix-route-study/identity-start.json`); `score_routing.py` at `03d688e9`, given `prefix-route-study/`, prints `gpu-case/routing-verdict.txt` byte for byte.
`SHA256SUMS` lists every committed file the session wrote, after that change; each cell's own `SHA256SUMS`, written by the study, covers 17 of its files.
This README was added after.

## Outcome

| phase | outcome | why |
|---|---|---|
| Triton against vLLM | **no comparison**: vLLM served 200 of 200 at each concurrency, Triton 0 of 200 | every Triton chat request failed with HTTP 500 in its chat template; round 2 then failed at admission |
| routing, four cells | **P1, P2 and P4 held in both blocks, and P3 in `shared-942`**, the only block it is registered for | the sample gap rule held this time: 106 to 109 samples per cell, the largest gap 7.8s |
| Open WebUI | 23 of 23 checks passed | |

This is one rerun that was not preregistered: section 8 of the plan does not register it, and every cell ran once.
The phases ran triton, routing, owui, not the registered routing, owui, triton.

An earlier attempt the same morning, `eks-session-20261207T233842Z`, bought no GPU: Spot had no g5 capacity (`UnfulfillableCapacity`) and no node joined.
Its teardown left the session's own GPU deadline schedule behind, which was removed by hand and is fixed by #846.

## Routing

From `gpu-case/routing-verdict.txt`.
Its first line, and the copies in `gpu-case/verdict.txt`, `gpu-case/run.log` and `session.log`, read "P1 to P4 held in both blocks"; P3 is judged in `shared-942` only, and a separate change corrects that line in `score_routing.py`.
A separate script that shares no code with `score_routing.py` re-derived each cell's hit ratio, full p99, p99 without compulsory misses and goodput, 16 figures, from `raw.jsonl`, the traces and the engine scrapes, and all matched; that script is not in the repository.

| prediction | `shared-941` | `shared-942` |
|---|---|---|
| P1 hit ratio H, PrefixAffinity against LeastQueue | PASS 0.8201 against 0.5589 | PASS 0.8191 against 0.5310 |
| P2 TTFT p99 without compulsory misses | PASS 749.7 against 2012.6 ms | PASS 1114.3 against 1996.2 ms |
| P3 tail set by cold misses (registered for `shared-942` only) | | PASS 5 of 5 in both arms |
| P4 goodput, TTFT at most 2000 ms | PASS 0.809 against 0.796 req/s | PASS 0.789 against 0.779 req/s |
| P5 full p99, reported and not judged | lower: 1384.4 against 2058.5 ms | not lower: 3165.0 against 3142.6 ms |

Every one of the 1,934 requests succeeded.
Several printed figures equal the 2026-12-06 run's (both PrefixAffinity hit ratios, `shared-942-LeastQueue`'s, and three of the four goodputs).
The rows behind them are this session's: their send times run from 02:51 to 03:44 UTC on 2026-12-08.
The PrefixAffinity hit ratios repeat exactly, 3,141,200 of 3,830,383 and 3,118,112 of 3,806,677 hit tokens in both runs, read from each cell's engine scrapes.
Both runs replay the same traces, and under PrefixAffinity none of the 77 prefix groups per block was routed to more than one backend in either run (`routedBackend` in `raw.jsonl`), so each group's requests met the same engine's cache in both runs, whichever engine that was, and the engines' hit counters, summed over both engines, agree to the token; that placement is consistent with the match but was not shown to be its only cause.
`shared-942-LeastQueue`'s does not repeat exactly: 2,021,296 hit tokens against 2,021,280 on 2026-12-06, which both print as 0.5310.
LeastQueue takes ties in turn (`internal/gateway/routing.go`, `leastLoaded`), so a route depends on the order of decisions and the loads they see, not on chance, and the two runs routed nearly alike.
The goodput is a count of requests within 2000 ms over the trace's scheduled span, which is the same in both runs, so an equal count gives an equal figure.

`prefix-route-study/verdict.txt` says "inconclusive" because it is the full study's scorer, which expects cells this case does not run (RoundRobin, `shared-943`, `control-944`); the case is judged by `gpu-case/routing-verdict.txt`.

## Triton against vLLM

| round 1 | concurrency 1 | concurrency 4 | concurrency 16 |
|---|---|---|---|
| vLLM completed, TTFT p50 / p99 ms | 200, 153.0 / 154.8 | 200, 250.1 / 326.4 | 200, 275.9 / 1969.5 |
| Triton completed | 0 of 200 | 0 of 200 | 0 of 200 |

- Triton failed every request with HTTP 500: `round1-triton.log` line 355, `TypeError: can only concatenate str (not "list") to str` in the Qwen chat template.
  `vllm bench serve --backend openai-chat` sends the message content as a list of text parts, and Triton 26.10's frontend hands that list to the template.
  The same image, on a CPU and with the tokenizer only, renders string content and raises the same error on list content; that check is reported in #850 and is not in this directory.
- The phase kept the three Triton result files although nothing completed, so their latencies read as zero; nothing here is a Triton measurement.
- Round 2 swapped the nodes and created vLLM on the node round 1's Triton still held; the kubelet failed it at admission (`UnexpectedAdmissionError`, requested 1, available 0), saved in `gpu-case/triton/round2-vllm-failed/`.
- Addressed in #847, which removes both engines before each round, and #850, which benchmarks both servers on `/v1/completions` and stops on a result short of every request.
  Neither has been run on a GPU.

## Measurement notes

- The memory figures are each engine container's cgroup memory, not GPU memory.
- The image bytes are the kubelet's uncompressed size, and the ready seconds include the image pull.

## Teardown and cost

The destroy started at 03:59:11 UTC; at 04:11:04 every residue query was answered with none of the session's resources, the lease was removed and the kill switch disarmed (`session.log`).
Cost is an estimate until Cost Explorer reports the day: about $2.4 or less for the cards, about $0.6 to $0.8 for the cluster, and about $0.35 for the earlier attempt.
NAT data and other charges are not estimated.
