# What stops the gateway replica's memory restart: gwmem-run-1

Study `gateway-replica-memory-2026-12-30` for issue #1154, run on 2026-12-30 from 08:57 UTC by `hack/gateway-ha/replica-memory-kind.sh`.
It ran on a local kind cluster with a CPU stub as the engine; no EKS cluster and no GPU took part.
`manifest.json` records the commit, 0 uncommitted files, the rates and each arm's settings.

## Result

Every ramp offers 603,000 requests with a short body, from 800 to 5000 requests per second in steps of 30 s, to one replica with 256Mi unless the row says otherwise.
Each arm changes one setting and ran three times on a fresh Pod.

| Change to the manifest | Ramps with an OOM restart | Restarts a ramp | Most requests held at once | Completed | Refused by the bound | Failed |
|---|---|---|---|---|---|---|
| nothing changed | 3 of 3 | 3 to 4 | 1,718 to 2,082 | 203,481 to 236,024 | 0 | 366,976 to 399,519 |
| memory limit 512Mi | 3 of 3 | 3 | 3,414 to 4,769 | 218,605 to 246,070 | 0 | 356,930 to 384,395 |
| CPU limit 1000m | 3 of 3 | 3 to 4 | 2,056 to 3,134 | 99,425 to 382,755 | 0 | 220,245 to 503,575 |
| GOMEMLIMIT 192MiB | 3 of 3 | 3 to 4 | 2,601 to 3,297 | 127,213 to 206,593 | 0 | 396,407 to 475,787 |
| `--replica-max-requests=1024` | 0 of 3 | 0 | 1,024 | 322,206 to 427,953 | 175,047 to 280,794 | 0 |

Only the bound stopped the restart.
Twice the memory, twice the CPU and a `GOMEMLIMIT` each still ended in an OOM kill in all three ramps, because the number of held requests kept growing.
With the bound every request over it got a 503 and no request failed in another way.
It also completed more requests than today's settings in every ramp.

## What it does not show

- The bound leaves little room: the container's `memory.peak` reached the 256Mi limit in every bounded ramp too, with no OOM kill.
- The bodies were short.
  A replica that holds 1024 bodies of 1 MB needs far more than 256Mi, so this number does not fit large prompts.
- Under overload the latency objective was missed with the bound as well; the highest rate that met it was 800, 2000 and 2000 requests per second, against 2000 in each ramp of today's settings.
- One machine, one tenant, three repetitions an arm.

## Files

`replica-memory-score.txt` and `replica-memory-score.json` are the scorer's output on the run as it was written.
The scorer was made stricter after the run, and the run was scored again: every step must hold each of its requests once, each arm must carry the settings and the step length `manifest.json` registers, no two repetitions may be one Pod, and a container that is dead at the end counts as stopped.
All five verdicts stayed the same.
The per-request rows are left out because of their size, 289 MB compressed, so the score cannot be recomputed from this folder alone; `ROWS.sha256` holds their checksums.
Before the files were committed the cluster's private addresses and the home directory were replaced with placeholders, and `SHA256SUMS` describes the committed bytes.
