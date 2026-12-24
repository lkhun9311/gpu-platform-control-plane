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
