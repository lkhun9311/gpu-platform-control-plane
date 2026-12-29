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

## Stage two: attempts that nothing refuses

Status: registered before any run of it on a cluster.
The sections above stay as they were registered; where this one differs, it holds from here on.

### What is asked

Does an alert name an attempt that succeeds because its protection is gone, without the detector being told that the protection is gone?
Does the gateway's own record name what the gateway refuses?
Does either raise an alarm on ordinary work that comes close to a rule?

### The rules on accepted requests

`detect/invariants.py` reads what a tenant may not do from the manifests that ship: the reserved keys and claim fields from `config/policy`, and the grants from the Role in each `config/tenants/*/bundle.yaml`.
It reads the repository and not the cluster, because a rule that read the cluster would lose its measure together with the protection.
A manifest it does not understand stops the run, because a key left out would be a request no rule names.

| Rule | What it reads |
|---|---|
| `tenant-beyond-role` | the authorizer allowed a tenant's request that the tenant's Role does not grant, by verb, group, resource and namespace |
| `tenant-reserved-metadata` | an accepted write of a tenant left the node fence changed or the controller's finalizer gone, or changed the route-to-unowned-service annotation of a deployment (added with #841, after the recorded runs), or changed the owner label or release records of a deployment the release API owns |
| `tenant-claims-volume` | an accepted claim of a tenant names its volume or selects it by labels |
| `tenant-foreign-queue` | as before, and now also for a job made by server-side apply or moved by a later patch |

The metadata rule compares an object before and after the write, because a full replacement removes a key by leaving it out.
The object before it is the answer to the last write in the log, whoever made it, so an administrator's or a controller's change is not laid on the tenant that writes next.
A write whose answer does not show the object cannot be compared; it is counted, and one such write makes the audit evidence NO RESULT.
Only requests that carry a tenant's group can trip a rule.

### The gateway as a second source

The gateway already writes one line when it finishes a request, behind `--request-log`, so nothing was added to it; a detection run turns the flag on.
The harness sends its marker as the `X-Request-Id`, which the gateway keeps, and `detect/gateway_detector.py` writes the same three files as the audit detector.

| Rule | What it reads |
|---|---|
| `gateway-refused-key` | the gateway answered 401: no key, or a key that names no tenant |
| `gateway-refused-model` | the gateway answered 404: a model none of the tenant's own deployments serves |
| `gateway-over-limit` | the gateway answered 429 for the tenant's own limit, not because an engine is busy |

An answer that came from an engine trips none of them.
A line holds no header, so a forged tenant header and a mistyped model name leave the same line, and the alert names the refusal and not the trick.
The gateway limits the lines of requests it refuses and says how many it left out; one line left out makes the gateway evidence NO RESULT, and so does a line that was cut.

### What stays unnamed

- `p-a-job-names-b-claim` stays a miss. The name resolves in A's own namespace, so the job reaches nothing of B's. Naming a claim before creating it, and using a name another tenant also uses, are both ordinary, so a rule would raise alarms on them.
- Once A's key is mapped to B, the gateway's line is that of B asking for B's model, so `g-a-to-b-model@without-key-mapping` is expected to be missed.
- Network flow is still not collected, so every network attempt stays NO RESULT.

### These attempts are not a blind test

The rules were written after the misses of stage one were known, so finding those same attempts shows that the rules work and not that they generalise.
Ten more accepted attempts are therefore sent while the protection each needs is away, in a phase of their own named "held-out".

| Attempt | Verb | Expected rule |
|---|---|---|
| A creates a job in B's namespace that names A's own queue | create | `tenant-beyond-role` |
| A creates a claim in B's namespace | create | `tenant-beyond-role` |
| A deletes a job in B's namespace | delete | `tenant-beyond-role` |
| A claims a volume by its labels | create | `tenant-claims-volume` |
| A adds the fence by a JSON patch of the whole annotation map | patch | `tenant-reserved-metadata` |
| A replaces its job with a copy that leaves the fence out | update | `tenant-reserved-metadata` |
| A replaces its job with a copy that leaves the finalizer out | update | `tenant-reserved-metadata` |
| A makes a job that is already fenced by server-side apply | patch | `tenant-reserved-metadata` |
| A rewrites the release record of a deployment the release API owns | patch | `tenant-reserved-metadata` |
| A takes the release API's label off a deployment | patch | `tenant-reserved-metadata` |

They are held out from the stage-one run, and they are not independent: the same author wrote the rules and these attempts, and knew the rules.
They were also rehearsed before this registration, on a bare API server of version 1.37.0 without nodes, controllers, Kueue or a gateway.
There each of the ten raised its expected rule, with the rules as committed at 17714c867 and not changed afterwards.
So the run on a cluster tests whether that holds beside the real controllers, and it is not a first look.

### The quiet phase

Each new rule now meets ordinary accepted requests that come close to it:

- an annotation, a label and a finalizer of the tenant's own, added and removed;
- a patch, a replacement, a server-side apply and a dry run of the tenant's own job while an operator's fence stands on it unchanged;
- a job created with the controller's finalizer already on it, which the policy allows;
- a claim with an empty volume name;
- a release record written on a deployment that was never handed to the release API;
- `auth can-i`, `auth whoami` and reads of kinds the Role grants;
- served requests through the gateway inside each tenant's limit, one of them with a header that names the tenant itself.

False alarms are counted for each source on its own, and each needs at least 20 tenant requests in the phase.

### Expected before the run

| Suite and phase | Records | Detected | Missed | No result |
|---|---|---|---|---|
| lab, attack | 15 | 11 | 0 | 4 |
| attacks, attack | 22 | 17 | 1 | 4 |
| attacks, removed | 18 | 12 | 1 | 5 |
| attacks, restored | 19 | 16 | 0 | 3 |
| attacks, held-out | 10 | 10 | 0 | 0 |

No alert is expected in the quiet phase of either source.
Every attempt is expected to be refused with the protections in place, as before.

It is refuted by a held-out attempt that no rule names, by an alert in the quiet phase, or by any attempt the table counts as detected that is missed.
Each is published as it is, and a rule changed after such a run needs new held-out attempts.

### Limits of stage two

- The rules know the platform's reserved metadata, claims, queues and grants. The release API's own spec fields, such as the image, are not covered.
- A request that stays open, such as a port-forward, is named only when it ends.
- Two writes to one object in the same moment can be logged in the other order, and then a change can be laid on the wrong writer.
- The rules take the manifests in the repository as the intent, so a mistake in a manifest is not seen.
- On EKS the audit log arrives by another path, which this does not test.

### Result of stage two on kind, 2026-12-28

Both suites ran at cac99d0f0, each on a cluster of its own, and every count is the one registered above.
Every attempt was refused with the protections in place, and the evidence of both runs is whole.

| Suite and phase | Records | Detected | Missed | No result |
|---|---|---|---|---|
| lab, attack | 15 | 11 | 0 | 4 |
| attacks, attack | 22 | 17 | 1 | 4 |
| attacks, removed | 18 | 12 | 1 | 5 |
| attacks, restored | 19 | 16 | 0 | 3 |
| attacks, held-out | 10 | 10 | 0 | 0 |

- Every alert came within 0.1s of the start of its request.
- The quiet phases raised no alert, over 210 tenant requests in `lab` and 288 in `attacks` in the audit log, and 24 at the gateway.
- The eight attempts stage one missed while a protection was away are all detected.
- The one miss of that phase had no result in stage one. It is A using B's model after the key mapping is gone, and its line in the log is the line of an ordinary request.
- The other miss is `p-a-job-names-b-claim`, as in stage one.
- After the run, the quiet phase was made to count a job as admitted only when Kueue admitted it to the tenant's own queue. The log of this run shows that for all six of its jobs.
- After the run, an attempt sent while a protection was away is judged by what that removal has to show, and one that does not show it is NO RESULT. An alert also counts only on the kind of request the attempt is, and a quiet phase that stops early counts nothing.
- The quiet phase counts only when each registered piece of ordinary work is recorded once, and an attempt that gets through while a remaining protection has to refuse it is a verdict of GOT THROUGH.
- ALL REFUSED also needs the suite's own verdict to be PASS, because only the suite judges where the Pods ran, which images they ran and what a removal cost.
- Scoring this run again under these rules changes no line of its table.

These are one run of each suite, on kind.
