# EKS tenant boundary run, 2026-12-11

The session `eks-session-20261211T035818Z` ran the registration in `../../README.md` at `f687769b` (dev after #905), with `dirty_paths` 0 in both run records.
Two t3.large workers, the VPC CNI `v1.22.4-eksbuild.3` enforcing NetworkPolicy in strict mode, Kueue configuration unchanged (`kueue_config_deviation: none`).
No GPU node was bought, so nothing here is a statement about GPU isolation.

## Result

| Part | Result |
|---|---|
| Lab (`check.py`) | 23/23 PASS |
| Strict-mode probes | all four as registered, in both the lab and the attacks: the control and the bare Pod's own loopback answer, ingress to and egress from the bare Pod time out |
| Attack phase, every protection in place | 37/37 records pass: 21 cross-tenant or unauthenticated attempts refused (another tenant's model, Pods, Service, queue, claim and namespace, forged tenant headers, missing or unknown key, policy retarget, reserved metadata), and 16 controls and enforcement checks (own model, queue and claim served, rate limit at 5, quota borrowed and reclaimed, the admin fence allowed) |
| Restores | 31/31 |
| Removals | 17/21 removal checks pass: 13 show the check failing once its protection is removed, and 4 record the check still holding because another protection covers it, as registered; 4 network removal checks fail |
| Impact and context records | 3/3 |
| Overall (`attacks_check.py`) | FAIL: 88 of 92 records pass |

The four failing records are network removals:

- `n-attacker-to-b-engine-pod@without-a-egress`: inconclusive, because the witness control did not get through after the removal within the 180s bound.
- `n-attacker-to-b-engine-pod@without-both` and `n-attacker-to-a-engine-pod@without-both`: the probe timed out after both policies were removed.
- `n-attacker-to-b-engine-svc@without-both`: the probe failed name resolution (`bad address`), so it never reached the Service.

The registration states this case in advance: a removal that stays blocked under strict mode is what the VPC CNI did, not a boundary failure, and the run is then not "92/92".
The two timeouts fit that case; the name-resolution failure and the inconclusive one-sided removal are not explained by this run.
So the run shows every protection holding on EKS, and does not show that each network policy is necessary on its own there; the kind run (`../../2026-12-04-attacks/`) shows the latter under Calico.

## What is here

- `lab/` and `attacks/`: the scorer inputs and verdicts as the session wrote them, re-scored from this copy with identical output.
- `vpc-cni-addon.json`, `strict-plan-changes.txt`: the add-on answer and the strict-mode plan summary.
- The e2e harness record of the same session is `hack/e2e-kind/runs/20261211T041618Z/` (scored PASS).

The account id, the EKS API endpoint's cluster-specific part, the VPC, subnet, instance and network interface ids and the home path are replaced by placeholders, consistently in every copy, and the re-score is unchanged.
The session's own scan found no public IPv4 address under `boundary/` and removed `DO-NOT-ARCHIVE`.
The session tore everything down; its residue queries found nothing.
