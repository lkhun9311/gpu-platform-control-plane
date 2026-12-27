Verdict: **INCOMPLETE**

| | fix | revert |
|---|---|---|
| repetitions valid / run | 1 / 1 | 1 / 2 |
| **made progress on the readmitted slice while quota was short** | 1 of 1 | 0 of 1 |
| unsuspended while quota was short | 1 of 1 | 0 of 1 |
| a scale-up probe was pending in that time | 1 of 1 | 1 of 1 |
| scaled to three computing workers after the quota was freed | 1 of 1 | 1 of 1 |
| ended with the right answer | 1 of 1 | 1 of 1 |
| never above nominal quota | 1 of 1 | 1 of 1 |
| nothing left behind | 1 of 1 | 1 of 1 |
| eviction to readmission, s | 36.3 (36.3 to 36.3, n=1) | 33.9 (33.9 to 33.9, n=1) |
| readmission to unsuspended, s | 0.1 (0.1 to 0.1, n=1) | 301.5 (301.5 to 301.5, n=1) |
| eviction to first new progress, s | 218.9 (218.9 to 218.9, n=1) | 360.9 (360.9 to 360.9, n=1) |
| readmission to first new progress, s | 182.6 (182.6 to 182.6, n=1) | 326.9 (326.9 to 326.9, n=1) |
| readmission to the driver's start, s | 178.7 (178.7 to 178.7, n=1) | 323.4 (323.4 to 323.4, n=1) |
| running workers the autoscaler removed before that | 2 (2 to 2, n=1) | 0 (0 to 0, n=1) |
| old Ray Pods still there after their quota was given away, s | 31.5 (31.5 to 31.5, n=1) | 30.8 (30.8 to 30.8, n=1) |
| quota held by a suspended RayJob, s | 0.1 (0.1 to 0.1, n=1) | 300.4 (300.4 to 300.4, n=1) |
| tasks finished while quota was short | 29 (29 to 29, n=1) | 0 (0 to 0, n=1) |
| quota freed to a 3-worker slice admitted, s | 84.4 (84.4 to 84.4, n=1) | 1.0 (1.0 to 1.0, n=1) |
| quota freed to three workers computing, s | 98.1 (98.1 to 98.1, n=1) | 249.1 (249.1 to 249.1, n=1) |
| tasks already done when the driver restarted | 44 (44 to 44, n=1) | 41 (41 to 41, n=1) |
| tasks recorded twice | 0 (0 to 0, n=1) | 0 (0 to 0, n=1) |
| highest CPU held by workloads, m | 4100 (4100 to 4100, n=1) | 4100 (4100 to 4100, n=1) |
| highest CPU reserved in the ClusterQueue status, m | 4100 (4100 to 4100, n=1) | 4100 (4100 to 4100, n=1) |
| highest CPU requested by bound Pods, m | 5100 (5100 to 5100, n=1) | 5100 (5100 to 5100, n=1) |

Median (lowest to highest). Each repetition is in `result.json`.
- revert-2 is invalid: not every watch started; the sequence stopped after nothing.
