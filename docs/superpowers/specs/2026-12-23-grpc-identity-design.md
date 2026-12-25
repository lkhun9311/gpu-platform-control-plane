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

**One place ties an identity to a tenant.**
The REST port authenticates password accounts and had no token verification to reuse.
What it had is the `Caller` that every permission is decided on, and the startup rule for its role and tenant; that rule
is now `Caller.bound`, used for the accounts and for the token callers alike.
The permissions are unchanged: `Access` and `ModelReleaseService` decide on the caller's role and tenant, and on the
tenant that owns the namespace a release names.

**What each refusal says.**

| Case | Status | Why |
|---|---|---|
| no token; unsigned, altered, expired, not valid yet, or of another key, issuer or audience | `UNAUTHENTICATED` | who sent it is not proven; the caller is not told which check failed, and the log says it |
| a proven identity that is bound to no caller, or lacks a claim its binding asks for | `PERMISSION_DENIED` | a new token would not help; the log names the issuer and subject an operator would have to bind |
| a caller acting on another tenant | `PERMISSION_DENIED` | the existing rule |
| the issuer's keys cannot be read, or not again so soon for an unknown key ID | `UNAVAILABLE` | nothing can be said of the token, and a retry may succeed |

**The audit actor is `<issuer>#<subject>`.**
A subject is unique only within its issuer, and startup refuses a password account that has a token caller's name.
The actor is part of the hash an operation ID is remembered with (`2026-12-22-release-safety-design.md`), so a write
begun with a password and retried with a token is refused as a different request; finish such retries before switching.

**Passwords are off by default** and come back only with `CONTROL_API_GRPC_BASIC_AUTH=true`, for local development.
The REST port still takes them.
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
Unknown key IDs cannot make the control API flood an issuer: the fetches are rate limited to a few in 30 s.

| Alternative | Why not |
|---|---|
| A tenant claim in the token | the tenant would be decided wherever tokens are minted, by issuers that know nothing of tenants |
| Subject patterns (`repo:org/*`) | a new branch or fork would become a caller without anyone deciding it |
| Spring's resource-server starter | it puts a token filter on the REST port; the decoder and validators it uses are used here directly |
| Opaque tokens and introspection | a network call to the issuer on every call |
| The `TokenReview` API of the cluster | accepts only that cluster's tokens, so CI would need a second path |

### What #965 and #966 configure

A pipeline's binding names the subject its platform signs and pins the claims a subject leaves open, for example:

```yaml
control-api:
  tokens:
    issuers:
      - issuer: https://token.actions.githubusercontent.com
        audience: control-api
        jwk-set-uri: https://token.actions.githubusercontent.com/.well-known/jwks
        callers:
          - subject: "repo:<owner>/<repository>:environment:release"
            role: TENANT_ADMIN
            tenant: <tenant>
            claims:
              - {name: job_workflow_ref, value: "<owner>/<repository>/.github/workflows/release.yml@refs/heads/main"}
```

Which subject and claims to pin is #965's decision, and no token of that platform has been used here.
The client is `ReleaseCli`, which takes the token from `RELEASE_CLI_TOKEN`.

### Verification of the identity

| Acceptance line of #964 | Covered by |
|---|---|
| An unsigned, expired, wrong-issuer or wrong-audience token ends the call `UNAUTHENTICATED` | `GrpcTokenTest`: `anUnsignedTokenIsUnauthenticated`, `anExpiredTokenIsUnauthenticated`, `aTokenOfAnotherIssuerIsUnauthenticated`, `aTokenForAnotherAudienceIsUnauthenticated`, `aTokenSignedByAnyoneElseIsUnauthenticated`; steps 3c and 17 of the rehearsal, except the wrong issuer |
| A valid token for tenant A calling on tenant B's deployment ends `PERMISSION_DENIED` | `GrpcTokenTest.aTokenIsDeniedOnAnotherTenantsDeployment`; step 4 of the rehearsal |
| A valid token for tenant A on its own deployment is served | `GrpcTokenTest.aTokenReleasesOnItsOwnTenantsDeployment`; steps 5 to 7 of the rehearsal |
| Mutation: accepting an expired token turns a test red | `anExpiredTokenIsUnauthenticated` turns red |

The refused tokens were refused before this change too, because the port refused every token.
Each of those tests therefore first requires the unspoiled token of the same caller to be served, and that is where it
fails on the base.

### Limits of the identity

- A token is checked when a call starts, so a stream that began with a good one runs on after it expires, for at most
  `CONTROL_API_GRPC_MAX_STREAM_DURATION` (5m).
- A token can be used again by whoever holds it until it expires; nothing binds it to its connection.
- Removing a caller takes a restart, because the bindings are read at startup.
- A call refused before it has a caller is logged and not written to the audit log.
- Fetching keys over https is tested with a stand-in for the network, and no public issuer has been called.
- The REST port still authenticates by password over plaintext; tokens there belong to the console's sign-in (#903).
