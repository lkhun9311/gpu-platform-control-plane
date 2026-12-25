# Tenant model store: the platform downloads the model, the engine never holds the credential

Date: 2026-12-25.
Issue: #972, part of #952 and of stage 2 of #1090.
It builds on the admission work of #961 (`2026-12-22-release-safety-design.md`), which this branch is stacked on.

## The gap

Whose model an engine loads is decided by `spec.model.storageUri`, and nothing but a check in this repository would tell one tenant's address from another's.
`spec.engine` takes only `hf://`, which is public, so there was no tenant credential to scope at all.

## What the code allows

| Fact | Where | What follows |
|---|---|---|
| the tenant names the engine's image | `spec.image` | a credential inside the engine container is in the tenant's hands |
| init and application containers share the Pod's network | Kubernetes | a NetworkPolicy cannot let the download out and keep the engine in |
| tenants create no Pods and cannot read Secrets or ServiceAccounts | the Role in `config/tenant/bundle.yaml.tmpl` | what the operator renders is the only way to use the reader's identity |
| the namespace's ServiceAccounts mount no token | the same file | a token reaches a container only where the operator mounts it |
| engines leave on public 443 only | `allow-engine-egress` | S3 and STS are reachable; a store inside the cluster needs its own rule |

## Decision

The operator adds one init container, `model-fetch`, from an image the platform chooses.
It downloads the model with the namespace's reader credential into an `emptyDir`, checks every byte against the digest in the spec, and ends.
The engine starts after that and mounts the volume read-only.

### API

One optional field, `spec.model.manifestSHA256`, 64 lower-case hex digits.
Setting it asks the platform to download the model.

- `storageUri` is then `s3://<bucket>/<tenant>/<path>`, a directory.
- The directory holds `SHA256SUMS`, in the format `sha256sum` writes, one line for each file of the model.
- The field is the SHA-256 of `SHA256SUMS`, so one value in the spec pins every file.

| Combination | Answer |
|---|---|
| `manifestSHA256` with an address that is not `s3://<bucket>/<path>` | refused by the CRD |
| `manifestSHA256` with backend `KServe` | refused by the CRD: KServe's predictor is not rendered with the init container |
| `spec.engine` with `s3://` and no `manifestSHA256` | refused by the CRD: the pinned engine reads no object store |
| `s3://` with neither | rendered as before: the address goes to the container, which gets no credential from the platform |

The last row keeps every committed sample's children as they were.

### The rendered Pod

```
serviceAccountName: model-reader          automountServiceAccountToken: false
initContainers:
- name: model-fetch                       the platform's image, not the tenant's
  args: [--uri, --manifest-sha256, --dir=/model]
  envFrom: secretRef model-reader         required, so a missing one is an error and not an anonymous read
  env: AWS_WEB_IDENTITY_TOKEN_FILE
  volumeMounts: /model (rw), /var/run/model-store (ro)
containers:
- name: server                            the tenant's image
  args: ... /model in place of the address
  volumeMounts: /model (ro)               neither the Secret nor the token
volumes:
- model: emptyDir
- model-store-token: projected serviceAccountToken, audience sts.amazonaws.com
```

### Who can read which credential

| Credential | init container | engine | tenant through the API | operator |
|---|---|---|---|---|
| Secret `model-reader`: a store user's keys on kind, `AWS_ROLE_ARN` and `AWS_REGION` on EKS | yes | no | no | no right to read Secrets |
| projected token for `sts.amazonaws.com` | yes | no | no | no |
| the downloaded files | writes | reads | no | no |

### The store

One policy and one credential for each tenant, from `config/model-store/reader-policy.json.tmpl`: get objects under `<tenant>/`, list that prefix, nothing else.
On kind the store is MinIO with one user for each tenant.
On EKS it is S3 with one IAM role for each tenant, trusted for `system:serviceaccount:<namespace>:model-reader`.

On EKS the role's name goes into the Secret and **not** into the ServiceAccount's annotation.
With the annotation, EKS's identity webhook mounts a token into every container of the Pod, the engine's included.
So the operator refuses to render for a `model-reader` that carries `eks.amazonaws.com/role-arn`, with the reason `ModelReaderExposed`.
An annotation added later would still reach the Pods of a template that is already there, so the template also carries `eks.amazonaws.com/skip-containers` for the engine.

### Status

| `Available=False` reason | Meaning |
|---|---|
| `ModelFetchUnavailable` | the operator runs without `--model-fetch-image` |
| `ModelReaderMissing` | the namespace has no ServiceAccount `model-reader` |
| `ModelReaderExposed` | the ServiceAccount carries the annotation above |
| `ModelFetchRefused` | the store, or STS, answered 401 or 403; the message carries its own error code |
| `ModelFetchFailed` | anything else, a digest that does not match among them |

The first three render nothing.
The last two are read from the `model-fetch` container of the newest Pod of the ReplicaSet that has the current template.
Until that ReplicaSet has a Pod, the newest engine Pod answers for an earlier spec, and its failure may be what the current one corrects.

### Releases

`ModelReleaseService` writes the address and does not carry the digest.
On a deployment that sets one it refuses a release of another address with `FAILED_PRECONDITION`, before anything is written.
Left alone, the old digest would refuse the new model after the default rollout had stopped the engine that served.
Carrying the digest was not chosen here: it would change the release messages, the kept history and the audit rows.
`config/policy/release-owned-fields.yaml` holds the digest with the other release fields, so nobody moves it beside a release.

## Threats

Stopped:

- Tenant A's deployment names tenant B's model, with admission absent or bypassed: the store refuses A's credential.
- Tenant A's image looks for a credential to take away and use elsewhere: there is none in its container.
- The model is replaced in the store after it was reviewed: the digest no longer matches and the engine does not start.
- A compromised engine alters the model it serves after the check: the mount is read-only.
- A download without a credential falls back to the node's role: the downloader knows the two sources above and no other, and asks nothing of the instance metadata service.

Not stopped:

- An administrator who widens a tenant's policy, or puts another tenant's keys into its namespace. The store enforces what it is told.
- A tenant reading any model under its **own** prefix. The credential covers the prefix, not one model.
- A tenant's engine copying out the model it was given. It has to read it to serve it.
- Whoever controls the node: root there reads every Pod's Secrets and volumes.
- An engine reaching the store over the network. It can, and is anonymous there, so the store must not serve anonymous reads.
- `hf://` models. The Hub is public and no tenant is told from another there.

## Alternatives

| Alternative | Why not |
|---|---|
| the credential in the engine container, as an earlier version of this branch did | the cross-tenant refusal holds just the same, but the key is the tenant's to copy out of the cluster and outlives its Pods |
| the operator signs a URL for each model | the operator would hold a credential for every tenant, and the boundary would be its code again and not the store |
| a sidecar that proxies the store | it stays reachable for the engine over the shared network for as long as the Pod lives |
| a download Job into a claim | it needs shared storage and an owner for the claim's life; worth it once downloads are too slow to repeat for each Pod |
| the AWS SDK in the downloader | its default chain ends at the node's role, the one fallback that must not happen, and one signed GET and one STS call are all that is needed |

## Costs

Every new engine Pod downloads the model again, as it does from the Hub into an `emptyDir` today.
The files count against the namespace's ephemeral-storage limits.

## What proves it

- The renderer's tests and goldens: no committed sample changes, and the credential is in the init container alone.
- The kind proof `hack/tenant-artifact-kind.sh` with a real store and no admission binding: A reads A, A is refused B by the store, B reads the same object, and widening A's policy makes the refused read succeed.
- Nothing on EKS yet. That needs an approved session, and `docs/22_MODEL_ARTIFACT_ACCESS.md` says what it would have to show.
