# Model artifact access

Which models a tenant can load from the object store is decided by the store, from a credential the tenant's engine never holds.
This page says what that credential is, who gives it, what was tried on kind, and what has to be done on EKS.
The reasons are in `docs/superpowers/specs/2026-12-25-tenant-model-store-design.md`.

## Contents

- [How an engine gets its model](#how-an-engine-gets-its-model)
- [Asking for a download](#asking-for-a-download)
- [The boundary and the second layer](#the-boundary-and-the-second-layer)
- [When it does not arrive](#when-it-does-not-arrive)
- [Setting it up](#setting-it-up)
- [On EKS](#on-eks)
- [Evidence](#evidence)
- [Limits](#limits)

## How an engine gets its model

| Address | Who reads it | Credential |
|---|---|---|
| `hf://<org>/<repo>` with `spec.engine` | the pinned vLLM, from the public Hub, into an `emptyDir` or the namespace's own cache on the node | none |
| `s3://<bucket>/<path>` with `spec.model.manifestSHA256` | the platform's init container `model-fetch`, before the engine starts | the namespace's `model-reader`, described here |
| any other address without `spec.engine` | whatever the image makes of it | none from the platform |

## Asking for a download

The model is a directory in the store with a file `SHA256SUMS` in it, as `sha256sum` writes it:

```
cd model && find . -type f ! -name SHA256SUMS -printf '%P\n' | sort | xargs -d '\n' sha256sum >SHA256SUMS
sha256sum SHA256SUMS      # the value of spec.model.manifestSHA256
```

```yaml
spec:
  model:
    name: chat
    storageUri: s3://<bucket>/<tenant>/chat/r1
    manifestSHA256: <64 hex digits>
```

The operator adds the init container `model-fetch`, from the image its flag `--model-fetch-image` names.
It downloads `SHA256SUMS`, holds it to the digest, downloads each file it lists and holds that to its line.
A file the manifest does not list is not downloaded.
The engine then starts with the files under `/model`, read-only, and is given that path in place of the address.

The init container alone gets the Secret `model-reader` and a token for AWS's token service.
The tenant names the engine's image, so anything in the engine's container would be the tenant's to copy.

The CRD refuses the field with an address of another form and with backend `KServe`.
It refuses `spec.engine` with an `s3://` address and no digest.
With the pinned vLLM, `modelRevision` stays required and only records which commit the files were copied from: the manifest is the pin.

A deployment without the field is rendered as before, so an upgrade restarts none of them.

## The boundary and the second layer

A tenant's models are under its own prefix, `s3://<bucket>/<tenant>/`.

**The store is the boundary.**
Each tenant's reader may get objects under that prefix and list it, by `config/model-store/reader-policy.json.tmpl`.
It may write and delete nothing.
The slash at the end of the prefix is part of the policy, so a tenant `serve` does not reach the models of `serve-b`.

**Admission is the second layer.**
`config/policy/tenant-artifact-prefix.yaml` refuses an `s3://` address outside the tenant's prefix in a namespace with the tenant label.
It tells the author at once what the store would say later, and it still stands when a credential was given too much.
It judges an address when it is written, and again at any later change of a spec that has the platform download it.
So a deployment from before the policy, or from before its namespace became a tenant's, does not start a download of another tenant's address by gaining a digest or a first replica.
Setting `replicas` to 0 (without an autoscaler) and taking the digest off always go through, and nothing the garbage collector writes is refused.

## When it does not arrive

The `Available` condition says why, with the store's own error code:

| Reason | What to do |
|---|---|
| `ModelFetchRefused` | the store, or the token service, answered 401 or 403: the address is not under the tenant's prefix, or the reader has no right yet |
| `ModelFetchFailed` | read the message: a digest that differs, an object that is missing, a Secret or an image that is not there |
| `ModelFetchUnavailable` | the operator runs without `--model-fetch-image` |
| `ModelReaderMissing` | the namespace has no ServiceAccount `model-reader`; apply the tenant bundle |
| `ModelReaderExposed` | take the annotation `eks.amazonaws.com/role-arn` off the ServiceAccount and name the role in the Secret |

The last three render nothing, and a running engine keeps the rendering it had.
The failure is that of the newest Pod made for the current spec, so a corrected spec does not inherit the failure of the one before.
The phase turns `Degraded`, which ends the watch of a release as failed, at once when the download is refused and at the third try when it fails otherwise.
An image or a Secret that is not there leaves the phase `Pending`, with the reason, until the Deployment's progress deadline of ten minutes.
The operator looks again every ten seconds while a download is under way, and every minute after the last three.

## Setting it up

1. Build `Dockerfile.model-fetch` and start the operator with `--model-fetch-image=<image by digest>`. No workflow of this repository publishes the image yet.
2. Apply the tenant bundle, which makes the ServiceAccount `model-reader` with no right in the cluster and no mounted token.
3. Give the tenant's reader its right in the store: `hack/tenant/model-reader.sh policy <tenant> <bucket>` prints the policy.
4. Write the Secret `model-reader` in the tenant's namespace. A tenant can read neither it nor the ServiceAccount through the API: its Role names neither kind.

| Key | A store with users of its own | S3 with a role |
|---|---|---|
| `AWS_REGION` | yes | yes |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | yes | no |
| `AWS_ENDPOINT_URL_S3` | yes | no |
| `AWS_ROLE_ARN` | no | yes |

A Secret with both keys and a role is an error, and there is no third source: the downloader never asks the node for a credential.

A store inside the cluster needs a way out for the engine's Pods, as `config/model-store/kind/tenant-egress.yaml.tmpl` gives one.
It opens for the engine too, because the containers of a Pod share its network, so the store must refuse requests without a credential.

`hack/tenant-artifact-kind.sh` does all of this on a cluster of its own.

## On EKS

These are manifests and commands for an administrator.
Nothing here has been run, and Terraform is not changed; an EKS result needs a session the owner has approved.

There is one IAM role for each tenant, trusted for the namespace's `model-reader` through the cluster's OIDC provider.
EKS Pod Identity is not used, because it needs the agent's link-local address, which `allow-engine-egress` refuses on purpose, and because it hands its token to every container.

1. Render the two documents. The second needs the cluster's OIDC provider, which `infra/aws/cluster` already creates.

   ```
   hack/tenant/model-reader.sh policy <tenant> <bucket> >policy.json
   hack/tenant/model-reader.sh trust <namespace> <oidc-provider-arn> >trust.json
   ```

2. Make the role, with no other policy attached.

   ```
   aws iam create-role --role-name <cluster>-model-reader-<tenant> --assume-role-policy-document file://trust.json
   aws iam put-role-policy --role-name <cluster>-model-reader-<tenant> --policy-name read-own-models --policy-document file://policy.json
   ```

3. Name it in the Secret, and **not** on the ServiceAccount. The annotation would make EKS mount a token into the engine's container as well, and the operator refuses to render beside it. For an annotation that comes later, the Pods also carry `eks.amazonaws.com/skip-containers: server`, which tells EKS to leave the engine alone; that has not been run on EKS.

   ```
   kubectl -n <namespace> create secret generic model-reader --from-literal=AWS_REGION=<region> --from-literal=AWS_ROLE_ARN=<role-arn>
   ```

What a session would have to show, with the binding of `tenant-artifact-prefix` removed:

- tenant A's deployment for tenant B's model ends in `ModelFetchRefused` with S3's `AccessDenied`, and tenant B's gets the same model;
- with A's policy widened to the bucket the first check fails;
- the engine's container has no token and no variable of AWS's, and what it asks of S3 is refused;
- with the Secret gone, A's deployment downloads nothing at all, so the node's role was not used.

A bucket encrypted with a customer key also needs `kms:Decrypt` on that key in each role, and the policy here does not give it.

## Evidence

- `internal/controller/inference_modelfetch_test.go` and `internal/controller/inference_modelfetch_envtest_test.go`: who holds the credential, what is refused, what the object says, and that the API server stores what is rendered.
- `internal/modelfetch/modelfetch_test.go`: the digests, the refusals, the two credentials, and AWS's published example of a signature.
- `internal/controller/tenant_artifact_policy_test.go`: the admission policy against a real API server.
- `hack/tenant-artifact-kind.sh`: the store's answers on kind. The run is kept in `hack/tenant-artifact/2026-12-25-kind/`.

| Check on kind | Result |
|---|---|
| Each tenant's deployment on its own model | `Ready`, with the stored bytes |
| The engine looks for a credential, writes to the model, and asks the store itself | finds none; read-only file system; 403 `AccessDenied` |
| The same image handed the credentials on purpose | finds them, so the search works |
| Tenant A's deployment naming tenant B's model, with the admission policy | refused by the policy |
| The same with the policy's binding removed | admitted; the store answers 403 `AccessDenied`, the object reports it, and the engine never starts |
| Tenant B's deployment on that same model | `Ready`, with the stored bytes |
| Tenant A's keys used directly: list the bucket, list B's prefix, write, delete | all refused by the store, and nothing was written or removed |
| No keys at all | 403 |
| Tenant A's policy widened to the bucket | the same deployment gets B's model; refused again once the policy is narrow again |
| A file replaced in the store behind its digest | the engine does not start, and the object names the file |

The engine there is a stand-in, the model is a megabyte of random bytes, and the store is MinIO.

## Limits

- No vLLM has been started on a downloaded directory yet: its arguments are rendered and tested, not run.
- The Hub is public, so nothing separates tenants there, and no policy limits which Hub model a tenant names.
- The credential reads the whole prefix of its tenant, not one model of it.
- Every new Pod downloads the model again, and the files count against the namespace's ephemeral-storage limits.
- A release through the control API does not carry the digest. On a deployment that sets one, a release of another address is refused with nothing written, and one of another image goes through. On a deployment whose releases the API owns, a platform operator takes the label off to change the address and the digest together (`docs/superpowers/specs/2026-12-22-release-safety-design.md`).
- Keys in a Secret do not expire. On EKS the role's credentials are temporary.
- An administrator can widen a reader's policy, or give a namespace another tenant's keys. The store enforces what it is told.
- An `s3://` address in a namespace without the tenant label is not judged at admission. Labelling the namespace later judges nothing by itself, so its engines keep what they were started with until their spec is changed; look at its deployments first.
