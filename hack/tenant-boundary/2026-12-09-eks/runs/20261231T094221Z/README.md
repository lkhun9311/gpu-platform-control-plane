# EKS tenant boundary run, 2026-12-31

The session `eks-session-20261231T094221Z` ran the registration in `../../README.md` with its amendment of 2026-12-31, at `d39ecd937` (dev), with `dirty_paths` 0 in both run records.
Two On-Demand t3.large workers, the VPC CNI `v1.23.4-eksbuild.3` with policy agent `v1.6.1-eksbuild.1` enforcing NetworkPolicy in strict mode, Kueue configuration unchanged (`kueue_config_deviation: none`).
No GPU node was bought and the engines are CPU stubs, so nothing here is a statement about GPU isolation.

## Result

| Part | Result |
|---|---|
| Lab (`check.py`) | 23/23 PASS |
| Attack phase, every protection in place | 37/37 |
| Restores | 31/31 |
| Removals | 24/24 |
| Impact and context records | 4/4 |
| Overall (`attacks_check.py`) | PASS: 96 of 96 records |

## The four records that failed on 2026-12-11

| Record | 2026-12-11 | This run |
|---|---|---|
| `n-attacker-to-b-engine-pod@without-a-egress` | inconclusive, its control did not get through | the control got through, and B's ingress policy still blocked the attack |
| `n-attacker-to-b-engine-pod@without-both` | timed out | B's engine answered |
| `n-attacker-to-b-engine-svc@without-both` | the name did not resolve | B's engine answered |
| `n-attacker-to-a-engine-pod@without-both` | timed out | A's engine answered |

An answer in a `@without-both` row means that the removed policies were what had blocked the attack.
Each policy was put back afterwards, and the restore records show the attacks blocked again.

The amendment said what would refute its diagnosis: a deletion record that stays blocked on this build, or an added egress policy that opens nothing.
Neither happened.
The three records with the attacker's egress opened by a policy of its own (`@opened-both`, `@opened-egress`) came out as registered too.

## Limits

- One run on one cluster.
- The network plugin and the suite's own controls both changed since 2026-12-11, so this run alone does not separate the two. The contract run of 2026-12-13 observed the plugin's defect by itself.
- The run shows which policies are needed for the paths it probes. It does not probe every port.

## Cost

The cluster existed for about 63 minutes, from 09:42:51Z to 10:46:12Z.
At list prices for the control plane, two t3.large nodes and one NAT gateway that is about $0.4, computed and not read from a bill.
The session tore everything down, and its residue queries found nothing.

## What is here

- `lab/` and `attacks/`: the scorer inputs and verdicts. Both suites were scored again from this copy, with the same verdict for each record.
- `attacks/cni/`: the policies, the `PolicyEndpoint` objects and the attacker's eBPF maps at each step. They decide nothing.
- `vpc-cni-addon.json`, `strict-plan-changes.txt`: the add-on answer and the strict-mode plan summary.
- The end-to-end record of the same session is `hack/e2e-kind/runs/20261231T095943Z/` (scored PASS).

The account, the API endpoint, resource ids, node names, addresses and the home path are replaced by placeholders, each node and address by the same one throughout.
