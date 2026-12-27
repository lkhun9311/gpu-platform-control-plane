"""H: the resource model: the six kinds, what their controllers own, and the link to Kueue.

The fields of each kind are read from api/v1, so a renamed field fails the check, and a new one must be drawn or named in ignore.txt.
"""
from engine import INK, Diagram

BADGES = {}
CTL = 'go:internal/controller/'
INFD = CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.'


def build():
    d = Diagram('H-crd-model', 'Custom resources and the objects they own', h=1112, clean=True, fs=16, sfs=14)
    bx, bw = 24, 344
    A, B, Q = 80, 512, 792
    d.fields('infd', bx, A, bw, 408, 'InferenceDeployment',
             ['backend', 'model', 'image', 'gpuCount', 'replicas', 'autoscaling', 'engine', 'admission', 'routing', 'endpointSelection', 'engineTransport'],
             ['phase', 'readyReplicas', 'url', 'autoscaling', 'admission', 'endpointSelection', 'engineTransport', 'conditions'], 176)
    d.fields('mltj', bx, B, bw, 248, 'MLTrainingJob', ['queue', 'image', 'gpuCount', 'parallelism', 'distributed', 'stateVolume'],
             ['phase', 'admittedAt', 'readyRanks', 'attempts', 'conditions'], 176)
    d.fields('gqp', bx, Q, bw, 296, 'GPUQuotaPolicy', ['tenant', 'targetNamespace', 'limits', 'rateLimit', 'trainingQuota'], ['phase', 'conditions'], 176)
    rx, rw = 1216, 360
    d.fields('run', rx, 80, rw, 176, 'WorkloadRun', ['scenario', 'target', 'observationWindowSeconds', 'recoversWithinSeconds'], ['phase', 'observations', 'verdict', 'conditions'], 232)
    d.fields('nh', rx, 512, rw, 160, 'NodeHealth', ['nodeName', 'gpuClass'], ['phase', 'faultSignal', 'conditions'], 232)
    d.fields('gsb', rx, 888, rw, 200, 'GpuSharingBenchmark', ['sharingMode', 'baseline', 'contender', 'repetitions', 'load'], ['phase', 'result', 'conditions'], 232)

    # ---- serving
    dep = d.node('dep', 504, 112, 'deploy', ['Deployment'], INFD + 'mutateDeployment')
    pod = d.node('pod', 728, 112, 'pod', ['Engine Pods'], INFD + 'mutateDeployment')
    svc = d.node('svc', 504, 208, 'svc', ['Service'], INFD + 'mutateService')
    pool = d.node('pool', 504, 296, 'crd', ['InferencePool', 'optional'], CTL + 'inference_delegated.go#mutateInferencePool', dashed=True)
    pick = d.node('pick', 728, 296, 'deploy', ['Endpoint picker', 'optional'], CTL + 'inference_delegated.go#mutatePickerDeployment', dashed=True)
    grd = d.node('guard', 1016, 168, 'shield', ['Release guard', 'admission policy'], 'k8s:config/policy/release-owned-fields.yaml#ValidatingAdmissionPolicy/release-owned-fields')
    d.edge('o1', [(bx + bw, 136), d.L(dep)], 'ctrl', 'infd', 'dep', INFD + 'reconcileServing', label='owns', label_at=(432, 128))
    d.edge('o2', [(bx + bw, 232), d.L(svc)], 'ctrl', 'infd', 'svc', INFD + 'reconcileServing', label='owns', label_at=(432, 224))
    d.edge('o3', [d.R(dep), d.L(pod)], 'ctrl', 'dep', 'pod', 'manual: the Deployment controller of Kubernetes makes the Pods')
    d.edge('o8', [(bx + bw, 320), d.L(pool)], 'opt', 'infd', 'pool', CTL + 'inference_delegated.go#InferenceDeploymentReconciler.syncDelegatedRouting', label='owns', label_at=(432, 312))
    d.edge('o9', [d.R(pool), d.L(pick)], 'opt', 'pool', 'pick', CTL + 'inference_delegated.go#mutateInferencePool', label='names', label_at=(640, 312))
    tls = CTL + 'inference_engine_tls.go#InferenceDeploymentReconciler.prepareEngineTLS'
    crt = d.node('cert', 504, 400, 'crd', ['Certificate', 'optional'], tls, dashed=True)
    sec = d.node('sec', 728, 400, 'secret', ['Engine TLS', 'Secret'], CTL + 'inference_engine_tls.go#engineSecretName', dashed=True)
    d.edge('o10', [(bx + bw, 424), d.L(crt)], 'opt', 'infd', 'cert', tls, label='owns', label_at=(432, 416))
    d.edge('o11', [d.R(crt), d.L(sec)], 'opt', 'cert', 'sec', 'manual: cert-manager writes the Secret that a Certificate names', label='names', label_at=(640, 416))
    d.edge('g1', [d.L(grd), (bx + bw, 192)], 'assoc', 'guard', 'infd', 'k8s:config/policy/release-owned-fields.yaml#ValidatingAdmissionPolicy/release-owned-fields', label='guards release fields', label_at=(912, 184))
    d.edge('ob1', [(rx, 104), (bx + bw, 104)], 'assoc', 'run', 'infd', CTL + 'workloadrun_controller.go#WorkloadRunReconciler.observeTarget', label='observes', label_at=(1104, 96))
    d.edge('ob2', [(rx + 184, 256), (rx + 184, 512)], 'assoc', 'run', 'nh', ['crd:WorkloadRun#spec.target.kind', CTL + 'workloadrun_controller.go#WorkloadRunReconciler.observeTarget'], label='observes', label_at=(rx + 194, 388), label_anchor='start')

    # ---- node
    nd = d.node('node', 1016, 552, 'node', ['Node'], 'crd:NodeHealth#spec.nodeName')
    d.edge('t1', [(rx, 576), d.R(nd)], 'ctrl', 'nh', 'node', [CTL + 'reconcile_helpers.go#ensureUnhealthyTaint', CTL + 'nodehealth_gpufault.go#ensureGPUFaultTaint'], label='taints', label_at=(1140, 568))

    # ---- training
    rsv = d.node('rsv', 504, 552, 'svc', ['Headless', '+Service'], CTL + 'mltrainingjob_distributed.go#buildRendezvousService')
    rk = d.node('ranks', 728, 552, 'pod', ['Rank Pods'], CTL + 'mltrainingjob_controller.go#buildJob')
    d.group('kq', 688, 648, 496, 288, 'Kueue', 'k8s:config/kueue-controller/manifests.yaml#Deployment/kueue-controller-manager', icon='kueue', stroke=INK, dash='6 4', rx=8)
    jb = d.node('job', 504, 672, 'job', ['Job'], CTL + 'mltrainingjob_controller.go#buildJob')
    wl = d.node('wl', 728, 672, 'crd', ['Workload'], CTL + 'mltrainingjob_controller.go#indexWorkloadByJobRef', owner='kq')
    own = CTL + 'mltrainingjob_controller.go#MLTrainingJobReconciler.syncPlainJob'
    d.edge('o4', [(bx + bw, 576), d.L(rsv)], 'ctrl', 'mltj', 'rsv', CTL + 'mltrainingjob_distributed.go#MLTrainingJobReconciler.ensureRendezvousServiceFor', label='owns', label_at=(432, 568))
    d.edge('o5', [(bx + bw, 696), d.L(jb)], 'ctrl', 'mltj', 'job', own, label='owns', label_at=(432, 688))
    d.edge('o6', [d.R(jb, -8), (640, 688), (640, 576), d.L(rk)], 'ctrl', 'job', 'ranks', 'manual: the Job controller of Kubernetes makes the Pods')
    d.edge('o7', [d.R(jb, 8), d.L(wl, 8)], 'ctrl', 'job', 'wl', CTL + 'mltrainingjob_controller.go#indexWorkloadByJobRef')

    # ---- quota
    kq = CTL + 'kueue_quota.go#'
    lq = d.node('lq', 728, 832, 'crd', ['LocalQueue'], kq + 'GPUQuotaPolicyReconciler.syncKueueTrainingQuota', owner='kq')
    cq = d.node('cq', 912, 832, 'quota', ['ClusterQueue'], kq + 'applyClusterQueueSpec', owner='kq')
    rf = d.node('rf', 1096, 832, 'crd', ['ResourceFlavor'], 'k8s:config/kueue/resourceflavor.yaml#ResourceFlavor/gpu', owner='kq')
    rq = d.node('rq', 504, 976, 'quota', ['ResourceQuota'], CTL + 'gpuquotapolicy_controller.go#GPUQuotaPolicyReconciler.syncNamespaceResourceQuota')
    d.edge('q1', [(bx + bw, 856), d.L(lq)], 'ctrl', 'gqp', 'lq', kq + 'GPUQuotaPolicyReconciler.syncKueueTrainingQuota', label='owns', label_at=(432, 848))
    d.edge('q2', [(bx + bw, 952), (936, 952), d.U(cq)], 'ctrl', 'gqp', 'cq', kq + 'GPUQuotaPolicyReconciler.syncKueueTrainingQuota', label='owns', label_at=(432, 944))
    d.edge('q3', [(bx + bw, 1000), d.L(rq)], 'ctrl', 'gqp', 'rq', CTL + 'gpuquotapolicy_controller.go#GPUQuotaPolicyReconciler.syncNamespaceResourceQuota', label='owns', label_at=(432, 992))
    d.edge('r1', [d.U(wl), d.T(lq)], 'assoc', 'wl', 'lq', 'crd:MLTrainingJob#spec.queue', label='queue name', label_at=(762, 784), label_anchor='start')
    d.edge('r2', [d.R(lq), d.L(cq)], 'assoc', 'lq', 'cq', kq + 'GPUQuotaPolicyReconciler.syncKueueTrainingQuota')
    d.edge('r3', [d.R(cq), d.L(rf)], 'assoc', 'cq', 'rf', kq + 'applyClusterQueueSpec')
    return d
