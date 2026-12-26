Verdict: **MATTERS**

| | fix | revert |
|---|---|---|
| repetitions valid / run | 5 / 5 | 5 / 5 |
| **made progress on the readmitted slice while quota was short** | 5 of 5 | 0 of 5 |
| unsuspended while quota was short | 5 of 5 | 0 of 5 |
| a scale-up probe was pending in that time | 5 of 5 | 5 of 5 |
| scaled to three computing workers after the quota was freed | 5 of 5 | 5 of 5 |
| ended with the right answer | 5 of 5 | 5 of 5 |
| never above nominal quota | 5 of 5 | 5 of 5 |
| nothing left behind | 5 of 5 | 5 of 5 |
| eviction to readmission, s | 34.6 (33.7 to 34.7, n=5) | 34.5 (33.7 to 34.8, n=5) |
| readmission to unsuspended, s | 0.0 (0.0 to 0.1, n=5) | 301.4 (301.3 to 301.7, n=5) |
| eviction to first new progress, s | 208.9 (208.2 to 212.1, n=5) | 362.1 (359.6 to 375.4, n=5) |
| readmission to first new progress, s | 174.4 (174.1 to 177.4, n=5) | 327.4 (325.4 to 340.9, n=5) |
| readmission to the driver's start, s | 170.9 (170.6 to 173.8, n=5) | 323.4 (321.9 to 337.2, n=5) |
| running workers the autoscaler removed before that | 2 (2 to 2, n=5) | 0 (0 to 0, n=5) |
| old Ray Pods still there after their quota was given away, s | 30.5 (30.3 to 30.6, n=5) | 30.6 (30.4 to 31.0, n=5) |
| quota held by a suspended RayJob, s | 0.0 (0.0 to 0.1, n=5) | 300.4 (300.2 to 300.6, n=5) |
| tasks finished while quota was short | 36 (34 to 37, n=5) | 0 (0 to 0, n=5) |
| quota freed to a 3-worker slice admitted, s | 40.8 (35.9 to 53.0, n=5) | 1.0 (1.0 to 1.0, n=5) |
| quota freed to three workers computing, s | 52.3 (47.2 to 64.3, n=5) | 203.6 (197.8 to 229.8, n=5) |
| tasks already done when the driver restarted | 46 (43 to 48, n=5) | 47 (43 to 48, n=5) |
| tasks recorded twice | 0 (0 to 0, n=5) | 0 (0 to 0, n=5) |
| highest CPU held by workloads, m | 4100 (4100 to 4100, n=5) | 4100 (4100 to 4100, n=5) |
| highest CPU reserved in the ClusterQueue status, m | 4100 (4100 to 4100, n=5) | 4100 (4100 to 4100, n=5) |
| highest CPU requested by bound Pods, m | 5100 (5100 to 5100, n=5) | 5100 (5100 to 6000, n=5) |

Median (lowest to highest). Each repetition is in `result.json`.
