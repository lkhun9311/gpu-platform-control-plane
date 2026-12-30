# Verified transport and caller identity on the control API's gRPC port

Date: 2026-12-23.
Issues: #963 (TLS) and #964 (token identity), both part of #952; #966 releases models through the result.
Scope: `services/control-api`, its two clients in this repository (`services/billing` and the rehearsal's release
client), and the scripts that deploy them.
The REST port and the Go gateway are not changed.

## Transport (#963)

**Invariant.**
A credential is sent to the control API's gRPC port only over a connection whose certificate chain and name the client
has verified, unless both ends were told to speak plaintext by a setting named for it.

| Setting | Default | Effect |
|---|---|---|
| `CONTROL_API_GRPC_TLS_CERTIFICATE_FILE`, `CONTROL_API_GRPC_TLS_PRIVATE_KEY_FILE` | none | the PEM chain and the PKCS#8 key the port serves with |
| `CONTROL_API_GRPC_TLS_RELOAD_INTERVAL` | 1m | how often the two files are read again; a setting, not a measurement |
| `CONTROL_API_GRPC_PLAINTEXT` | false | local development: plaintext, and on the loopback address only |
| `BILLING_CONTROL_API_CA_FILE` | none | the CA billing trusts for the control API; without it, or plaintext, billing does not start |
| `BILLING_CONTROL_API_PLAINTEXT` | false | local development: billing speaks plaintext |

**With no certificate and no plaintext setting, the control API does not start.**
Falling back to plaintext would look like a working deployment, and turning gRPC off would look like a network fault to
its callers.
The message names the three ways out: a certificate, `CONTROL_API_GRPC_ENABLED=false`, or the plaintext setting.
Both services refuse a certificate or a CA beside the plaintext setting, because one of the two would silently lose.

**Plaintext listens on the loopback address only.**
A development setting left on in a cluster then leaves the port unreachable from other Pods instead of quietly open.
`kubectl port-forward` still reaches it, because it connects inside the Pod.

**A rotated certificate is served without a restart.**
The files are compared by content, and a new pair is installed only when the key belongs to the certificate and
the certificate is within its dates.
A pair read halfway through a rotation is therefore skipped and read again at the next interval, and a broken file
leaves the previous certificate in service with an error in the log.
grpc-java's own file watcher (`AdvancedTlsX509KeyManager` with an executor) does not compare the key with the
certificate and enforces an interval of at least a minute, so only its key manager is used.
A certificate that expires while nothing replaces it is logged as an error at every interval, because no reload fails
then and only the clients would notice.

**TLS 1.2 is the floor.**
It is the gRPC library's own, for HTTP/2 needs it, and `GrpcTransportTest.tlsBelow12IsRefused` keeps an upgrade from
lowering it unseen.

**Billing names its CA.**
Without one the JVM's trust store would decide, which never holds a private CA, so a forgotten setting would surface as
`UNAVAILABLE` in the nightly run; billing refuses to start instead and names the setting.

| Alternative | Why not |
|---|---|
| Mutual TLS as the caller's identity | a CI job and a CronJob would each need a certificate issued and rotated for them, while both platforms already give them a signed token (#964, #965) |
| TLS ended by a sidecar or a mesh | the control API runs as one Deployment and the cluster has no mesh; the hop from the proxy to the process would stay outside what the client verifies |
| cert-manager in every kind rehearsal | a cluster that lives for one run needs one certificate; `hack/lib/grpc-tls.sh` issues it with `openssl` |

Issue and rotation for kind and for EKS are described in `services/control-api/README.md`.

### Verification of the transport

| Acceptance line of #963 | Covered by |
|---|---|
| A client that trusts the serving CA completes calls over TLS | `GrpcTlsTest.aClientThatTrustsTheServingCaCompletesCalls`, `ControlApiChannelTest.aTrustedControlApiIsReadOverTls`, every call of the kind rehearsal |
| A client that does not trust the CA, or expects another name, fails the handshake | `GrpcTlsTest.aClientThatDoesNotTrustTheCaFailsTheHandshake` and `aClientThatExpectsAnotherNameFailsTheHandshake`, the same two cases in `ControlApiChannelTest`, step 3b of the rehearsal |
| A plaintext connection to the default configuration is refused | `GrpcTlsTest.aPlaintextConnectionToTheDefaultConfigurationIsRefused` and `withoutACertificateThePortDoesNotStart`, step 3b of the rehearsal |
| Mutation: the client does not verify the name | the name cases of both test classes turn red |

The handshake tests require a TLS error in the status's causes, because `UNAVAILABLE` alone is also what a server that
is not there gives.

### Limits of the transport

- The REST port is still plaintext.
- There is no metric for the certificate's expiry; the error in the log is the only sign.
- Issue and rotation through cert-manager on EKS are documented and have not been run.
- A connection that is already open keeps the certificate it was made with until it closes.
- The client reads its CA file when it starts, so replacing the CA needs a period in which clients trust both.

## Caller identity (#964)

**Invariant.**
A gRPC call acts as the caller that the control API's own configuration binds to the issuer and subject of a verified
token, and as nobody else.

**A caller proves itself with a signed bearer token.**
`TokenCallers` checks the signature against the issuer's keys (RS256 or ES256, never an algorithm the token chooses),
the issuer, the audience, and the times, with 30 s allowed between the two clocks.
A token without an expiry is refused, because it would be good for ever.

**The tenant comes from the configuration and never from the token.**
The issuers this is for, a CI platform and a Kubernetes apiserver, say which repository or ServiceAccount a workload is
and know nothing of tenants.
`control-api.tokens.issuers` lists each issuer with the callers it may speak for: the exact subject, a role, a tenant,
and any further claims the token must carry.
A `tenant` or `role` claim in a token decides nothing.

**Three issuers, each trusted for one kind of caller** (decided on 2026-12-25; no Keycloak and no policy engine of our own).

| `kind` | Issuer | Subject a binding may name | Why the shape is checked |
|---|---|---|---|
| `PERSON` | Google OIDC | the opaque `sub` | an email address can pass to someone else, and a `sub` cannot |
| `PIPELINE` | GitHub Actions OIDC | a repository with a branch, or with an environment and the `ref` claim pinned | a subject that names the environment leaves out the branch, so any branch let into it would pass |
| `WORKLOAD` | the cluster's apiserver, for this API's audience | a ServiceAccount | a node or a user of the same apiserver is no workload |

`CallerKind` checks each binding at startup, so an issuer cannot be configured to name another kind's callers, and no
binding may pin `email`, `preferred_username` or `upn`.
At run time a subject is looked up under its own issuer only, so a pipeline that signs a ServiceAccount's name is nobody.

**One place ties an identity to a tenant.**
The REST port authenticates password accounts and had no token verification to reuse.
What it had is the `Caller` that every permission is decided on, and the startup rule for its role and tenant; that rule
is now `Caller.bound`, used for the accounts and for the token callers alike.
What a role may do is unchanged; `RolePermissions` holds it ("The way to #1091" below).

**What each refusal says.**

| Case | Status | Why |
|---|---|---|
| no token; unsigned, altered, expired, not valid yet, or of another key, issuer or audience | `UNAUTHENTICATED` | who sent it is not proven; the caller is not told which check failed, and the log says it, without the token |
| a proven identity that is bound to no caller, or lacks a claim its binding asks for | `PERMISSION_DENIED` | a new token would not help; the log names the issuer, and the subject of a workload only |
| a caller acting on another tenant | `PERMISSION_DENIED` | the existing rule |
| the issuer's keys cannot be read, or not again so soon for an unknown key ID | `UNAVAILABLE` | nothing can be said of the token, and a retry may succeed |

**The audit actor is `<issuer>#<subject>`.**
A subject is unique only within its issuer, and startup refuses a password account that has a token caller's name.
The actor is part of the hash an operation ID is remembered with (`2026-12-22-release-safety-design.md`), so a write
begun with a password and retried with a token is refused as a different request; finish such retries before switching.

**No person reaches the log.**
A Google `sub` and a repository under someone's own name both say who a caller is, so an unbound token's subject is logged
for a `WORKLOAD` only, a refused configuration is named by its place in the list, and `Caller.toString` leaves the name
out.
The audit log is the one place that names every caller, because that is its purpose; it is a table only administrators
read through the API.

**Passwords are off by default** and come back only with `CONTROL_API_GRPC_BASIC_AUTH=true`, for local development.
That setting is refused without `CONTROL_API_GRPC_PLAINTEXT=true`, which confines the port to the loopback address, so a
setting left on cannot open a second way in for other Pods.
The REST port still takes passwords, until #903 signs people in there; an empty `control-api.users` switches them off.
Without an issuer and without that setting the port starts, logs that every call is refused, and refuses every call.
It does not stop the start, unlike a missing certificate, because nothing unsafe follows from it and a deployment whose
callers all use REST needs no issuer.

**Where the keys come from.**

| Issuer | Keys | Used for |
|---|---|---|
| a public OIDC issuer (GitHub Actions, an EKS cluster) | `jwk-set-uri`, https only, cached for 5 minutes and fetched again for an unknown key ID | #965, #966, billing on EKS |
| a kind cluster's apiserver | `jwk-set-file`, written by `hack/lib/kube-token-issuer.sh` and read for every token | the rehearsals and billing on kind |
| a key made by the test run | the same file setting | the unit tests (`TestIssuer`) |

An apiserver signs the tokens of its ServiceAccounts for any audience asked for, so a kind run has a real issuer without
running one, and a caller is a ServiceAccount with no right in the cluster.
Neither unknown key IDs nor an outage can make the control API flood an issuer: it is asked twice in 30 s at most.
One fetch may take 3 s in all, and a call waits 4 s at most for a fetch another call began, so an issuer that hangs holds a
call for 7 s and not for its whole 10 s.
Keys are not kept past their 5 minutes when the issuer is away: every call is then `UNAVAILABLE`, because an issuer may
have withdrawn a key in the meantime.

| Alternative | Why not |
|---|---|
| A tenant claim in the token | the tenant would be decided wherever tokens are minted, by issuers that know nothing of tenants |
| Subject patterns (`repo:org/*`) | a new branch or fork would become a caller without anyone deciding it |
| Spring's resource-server starter | it puts a token filter on the REST port; the decoder and validators it uses are used here directly |
| Opaque tokens and introspection | a network call to the issuer on every call |
| The `TokenReview` API of the cluster | accepts only that cluster's tokens, so CI would need a second path |

### The way to #1091

#1091 moves the permissions into Kubernetes RBAC and asks for them with a SubjectAccessReview.
This branch does not do that.
It leaves one seam: `Permissions.allows(caller, verb, resource, tenant)`, phrased as such a review is, over the virtual
resources `apikeys`, `releases`, `usage`, `audit` and `tenants`.
Every permission REST and gRPC check goes through `Access` to it, `RolePermissions` is the only implementation, and an
`ArchitectureTest` rule fails when any other package reads a caller's role to decide.
`Access` refuses when the question fails, so an apiserver that does not answer already means no.

| This branch | What #1091 changes |
|---|---|
| A caller's role and tenant are in `control-api.tokens` | **This contradicts #1091**, which reads membership from RoleBindings only. It is a bridge: both fields go, and with them `RolePermissions` and `Caller.bound` |
| An identity that is not listed is `PERMISSION_DENIED` before any handler | It becomes a caller with no RoleBinding, refused by the review instead; the shape rules of `CallerKind` then have to be applied to each token's subject and not to the list |
| `claims` pins what a pipeline's subject leaves open | RBAC cannot express it, so a pipeline keeps an entry here, or its platform is set to sign the branch into the subject |
| The name is `<issuer>#<subject>` | It can be the `User` of a RoleBinding as it is. The cluster's own ServiceAccounts already have a name in RBAC, and #1091 has to choose which of the two it asks about |
| `ModelReleaseService` takes the caller's one tenant and finds its namespace | It asks about the tenant that owns the namespace instead, because a RoleBinding may give a caller several |
| `isAdmin` asks for every resource at once | Creating tenants, reconciling usage and republishing keys each get a verb of their own |

### What a pipeline and a person need

`services/control-api/README.md`, "Callers", has the three entries.
Which claims a release pipeline pins beyond `ref` is #965's decision, and no token of GitHub or Google has been used here.
The release client is `ReleaseCli`, which takes the token from `RELEASE_CLI_TOKEN`.
A person's token reaches the gRPC port only from a client that has one, and the console that gets it is #903.

### Verification of the identity

| Acceptance line of #964 | Covered by |
|---|---|
| An unsigned, expired, wrong-issuer or wrong-audience token ends the call `UNAUTHENTICATED` | `GrpcTokenTest`: `anUnsignedTokenIsUnauthenticated`, `anExpiredTokenIsUnauthenticated`, `aTokenOfAnotherIssuerIsUnauthenticated`, `aTokenForAnotherAudienceIsUnauthenticated`, `aTokenSignedByAnyoneElseIsUnauthenticated`; steps 3c and 17 of the rehearsal, except the wrong issuer; its recorded run is of commit `200e87ae1`, before `kind` was added |
| A valid token for tenant A calling on tenant B's deployment ends `PERMISSION_DENIED` | `GrpcTokenTest.aTokenIsDeniedOnAnotherTenantsDeployment`; step 4 of the rehearsal |
| A valid token for tenant A on its own deployment is served | `GrpcTokenTest.aTokenReleasesOnItsOwnTenantsDeployment`; steps 5 to 7 of the rehearsal |
| Mutation: accepting an expired token turns a test red | `anExpiredTokenIsUnauthenticated` turns red |

| Decision of 2026-12-25 | Covered by |
|---|---|
| Another repository, environment or branch of the CI platform is nobody | `GrpcTokenTest.aPipelineIsServedOnlyForItsRepositoryEnvironmentAndBranch` |
| Mutation: not comparing the bound `repository_id` claim turns a test red | run on 2026-12-29 at `4d7fbc985`: `TokenCallers.authenticate` made to skip that one claim; `GrpcTokenTest` went from 21 passed to 20 passed and 1 failed, `aPipelineIsServedOnlyForItsRepositoryEnvironmentAndBranch`, on the case "a repository made anew under the old name", which was answered OK; restored, 21 passed |
| A ServiceAccount of another namespace is nobody | `aServiceAccountOfAnotherNamespaceIsDenied` |
| An issuer speaks for its own kind of caller only | `anIssuerCannotSpeakForAnothersCallers`, `TokenCallersTest.anIssuerMayNameOneKindOfCallerOnly` |
| A person is known by subject and never by email | `aPersonIsKnownBySubjectAndNeverByEmail` |
| The clocks may differ by 30 s and no more | `theClocksMayDifferByTheSkewAndNoMore` |
| An issuer that is down or hangs is neither flooded nor waited for | `TokenCallersTest.anIssuerThatIsDownIsNotAskedForEveryCall`, `anIssuerThatHangsHoldsNoCallerForLong` |
| No token and no person in the log | `noTokenAndNoClaimThatNamesAPersonReachesTheLog` |
| REST and gRPC ask one function, and no answer is a refusal | `PermissionsTest` |
| Passwords only on the loopback port | `GrpcTransportTest.passwordsAreAcceptedOnTheLoopbackPortOnly` |

The refused tokens were refused before this change too, because the port refused every token.
Each of those tests therefore first requires the unspoiled token of the same caller to be served, and that is where it
fails on the base.

### Limits of the identity

- A token is checked when a call starts, so a stream that began with a good one runs on after it expires, for at most
  `CONTROL_API_GRPC_MAX_STREAM_DURATION` (5m).
- A token can be used again by whoever holds it until it expires; nothing binds it to its connection.
- Removing a caller takes a restart, because the bindings are read at startup.
- A key an issuer withdraws is still accepted for up to 5 minutes when it is fetched, and at once when it is a file.
- A ServiceAccount's token stays good until it expires after its Pod or the account is deleted, because only the
  apiserver that signed it knows; the 1 hour of billing's token bounds that.
- A workload's or pipeline's token that names several audiences is accepted when this API's is one of them, so its other
  recipients could replay it; a person's is refused (`2026-12-26-console-oidc-sign-in-design.md`).
- A call refused before it has a caller is logged and not written to the audit log.
- Fetching keys over https is tested with a stand-in for the network, and no public issuer has been called.
- The REST port still authenticates by password over plaintext; tokens there belong to the console's sign-in (#903).
