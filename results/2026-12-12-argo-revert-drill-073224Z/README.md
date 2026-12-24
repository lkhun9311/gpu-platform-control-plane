# GitOps promotion and rollback drill on kind

## What was run

- **Script:** `hack/argo-revert-drill.sh` at commit `34f9830d548baee3e2eb5cb826c14a7acdda5fba`, started 20261212T073224Z (UTC); `provenance.txt` lists the tool versions.
- **Cluster:** kind cluster `argo-revert`, one node, `kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0`, capped at 4g.
- **Argo CD:** the argo-cd chart 7.7.0, the version `infra/aws/argo-bootstrap/variables.tf` pins, at its default settings; `argocd-settings.txt` records the controller image and both ConfigMaps.
- **Application:** `config/argocd/gateway.yaml` with only its repoURL changed (`application-diff.txt`), so automated sync, prune and self-heal are the repository's own.
- **Git:** a bare repository on this machine, served by `git daemon` from a container on the kind network (`quay.io/argoproj/argocd:v2.13.0@sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909`), which Argo CD reached at `git://<container address>/drill.git`; `drill-repo.bundle` holds its four commits and `git-log.txt` what each pins.
- **Images:** X built from `Dockerfile.gateway` at the commit above, Y is X plus one label; both pushed to a `registry:3` container and pulled onto the node before the drill (`images.tsv`).
- **Refresh:** REFRESH=annotate; with poll the Application found each commit by Argo CD's own periodic refresh, with annotate a refresh was requested right after each push.

## Steps

| Step | Commit | Pinned in git | Application revision | Sync, health | Running digest | Smoke: readyz, chat | Seen, synced, converged (s) | Clock from |
|---|---|---|---|---|---|---|---|---|
| A | `47e104368098` | `sha256:4dfeb8e59bd8` | `47e104368098` | Synced, Healthy | `sha256:4dfeb8e59bd8` | 200, 401 (challenge yes) | 1.067, 3.196, 14.933 | application-created |
| B | `9d12842b7a8e` | `sha256:5a2eec4dd64f` | `9d12842b7a8e` | Synced, Healthy | `sha256:5a2eec4dd64f` | 200, 401 (challenge yes) | 1.094, 1.094, 12.831 | push |
| revert | `d624a3639bae` | `sha256:4dfeb8e59bd8` | `d624a3639bae` | Synced, Healthy | `sha256:4dfeb8e59bd8` | 200, 401 (challenge yes) | 1.091, 1.091, 12.817 | push |

Every value is copied from `steps.tsv`; `transitions-<step>.tsv` holds each change of state the drill observed, with its elapsed seconds.
Step A's clock starts when the Application was created, so it is a first sync, not a promotion, and is not comparable with B and the revert, whose clocks start when the push returned.
Times are read by a client polling once a second, so they carry up to a second of polling delay.

## Availability during each step

| Step | Probes | Failed | Longest failed run (s) |
|---|---|---|---|
| A | 25 | 25 | 14.110 |
| B | 17 | 17 | 12.065 |
| revert | 18 | 17 | 11.063 |

An in-cluster prober asked the gateway Service's /readyz twice a second for the whole drill (`probe.log`, timestamps from the kubelet).
The gateway Deployment uses the Recreate strategy, so each rollout is expected to leave a gap while the old Pod drains and the new one becomes ready; this records its length and does not judge it.

## Verdict

```
ok: X sha256:4dfeb8e59bd8 and Y sha256:5a2eec4dd64f are two different registry digests
ok: A: 47e104368098 pins sha256:4dfeb8e59bd8, Synced, Healthy, one Pod running it, smoke answered, converged in 14.933 s
ok: B: 9d12842b7a8e pins sha256:5a2eec4dd64f, Synced, Healthy, one Pod running it, smoke answered, converged in 12.831 s
ok: revert: d624a3639bae pins sha256:4dfeb8e59bd8, Synced, Healthy, one Pod running it, smoke answered, converged in 12.817 s
ok: B's parent is A and the revert's parent is B
ok: the final running digest is X, sha256:4dfeb8e59bd8
ok: the Application's sync history is A, B, revert
verdict: PASS
```

## What this shows

On one kind cluster, with Argo CD at the chart version the EKS bootstrap pins and the repository's own gateway Application, a commit that pinned a second digest was deployed, and `git revert` of that commit returned the running gateway Pod to the first digest, with the gateway answering after each step.
The verdict above says whether every assertion held in this run.

## What this does not show

- **Not EKS or ECR:** one kind node, one environment; the registry is a local `registry:3` container, and its digests stand in for ECR's.
- **Not CI:** this script made the commits, with the same `kustomize edit set image` command `ci.yml` runs; no workflow ran, no image was built by CI, and the pin's `[skip ci]` push to GitHub was not exercised.
- **Not GitHub:** Argo CD read a local repository over `git://`; GitHub's latency, authentication and rate limits played no part, and no webhook was configured.
- **Not a behavioural rollback:** X and Y run the same binary and differ only by a label, so the smoke request cannot tell them apart; the running digest is the evidence of which image ran.
- **Not the platform:** only the gateway Application ran; the root app-of-apps, the operator and the other Applications were not installed, and the operator's pin, which `ci.yml` commits beside the gateway's, was not changed.
- **Not a timing claim:** one run, with both images already on the node; the convergence seconds include Argo CD's refresh interval, the rollout and a second of polling, and say nothing about a production cluster.

## What was changed after the run

`drill-repo.bundle` is not committed, because its seed commit carries the ECR pin with the AWS account ID.
Its sha256 is in `NOT-COMMITTED.sha256`, and `git-log.txt` still shows what each of its four commits pins.
