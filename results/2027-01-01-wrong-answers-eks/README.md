# A rollout that every readiness check accepts and that serves the wrong model, on EKS with two A10Gs, 2027-01-01

**Readiness and a canary on the error rate accepted the rollout in six of six cells while 480 of 480 answers came from the wrong model.**
**The per-replica check refused it within 0.3 s of Ready, and a release step that acts on the check ended the wrong answers within 2.6 s with no failed request.**

All seven predictions of [the registration](../../docs/superpowers/specs/2026-12-27-wrong-answers-registration.md) held in three repetitions, 24 cells in all.
It is the seventh attempt; the registration says what ended the six before it, and no cell of those is counted here.

## Setting

| Part | Value |
|---|---|
| Commit | `5a0b79aa0` |
| Cluster | EKS, two On-Demand `g5.xlarge` with one A10G each |
| Engine | vLLM 0.27.1, one replica, released as a surge |
| Right and wrong model | Qwen2.5-1.5B-Instruct and Qwen2.5-0.5B-Instruct at pinned commits, told apart by their answers to fixed prompts |
| Load | 4 requests a second through the gateway, for 120 s from Ready |
| Fault | the replica of the other model is taken out of its ReplicaSet by hand and stays behind the Service |

## Four judges of the same fault

Each judge watched and nobody acted.
Wrong answers are those to requests sent before the judge refused the rollout.

| Judge | Verdict in the six cells | Time after Ready | Wrong answers by then |
|---|---|---|---|
| readiness | accepted | 0 s | 480 of 480, until the cell ended |
| canary, at most 1% errors in 100 requests | accepted | 24.9 to 25.0 s | 480 of 480, until the cell ended |
| golden prompts, one a second | refused | 1.1 to 2.1 s | 5 to 9 |
| per-replica check | refused | 0.0 to 0.3 s | 0 or 1 |

- Three of the six cells are a release and three are a rollback, so a rollback with a wrong replica was reported as recovered as well.
- The golden prompts found the fault about 2 s later than the check and need no access to the cluster.
  What the check adds is the name of the wrong replica.
- An error rate could not have found this fault, because both models answer without errors.
  That it accepted is a control and no finding.

## Acting on the check

The release step took the named replica out of the Service and left it running for a diagnosis.
Times are from Ready.

| Cell | Removed | Last wrong answer | Right again | Wrong of 240 | Failed |
|---|---|---|---|---|---|
| release 1 | 0.5 s | 2.6 s | 6.1 s | 8 | 0 |
| release 2 | 0.6 s | 0.5 s | 6.1 s | 2 | 0 |
| release 3 | 0.5 s | 2.6 s | 6.2 s | 8 | 0 |
| rollback 1 | 0.5 s | 2.0 s | 6.3 s | 8 | 0 |
| rollback 2 | 0.5 s | 0.6 s | 6.3 s | 2 | 0 |
| rollback 3 | 0.5 s | 0.4 s | 6.1 s | 2 | 0 |

The service counts as right again once the clients' answers are right and the check says `READY`.

## The controls

- In six clean cells the check said `READY` 1.1 to 1.3 s after the wrong replica was gone, and none of 1,080 answers was wrong.
- A release whose engine could not start was accepted by neither readiness nor the check in three cells, and the old replica answered all 2,880 requests.
  The golden prompts accepted that release after 19.2 s, because the old replica gave the right answers they look for.
- When the wrong replica was ended under eight open streams, 7, 4 and 4 of them were cut, and none was continued by the other model.

## Limits

- The fault was made by hand. The study does not say how often a rollout leaves such a replica.
- All answers were wrong because the gateway reuses the connections it opened before the release; another share is possible with other traffic.
- The gateway ran with `--retire-left-endpoints`, which is off by default, and without it a removal may not end the wrong answers.
- The check reads which model the engine was told to load. Weights were hashed once before the first cell.
- Wrong answers are ended and not prevented.
- One replica, one tenant, two small models and a light load, so the times are a size and no distribution.

## Cost

The two GPU nodes ran for 78 and 77 minutes, which is $3.19 at the list price of $1.237 an hour.
The control plane and the CPU nodes come to about $0.83 for 2.3 hours.
Both are computed and not read from a bill, and they leave out the NAT gateway's traffic, for which the registration allowed $3.01, and the volumes.
The session's own queries after the destroy found nothing of its own left that charges.

## Evidence

| File | What it is |
|---|---|
| [run/verdict.txt](run/verdict.txt) | the scorer's verdict for each cell and prediction |
| `run/cells.tar.xz` | the raw files of the 24 cells |
| [run/files-wrong.json](run/files-wrong.json), [run/files-wrong-cal.json](run/files-wrong-cal.json) | the digests of the files each engine loaded |
| [session.log](session.log) | the session from the first resource to the end of the destroy |
| `SHA256SUMS` | the digests of the committed files |

The committed copy can be scored again: unpack `run/cells.tar.xz` inside `run/` and run `python3 hack/wrong-answers/score.py study results/2027-01-01-wrong-answers-eks/run`.
