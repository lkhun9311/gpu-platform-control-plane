# Injected GPU faults were detected in under 2 seconds, work moved off the card, and the card came back

![Detect time per fault type, median with min-max](charts/detect-seconds.svg)

## What was asked

When DCGM reports a serious GPU fault (Xid 79 or an ECC double-bit error), does the platform detect it, taint the node and move the training job to a healthy GPU, stay quiet on harmless signals, and return the node to service once the fault clears?

## Setup

- **Where:** one rented g5.2xlarge Spot A10G running kind on EC2, 2026-11-01 (run 3).
- **What was measured:** detect time (fault value in DCGM to the platform seeing it) and end to end time (to the job placed on a healthy device); a recovery check afterwards ran a CUDA job on the cleared card.
- **Bound, registered before the run:** detect no slower than 2.8 s.
- **n:** five repetitions per arm, four arms: Xid 79, ECC double-bit, single-bit ECC (benign), no fault.

## Result

| Arm | Verdict | Valid | Detect, median (min-max) | End to end, median (min-max) |
|---|---|---:|---|---|
| Xid 79 | REACTED | 5 of 5 | 1.634 s (1.213-1.999) | 2.803 s (2.381-3.168) |
| ECC double-bit | REACTED | 5 of 5 | 1.666 s (1.182-1.984) | 2.834 s (2.351-3.153) |
| Single-bit ECC | QUIET | 5 of 5 | - | - |
| No fault | QUIET | 5 of 5 | - | - |

Recovery check: **PASS**. Once the fault cleared, a CUDA vectorAdd job sent through the platform's queue ran on the same A10G and printed `Test PASSED`. The instance cost about $0.60.

## What this does not show

- A real hardware fault: every fault was a value injected into DCGM's cache.
- A healthy GPU target for the moved job: it was placed on a simulated device.
- A recovery time: the recovery check is one observation.
- Run 2 (2026-10-27) reacted the same way but its stale-latched check **failed**, which led to the fix run 3 measured ([index](../INDEX.md)).

## Raw record

[Design and results page, run 3](../../docs/superpowers/specs/2026-10-27-gpu-fault-reaction-design.md#result-2026-11-01-run-3-is-a-result-both-fault-arms-reacted-both-stale-checks-pass-and-the-recovery-check-passes); evidence in `hack/gpu-fault/2026-11-01-run3/`.
