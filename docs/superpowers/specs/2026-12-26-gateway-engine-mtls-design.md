# Mutual TLS between the gateway and the engines

Date: 2026-12-26.
Issue: #992.
Status: implemented and tested in Go and against a real API server.
The kind rehearsal, `hack/engine-mtls-kind.sh`, is written and has not been run.

## The threat

The gateway sends prompts to engines over plain HTTP and reads completions the same way.
Two things follow.

- Whoever can read the node network reads every prompt and completion.
- An engine cannot tell who is calling.
  The policy `allow-gateway-to-engines` admits any Pod with the gateway's label in a namespace with the platform's role label.
  It also does nothing on a CNI that does not enforce NetworkPolicy.

A third one is less obvious: the gateway cannot tell who is answering.
A changed Service or EndpointSlice leads prompts to another Pod without a sign.

## Decision

`spec.engineTransport: MTLS` puts a proxy of the platform's, `cmd/engineproxy`, in front of the engine as a sidecar.
The proxy ends TLS on the Pod's address, accepts one client identity and forwards to the engine on the loopback address.
cert-manager issues every certificate from one CA (`config/engine-mtls`).
Absent or `HTTP` is the behaviour from before.

```
gateway ── TLS 1.3, both sides verified ──> POD_IP:port  engine-proxy ── HTTP ──> 127.0.0.1:port  engine
kubelet, Prometheus, autoscaler ── HTTP ──> POD_IP:18081 engine-proxy ── /health, /metrics ──> the same
```

### Why a sidecar and not the engine's own TLS

vLLM can end TLS itself.
Its v0.27.1 source has `--ssl-certfile`, `--ssl-keyfile`, `--ssl-ca-certs`, `--ssl-cert-reqs` and `--enable-ssl-refresh`, and the last one reloads changed files.
It was rejected for four reasons.

1. It covers one engine.
   Triton's documentation describes TLS for its gRPC endpoint only (`--grpc-use-ssl`, `--grpc-use-ssl-mutual`), and for the rest it points to a gateway or proxy in front.
   This gateway speaks HTTP.
   The generic container is any image, with no TLS contract at all.
2. It checks the CA and not the caller.
   `--ssl-cert-reqs` asks for a certificate the CA signed, and has no setting for whose it is.
   Every other client certificate of that CA would open every engine.
3. It gives the private key to the engine's container, whose image the tenant chooses.
4. It leaves the kubelet without a probe.
   Its HTTPS probe presents no client certificate, and vLLM has one listener for everything.

The price of the sidecar is one more process per engine, one more hop on the loopback address and one more image to publish.
Its latency has not been measured.

Other alternatives:

| Alternative | Why not |
|---|---|
| A service mesh | It would do this and much more. It needs a control plane, an injected proxy in every Pod and a second place where traffic policy lives. The issue asks for one hop. |
| Envoy or nginx as the sidecar | Either works. The checks here are about a hundred lines of Go that the repository can test with real handshakes, while a proxy's configuration can be tested only by running it. |
| WireGuard or IPsec in the CNI | It encrypts between nodes and says nothing about which Pod is calling. |
| One Issuer per tenant | A CA Issuer reads its key from its own namespace, so each tenant's namespace would hold a copy of the CA's key. |

### Why an engine cannot be reached around the proxy

The proxy and the engine use the same port number on different addresses.
The proxy is a native sidecar with a startup probe, so it holds `POD_IP:port` before the engine starts.
The engine gets `--host=127.0.0.1`.
An engine that ignores the flag and listens on every address fails with `address already in use`, so it does not start.
An image that does not know the flag usually exits as well.
Both end in an engine that never becomes ready, and neither in an open port.

The same number has a second use: the Service, the named port and the network policies stay as they are.

### Which names are verified

| Certificate | Name | Usage |
|---|---|---|
| engine | DNS `<name>.<namespace>.svc` | server auth |
| gateway | URI `spiffe://gpuaas/gateway` | client auth |

The gateway dials `<name>.<namespace>.svc`, and Go verifies that host against the certificate.
The connection goes to a Pod behind the Service, and the name stays the one that was dialled.
An engine of another tenant has another namespace in its name, so its certificate is refused.
Another engine of the same tenant is refused in the same way.

The proxy checks three things: the CA, the client-auth usage and the URI.
An engine's certificate fails the second check, so one engine cannot open another.

### The CA's reach

One ClusterIssuer signs for every tenant, so whoever may create a Certificate or a CertificateRequest can obtain the gateway's name.
The tenant role grants nothing in `cert-manager.io`.
cert-manager's chart adds its kinds to the built-in roles `admin` and `edit`, so a tenant given `edit` later would get that right.
The admission policy `tenant-certificates` refuses it to every identity with a `tenant:` group.
The CA's key stays in cert-manager's namespace.
The operator now may write Certificates in every namespace, so a compromised operator can obtain the gateway's name.
It could already replace any engine.

### The other readers

| Reader | Path |
|---|---|
| kubelet, engine probes | `GET :18081/health`, passed to the engine |
| kubelet, proxy probes | `GET :18081/live` once both ports are held, `GET :18081/ready` while the certificate is valid |
| Prometheus | `GET :18081/metrics`. No scrape job for engines exists in `config/`, and `allow-monitoring` admits every port |
| the operator's autoscaler | `GET :18081/metrics`, chosen by an annotation on each Pod. `allow-manager-to-engines` now lists the port |
| the gateway's kv-aware scraper | the serving port, with the gateway's certificate |
| llm-d's endpoint picker | none. It reads metrics on the serving port and has no client certificate, so the CRD refuses `Delegated` with `MTLS` |
| an external autoscaler, such as KEDA over Prometheus | whatever Prometheus read |

Port 18081 is plain HTTP and passes `/health` and `/metrics` only.
Metrics name the model and its load, and hold no prompt.

### Renewal

cert-manager renews at two thirds of the 90 days, with a new key each time.
The kubelet projects the new Secret, and both sides read their files again within a second of a request.

- The gateway gets a new connection pool for a new certificate.
  The old pool closes what is idle now, and the rest as each running response ends.
- The proxy uses the new certificate for each new handshake.
  On a connection made with an earlier one it answers `Connection: close`.
  Such a connection serves at most one more response.
  Closing it at once was rejected, because a request just arriving on it would be lost, and a completion is not retried.
- A running stream is never touched.

The proxy logs one line for each new pair of serial numbers, so a renewal can be followed.

### What fails, and how it is named

Nothing falls back to plain HTTP.

| Failure | Answer |
|---|---|
| the gateway has no `--engine-tls-dir` | 503 `engine_tls_not_configured` |
| the directory is empty at start | the gateway and the proxy exit with `engine_tls_certificate_missing` |
| the gateway's certificate has expired | 503 `engine_tls_certificate_expired` |
| the engine's certificate has expired | new handshakes fail, a kept connection gets 503 `engine_tls_certificate_expired`, and the Pod leaves its Service |
| the engine's certificate is not the right one, or it speaks no TLS | 502 `engine_tls_handshake_failed` |
| the engine refuses the gateway's certificate | 502 `engine_tls_peer_refused` |
| the gateway's certificate expired on a connection still in use | 401 `engine_tls_client_certificate_expired` |
| the operator runs without its two flags | the deployment is Degraded with `EngineTLSUnavailable`, and nothing is rendered |
| cert-manager has not issued the certificate | the Pod waits for its Secret, and `EngineTransportInForce` is False with `EngineCertificateNotReady` and cert-manager's own words |

A renewed file that cannot be read or does not match its key leaves the last good certificate in use until that expires.

A fallback to a second deployment stays possible, except from one with MTLS to one without it.
Otherwise whoever can make the first one unreachable could have the prompt sent in the clear.

### Turning it on and off

1. Apply `config/engine-mtls`. It needs cert-manager.
2. Start the operator with `--engine-mtls-issuer=gpuaas-engine-ca` and `--engine-proxy-image=<Dockerfile.engine-proxy, by digest>`.
3. Run the gateway from `config/gateway-engine-mtls`.
4. Render the tenant bundles again, so that the autoscaler reaches port 18081.
5. Set `spec.engineTransport: MTLS` on a deployment.

`status.engineTransport` is `MTLS` while any engine may expect TLS.
The operator writes it before it renders the first one, and takes it back when none serves any more.
The condition `EngineTransportInForce` is True when every engine has it.
The gateway uses TLS while the spec or the status says `MTLS`, and looks again after a request has waited in admission and before it enters a fallback.
So a change in either direction refuses requests while engines of the other kind still serve, and never sends a prompt in the clear to an engine that expects TLS.
To avoid the gap, serve the model from a second deployment with `MTLS` and delete the first.

## Limits

- A change of `engineTransport` in place is an outage for that deployment until its rollout ends.
- `Delegated`, KServe and `engine.triton` are refused with `MTLS`.
  Triton needs a review of the flags that hold its server on the loopback address, and its rendering has to pass through `setEngineTLS`.
- Between the proxy and the engine the traffic is plain HTTP inside the Pod's network namespace.
- If the proxy's container crashes, an engine image that keeps retrying to listen on every address could take the port before the proxy is back.
  The gateway would then refuse it, and other callers would be held off by the network policies alone.
- The engine answers behind a proxy that accepts connections, so an engine that has just died gives 502 and not a refused connection.
  The gateway falls back to a second deployment only for the latter, so requests fail until the readiness probe takes the Pod out.
- The CA certificate lasts ten years and keeps its key when it is renewed.
  Replacing the CA's key refuses traffic until every certificate is issued again.
- cert-manager leaves a Secret behind when its Certificate is deleted, unless it runs with `--enable-certificate-owner-ref`.
- There is no revocation. A stolen key works until its certificate expires, or until the CA is replaced.
- A tenant may leave its deployment on `HTTP`. Nothing forces `MTLS` on a namespace yet.
- The proxy is a native sidecar, which Kubernetes runs by default from v1.29. An older cluster would never start the engine.
- No workflow publishes the proxy's image yet.

## Sources, read on 2026-12-26

- vLLM v0.27.1: `vllm/entrypoints/openai/cli_args.py`, `vllm/entrypoints/serve/utils/ssl.py`.
- Triton: [secure deployment](https://github.com/triton-inference-server/server/blob/main/docs/customization_guide/deploy.md) and [protocols](https://github.com/triton-inference-server/server/blob/main/docs/customization_guide/inference_protocols.md).
- cert-manager: <https://cert-manager.io/docs/usage/certificate/>.
- Kubernetes sidecars, stable since v1.33: <https://kubernetes.io/docs/concepts/workloads/pods/sidecar-containers/>.
