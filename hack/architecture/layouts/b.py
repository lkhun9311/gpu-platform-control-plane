"""B: inference, tenancy and release; HoldCap and routing as two serving profiles, and the profiles and guards around them."""
from engine import INK, Diagram, badge_legend, chain, legend_lines, step_legend

BADGES = {}
STEPS = ['API key', 'Tenant policy', 'HoldCap prefill gate', 'In-flight cap', 'Routing policy',
         'Shared Redis state', 'Release commit', 'SLO gate', 'Promote or revert']
GW = 'go:internal/gateway/'
CTL = 'go:internal/controller/'
BUNDLE = 'k8s:config/tenants/serve-a/bundle.yaml#'
API = 'services/control-api/src/main/'
JAVA = f'text:{API}java/io/github/lkhun9311/gpuaas/controlapi/'
SVC = CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.mutateService'
VLLM = CTL + 'inference_engine.go#mutateEngineDeployment'


def serving_panel(d, pid, x0, title, claim, admission, second):
    """One serving profile: tenants, gateway stages, engines.  x0 is the panel's left edge."""
    numbered = claim == 'holdcap-path'
    d.group(pid, x0, 88, 768, 288, title, ['path:' + e for e in BADGES[claim]['evidence']], icon='deploy', stroke='#1A73E8', path=True, badge=claim)
    t1 = d.node(pid + 't1', x0 + 32, 168, 'client', ['Premium', '+tenant'], GW + 'admission.go#tierForPolicy', owner=pid)
    t2 = d.node(pid + 't2', x0 + 32, 272, 'client', ['Standard', '+tenant'], GW + 'admission.go#tierForPolicy', owner=pid)
    gw = pid + 'gw'
    d.group(gw, x0 + 120, 128, 416, 232, 'Gateway', 'k8s:config/gateway/deployment.yaml#Deployment/gateway', icon='deploy', detail='=Go', stroke=INK, dash='6 4', rx=8, parent=pid)
    s = [x0 + 144 + 104 * i for i in range(4)]
    k = d.node(pid + 'key', s[0], 168, 'key', ['API key', 'tenant lookup'], GW + 'tenant.go#Server.resolveTenant', owner=gw, step=1 if numbered else None, step_at='r')
    b = d.node(pid + 'bk', s[1], 168, 'bucket', ['Tenant policy', 'token bucket'], GW + 'ratelimit.go#bucketRegistry.Decide', owner=gw, step=2 if numbered else None, step_at='r')
    a = d.node(pid + 'adm', s[2], 168, *admission, owner=gw, step=3 if numbered else 5, step_at='r')
    c = d.node(pid + 'cap', s[3], 168, 'filter', ['In-flight cap', 'per tenant'], GW + 'inflight.go#memoryInflight.Acquire', owner=gw, step=4 if numbered else None)
    d.node(pid + 'keys', s[0], 272, 'secret', ['API keys', 'hashed Secret'], GW + 'tenant.go#HashedKeyEntry', owner=gw)
    d.node(pid + 'gqp', s[1], 272, 'crd', ['GPUQuotaPolicy', second[0]], 'crd:GPUQuotaPolicy#spec.rateLimit', owner=gw)
    for i, (icon, lab, src) in enumerate(second[1:]):
        d.node(pid + f'g2{i}', s[2 + i], 272, icon, lab, src, owner=gw)
    flow = GW + 'server.go#Server.chatCompletions'
    d.edge(pid + 'e1', [d.R(t1), d.L(k)], 'req', t1['id'], k['id'], GW + 'server.go#Server.Handler', heads='both')
    d.edge(pid + 'e2', [d.R(t2), (x0 + 104, 296), (x0 + 104, 208), d.L(k, 16)], 'req', t2['id'], k['id'], GW + 'server.go#Server.Handler', heads='both')
    d.edge(pid + 'e3', [d.R(k), d.L(b)], 'req', k['id'], b['id'], flow)
    d.edge(pid + 'e4', [d.R(b), d.L(a)], 'req', b['id'], a['id'], flow)
    d.edge(pid + 'e5', [d.R(a), d.L(c)], 'req', a['id'], c['id'], GW + 'delegated.go#Server.placeAndReserve')
    eg = pid + 'eng'
    d.group(eg, x0 + 552, 128, 200, 232, 'Engines', 'crd:InferenceDeployment#spec.engine', icon='vllm', stroke=INK, dash='6 4', rx=8, parent=pid)
    return c, eg


def build(clean=False):
    d = Diagram('B-clean' if clean else 'B-inference-tenancy-release', 'Inference, tenancy and release', None if clean else 'Two serving profiles · one tenant boundary', h=1264 if clean else 1352,
                badges=BADGES, clean=clean, terse=clean, fs=15 if clean else 13, sfs=13 if clean else 12)
    badge_legend(d)

    # ---- one shared engine with HoldCap
    a, eg = serving_panel(d, 'ph', 24, 'Shared engine · HoldCap', 'holdcap-path', ('holdcap', ['HoldCap', 'prefill gate'], GW + 'holdcap.go#holdCapAdmitter.Reserve'),
                          ['tier annotation', ('warning', ['Refused', 'bounded wait'], GW + 'server.go#Server.refuseAdmission'), ('ledger', ['Usage record', 'per request'], GW + 'usage.go#Server.startUsage')])
    es = d.node('ph-es', 600, 168, 'svc', ['Engine', '+Service', 'ClusterIP'], SVC, owner=eg)
    vl = d.node('ph-vl', 704, 168, 'vllm', ['vLLM', 'one process'], VLLM, owner=eg)
    d.node('ph-ind', 600, 272, 'crd', ['Inference', '+Deployment'], 'crd:InferenceDeployment#spec.admission.mode', owner=eg)
    d.node('ph-g5', 704, 272, 'g5', ['A10G', 'shared KV'], 'tf:cluster/var.gpu_single_node_instance_type?default="g5.xlarge"', owner=eg)
    d.edge('ph-e6', [d.R(a), d.L(es)], 'req', a['id'], 'ph-es', GW + 'router.go#Server.backendsFor', heads='both')
    d.edge('ph-e7', [d.R(es), d.L(vl)], 'req', 'ph-es', 'ph-vl', SVC, heads='both')

    # ---- several engines with a routing policy
    r, eg2 = serving_panel(d, 'pr', 808, 'Multiple engines · routing', 'routing-path', ('route', ['Routing', '+policy'], GW + 'routing.go#router.route'),
                           ['target namespace', ('ep', ['Backends', 'lookup'], GW + 'router.go#Server.backendsFor'), ('checklist', ['Policy set', 'prefix · queue'], ['crd:InferenceDeployment#spec.routing.policy', GW + 'prefixindex.go#prefixChain'])])
    ea = d.node('pr-ea', 1384, 168, 'svc', ['Engine A', '=Service'], SVC, owner=eg2)
    va = d.node('pr-va', 1488, 168, 'vllm', ['vLLM A', 'own A10G'], VLLM, owner=eg2)
    eb = d.node('pr-eb', 1384, 272, 'svc', ['Engine B', '=Service'], SVC, owner=eg2)
    vb = d.node('pr-vb', 1488, 272, 'vllm', ['vLLM B', 'own A10G'], VLLM, owner=eg2)
    d.edge('pr-e6', [d.R(r), d.L(ea)], 'req', r['id'], 'pr-ea', GW + 'proxy.go#tryBackendsObserved', heads='both')
    d.edge('pr-e7', [d.R(r, 16), (1352, 208), (1352, 296), d.L(eb)], 'req', r['id'], 'pr-eb', GW + 'proxy.go#tryBackendsObserved', heads='both')
    d.edge('pr-e8', [d.R(ea), d.L(va)], 'req', 'pr-ea', 'pr-va', SVC, heads='both')
    d.edge('pr-e9', [d.R(eb), d.L(vb)], 'req', 'pr-eb', 'pr-vb', SVC, heads='both')

    # ---- gateway HA profile, an alternative to HoldCap
    ha = 'text:config/gateway-ha/deployment-patch.yaml#'
    d.group('pha', 24, 392, 768, 264, 'Gateway HA profile · alternative', 'path:config/gateway-ha/kustomization.yaml', icon='redis', stroke='#7D8998', dash='6 4', path=True, badge='ha-path')
    cl = d.node('ha-cl', 56, 432, 'client', ['Tenant', '+client'], 'path:results/2026-12-12-gateway-ha-kind/README.md', owner='pha')
    sv = d.node('ha-sv', 176, 432, 'svc', ['Gateway', '+Service'], 'k8s:config/gateway/service.yaml#Service/gateway?spec.type=ClusterIP', owner='pha')
    g3 = d.node('ha-gw', 288, 432, 'deploy', ['Gateway x3', 'RollingUpdate'], 'k8s:config/gateway-ha/deployment-patch.yaml#Deployment/gateway?spec.replicas=3', owner='pha')
    he = d.node('ha-es', 464, 432, 'svc', ['Engine', '+Service'], SVC, owner='pha')
    hv = d.node('ha-en', 600, 432, 'vllm', ['Engines'], VLLM, owner='pha')
    d.node('ha-ls', 712, 432, 'lease', ['In-flight', '+leases'], GW + 'inflight.go#redisInflight.Acquire', owner='pha')
    d.node('ha-pdb', 176, 560, 'pdb', ['PDB', 'min available'], 'k8s:config/gateway-ha/pdb.yaml#PodDisruptionBudget/gateway?spec.minAvailable=2', owner='pha')
    d.node('ha-dr', 288, 560, 'power', ['preStop', 'drain'], ha + 'preStop', owner='pha')
    rd = d.node('ha-rd', 464, 560, 'redis', ['Redis', 'shared buckets'], GW + 'ratelimit_redis.go#redisLimiter.Decide', owner='pha', step=6)
    fc = d.node('ha-fc', 600, 560, 'failclosed', ['Fail closed', 'Redis lost'], GW + 'ratelimit_redis.go#redisLimiter.trip', owner='pha')
    d.node('ha-sp', 712, 560, 'node', ['Spread', 'host · zone'], ha + 'topologySpreadConstraints', owner='pha')
    chain(d, 'ha', [cl, sv, g3, he, hv], 'req', GW + 'proxy.go#newReverseProxy', heads='both')
    d.edge('ha5', [d.R(g3, 16), (400, 472), (400, 584), d.L(rd)], 'ctrl', 'ha-gw', 'ha-rd', 'text:cmd/gateway/main.go#rate-limit-redis-addr', heads='both')
    d.edge('ha6', [d.R(rd), d.L(fc)], 'block', 'ha-rd', 'ha-fc', 'text:cmd/gateway/main.go#rate-limit-redis-failure-policy')

    # ---- tenant boundary
    d.group('pt', 808, 392, 768, 264, 'Tenant boundary', BUNDLE + 'Namespace/serve-a', icon='lock', stroke='#D13212', path=True, badge='tenant-contract')
    row1 = [('nsl', ['Namespace', 'per tenant'], BUNDLE + 'Namespace/serve-a'), ('netpol', ['NetworkPolicy', 'default deny'], BUNDLE + 'NetworkPolicy/default-deny'),
            ('shield', ['IMDS blocked', 'IMDSv2 · egress'], ['tf:cluster/module.eks?eks_managed_node_groups.gpu.metadata_options.http_tokens="required"&eks_managed_node_groups.gpu.metadata_options.http_put_response_hop_limit=1', BUNDLE + 'NetworkPolicy/allow-engine-egress']),
            ('psp', ['Pod Security', 'baseline'], 'text:config/tenants/serve-a/bundle.yaml#pod-security.kubernetes.io/enforce: baseline'), ('limits', ['LimitRange', 'defaults'], BUNDLE + 'LimitRange/tenant-defaults'),
            ('quota', ['ResourceQuota', 'tenant cap'], BUNDLE + 'ResourceQuota/tenant-baseline')]
    row2 = [('secret', ['API keys', 'hashed'], GW + 'tenant.go#HashedKeyEntry'), ('trash', ['Key revocation', 'Control API'], JAVA + 'key/KubernetesSecretPublisher.java#class KubernetesSecretPublisher'),
            ('role', ['RBAC Role', 'tenant scope'], BUNDLE + 'Role/tenant'), ('api', ['Webhooks', 'Pod · Job'], ['go:internal/webhook/v1/gpupod_webhook.go#SetupGPUPodWebhookWithManager', 'go:internal/webhook/v1/gpujob_webhook.go#SetupGPUJobWebhookWithManager']),
            ('checklist', ['Admission', '+policies'], ['k8s:config/policy/gpu-workload-static.yaml#ValidatingAdmissionPolicy/gpu-workload-static', 'k8s:config/policy/tenant-claim-binding.yaml#ValidatingAdmissionPolicy/tenant-claim-binding', 'k8s:config/policy/tenant-reserved-metadata.yaml#ValidatingAdmissionPolicy/tenant-reserved-metadata', 'k8s:config/policy/tenant-reserved-metadata.yaml#ValidatingAdmissionPolicy/tenant-reserved-route']),
            ('search', ['Contract probes', 'cross-tenant'], 'path:hack/tenant-boundary/contract.sh')]
    for r_, (y, row) in enumerate(((432, row1), (560, row2))):
        for i, (icon, lab, src) in enumerate(row):
            d.node(f'tb{r_}{i}', 848 + 120 * i, y, icon, lab, src, owner='pt')

    # ---- release through Git
    rel = 'path:results/2026-12-12-argo-revert-drill-085249Z/README.md'
    d.group('prl', 24, 672, 1000, 264, 'Release through Git', rel, icon='argo', stroke='#8C4FFF', path=True, badge='release-gitops')
    c1 = d.node('rl1', 56, 712, 'commit', ['Release commit', 'model ref'], 'path:hack/model-release/release.py', owner='prl', step=7, step_at='r')
    c2 = d.node('rl2', 208, 712, 'argo', ['Argo CD', 'sync deploy'], 'k8s:config/argocd/serving.yaml#Application/gpu-platform-serving?spec.source.targetRevision=deploy', owner='prl')
    c3 = d.node('rl3', 352, 712, 'svc', ['Canary split', 'stable · canary'], 'text:.github/workflows/model-release.yml#a canary beside the stable InferenceDeployment', owner='prl')
    c4 = d.node('rl4', 496, 712, 'timer', ['SLO gate', 'latency · errors'], 'path:hack/model-release/gate.py', owner='prl', step=8)
    c5 = d.node('rl5', 640, 712, 'commit', ['Promote', 'by commit'], 'path:hack/model-release/release.py', owner='prl', step=9)
    c6 = d.node('rl6', 784, 712, 'vllm', ['Stable', 'new revision'], 'path:config/model-release/serving/stable.yaml', owner='prl')
    d.node('rl7', 928, 712, 'pod', ['Running Pod', 'digest from Git'], rel, owner='prl')
    d.node('rl8', 56, 840, 'tag', ['Model ref', 'pinned artifacts'], 'path:hack/model-release/modelref.py', owner='prl')
    d.node('rl9', 208, 840, 'crd', ['Serving app', 'child app'], 'k8s:config/argocd/serving.yaml#Application/gpu-platform-serving', owner='prl')
    d.node('rl10', 352, 840, 'prom', ['Prometheus', 'canary metrics'], 'path:hack/model-release/metrics.py', owner='prl')
    rv = d.node('rl11', 640, 840, 'revert', ['Reject', 'git revert'], rel, owner='prl')
    pv = d.node('rl12', 784, 840, 'pod', ['Previous', 'revision back'], rel, owner='prl')
    d.node('rl13', 928, 840, 'github', ['History', 'audit trail'], 'path:results/2026-12-12-argo-revert-drill-085249Z/git-log.txt', owner='prl')
    chain(d, 'rle', [c1, c2, c3, c4, c5, c6], 'ctrl', 'path:.github/workflows/model-release.yml')
    d.edge('rlr', [d.R(c4, 16), (584, 752), (584, 864), d.L(rv)], 'block', 'rl4', 'rl11', 'path:hack/model-release/gate.py')
    d.edge('rlp', [d.R(rv), d.L(pv)], 'ctrl', 'rl11', 'rl12', rel)

    # ---- a tenant's model from the object store
    mf = CTL + 'inference_modelfetch.go#InferenceDeploymentReconciler.setModelFetch'
    d.group('pms', 1040, 672, 536, 264, 'Model from a store', 'path:docs/22_MODEL_ARTIFACT_ACCESS.md', icon='layers', stroke='#01A88D', path=True, badge='model-store')
    m1 = d.node('ms1', 1080, 712, 's3', ['Object store', 'tenant prefix'], 'path:config/model-store/reader-policy.json.tmpl', owner='pms')
    m2 = d.node('ms2', 1256, 712, 'download', ['model-fetch', 'init container'], [mf, 'go:internal/modelfetch/modelfetch.go#Fetch'], owner='pms')
    m3 = d.node('ms3', 1440, 712, 'vllm', ['Engine', 'no credential'], mf, owner='pms')
    m4 = d.node('ms4', 1080, 840, 'secret', ['model-reader', 'store credential'], 'text:internal/controller/inference_modelfetch.go#modelReaderName = "model-reader"', owner='pms')
    d.node('ms5', 1256, 840, 'checklist', ['Manifest digest', 'every file'], 'crd:InferenceDeployment#spec.model.manifestSHA256', owner='pms')
    d.node('ms6', 1440, 840, 'shield', ['Prefix policy', 'at admission'], 'k8s:config/policy/tenant-artifact-prefix.yaml#ValidatingAdmissionPolicy/tenant-artifact-prefix', owner='pms')
    d.edge('mse1', [d.L(m2), d.R(m1)], 'state', 'ms2', 'ms1', 'go:internal/modelfetch/modelfetch.go#Fetch')
    d.edge('mse2', [d.R(m2), d.L(m3)], 'state', 'ms2', 'ms3', mf)
    d.edge('mse3', [d.R(m4), (1192, 864), (1192, 752), d.L(m2, 16)], 'ctrl', 'ms4', 'ms2', mf)

    # ---- the endpoint picker, off unless an InferenceDeployment asks for it
    pk = CTL + 'inference_delegated.go#mutatePickerDeployment'
    d.group('ppk', 24, 952, 480, 264, 'Endpoint picker · optional', 'crd:InferenceDeployment#spec.endpointSelection', icon='route', stroke='#7D8998', dash='6 4', path=True, badge='endpoint-picker')
    p1 = d.node('pk1', 64, 992, 'search', ['llm-d picker', '=gRPC'], pk, owner='ppk', dashed=True)
    p2 = d.node('pk2', 232, 992, 'deploy', ['Gateway'], GW + 'delegated.go#Server.pickEndpoint', owner='ppk')
    p3 = d.node('pk3', 400, 992, 'pod', ['Engine Pod', 'the one named'], GW + 'delegated.go#Server.confirmPick', owner='ppk')
    d.node('pk4', 64, 1120, 'crd', ['InferencePool', 'owned'], CTL + 'inference_delegated.go#mutateInferencePool', owner='ppk')
    d.node('pk5', 232, 1120, 'shield', ['Pool ownership', 'at admission'], ['k8s:config/policy/tenant-pool-ownership.yaml#ValidatingAdmissionPolicy/tenant-pool-ownership', 'k8s:config/policy/tenant-pool-ownership.yaml#ValidatingAdmissionPolicy/tenant-pool-ownership-routes', 'k8s:config/policy/tenant-pool-ownership.yaml#ValidatingAdmissionPolicy/tenant-pool-ownership-grants'], owner='ppk')
    d.node('pk6', 400, 1120, 'warning', ['Refused', 'no valid pick'], GW + 'delegated.go#Server.refusePick', owner='ppk')
    d.edge('pke1', [d.L(p2), d.R(p1)], 'opt', 'pk2', 'pk1', GW + 'endpointpicker.go#endpointPickers.ask', heads='both')
    d.edge('pke2', [d.R(p2), d.L(p3)], 'opt', 'pk2', 'pk3', GW + 'delegated.go#Server.transportFor', heads='both')

    # ---- release through the Control API
    d.group('pra', 520, 952, 616, 264, 'Release through the Control API', f'text:{API}proto/gpuaas/controlapi/v1/control_api.proto#service ModelReleaseService', icon='api', stroke='#8C4FFF', path=True, badge='release-api')
    a1 = d.node('ra1', 560, 992, 'client', ['Release caller', 'signed token'], JAVA + 'security/TokenCallers.java#class TokenCallers', owner='pra')
    a2 = d.node('ra2', 712, 992, 'deploy', ['Control API', '=gRPC · TLS'], f'text:{API}kotlin/io/github/lkhun9311/gpuaas/controlapi/release/grpc/ModelReleaseGrpcService.kt#class ModelReleaseGrpcService', owner='pra')
    a3 = d.node('ra3', 864, 992, 'postgres', ['Audit entry', 'before the send'], JAVA + 'release/ReleaseIntent.java#ReleaseIntent', owner='pra')
    a4 = d.node('ra4', 1016, 992, 'crd', ['Inference', '+Deployment'], f'text:{API}kotlin/io/github/lkhun9311/gpuaas/controlapi/release/kubernetes/KubernetesInferenceDeployments.kt#class KubernetesInferenceDeployments', owner='pra')
    d.node('ra5', 560, 1120, 'tag', ['Owner label', 'opt-in'], 'text:config/policy/release-owned-fields.yaml#platform.lkhun9311.github.io/release-owner: control-api', owner='pra')
    d.node('ra6', 712, 1120, 'refresh', ['Stale refused', 'retry answered'], JAVA + 'release/ReleaseOperation.java#ReleaseOperation', owner='pra')
    d.node('ra7', 864, 1120, 'reconcile', ['Reconciler', 'lost answers'], JAVA + 'release/ReleaseReconciler.java#class ReleaseReconciler', owner='pra')
    d.node('ra8', 1016, 1120, 'shield', ['Release guard', 'at admission'], 'k8s:config/policy/release-owned-fields.yaml#ValidatingAdmissionPolicy/release-owned-fields', owner='pra')
    chain(d, 'rae', [a1, a2, a3, a4], 'ctrl', JAVA + 'release/ModelReleaseService.java#class ModelReleaseService')

    # ---- what a tenant's streams are held to
    d.group('pso', 1152, 952, 424, 264, 'Stream objectives', 'path:docs/superpowers/specs/2026-12-25-streaming-objectives-design.md', icon='budget', stroke='#3F8624', path=True, badge='stream-budget')
    s1 = d.node('so1', 1184, 992, 'pulse', ['Stream', '+outcome', 'lost · late'], GW + 'slo.go#streamTrace.finish', owner='pso')
    s2 = d.node('so2', 1328, 992, 'prom', ['Prometheus', 'monthly budget'], 'text:config/prometheus/gateway_slo_rules.yaml#gateway:stream_lost:increase3d', owner='pso')
    s3 = d.node('so3', 1472, 992, 'bell', ['Burn alert', 'fast · slow'], 'text:config/prometheus/gateway_slo_rules.yaml#GatewayStreamLossBurnFast', owner='pso')
    s4 = d.node('so4', 1184, 1120, 'otel', ['Exported spans', 'counted'], 'path:internal/tracing/accounting.go', owner='pso')
    s5 = d.node('so5', 1328, 1120, 'prom', ['Prometheus', 'gateway rules'], 'path:config/prometheus/gateway_rules.yaml', owner='pso')
    s6 = d.node('so6', 1472, 1120, 'bell', ['Dropped spans', 'alert'], 'text:config/prometheus/gateway_rules.yaml#GatewayTraceSpansDropped', owner='pso')
    chain(d, 'soe', [s1, s2, s3], 'otel', 'path:config/prometheus/gateway_slo_rules.yaml')
    chain(d, 'sof', [s4, s5, s6], 'otel', 'path:config/prometheus/gateway_rules.yaml')

    step_legend(d, 24, 1256, STEPS, cols=5, colw=208)
    legend_lines(d, 1112, 1252, [('req', None, 'request · response'), ('ctrl', None, 'release and shared state'), ('block', None, 'refused · rejected'),
                                 ('state', None, 'model files'), ('opt', '6 4', 'optional'), ('otel', None, 'telemetry')], cols=2, colw=232)
    return d
