# GitOps promotion and rollback drill on kind

## What was run

- **Script:** `hack/argo-revert-drill.sh` at commit `655773d41fa07534f95d90fa7f8c58c8263bbe12`, started 20261212T085249Z (UTC); `provenance.txt` lists the tool versions.
- **Cluster:** kind cluster `argo-revert`, one node, `kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0`, capped at 5g.
- **Argo CD:** the argo-cd chart 7.7.0, the version `infra/aws/argo-bootstrap/variables.tf` pins, at its default settings; `argocd-settings.txt` records the controller image and both ConfigMaps.
- **Profile:** ha: the Application deploys `config/gateway-ha`, three replicas with RollingUpdate, a preStop sleep, a shutdown linger and a PodDisruptionBudget, sharing rate limits and in-flight caps through a Redis the drill runs beside it; the round trip ran 3 time(s).
- **Application:** `config/argocd/gateway.yaml` with its repoURL and its path changed and nothing else (`application-diff.txt`), so automated sync, prune and self-heal are the repository's own.
- **Git:** a bare repository on this machine, served by `git daemon` from a container on the kind network (`quay.io/argoproj/argocd:v2.13.0@sha256:5806aac0c6e4d04aeeb385a218cfeaeb4daaab9bfbc2b41f908788eb5b3d2909`), which Argo CD reached at `git://<container address>/drill.git`; `drill-repo.bundle` holds its 8 commits and `git-log.txt` what each pins.
- **Images:** X built from `Dockerfile.gateway` at the commit above, Y is X plus one label; both pushed to a `registry:3` container and pulled onto the node before the drill (`images.tsv`).
- **Backend and store:** the stub S built from `Dockerfile.benchharness` at the same commit, behind an InferenceDeployment no operator reconciles, and `docker.io/library/redis:7.4.7-alpine@sha256:02f2cc4882f8bf87c79a220ac958f58c700bdec0dfb9b9ea61b62fb0e8f1bfcf`; both pulled onto the node before the drill.
- **Refresh:** REFRESH=annotate; with poll the Application found each commit by Argo CD's own periodic refresh, with annotate a refresh was requested right after each push.

## Steps

| Step | Commit | Pinned in git | Application revision | Sync, health | Running digest | Smoke: readyz, chat | Seen, synced, converged (s) | Clock from |
|---|---|---|---|---|---|---|---|---|
| A | `f603c16b4bd3` | `sha256:d411c5c07a26` | `f603c16b4bd3` | Synced, Healthy | `sha256:d411c5c07a26` | 200, 401 (challenge yes) | 1.065, 1.065, 12.829 | application-created |
| B1 | `e84d15be72bb` | `sha256:857f22bc9ab4` | `e84d15be72bb` | Synced, Healthy | `sha256:857f22bc9ab4` | 200, 401 (challenge yes) | 1.096, 1.096, 42.901 | push |
| revert1 | `4aa239a84a9a` | `sha256:d411c5c07a26` | `4aa239a84a9a` | Synced, Healthy | `sha256:d411c5c07a26` | 200, 401 (challenge yes) | 1.112, 1.112, 42.957 | push |
| B2 | `d6dbf4111021` | `sha256:857f22bc9ab4` | `d6dbf4111021` | Synced, Healthy | `sha256:857f22bc9ab4` | 200, 401 (challenge yes) | 1.110, 1.110, 42.958 | push |
| revert2 | `da4a523e1e90` | `sha256:d411c5c07a26` | `da4a523e1e90` | Synced, Healthy | `sha256:d411c5c07a26` | 200, 401 (challenge yes) | 1.111, 1.111, 42.918 | push |
| B3 | `a83e2150e6ad` | `sha256:857f22bc9ab4` | `a83e2150e6ad` | Synced, Healthy | `sha256:857f22bc9ab4` | 200, 401 (challenge yes) | 1.115, 1.115, 42.932 | push |
| revert3 | `0010a9d24357` | `sha256:d411c5c07a26` | `0010a9d24357` | Synced, Healthy | `sha256:d411c5c07a26` | 200, 401 (challenge yes) | 1.116, 1.116, 42.929 | push |

Every value is copied from `steps.tsv`; `transitions-<step>.tsv` holds each change of state the drill observed, with its elapsed seconds.
Step A's clock starts when the Application was created, so it is a first sync, not a promotion, and is not comparable with the B and revert steps, whose clocks start when the push returned.
Times are read by a client polling once a second, so they carry up to a second of polling delay.

## Availability during each step

| Step | Probes | Failed | Longest failed run (s) |
|---|---|---|---|
| A | 20 | 19 | 12.575 |
| B1 | 86 | 0 | 0.000 |
| revert1 | 85 | 0 | 0.000 |
| B2 | 85 | 0 | 0.000 |
| revert2 | 86 | 0 | 0.000 |
| B3 | 85 | 0 | 0.000 |
| revert3 | 85 | 0 | 0.000 |

An in-cluster prober asked the gateway Service's /readyz twice a second for the whole drill (`probe.log`, timestamps from the kubelet).

During every B and revert step a load client in the cluster also sent 50 chat completions a second through the gateway Service for 150 s, on keep-alive connections, starting 5 s before the push (`load/<step>.jsonl`, one row per request).
The judge counts every failed probe and every request that did not complete, per step, and the lines below are its own:

```
availability: A: probes 20, failed 19; first sync, with no gateway before it, so not judged
availability: B1: probes 86, failed 0; requests 7500, failed 0; load 1797065691.216 to 1797065841.216, step 1797065696.242 to 1797065739.204, covered yes
availability: revert1: probes 85, failed 0; requests 7500, failed 0; load 1797065845.558 to 1797065995.558, step 1797065850.573 to 1797065893.597, covered yes
availability: B2: probes 85, failed 0; requests 7500, failed 0; load 1797065999.952 to 1797066149.952, step 1797066004.986 to 1797066048.010, covered yes
availability: revert2: probes 86, failed 0; requests 7500, failed 0; load 1797066154.380 to 1797066304.380, step 1797066159.402 to 1797066202.389, covered yes
availability: B3: probes 85, failed 0; requests 7500, failed 0; load 1797066308.784 to 1797066458.784, step 1797066313.820 to 1797066356.821, covered yes
availability: revert3: probes 85, failed 0; requests 7500, failed 0; load 1797066463.190 to 1797066613.190, step 1797066468.207 to 1797066511.204, covered yes
zero-downtime: yes
```

A step is zero-downtime only if both counts are 0 and the load ran from before the push until the last old Pod was gone; step A, the first sync, had no gateway before it and is not judged.

## Verdict

```
ok: X sha256:d411c5c07a26 and Y sha256:857f22bc9ab4 are two different registry digests
ok: A: f603c16b4bd3 pins sha256:d411c5c07a26, Synced, Healthy, 3 Pods running it, smoke answered, converged in 12.829 s
ok: B1: e84d15be72bb pins sha256:857f22bc9ab4, Synced, Healthy, 3 Pods running it, smoke answered, converged in 42.901 s
ok: revert1: 4aa239a84a9a pins sha256:d411c5c07a26, Synced, Healthy, 3 Pods running it, smoke answered, converged in 42.957 s
ok: B2: d6dbf4111021 pins sha256:857f22bc9ab4, Synced, Healthy, 3 Pods running it, smoke answered, converged in 42.958 s
ok: revert2: da4a523e1e90 pins sha256:d411c5c07a26, Synced, Healthy, 3 Pods running it, smoke answered, converged in 42.918 s
ok: B3: a83e2150e6ad pins sha256:857f22bc9ab4, Synced, Healthy, 3 Pods running it, smoke answered, converged in 42.932 s
ok: revert3: 0010a9d24357 pins sha256:d411c5c07a26, Synced, Healthy, 3 Pods running it, smoke answered, converged in 42.929 s
ok: each step's parent is the step before it
ok: the final running digest is X, sha256:d411c5c07a26
ok: the Application's sync history is A, B1, revert1, B2, revert2, B3, revert3
ok: zero-downtime: every probe and every request was answered in all 6 rollouts
availability: A: probes 20, failed 19; first sync, with no gateway before it, so not judged
availability: B1: probes 86, failed 0; requests 7500, failed 0; load 1797065691.216 to 1797065841.216, step 1797065696.242 to 1797065739.204, covered yes
availability: revert1: probes 85, failed 0; requests 7500, failed 0; load 1797065845.558 to 1797065995.558, step 1797065850.573 to 1797065893.597, covered yes
availability: B2: probes 85, failed 0; requests 7500, failed 0; load 1797065999.952 to 1797066149.952, step 1797066004.986 to 1797066048.010, covered yes
availability: revert2: probes 86, failed 0; requests 7500, failed 0; load 1797066154.380 to 1797066304.380, step 1797066159.402 to 1797066202.389, covered yes
availability: B3: probes 85, failed 0; requests 7500, failed 0; load 1797066308.784 to 1797066458.784, step 1797066313.820 to 1797066356.821, covered yes
availability: revert3: probes 85, failed 0; requests 7500, failed 0; load 1797066463.190 to 1797066613.190, step 1797066468.207 to 1797066511.204, covered yes
zero-downtime: yes
verdict: PASS
```

## What this shows

On one kind cluster, with Argo CD at the chart version the EKS bootstrap pins and the repository's own gateway Application, a commit that pinned a second digest was deployed, and `git revert` of that commit returned the running gateway Pods to the first digest, with the gateway answering after each step.
In the ha profile the verdict also says whether any probe or request failed during any of the 6 rollouts.
The verdict above says whether every assertion held in this run.

## What this does not show

- **Not EKS or ECR:** one kind node, one environment; the registry is a local `registry:3` container, and its digests stand in for ECR's.
- **Not CI:** this script made the commits, with the same `kustomize edit set image` command `ci.yml` runs; no workflow ran, no image was built by CI, and the pin's `[skip ci]` push to GitHub was not exercised.
- **Not GitHub:** Argo CD read a local repository over `git://`; GitHub's latency, authentication and rate limits played no part, and no webhook was configured.
- **Not a behavioural rollback:** X and Y run the same binary and differ only by a label, so the smoke request cannot tell them apart; the running digest is the evidence of which image ran.
- **Not the platform:** only the gateway Application ran; the root app-of-apps, the operator and the other Applications were not installed, and the operator's pin, which `ci.yml` commits beside the gateway's, was not changed.
- **Not a timing claim:** one run, with both images already on the node; the convergence seconds include Argo CD's refresh interval, the rollout and a second of polling, and say nothing about a production cluster.
- **Not every client:** the load came from one client, at one rate, on keep-alive connections it reused, and the prober on fresh ones; a client with long idle connections, HTTP/2 or long streams was not measured.
- **Not a node loss or a Redis fault:** only rolling updates the Application started were measured; the Pods' nodes and Redis stayed up.
- **Not a proof of absence:** 0 failures in these rollouts bounds the failure rate only as far as their request count allows; a connection the client leaves idle through the whole linger can still be closed under a request.

## What was changed after the run

In `log.txt` the operator's home directory was replaced with `~`.
In `git-log.txt` the AWS account ID in the seed commit's ECR pin was replaced with `<account>`.
In `log.txt`, `application-diff.txt` and the `application-*.json` files the git server container's address on the kind network was replaced with `GIT-CONTAINER-ADDRESS`, as the README above already wrote it.
Nothing else was changed, and `hack/argo-revert-drill.sh judge` on this directory prints the same verdict, byte for byte, as `verdict.txt`.
`drill-repo.bundle` is not committed, because its seed commit holds the ECR pin with the AWS account ID; its sha256 is in `NOT-COMMITTED.sha256`.
`SHA256SUMS` lists every file in the directory as committed.
