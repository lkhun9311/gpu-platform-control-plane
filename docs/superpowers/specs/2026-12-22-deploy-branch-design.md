# The deploy branch: where CI records what Argo CD deploys

**Status:** implemented with this note, 2026-12-22.
Not yet run on GitHub: the first run happens after the change reaches `main`.
**What is verified and how** is the last section.

## The problem

CI built the operator and gateway images on `main` and committed their digests to `main`.
Since 2026-12-19 a ruleset requires a pull request on `main`, with two required checks and no bypass, so that push is refused (GH013).
The images of the first `main` build after it are in ECR, and `main` still pinned the previous ones.

Two ways out are closed.
A pull request for the pin was the earlier version: merging it ran the workflow again, which built new digests and opened the next one, six runs on 2026-09-19.
Weakening the ruleset gives up the protection it was added for.

## What `deploy` holds

Every commit on `deploy` has the tree of one `main` commit with two image pins filled in, and nothing else.
`hack/record-deployment.sh <main commit> <operator ref> <gateway ref>` writes it.

- **The tree is built, not merged.** The script reads the `main` commit's tree into a private index, replaces the digest and registry in `config/manager/kustomization.yaml` and `config/gateway/kustomization.yaml`, and writes the commit.
  A merge would carry whatever `deploy` held into the next deployment, and could conflict in the pinned lines.
  A built tree cannot do either, so config and image cannot drift apart.
- **The parents are the previous `deploy` commit and the `main` commit.** Every push is a fast-forward, so there is no force push, and `git log --first-parent deploy` lists the deployments.
- **The pin is checked where it matters.** Before pushing, the script renders `config/operator-webhook` and `config/gateway`, the two paths Argo CD builds, and refuses a tree that does not deploy exactly the two images.

| Case | What happens |
|---|---|
| `deploy` does not exist | It is created from the `main` commit. An unanswered `ls-remote` is an error, not an absence. |
| `main` moved | One commit is added with the new tree. |
| The same job runs again | The tree is identical, so nothing is written and the job succeeds. |
| An older build finishes after a newer one | The older commit is an ancestor of the one deployed, so nothing is written, a notice says so and the job succeeds. |
| Two builds push at once | The refused one reads the branch again and decides again, five times at most, then fails. |
| Someone changed `deploy` by hand | The job fails and leaves the branch alone, until the change is reverted there; one that should stay goes into `main`. It is noticed because the branch's tree is no longer the one the script last wrote. |

`ci.yml` cancels a running `main` workflow when a newer one starts.
So re-running an old run cancels a newer one in progress, as it did before, and the newer one then has to be re-run.

## Rolling back

Revert the change on `main` through a pull request; the next build deploys it, about an hour later.

To be faster, run `hack/rollback-deployment.sh <deploy commit>`, naming an earlier deployment from `git log --first-parent` on the branch.
It adds a commit with that deployment's tree, so its manifests and images come back together, and it needs no force push.
It refuses a commit that was never deployed, and a tree whose images are placeholders.
That is what lies behind the first deployment when the branch was not seeded, so until there are two deployments, or one and a seed, only the revert on `main` works.
`git revert` on the branch has no such check: on the first deployment it would deploy the placeholders, so do not use it to roll back.

The next `main` build refuses to write over a rollback and fails, so the rollback holds.
To end it, run the script again with the deployment that was rolled back, then re-run the refused job.

## No workflow run and no loop

| Workflows | `push` trigger | On a push to `deploy` |
|---|---|---|
| `ci`, `lint`, `test`, `test-e2e`, `secret-scan`, `codeql`, `evidence-identifiers`, `needs-rebase` | `dev`, `main` | no |
| `billing`, `control-api`, `python`, `reclaim-oracle` | `dev`, `main`, by path | no |
| `infra` | `main` | no |
| the others | no `push` trigger | no |

Four things stop a run, and any one of them is enough to stop a loop:

1. No workflow has a `push` trigger for `deploy`: `hack/test/check-ci-triggers.sh` holds the `push` trigger of every workflow to `dev` and `main`.
2. GitHub starts no workflow for a push made with `GITHUB_TOKEN`; the exceptions are `workflow_dispatch`, `repository_dispatch` and some `pull_request` events ([documentation](https://docs.github.com/en/actions/concepts/security/github_token)).
3. The commit message ends in `[skip ci]`.
4. The job that builds images runs only on `refs/heads/main`.

A person's push to `deploy` has neither the second nor the third, and still starts nothing, because of the first.

## Which Applications read it

Everything written against this repository's own CRDs or images reads `deploy`.
The rest reads `main`.

| Reads `deploy` | Why |
|---|---|
| `operator`, `gateway` | They hold the images. |
| `crds` | The operator is compiled against them. From `main` they would arrive about an hour before it, or without it when the build fails. |
| `policy` | Its rules read fields of those CRDs and fail closed. |
| `samples`, `serving`, `training` | Their objects are of those CRDs. |
| `observability` | Its rules and dashboard name metrics the images export. |

| Reads `main` | Why |
|---|---|
| `root` | It is applied by hand from a checkout, and it says which branch the others read. |
| `kueue`, `storage`, `device-plugin`, `nvidia-device-plugin` | They know neither the CRDs nor the images, so they should not wait for a build. |

`cert-manager` is a chart and reads neither.
Being on one commit does not make the `crds` and `operator` Applications sync in one step: Argo CD polls each by itself, so they can be some minutes apart.
`TestArgoReadsEachApplicationFromTheBranchThatFitsIt` holds this table, and a new Application fails it until someone decides.

## What `main` and `dev` hold

A placeholder: `pinned-on-deploy-branch.invalid/gpu-platform-operator` at a digest of 64 zeros, and the same for the gateway.
`.invalid` is reserved never to resolve, so it cannot be pulled and cannot be read as an old release.
It keeps the shape of a pin, because `make deploy`, `hack/m7-evidence-trail.sh` and the recorder all replace those lines.
Neither branch carries a digest that moves, so the step that offered the pin to `dev`, and the merge back after a promotion, are gone.

## Who reads the pin

| Reader | Until now | Now |
|---|---|---|
| Argo CD on EKS | `main` | `deploy` |
| `restart_operator_gate` in `hack/lib/restart-session.sh` | Takes the operator Application's revision and the digest at that revision. | The same, and the revision is a `deploy` commit. A registered stage's `RESTART_OPERATOR_REV` must name that commit. |
| `hack/eks-gitops-runbook.sh apply` | Recorded the root's revision only. | Reads the root's, the operator's and the gateway's after the wait, records them in `deployed-revisions.txt` with their sync and health, and warns about each that is not Synced and Healthy, that does not include `main` as origin has it then, or that is a rollback. |
| `hack/eks-gitops-runbook.sh serve-sync` | Asked for revision `main` by name. | Names none, so the Application's own branch syncs. |
| `hack/m5a-ephemeral-runbook.sh` | Applied this checkout's `config/operator` to EKS. | Reads `config/` from `deploy`, before it creates anything, and stops when it cannot. |
| `hack/test/rehearse-kueue-gitops.sh`, `rehearse-train-session.sh` | Read the digests from the refs they rehearse. | Fill a ref's placeholders with the images `deploy` records for the same operator and gateway source, and stop when there are none. |
| `make deploy`, `make build-installer` | Replace the pin with `IMG`. | No change. |
| Kind scripts that apply `config/operator` or `config/gateway` and then `kubectl set image` | Replace an image kind cannot pull. | No change. |
| `hack/m5b-gateway-path.sh` | Never replaces the image, so its rollout fails on kind. | Still fails, naming the placeholder. |
| `hack/queuelab-gpu-session.sh` | Its `sed` expects four spaces where the file has two, so its own check stops the run on the instance. | Still does. Not changed here. |
| The holdcap and prefix studies | Record the gateway Application's revision and running image. | No change; the revision is a `deploy` commit. |

A promotion is not deployed when it merges.
On the `main` run of 2026-12-22 the images were pushed 56 minutes after the run started, so a paid session should start after the `Record the deployment` job has finished.

## Permissions

The work is split into two jobs, and neither has more than the old one had.

| Job | `contents` | `id-token` |
|---|---|---|
| Old: build, push and pin | write | write |
| `build-push` | read | write |
| `record-deployment` | write | none |

The job that runs the image builds can no longer write to the repository, and the one that writes has no AWS identity.
The digests cross between the jobs without the registry host, because GitHub drops a job output that contains a masked secret and the host contains the account ID.
`record-deployment` puts the host back from the `LAB_ACCOUNT_ID` secret, and `build-push` stops before building when that secret is not the account it pushes to.

`contents: write` still covers every branch, since GitHub has no narrower scope; the rulesets are what keep it off `main`.

## Protecting `deploy`

For the owner to run, once, before or after the branch exists:

```
printf '%s' '{"name":"protect deploy history","target":"branch","enforcement":"active","bypass_actors":[],"conditions":{"ref_name":{"include":["refs/heads/deploy"],"exclude":[]}},"rules":[{"type":"deletion"},{"type":"non_fast_forward"}]}' | gh api -X POST repos/lkhun9311/gpu-platform-control-plane/rulesets --input -
```

It has no `creation` or `update` rule, so CI can create the branch and move it forward.
It does not limit who can push: anyone with write access can still deploy through this branch.
The recorder notices such a change at the next build, not before Argo CD deploys it.

## The change-over

1. Promote with no cluster up.
   On a live cluster the operator and gateway Applications can read the placeholder from `main` before the root moves them to `deploy`, and the gateway is `Recreate`, so it would be down until they move.
2. Optionally seed the branch before promoting, with `git push origin 13e9fdfb0bd0239c396452dc20751f3f6ecf5ed1:refs/heads/deploy`.
   That is `main` before this change, with the images deployed until now; it is named by id because `main` after the promotion holds the placeholders.
   It also gives the first deployment something to roll back to.
   Without it `deploy` does not exist until the first run finishes, and a cluster created in that time deploys none of the Applications that read it; the runbook reports them as not converged.
   The recorder accepts a seeded branch, because its tip is a `main` commit.
3. The first `main` run creates or moves `deploy`.

## What was verified

- `hack/test/check-record-deployment.sh`, in `make harness-check`, runs the script against scratch bare repositories holding this repository's real `config/`: every row of the case table, `hack/rollback-deployment.sh`, the seeded branch, a shallow clone, and a server that refuses every push.
- `hack/test/check-gitops-apply-revision.sh`, beside it, runs the runbook's `apply` against a stub cluster that is behind `main` as a whole or in one Application.
- Not verified before the first run: the push from GitHub Actions, that it starts no workflow, and the ruleset command.
- Not run: the two rehearsals and `hack/m5a-ephemeral-runbook.sh`, which need a cluster and AWS.
