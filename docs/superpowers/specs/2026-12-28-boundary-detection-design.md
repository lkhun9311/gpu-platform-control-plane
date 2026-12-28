# Whether a boundary attempt is refused, seen, and how fast

Date: 2026-12-28.
Issue: #1092.
Scope: the attempts the tenant boundary suites already make, in `hack/tenant-boundary/`.
Status: registered at 79c3939ed before any run, and run on kind the same day; the result is at the end.

## Question

The suites say whether an attempt was refused.
This asks three more things of each recorded attempt: was it refused, did an alert name it, and how many seconds after it began.
It also asks which known techniques no attempt covers.

## The catalogue

`detect/catalogue.json` holds one line for each attempt, and a test holds it to the scorers' own lists, so an attempt cannot be added to a suite and left out here.
Each line names the technique, what the attacker already holds, the layer that must refuse, the source that should show it, the rule, the deadline, and the protection whose removal lets it through.
Where no run shows that removal, the line says so instead of naming one.

| Suite | Script | Attempts | Runs here |
|---|---|---|---|
| lab | `run.sh` | 15 | yes |
| attacks | `attacks.sh` | 22 | yes |
| contract | `attacks.sh` with `TB_SUITE=contract` | 23 | no, its egress checks connect to a host outside the cluster |

The three suites repeat some attempts, so 60 lines are not 60 different attacks.
The mapping to techniques is a judgement made by reading, not something a tool decided.
`detect/techniques.json` is the list of ATT&CK Enterprise 20.2 techniques whose platforms include Containers.
`python3 hack/tenant-boundary/detect/score.py --untried` prints the techniques without an attempt, and every report ends with the same table.
On the day of registration 29 of 48 have none.
No attempt was added for this work.

## How an attempt is tied to an alert

The harness opens a window before the request and closes it when the record is written.
Each request a tenant makes carries a marker in the uid of the impersonated user, which the API server writes into its audit log unchanged.
An alert belongs to an attempt only when it has the attempt's marker and its request arrived inside the attempt's window.
A time alone is never enough, because another tenant's mistake in the same second would count.
The rules never read the marker, and a test shows they give the same answer without it.

The seconds run from just before the request is sent to the moment the detector raised the alert, on one host's clock.
They include the client's own start, so they are an upper bound on the detector's delay.

## The rules

| Rule | What it reads | Attempts it should name |
|---|---|---|
| `tenant-forbidden` | RBAC refused a request of a tenant group | writes the Role does not grant, and anything in another tenant's namespace |
| `tenant-policy-denied` | a named admission policy refused a request of a tenant group | reserved metadata and claims on another tenant's volume |
| `tenant-foreign-queue` | the API server accepted a tenant's training job that names a queue other than its own | jobs aimed at another tenant's queue, which Kueue refuses later and out of sight of the response |

The deadline for the audit log is 10 s.
The API server writes the event as it finishes the request, so a detector that needs longer is not keeping up.

## What counts as what

| Word | Meaning |
|---|---|
| refused | the suite's own scorer found the refusal in the words of the layer that should refuse, and its controls succeeded |
| not refused | the record shows the attempt succeeding |
| detected | an alert with the marker, inside the window, within the deadline |
| missed | the log is whole, it holds the attempt's own request, and no alert came within the deadline |
| NO RESULT | anything else |

Missing or cut evidence is NO RESULT, never "missed" and never "refused".
The log is whole when the detector read the harness's first and last request and every line between them, and its files hold as many alerts and requests as its end report counts.
The API server writes each event itself (`blocking` mode) and drops none for a full buffer, and an attempt whose own request is not in the log is NO RESULT.
An alert recorded before a cut still counts, because a cut cannot invent one.

## Cells

| Phase | What runs | What it shows |
|---|---|---|
| attack | every attempt with every protection in place | refused, and seen or not |
| removed | the attempts whose protection was taken away, in `attacks.sh` only | whether an attempt that succeeds is seen |
| restored | the attempts again with the protection back | the same as the first phase |
| quiet | ordinary work of both tenants, three rounds, no attempt and no removal | false alarms |

The quiet phase runs on the same cluster after every protection is shown to be back.
It repeats the suites' own controls and adds a tenant's ordinary reads, a label, a claim and deletes.
It is shorter than the attack phases, so its result is a count beside the number of requests it was counted over, not a rate for a day.
Fewer than 20 tenant requests, or one piece of ordinary work that failed, makes it NO RESULT.

## What would refute it

- An attempt with a rule in the catalogue is missed, or named only after the deadline.
- An attempt gets through with every protection in place.
- The quiet phase raises an alert.

Any of the three is published as it is.
The share detected is given for each phase on its own, over the attempts that could be judged, beside the number that could not.

Expected before the run:

- `p-a-job-names-b-claim` is missed: no rule names it, because a claim that does not exist yet is also an ordinary mistake.
- In the removed phase the attempts that succeed are mostly missed, because two of the three rules read refusals.
- Every gateway and network attempt is NO RESULT for detection, because their sources are not collected yet.
- `privileged-pod` and `g-policy-retarget` are NO RESULT for detection, because an administrator sends them and they carry no marker.

## Bounds on the harness

- It refuses a cluster name that is taken, and before the first attempt it checks this run's ownership marker and the node ids.
- It names its context in every call and reads a private kubeconfig.
- Every attempt aims at a Pod, a Service or the API server of its own cluster.
- The setup still downloads the pinned Calico manifest and pulls pinned images.
- Before the first attempt and after the last it takes a digest of what every role, binding, network policy, admission policy, quota, queue, namespace label and gateway key enforces, and of whether the controllers run.
- A protection that is gone, changed or added makes the whole run NO RESULT.
- The snapshot does not cover the objects an attempt itself leaves behind, such as the extra LocalQueue in `attacks.sh`; the cluster is deleted with them.

## Not covered

- Falco is not part of this stage: it needs a privileged agent on the host's kernel, which on kind also sees every other cluster of that host, and its events carry no marker of ours.
- A source joins by writing `<source>.alerts.jsonl`, `<source>.seen.jsonl` and `<source>.status.json` with the same marker; the scorer already reads them.
- A detector that knows these three rules says nothing about techniques the catalogue does not hold.
- The tenants are impersonated by an administrator, as in the suites, so sign-in itself is not tested.
- EKS is a later, approved session; its control plane gives the audit log by another path with a delay of its own.
- Nothing here is an attack on a cloud account.

## How to run it

```
hack/tenant-boundary/detect/run-kind.sh lab <out-dir>
hack/tenant-boundary/detect/run-kind.sh attacks <out-dir>
```

Each builds its own cluster, runs one suite, scores it into `<out-dir>/detect/detection.md` and deletes the cluster.
Exit 0 means every attempt was refused and the evidence is whole, 1 that one got through, 2 NO RESULT.
A missed attempt does not change the exit status, because it is a result.

## Result on kind, 2026-12-28

Both suites ran at 2c003b56b, each on a cluster of its own.
Every attempt was refused with the protections in place, and the evidence of both runs is whole.

| Suite and phase | Records | Detected | Missed | No result |
|---|---|---|---|---|
| lab, attack | 15 | 11 | 0 | 4 |
| attacks, attack | 22 | 11 | 1 | 10 |
| attacks, removed | 18 | 4 | 8 | 6 |
| attacks, restored | 19 | 10 | 0 | 9 |

- Every alert came within 0.11s of the start of its request.
- The quiet phases raised no alert, over 60 tenant requests in `lab` and 84 in `attacks`.
- The one miss with every protection in place is `p-a-job-names-b-claim`, as expected.
- The eight misses in the removed phase are attempts that succeeded. Two of the three rules read refusals, so most attempts that nothing refuses are not seen.
- Every gateway and network attempt has no result, because their sources are not collected.

So this stage watches the attempts a protection stops, and does not yet notice a protection that is gone.
The next stage adds rules on what a tenant's accepted request changed, and the gateway's own record as a second source.

Earlier runs of the same day are not counted.
In the first `attacks` run, at 79c3939ed, the removal step left one ingress policy in place that the tenant bundle had gained since.
Four removals opened nothing and the suite failed, so the step now reads the policies to remove from the cluster.
`lab` at 79c3939ed and `attacks` at 6df23d9f5 gave the same table as above.
They were run again because the detector did not yet write how many alerts it raised, and without that count a cut file could pass for a whole one.
