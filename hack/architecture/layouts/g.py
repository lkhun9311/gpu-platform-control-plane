"""G: the inside of the Gateway and of the Operator, C4 component level, from the Go packages."""
from engine import INK, Diagram

BADGES = {}
X = [64 + 176 * i for i in range(9)]
# The gateway's row holds more parts than the operator's.
XG = [64 + 144 * i for i in range(11)]
GW = 'go:internal/gateway/'
CTL = 'go:internal/controller/'
HOOK = 'go:internal/webhook/v1/'


def build():
    d = Diagram('G-gateway-and-operator-components', 'Inside the Gateway and the Operator', h=1184, clean=True, fs=16, sfs=14)

    # ---- gateway: the row is the order of calls in chatCompletions
    d.group('gw', 24, 72, 1552, 328, 'Gateway', 'path:cmd/gateway/main.go', icon='go', stroke='#1A73E8', rx=8)
    y1, y2 = 120, 272
    row = [('http', 'exit', ['HTTP handler'], [GW + 'server.go#Server.Handler', GW + 'server.go#Server.chatCompletions'], False),
           ('ten', 'key', ['Tenant lookup'], GW + 'tenant.go#Server.resolveTenant', False),
           ('lim', 'bucket', ['Policy and', '+rate limit'], [GW + 'ratelimit.go#Server.policyForTenant', GW + 'ratelimit.go#bucketRegistry.Decide', GW + 'ratelimit_redis.go#redisLimiter.Decide', GW + 'sharedstore.go#SharedStoreRefusal'], False),
           ('body', 'document', ['Request reader'], [GW + 'proxy.go#readRequestMeta', GW + 'priority.go#bindEnginePriority'], False),
           ('back', 'search', ['Backend', '+lookup'], [GW + 'server.go#Server.resolveBackend', GW + 'router.go#Server.backendsFor'], False),
           ('route', 'route', ['Router'], [GW + 'routing.go#router.route', GW + 'prefixindex.go#prefixIndex.matched'], False),
           ('adm', 'holdcap', ['Admission', 'optional'], [GW + 'admission.go#NewOffAdmitter', GW + 'holdcap.go#holdCapAdmitter.Reserve', GW + 'serialprefill.go#serialPrefillAdmitter.Reserve', GW + 'holdbudget.go#holdBudget', GW + 'kvguard.go#kvAwareAdmitter.Admit'], True),
           ('grant', 'lock', ['Request grant'], [GW + 'grant.go#newGrant', GW + 'grant.go#Server.mayOpen'], False),
           ('place', 'filter', ['Picker client', 'optional'], [GW + 'delegated.go#Server.placeAndReserve', GW + 'endpointpicker.go#endpointPickers.ask', GW + 'inflight.go#memoryInflight.Acquire'], True),
           ('proxy', 'swap', ['Streaming', '+proxy'], [GW + 'proxy.go#tryBackendsObserved', GW + 'bodyidle.go#newIdleWatch', GW + 'cutshort.go#cutShortCause', GW + 'slo.go#traceStream', GW + 'streamtiming.go#newStreamTiming', GW + 'grant.go#grantedTransport.RoundTrip'], False),
           ('etls', 'shield', ['Engine TLS', 'optional'], [GW + 'enginetls.go#engineRoundTripper.RoundTrip', GW + 'enginetls.go#OpenEngineTLS', 'go:internal/enginetls/transport.go#Transport.RoundTrip'], True)]
    n = [d.node(i, XG[k], y1, ic, lab, src, owner='gw', dashed=opt) for k, (i, ic, lab, src, opt) in enumerate(row)]
    for a, b in zip(n, n[1:]):
        d.edge(f'g-{a["id"]}', [d.R(a), d.L(b)], 'req', a['id'], b['id'], GW + 'server.go#Server.chatCompletions')
    spans = d.node('span', XG[0], y2, 'otel', ['Request spans'], [GW + 'tracing.go#Server.startRequestSpan', GW + 'tracemetrics.go#traceSpansCollector'], owner='gw')
    ca = d.node('gcache', XG[2], y2, 'layers', ['Informer cache'], GW + 'server.go#NewCache', owner='gw')
    st = d.node('store', XG[7], y2, 'ledger', ['Usage store', 'SQLite'], 'go:internal/usage/store.go#Store.Append', owner='gw')
    rec = d.node('rec', XG[8], y2, 'inbox', ['Usage recorder'], 'go:internal/usage/recorder.go#NewRecorder', owner='gw')
    ut = d.node('ut', XG[9], y2, 'calc', ['Usage meter'], [GW + 'usage.go#Server.startUsage', GW + 'runningcount.go#countFilter.write', 'go:internal/usage/meter.go#Meter.Write', GW + 'usageotel.go#NewUsageMeter'], owner='gw')
    d.edge('sp', [d.U(n[0]), d.T(spans)], 'otel', 'http', 'span', GW + 'tracing.go#Server.startRequestSpan', dash='6 4')
    d.edge('c1', [d.L(ca), (XG[1] + 24, y2 + 24), d.U(n[1])], 'ctrl', 'gcache', 'ten', GW + 'tenant.go#Server.resolveTenant')
    d.edge('c2', [d.T(ca), d.U(n[2])], 'ctrl', 'gcache', 'lim', GW + 'ratelimit.go#Server.policyForTenant')
    d.edge('c3', [d.R(ca), (XG[4] + 24, y2 + 24), d.U(n[4])], 'ctrl', 'gcache', 'back', GW + 'router.go#Server.backendsFor')
    sv = d.node('served', XG[5], y2, 'checklist', ['Served', '+revision'], [GW + 'servedrevision.go#Server.servedRevisionHandler', GW + 'servedrevision.go#Server.askServed'], owner='gw')
    d.edge('sv1', [d.L(sv), (XG[4] + 40, y2 + 24), d.U(n[4], 16)], 'req', 'served', 'back', GW + 'servedrevision.go#Server.servedRevisionOf')
    d.edge('u1', [d.U(n[9]), d.T(ut)], 'usage', 'proxy', 'ut', GW + 'usage.go#usageTrace.observe')
    d.edge('u2', [d.L(ut), d.R(rec)], 'usage', 'ut', 'rec', GW + 'usage.go#usageTrace.finish')
    d.edge('u3', [d.L(rec), d.R(st)], 'usage', 'rec', 'store', 'go:internal/usage/store.go#Store.Append')

    # ---- the API server between them
    d.group('api', 24, 432, 1552, 40, 'Kubernetes API', 'path:config/crd/kustomization.yaml', icon='api', stroke='#326CE5')
    d.edge('watch', [d.U(ca), (XG[2] + 24, 432)], 'ctrl', 'gcache', 'api', GW + 'server.go#NewCache', heads='both')

    # ---- operator
    d.group('op', 24, 504, 1552, 656, 'Operator', 'path:cmd/main.go', icon='go', stroke='#8C4FFF', rx=8)
    d.group('mgr', 56, 552, 1488, 40, 'Controller manager', 'text:cmd/main.go#ctrl.NewManager', icon='cog', stroke=INK, dash='6 4', parent='op')
    d.edge('m-api', [(X[2] + 24, 552), (X[2] + 24, 472)], 'ctrl', 'mgr', 'api', 'text:cmd/main.go#ctrl.NewManager', heads='both')
    y3, y4, y5, y6 = 632, 784, 928, 1072
    ctl = [(0, 'web', 'shield', ['Admission', '+webhooks'], [HOOK + 'mltrainingjob_webhook.go#SetupMLTrainingJobWebhookWithManager', HOOK + 'gpupod_webhook.go#SetupGPUPodWebhookWithManager', HOOK + 'gpujob_webhook.go#SetupGPUJobWebhookWithManager', HOOK + 'quota_mode.go#meteredByResourceQuota']),
           (1, 'quota', 'quota', ['GPUQuotaPolicy', '+controller'], CTL + 'gpuquotapolicy_controller.go#GPUQuotaPolicyReconciler.Reconcile'),
           (2, 'infd', 'deploy', ['Inference', '+controller'], [CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.Reconcile', CTL + 'owned_child.go#syncOwnedChild', CTL + 'inference_admission.go#admissionInForce']),
           (4, 'mltj', 'job', ['Training', '+controller'], CTL + 'mltrainingjob_controller.go#MLTrainingJobReconciler.Reconcile'),
           (5, 'nh', 'node', ['NodeHealth', '+controller'], CTL + 'nodehealth_controller.go#NodeHealthReconciler.Reconcile'),
           (6, 'prov', 'crd', ['NodeHealth', '+provisioner'], CTL + 'nodehealth_provision.go#NodeHealthProvisioner.Reconcile'),
           (7, 'run', 'eye', ['WorkloadRun', '+controller'], CTL + 'workloadrun_controller.go#WorkloadRunReconciler.Reconcile'),
           (8, 'meter', 'timer', ['GPU meter'], 'go:internal/gpumeter/meter.go#Meter')]
    c = {}
    for k, i, ic, lab, src in ctl:
        c[i] = d.node(i, X[k], y3, ic, lab, src, owner='op')
        d.edge(f'o-{i}', [(X[k] + 24, 592), d.T(c[i])], 'ctrl', 'mgr', i, 'path:cmd/main.go', heads='both')
    parts = [('quota', 1, y4, 'kq', 'kueue', ['Kueue quota sync'], CTL + 'kueue_quota.go#GPUQuotaPolicyReconciler.syncKueueTrainingQuota', 'ctrl'),
             ('infd', 2, y4, 'eng', 'vllm', ['Engine renderer'], CTL + 'inference_engine.go#mutateEngineDeployment', 'ctrl'),
             ('eng', 2, y5, 'mf', 'download', ['Model download'], CTL + 'inference_modelfetch.go#InferenceDeploymentReconciler.setModelFetch', 'ctrl'),
             ('mltj', 4, y4, 'rst', 'refresh', ['Restart', '+lifecycle'], [CTL + 'mltrainingjob_restart.go#MLTrainingJobReconciler.reconcileRestartable', CTL + 'mltrainingjob_distributed.go#applyDistributed'], 'ctrl'),
             ('nh', 5, y4, 'fault', 'warning', ['GPU fault policy'], CTL + 'nodehealth_gpufault.go#decideGPUFault', 'ctrl'),
             ('fault', 5, y5, 'move', 'swap', ['Engine move'], CTL + 'nodehealth_gpufault_serving.go#NodeHealthReconciler.displaceServing', 'ctrl'),
             ('meter', 8, y4, 'gl', 'ledger', ['GPU time', '+ledger'], 'go:internal/gpumeter/store.go#Store.Apply', 'usage')]
    for src_id, k, y, i, ic, lab, src, kind in parts:
        c[i] = d.node(i, X[k], y, ic, lab, src, owner='op')
        d.edge(f'h-{i}', [d.U(c[src_id]), d.T(c[i])], kind, src_id, i, src)
    # ---- the parts of an engine's rendering that lie beside its column
    cap = CTL + 'inference_capacity.go#InferenceDeploymentReconciler.'
    c['cap'] = d.node('cap', X[1], y5, 'gpucard', ['Capacity report'], [cap + 'observeRollout', cap + 'reportCapacity'], owner='op')
    d.edge('h-cap', [d.L(c['infd'], 16), (344, y3 + 40), (344, y5 + 24), d.R(c['cap'])], 'ctrl', 'infd', 'cap', cap + 'reportCapacity')
    tri = CTL + 'inference_triton.go#mutateTritonDeployment'
    c['tri'] = d.node('tri', X[1], y6, 'gpucard', ['Triton renderer'], tri, owner='op')
    d.edge('h-tri', [d.L(c['eng']), (368, y4 + 24), (368, y6 + 24), d.R(c['tri'])], 'ctrl', 'eng', 'tri', tri)
    prox = CTL + 'inference_engine_tls.go#InferenceDeploymentReconciler.'
    c['etl'] = d.node('etl', X[3], y5, 'lock', ['Engine TLS', 'optional'], [prox + 'prepareEngineTLS', prox + 'setEngineTLS'], owner='op', dashed=True)
    d.edge('h-etl', [d.R(c['eng'], 8), (504, y4 + 32), (504, y5 + 24), d.L(c['etl'])], 'ctrl', 'eng', 'etl', prox + 'setEngineTLS', dash='6 4')
    c['pick'] = d.node('pick', X[3], y4, 'search', ['Picker renderer', 'optional'], CTL + 'inference_delegated.go#InferenceDeploymentReconciler.reconcileDelegatedRouting', owner='op', dashed=True)
    d.edge('h-pick', [d.R(c['infd'], 16), (X[2] + 96, y3 + 40), (X[2] + 96, y4 + 24), d.L(c['pick'])], 'ctrl', 'infd', 'pick', CTL + 'inference_delegated.go#InferenceDeploymentReconciler.reconcileDelegatedRouting', dash='6 4')
    scr = d.node('scr', X[6], y4, 'pulse', ['DCGM scraper'], [CTL + 'gpufault_source.go#GPUFaultSource.Tick', CTL + 'gpufault_setup.go#GPUFaultFlags'], owner='op')
    cls = d.node('cls', X[7], y4, 'filter', ['Fault classifier'], 'go:internal/gpufault/classify.go#Assess', owner='op')
    auto = d.node('auto', X[3], y3, 'pulse', ['Autoscaler', 'optional'], [CTL + 'inference_autoscale.go#decideReplicas', CTL + 'inference_engine_reads.go#engineReads'], owner='op', dashed=True)
    d.edge('h-auto', [d.R(c['infd']), d.L(auto)], 'ctrl', 'infd', 'auto', CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.autoscale', dash='6 4')
    d.edge('f1', [d.L(scr), d.R(c['fault'])], 'otel', 'scr', 'fault', CTL + 'gpufault_source.go#GPUFaultStore.Get')
    d.edge('f2', [d.R(scr), d.L(cls)], 'otel', 'scr', 'cls', 'go:internal/gpufault/classify.go#ParseExposition', heads='both')
    return d
