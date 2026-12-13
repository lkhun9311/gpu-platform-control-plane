# End-to-end run: control API, gateway, operator and both ledgers

`run.sh` runs the whole path once and `score.py` decides whether it passed.
The study page is [results/2026-12-06-e2e-control-plane](../../results/2026-12-06-e2e-control-plane/README.md).

| Step | What runs | What the scorer requires |
|---|---|---|
| tenant-and-key | The Spring control API creates tenant `e2e` and issues a key | The key's SHA-256 is in the gateway's key Secret and in `api_keys`; the plaintext and its base64 occur 0 times in the Secret and in a `pg_dump` |
| serve | The client polls until the gateway accepts the new key (its informer reads the Secret after the API answers), then 60 streamed chat completions through the Go gateway to the stub behind an operator-managed InferenceDeployment | Every stream 200 with `[DONE]` and an engine usage chunk |
| ledger | The gateway's SQLite ledger is pulled into the control API's Postgres ledger | Each request id the client sent with an accepted key has one gateway row and one Postgres row with the same entry id, outcome and counts; completed streams carry the client's engine usage; no row nobody sent; stub served count equals the client's 200s; reconciliation matched; a full replay returns every exported row as a duplicate and inserts 0 |
| revoke | The key is revoked through the control API; `propagation.py` repeats issue and revoke 100 times on tenant `probe` | First 401 after the revoke, 20 more probes and a real stream all 401; every round refused |
| engine-kill | The engine Pod is force-deleted with no grace after 20 content events of a 600-token stream | The client sees no `[DONE]`; one ledger row for it, `cut_short`, with the client's event count; the Pod is replaced and serves a stream |

The record keeps no key, key prefix or full key hash: keys are matched on an 8-hex label of the hash, and before
scoring the record is scanned with the repository's gitleaks rules (`scan-evidence.sh`) and searched for both keys and
their hashes.
Each step writes 0 to `steps.tsv` when it reaches its end and 1 when a checked command fails it; a step that is
missing or 1 fails the score, and so does a missing or empty artifact.
`test_score.py` breaks each rule on hand-made evidence and `mutate.py` removes each guard from `score.py` and checks
a test fails; both run in `hack/python-ci.sh`.

## On kind (the default)

```
bash hack/e2e-kind/run.sh
```

It refuses to start below 8G of available memory or with uncommitted changes in the code it builds, creates a kind
cluster `e2e-<UTC time>` confined to CPUs `CPUSET` (default 16-31), and deletes it on exit, including on failure.
Records land in `hack/e2e-kind/runs/<UTC time>/`; temporary files and keys in `$E2E_WORK` (default
`${TMPDIR:-/tmp}/gpuaas-e2e`), removed on exit.
The whole working tree must be committed, since `run.json` names only `HEAD`.

## On an existing cluster (EKS)

```
E2E_CONTEXT=<context> E2E_CONFIRM_CONTEXT=<context> E2E_IMAGE_PREFIX=<registry>/<path> bash hack/e2e-kind/run.sh
```

- The four images are tagged `<prefix>/{controller,gateway,benchharness,control-api}:e2e-<UTC time>` and pushed; the
  repositories must exist and the nodes must be able to pull from them.
- It installs Kueue v0.18.3, the CRDs and the operator cluster-wide, so use a cluster made for the run.
  It refuses a cluster where `control-api`, `e2e-ns`, `probe-ns` or the gateway's key Secret already exist, and on exit
  deletes those namespaces and the Secrets, ConfigMap and Services it created beside the gateway.
- The Postgres claim needs a default StorageClass.
- The gateway and control API are reached by `kubectl port-forward`, so the revoke figures include the apiserver's
  tunnel, which the kind figures do not.
- On a paid EKS session cluster, `STUDY=e2e` of `hack/eks-gitops-session.sh` runs it after the GitOps baseline: it
  removes what Argo CD deployed, adds a default gp3 StorageClass, pushes to the four `gpu-platform-e2e/*` ECR
  repositories (`infra/aws/bootstrap/ecr.tf`), and waits up to 300s for the Postgres volume to be deleted before the
  destroy. If the deletion cannot be confirmed in that time it records a failure naming the volume and the destroy goes
  ahead, so the volume may be left billing and need deleting by hand.
