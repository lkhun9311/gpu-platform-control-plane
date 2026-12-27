"""K: the engine side of serving in detail: mutual TLS to an engine, a rollout on a full GPU node, a Triton engine's Pod and the served revision check."""
from engine import INK, Diagram, chain

BADGES = {}
GW = 'go:internal/gateway/'
CTL = 'go:internal/controller/'
TLS = CTL + 'inference_engine_tls.go#'
CAP = CTL + 'inference_capacity.go#'
TRI = CTL + 'inference_triton.go#mutateTritonDeployment'
CA = 'k8s:config/engine-mtls/ca.yaml#'
MAIN = 'services/control-api/src/main/'
REL = f'{MAIN}kotlin/io/github/lkhun9311/gpuaas/controlapi/release/'
CHECK = f'text:{MAIN}java/io/github/lkhun9311/gpuaas/controlapi/release/ServedRevisionService.java#class ServedRevisionService'


def mutual_tls(d):
    d.group('mt', 24, 72, 1552, 568, 'Mutual TLS, gateway to engine', 'crd:InferenceDeployment#spec.engineTransport', icon='lock', stroke='#1A73E8', rx=8)
    y1, y2, y3 = 152, 408, 528
    gw = d.node('gw', 96, y1, 'deploy', ['Gateway'], 'k8s:config/gateway-engine-mtls/deployment-patch.yaml#Deployment/gateway', owner='mt')
    sv = d.node('sv', 352, y1, 'svc', ['Engine', '+Service'], CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.mutateService', owner='mt')
    d.group('pod', 560, 112, 480, 256, 'Engine Pod', TLS + 'InferenceDeploymentReconciler.setEngineTLS', icon='pod', stroke=INK, dash='6 4', rx=8, parent='mt')
    px = d.node('px', 616, y1, 'proxy', ['Engine proxy', 'sidecar'], ['go:cmd/engineproxy/main.go#run', 'go:internal/enginetls/proxy.go#NewProxy'], owner='pod')
    en = d.node('en', 920, y1, 'vllm', ['Engine', 'loopback only'], ['text:internal/controller/inference_engine_tls.go#engineLoopbackArg = "--host=127.0.0.1"', TLS + 'InferenceDeploymentReconciler.setEngineTLS'], owner='pod')
    d.edge('t1', [d.R(gw), d.L(sv)], 'req', 'gw', 'sv', [GW + 'enginetls.go#engineRoundTripper.RoundTrip', 'go:internal/enginetls/transport.go#Transport.RoundTrip'], heads='both', label='mutual TLS', label_at=(248, y1 + 16))
    d.edge('t2', [d.R(sv), d.L(px)], 'req', 'sv', 'px', 'go:internal/enginetls/proxy.go#Proxy.serverConfigWith', heads='both', label='mutual TLS', label_at=(480, y1 + 16))
    d.edge('t3', [d.R(px), d.L(en)], 'req', 'px', 'en', 'go:internal/enginetls/proxy.go#Proxy.serveGateway', heads='both', label='HTTP inside the Pod', label_at=(792, y1 + 16))
    d.group('rd', 1144, 240, 408, 128, 'Readers without a certificate', 'go:internal/enginetls/proxy.go#Proxy.OpsHandler', stroke='#7D8998', dash='6 4', rx=8, parent='mt')
    d.node('kl', 1216, 272, 'kubelet', ['Kubelet', 'probes'], TLS + 'InferenceDeploymentReconciler.setEngineTLS', owner='rd')
    d.node('as', 1416, 272, 'pulse', ['Autoscaler', 'metrics'], TLS + 'engineMetricsPort', owner='rd')
    d.edge('t4', [(1144, 304), (656, 304), d.U(px, 16)], 'otel', 'rd', 'px', ['text:internal/enginetls/material.go#OpsPort = 18081', 'go:internal/enginetls/proxy.go#Proxy.ServeOps'], label='health and metrics, HTTP 18081', label_at=(824, 296))

    gc = d.node('gc', 96, y2, 'secret', ['Client', '+certificate'], 'k8s:config/gateway-engine-mtls/certificate.yaml#Certificate/gateway-engine-client?spec.secretName=gateway-engine-client-tls', owner='mt')
    cm = d.node('cm', 352, y2, 'cog', ['cert-manager'], 'k8s:config/argocd/cert-manager.yaml#Application/cert-manager', owner='mt')
    ec = d.node('ec', 616, y2, 'secret', ['Server', '+certificate'], TLS + 'engineSecretName', owner='mt')
    d.edge('c1', [d.T(gc), d.U(gw)], 'ctrl', 'gc', 'gw', 'text:config/gateway-engine-mtls/deployment-patch.yaml#secretName: gateway-engine-client-tls', label='mounted', label_at=(130, 320), label_anchor='start')
    d.edge('c2', [d.T(ec, -16), d.U(px, -16)], 'ctrl', 'ec', 'px', TLS + 'InferenceDeploymentReconciler.setEngineTLS', label='mounted', label_at=(632, 392), label_anchor='start')
    d.edge('c3', [d.L(cm), d.R(gc)], 'ctrl', 'cm', 'gc', 'k8s:config/gateway-engine-mtls/certificate.yaml#Certificate/gateway-engine-client?spec.issuerRef.name=gpuaas-engine-ca', label='issues and renews', label_at=(248, y2 + 16))
    d.edge('c4', [d.R(cm), d.L(ec)], 'ctrl', 'cm', 'ec', TLS + 'InferenceDeploymentReconciler.mutateCertificate', label='issues and renews', label_at=(508, y2 + 16))
    bi = d.node('bi', 96, y3, 'crd', ['Bootstrap', '+issuer', 'self-signed'], CA + 'ClusterIssuer/gpuaas-engine-ca-bootstrap', owner='mt')
    cc = d.node('cc', 224, y3, 'key', ['CA key and', '+certificate'], CA + 'Certificate/gpuaas-engine-ca?spec.isCA=true&metadata.namespace=cert-manager', owner='mt')
    ci = d.node('ci', 352, y3, 'crd', ['Engine CA', 'ClusterIssuer'], CA + 'ClusterIssuer/gpuaas-engine-ca?spec.ca.secretName=gpuaas-engine-ca', owner='mt')
    ce = d.node('ce', 616, y3, 'crd', ['Certificate', 'one per deployment'], TLS + 'InferenceDeploymentReconciler.prepareEngineTLS', owner='mt')
    wp = d.node('wp', 768, y3, 'shield', ['Writer policy', 'at admission'], 'k8s:config/engine-mtls/certificate-writers.yaml#ValidatingAdmissionPolicy/engine-ca-writers', owner='mt')
    op = d.node('op', 920, y3, 'deploy', ['Operator'], 'k8s:config/manager/manager.yaml#Deployment/controller-manager', owner='mt')
    d.edge('i1', [d.R(bi), d.L(cc)], 'ctrl', 'bi', 'cc', CA + 'Certificate/gpuaas-engine-ca?spec.issuerRef.name=gpuaas-engine-ca-bootstrap')
    d.edge('i2', [d.L(ci), d.R(cc)], 'assoc', 'ci', 'cc', CA + 'ClusterIssuer/gpuaas-engine-ca?spec.ca.secretName=gpuaas-engine-ca')
    d.edge('i3', [d.U(cm), d.T(ci)], 'ctrl', 'cm', 'ci', 'manual: cert-manager signs through the issuer that a Certificate names')
    d.edge('i4', [d.L(ce), d.R(ci)], 'assoc', 'ce', 'ci', TLS + 'InferenceDeploymentReconciler.mutateCertificate', label='names the issuer', label_at=(508, y3 + 16))
    d.edge('i5', [d.L(op), d.R(wp)], 'ctrl', 'op', 'wp', TLS + 'InferenceDeploymentReconciler.prepareEngineTLS')
    d.edge('i6', [d.L(wp), d.R(ce)], 'ctrl', 'wp', 'ce', 'k8s:config/engine-mtls/certificate-writers.yaml#ValidatingAdmissionPolicy/engine-ca-writers')
    d.table('ck', 1064, 432, 488, 168, 'What each check accepts', [(16, 'Where'), (176, 'Accepts only')], [
        (('Engine proxy', 'the gateway identity'), ['go:internal/enginetls/proxy.go#Proxy.serverConfigWith', 'text:config/gateway-engine-mtls/certificate.yaml#spiffe://gpuaas/gateway']),
        (('Gateway', 'the name of that Service'), ['go:internal/enginetls/transport.go#clientConfig', TLS + 'engineHost']),
        (('Writer policy', 'writers with the RBAC verb'), 'text:config/engine-mtls/certificate-writers.yaml#authorizer.group('),
        (('Fallback', 'engines behind mutual TLS'), GW + 'enginetls.go#wantsTLS')], 'go:internal/enginetls/material.go#Open', parent='mt')


def rollout(d):
    top = 656
    d.group('ro', 24, top, 1552, 320, 'Rollout without a spare GPU', 'path:docs/superpowers/specs/2026-12-26-capacity-aware-rollout-design.md', icon='refresh', stroke='#8C4FFF', rx=8)
    y1, y2 = top + 96, top + 216
    strat = CTL + 'inference_engine.go#engineStrategy'
    inf = d.node('inf', 96, y1, 'crd', ['Inference', '+Deployment', 'capacity policy'], 'crd:InferenceDeployment#spec.engine.capacityPolicy', owner='ro')
    op = d.node('rop', 288, y1, 'deploy', ['Operator'], CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.reconcileServing', owner='ro')
    dep = d.node('dep', 480, y1, 'deploy', ['Deployment', 'rollout strategy'], strat, owner='ro')
    d.edge('r1', [d.L(op), d.R(inf)], 'ctrl', 'rop', 'inf', CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.Reconcile', label='watches', label_at=(216, y1 + 16))
    d.edge('r2', [d.R(op), d.L(dep)], 'ctrl', 'rop', 'dep', strat, label='renders', label_at=(408, y1 + 16))
    cards = 'manual: the scheduler gives a GPU to one Pod at a time'
    for gid, x, w, name, old, new in (('wait', 640, 440, 'Wait · default', 'keeps serving', 'Pending'), ('one', 1104, 448, 'ReplaceOne', 'stops first', 'takes its place')):
        d.group(gid, x, top + 56, w, 144, name, strat, stroke=INK, dash='6 4', rx=8, parent='ro')
        o = d.node(gid + 'o', x + 48, y1, 'vllm', ['Old engine', old], strat, owner=gid, dashed=gid == 'one')
        g = d.node(gid + 'g', x + 200, y1, 'gpucard', ['GPU'], CAP + 'InferenceDeploymentReconciler.countSpareGPU', owner=gid)
        n = d.node(gid + 'n', x + 352, y1, 'vllm', ['New engine', new], strat, owner=gid, dashed=gid == 'wait')
        if gid == 'wait':
            d.edge('w1', [d.R(o), d.L(g)], 'req', o['id'], g['id'], cards, label='holds', label_at=(x + 148, y1 + 16))
            d.edge('w2', [d.L(n), d.R(g)], 'block', n['id'], g['id'], CAP + 'refusedPlace', label='no room', label_at=(x + 296, y1 + 16))
        else:
            d.edge('n1', [d.R(o), d.L(g)], 'opt', o['id'], g['id'], cards, label='frees', label_at=(x + 152, y1 + 16))
            d.edge('n2', [d.L(n), d.R(g)], 'req', n['id'], g['id'], cards, label='takes', label_at=(x + 300, y1 + 16))
    d.edge('r3', [d.R(dep), (640, y1 + 24)], 'ctrl', 'dep', 'wait', strat)
    d.edge('r4', [d.T(dep), (504, top + 32), (1328, top + 32), (1328, top + 56)], 'ctrl', 'dep', 'one', strat, label='one policy or the other', label_at=(916, top + 24))
    cb = d.node('cb', 96, y2, 'warning', ['CapacityBlocked', 'status condition'], CAP + 'setCapacityStatus', owner='ro')
    ct = d.node('ct', 288, y2, 'calc', ['Spare GPUs', 'counted per node'], CAP + 'InferenceDeploymentReconciler.countSpareGPU', owner='ro')
    rf = d.node('rf', 480, y2, 'eye', ['Refusals', 'scheduler · Kueue · quota'], [CAP + 'InferenceDeploymentReconciler.observeRollout', CAP + 'refusedPlace', CAP + 'InferenceDeploymentReconciler.addKueueWord'], owner='ro')
    ph = d.node('ph', 736, y2, 'pulse', ['Status phase', 'Degraded on evidence only'], [CAP + 'engineRollout.failureEvidence', 'crd:InferenceDeployment#status.phase'], owner='ro')
    ra = d.node('ra', 992, y2, 'deploy', ['Control API', 'ends release on Degraded'], f'text:{MAIN}java/io/github/lkhun9311/gpuaas/controlapi/release/RolloutState.java#case "Degraded" -> FAILED', owner='ro')
    d.edge('r8', [d.R(rf), d.L(ph)], 'ctrl', 'rf', 'ph', CAP + 'InferenceDeploymentReconciler.reportCapacity', label='not a failure', label_at=(632, y2 + 16))
    d.edge('r9', [d.L(ra), d.R(ph)], 'ctrl', 'ra', 'ph', f'text:{REL}kubernetes/KubernetesInferenceDeployments.kt#class KubernetesInferenceDeployments', label='reads', label_at=(888, y2 + 16))
    d.edge('r5', [d.L(op, 16), (232, y1 + 40), (232, y2 + 24), d.R(cb)], 'ctrl', 'rop', 'cb', CAP + 'InferenceDeploymentReconciler.reportCapacity', label='reports', label_at=(224, y2 + 16), label_anchor='end')
    d.edge('r6', [d.U(op), d.T(ct)], 'ctrl', 'rop', 'ct', CAP + 'InferenceDeploymentReconciler.countSpareGPU')
    d.edge('r7', [d.R(op, 16), (384, y1 + 40), (384, y2 + 24), d.L(rf)], 'ctrl', 'rop', 'rf', CAP + 'InferenceDeploymentReconciler.observeRollout', label='reads', label_at=(392, y2 + 16), label_anchor='start')


def triton_pod(d):
    top = 992
    d.group('tr', 24, top, 616, 320, 'Triton engine', 'crd:InferenceDeployment#spec.engine.triton', icon='gpucard', stroke='#7D8998', rx=8)
    y1, y2 = top + 72, top + 208
    r = d.node('trr', 72, y1, 'deploy', ['Operator', 'Triton renderer'], TRI, owner='tr')
    d.group('trp', 192, top + 40, 432, 264, 'Engine Pod', TRI, icon='pod', stroke=INK, dash='6 4', rx=8, parent='tr')
    a = d.node('tra', 232, y1, 'tag', ['Annotations', 'model settings'], TRI, owner='trp')
    f = d.node('trf', 384, y1, 'document', ['Model files', 'downward API'], TRI, owner='trp')
    s = d.node('trs', 536, y1, 'gpucard', ['Triton server', 'vLLM backend'], [TRI, CTL + 'inference_triton.go#tritonModelOf'], owner='trp')
    c = d.node('trc', 536, y2, 'layers', ['Weight cache'], CTL + 'inference_engine.go#engineCacheFor', owner='trp')
    chain(d, 'tre', [r, a, f, s], 'ctrl', TRI)
    d.edge('trw', [d.U(s), d.T(c)], 'state', 'trs', 'trc', TRI, heads='both')


def served(d):
    top = 992
    d.group('sr', 656, top, 920, 320, 'Served revision before READY', 'path:docs/superpowers/specs/2026-12-26-served-revision-check-design.md', icon='checklist', stroke='#3F8624', rx=8)
    y1, y2 = top + 72, top + 208
    own = GW + 'servedrevision.go#Server.'
    cl = d.node('scl', 704, y1, 'client', ['Release caller', 'tenant key'], f'text:{MAIN}proto/gpuaas/controlapi/v1/control_api.proto#tenant_api_key', owner='sr')
    ca = d.node('sca', 880, y1, 'deploy', ['Control API'], CHECK, owner='sr')
    gw = d.node('sgw', 1112, y1, 'deploy', ['Gateway'], own + 'servedRevisionHandler', owner='sr')
    d.group('eng', 1288, top + 40, 272, 136, 'Every engine Pod', own + 'servingEndpoints', icon='pod', stroke=INK, dash='6 4', rx=8, parent='sr')
    d.node('se1', 1336, y1, 'vllm', ['New release'], own + 'askServed', owner='eng')
    d.node('se2', 1464, y1, 'vllm', ['Old release', 'draining'], own + 'askServed', owner='eng')
    vd = d.node('svd', 704, y2, 'checklist', ['Verdict', 'ready or not'], f'text:{MAIN}proto/gpuaas/controlapi/v1/control_api.proto#SERVED_MISMATCH', owner='sr')
    cp = d.node('scp', 880, y2, 'search', ['Comparison', 'answer and release'], CHECK, owner='sr')
    api = d.node('sapi', 1112, y2, 'api', ['Kubernetes API'], f'text:{REL}kubernetes/KubernetesEnginePods.kt#class KubernetesEnginePods', owner='sr')
    d.edge('s1', [d.R(cl), d.L(ca)], 'ctrl', 'scl', 'sca', f'text:{REL}grpc/ModelReleaseGrpcService.kt#class ModelReleaseGrpcService', heads='both', label='gRPC · TLS', label_at=(816, y1 + 16))
    d.edge('s2', [d.R(ca), d.L(gw)], 'ctrl', 'sca', 'sgw', f'text:{REL}gateway/GatewayServedModels.kt#class GatewayServedModels', heads='both', label='asks what is served', label_at=(1020, y1 + 16))
    d.edge('s3', [d.R(gw), (1288, y1 + 24)], 'req', 'sgw', 'eng', own + 'probe', heads='both', label='each Pod', label_at=(1224, y1 + 16))
    d.edge('s4', [d.U(gw), d.T(api)], 'ctrl', 'sgw', 'sapi', own + 'servingEndpoints', heads='both', label='EndpointSlices', label_at=(1146, y2 - 16), label_anchor='start')
    d.edge('s5', [d.R(ca, 16), (1000, y1 + 40), (1000, y2 + 24), d.L(api)], 'ctrl', 'sca', 'sapi', f'text:{REL}kubernetes/KubernetesEnginePods.kt#class KubernetesEnginePods', heads='both', label='each Pod spec', label_at=(1008, y2 - 24), label_anchor='start')
    d.edge('s6', [d.U(ca), d.T(cp)], 'ctrl', 'sca', 'scp', CHECK)
    d.edge('s7', [d.L(cp), d.R(vd)], 'ctrl', 'scp', 'svd', CHECK)


def build():
    d = Diagram('K-engine-security-and-rollout', 'Engine security and rollout', h=1336, clean=True, fs=16, sfs=14, ports=True)
    mutual_tls(d)
    rollout(d)
    triton_pod(d)
    served(d)
    return d
