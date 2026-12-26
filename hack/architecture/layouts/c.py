"""C: GPU workload recovery; one fault observation feeding two lanes, serving and training."""
from engine import Diagram, badge_legend, legend_lines, step_legend

BADGES = {}
STEPS = ['DCGM fatal signal', 'Quarantine taint', 'Surge or evict', 'Engine on healthy card', 'Rank or node fault',
         'Retire the attempt', 'Stop barrier', 'External fencing', 'Re-admit via Kueue', 'Resume from checkpoint']
S = [416 + 144 * i for i in range(8)]
CTL = 'go:internal/controller/'
FAULT = CTL + 'nodehealth_gpufault.go#'
MOVE = CTL + 'nodehealth_gpufault_serving.go#'
RST = CTL + 'mltrainingjob_restart.go#MLTrainingJobReconciler.'
TRAIN = 'path:experiments/distributed-restart/train.py'


def row(d, eid, nodes, kinds, srcs):
    for i, (a, b) in enumerate(zip(nodes, nodes[1:])):
        d.edge(f'{eid}{i}', [d.R(a), d.L(b)], kinds[i], a['id'], b['id'], srcs[i])


def build(clean=False):
    d = Diagram('C-clean' if clean else 'C-gpu-workload-recovery', 'GPU workload recovery', None if clean else 'Serving and training lanes · one fault signal', h=984 if clean else 1072,
                badges=BADGES, clean=clean, terse=clean, fs=15 if clean else 13, sfs=13 if clean else 12)
    badge_legend(d)

    d.group('cp', 24, 88, 1552, 120, 'Control plane', 'path:cmd/main.go', icon='crd', detail='operator and Kueue', stroke='#8C4FFF')
    for i, (icon, lab, src) in enumerate([
            ('crd', ['NodeHealth', 'per GPU node'], 'crd:NodeHealth#spec.nodeName'), ('crd', ['MLTrainingJob', 'restartable'], 'crd:MLTrainingJob#spec.distributed.maxRestarts'),
            ('crd', ['Inference', '+Deployment'], 'crd:InferenceDeployment'), ('deploy', ['Operator', 'controllers'], 'k8s:config/manager/manager.yaml#Deployment/controller-manager'),
            ('api', ['Webhooks', 'Pod · Job'], 'go:internal/webhook/v1/gpupod_webhook.go#SetupGPUPodWebhookWithManager'), ('kueue', ['Kueue', 'admission'], 'k8s:config/kueue-controller/manifests.yaml#Deployment/kueue-controller-manager'),
            ('quota', ['ClusterQueue', 'per tenant'], CTL + 'kueue_quota.go#applyClusterQueueSpec'), ('crd', ['ResourceFlavor', 'GPU nodes'], 'k8s:config/kueue/resourceflavor.yaml#ResourceFlavor/gpu')]):
        d.node(f'cp{i}', 72 + 192 * i, 120, icon, lab, src, owner='cp')

    # ---- fault observation
    d.group('pf', 24, 224, 336, 528, 'Fault observation', 'text:internal/controller/gpufault_setup.go#gpu-fault-source', icon='eye', stroke='#D13212', path=True, badge='gpu-fault-detect')
    dc = d.node('dcgm', 64, 264, 'ds', ['DCGM', '+exporter'], 'k8s:config/dcgm-exporter/daemonset.yaml#DaemonSet/dcgm-exporter', owner='pf', step=1, step_at='r')
    nh = d.node('nh', 232, 264, 'deploy', ['NodeHealth', '+controller'], CTL + 'nodehealth_controller.go#NodeHealthReconciler.Reconcile', owner='pf')
    d.node('sig', 64, 392, 'warning', ['Fatal signal', '=Xid 79 · ECC'], 'go:internal/gpufault/classify.go#Assess', owner='pf')
    d.node('latch', 232, 392, 'tag', ['Latched', '+fingerprint'], FAULT + 'decideGPUFault', owner='pf')
    d.node('cond', 64, 520, 'crd', ['GPUHealthy', 'condition'], 'text:internal/controller/nodehealth_gpufault.go#"GPUHealthy"', owner='pf')
    d.node('ack', 232, 520, 'checklist', ['Acknowledge', 'annotation'], 'text:internal/controller/nodehealth_gpufault.go#gpuFaultAnnotationPrefix + "ack', owner='pf')
    d.node('fresh', 64, 648, 'pulse', ['GPUSignal', 'freshness'], CTL + 'gpufault_source.go#GPUFaultSource.fresh', owner='pf')
    d.node('clear', 232, 648, 'refresh', ['Taint cleared', 'on recovery'], FAULT + 'removeGPUFaultTaint', owner='pf')
    d.edge('f0', [d.R(dc), d.L(nh)], 'fault', 'dcgm', 'nh', CTL + 'gpufault_source.go#GPUFaultSource.scrapeNode')

    # ---- serving lane
    d.group('ps', 376, 224, 1200, 256, 'Serving · quarantine and replace', MOVE + 'NodeHealthReconciler.displaceServing', icon='vllm', stroke='#1A73E8', path=True, badge='serving-failover')
    r1 = [d.node('s0', S[0], 264, 'gpuoff', ['Faulted A10G', 'engine on it'], 'go:internal/gpufault/classify.go#Assess', owner='ps'),
          d.node('s1', S[1], 264, 'lock', ['Quarantine', 'NoSchedule taint'], FAULT + 'ensureGPUFaultTaint', owner='ps', step=2, step_at='r'),
          d.node('s2', S[2], 264, 'deploy', ['Displace', 'serving Pods'], MOVE + 'NodeHealthReconciler.displaceServing', owner='ps'),
          d.node('s3', S[3], 264, 'refresh', ['Surge', 'new engine first'], MOVE + 'surgeEligible', owner='ps', step=3, step_at='r'),
          d.node('s4', S[4], 264, 'vllm', ['vLLM', 'healthy A10G'], CTL + 'inference_engine.go#mutateEngineDeployment', owner='ps', step=4, step_at='r'),
          d.node('s5', S[5], 264, 'pulse', ['Readiness', 'model loaded'], 'text:internal/controller/inference_engine.go#ReadinessProbe', owner='ps'),
          d.node('s6', S[6], 264, 'svc', ['Engine Service', 'endpoints'], CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.mutateService', owner='ps'),
          d.node('s7', S[7], 264, 'deploy', ['Gateway', 'traffic back'], 'go:internal/gateway/router.go#Server.backendsFor', owner='ps')]
    mv = MOVE + 'NodeHealthReconciler.displaceServing'
    svc = CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.mutateService'
    row(d, 'se', r1, ['fault', 'ctrl', 'ctrl', 'ctrl', 'ctrl', 'req', 'req'], [FAULT + 'applyGPUFaultToNode', mv, MOVE + 'surgeEligible', CTL + 'inference_engine.go#engineStrategy', CTL + 'inference_engine.go#mutateEngineDeployment', svc, svc])
    d.node('s8', S[0], 392, 'vllm', ['Old engine', 'faulted card'], MOVE + 'NodeHealthReconciler.deploymentOf', owner='ps')
    d.node('s9', S[1], 392, 'node', ['Other GPU work', 'Kueue requeue'], FAULT + 'NodeHealthReconciler.displaceGPUWork', owner='ps')
    d.node('s10', S[2], 392, 'pdb', ['PDB', 'respected'], 'text:internal/controller/nodehealth_gpufault_serving.go#PodDisruptionBudget', owner='ps')
    ev = d.node('s11', S[3], 392, 'warning', ['Eviction API', 'after grace'], 'text:internal/controller/nodehealth_gpufault_serving.go#Eviction', owner='ps')
    hn = d.node('s12', S[4], 392, 'gpucard', ['Healthy A10G', 'spare card'], 'path:hack/serving-failover/runs/eks-session-20261213T065635Z/README.md', owner='ps')
    d.node('s13', S[5], 392, 'ng', ['GPU capacity', 'node group'], 'tf:cluster/module.eks?eks_managed_node_groups.gpu.max_size=var.gpu_max_nodes', owner='ps')
    d.node('s14', S[6], 392, 'ep', ['Endpoints', 'new Pod'], svc, owner='ps')
    d.node('s15', S[7], 392, 'client', ['Clients', 'through gateway'], 'path:hack/serving-failover/load.py', owner='ps')
    d.edge('sev', [d.R(r1[2], 16), (776, 304), (776, 416), d.L(ev)], 'ctrl', 's2', 's11', mv)
    d.edge('sev2', [d.R(ev), d.L(hn)], 'ctrl', 's11', 's12', mv)
    d.edge('f1', [d.R(nh), d.L(r1[0])], 'fault', 'nh', 's0', FAULT + 'NodeHealthReconciler.recordGPUFault')

    # ---- training lane
    d.group('pt', 376, 496, 1200, 256, 'Training · retire and re-admit', RST + 'reconcileRestartable', icon='job', stroke='#8C4FFF', path=True, badge='training-restart')
    r2 = [d.node('t0', S[0], 536, 'warning', ['Rank fault', 'kill · hang · loss'], RST + 'trigger', owner='pt', step=5, step_at='r'),
          d.node('t1', S[1], 536, 'job', ['Retire attempt', 'Job · Pods'], RST + 'stopAttempt', owner='pt', step=6, step_at='r'),
          d.node('t2', S[2], 536, 'hourglass', ['Stop barrier', 'ranks stopped'], RST + 'stopBarrier', owner='pt', step=7, step_at='r'),
          d.node('t3', S[3], 536, 'shield', ['Fencing', 'external record'], CTL + 'mltrainingjob_restart.go#fenceVouches', owner='pt', step=8, step_at='r'),
          d.node('t4', S[4], 536, 'kueue', ['Re-admit', 'Kueue'], RST + 'afterStopped', owner='pt', step=9, step_at='r'),
          d.node('t5', S[5], 536, 'job', ['New attempt', 'Indexed Job'], RST + 'prepareAttempt', owner='pt'),
          d.node('t6', S[6], 536, 'pod', ['Trainer', 'checkpoint-aware'], TRAIN, owner='pt'),
          d.node('t7', S[7], 536, 'efs', ['Resume', 'LATEST on EFS'], TRAIN, owner='pt', step=10)]
    row(d, 'te', r2, ['fault', 'ctrl', 'ctrl', 'ctrl', 'ctrl', 'ctrl', 'state'], [RST + 'trigger', RST + 'stopBarrier', RST + 'unfencedNodes', RST + 'afterStopped', RST + 'prepareAttempt', RST + 'runAttempt', TRAIN])
    d.node('t8', S[0], 664, 'pod', ['Rank Pods', '=NCCL'], TRAIN, owner='pt')
    d.node('t9', S[1], 664, 'crd', ['Workload', 'evicted'], CTL + 'mltrainingjob_restart.go#evictedForRestart', owner='pt')
    d.node('t10', S[2], 664, 'lock', ['Rank finalizer', 'held'], 'text:internal/controller/mltrainingjob_controller.go#finRankStopped', owner='pt')
    d.node('t11', S[3], 664, 'client', ['Session runner', 'fenced nodes'], 'path:hack/lib/restart-session.sh', owner='pt')
    d.node('t12', S[4], 664, 'quota', ['ClusterQueue', 'tenant quota'], CTL + 'kueue_quota.go#applyClusterQueueSpec', owner='pt')
    d.node('t13', S[5], 664, 'checklist', ['Attempt record', 'status'], 'crd:MLTrainingJob#status.attempts', owner='pt')
    sh = d.node('t14', S[6], 664, 'layers', ['Shards', 'agreed step'], TRAIN, owner='pt')
    pv = d.node('t15', S[7], 664, 'pvc', ['PVC', 'EFS CSI'], ['crd:MLTrainingJob#spec.stateVolume', 'tf:cluster/aws_efs_mount_target.shared'], owner='pt')
    d.edge('tsh', [d.R(sh), d.L(pv)], 'state', 't14', 't15', TRAIN)
    d.edge('f2', [d.R(nh, 16), (368, 304), (368, 560), d.L(r2[0])], 'fault', 'nh', 't0', FAULT + 'NodeHealthReconciler.displaceGPUWork')

    # ---- placement
    grp = 'tf:cluster/module.eks?eks_managed_node_groups.gpu.desired_size=0'
    d.group('pl', 24, 768, 1552, 200, 'GPU nodes', grp, icon='ng', detail='one A10G each', stroke='#ED7100', dash='6 4')
    for x0, gid, title, items in (
            (40, 'aza', 'Faulted node', [('gpuoff', ['GPU node', 'quarantined'], FAULT + 'ensureGPUFaultTaint'), ('vllm', ['Old engine', 'moved off'], mv), ('pod', ['Rank', 'first rank'], TRAIN)]),
            (808, 'azb', 'Healthy node', [('gpucard', ['GPU node', 'healthy'], grp), ('vllm', ['New engine', 'replacement'], mv), ('pod', ['Rank', 'second rank'], TRAIN)])):
        d.group(gid, x0, 808, 752, 144, title, grp, icon='node', stroke='#ED7100', parent='pl')
        items = items + [('ds', ['DCGM', '+exporter'], 'k8s:config/dcgm-exporter/daemonset.yaml#DaemonSet/dcgm-exporter'), ('ds', ['Device plugin', 'nvidia.com/gpu'], 'k8s:config/nvidia-device-plugin/daemonset.yaml#DaemonSet/nvidia-device-plugin'),
                         ('ds', ['EFS CSI', 'node driver'], 'tf:cluster/local.efs_addon')]
        for i, (icon, lab, src) in enumerate(items):
            d.node(f'{gid}{i}', x0 + 32 + 120 * i, 848, icon, lab, src, owner=gid)

    step_legend(d, 24, 1000, STEPS, cols=5, colw=232)
    legend_lines(d, 1224, 996, [('fault', None, 'fault signal'), ('ctrl', None, 'recovery control'), ('req', None, 'traffic'), ('state', None, 'checkpoint data')], cols=2)
    return d
