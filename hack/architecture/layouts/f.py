"""F: logical application architecture, C4 container level, with the interface on each line; no VPC, subnet or account."""
from engine import Diagram

BADGES = {}
C = [72, 408, 760, 1112, 1464]
S = 64
API = 'services/control-api/src/main/'
JAVA = f'text:{API}java/io/github/lkhun9311/gpuaas/controlapi/'
PROTO = f'text:{API}proto/gpuaas/controlapi/v1/control_api.proto#'
CTL = 'go:internal/controller/'


def build():
    d = Diagram('F-logical-application', 'Logical application architecture', h=1384, clean=True, fs=17, sfs=15, max_bends=2)
    r1, p, r2, r3, r4, r5 = 160, 280, 464, 592, 784, 928

    d.group('serve', 344, 72, 904, 328, 'Serving', 'path:cmd/gateway/main.go', stroke='#1A73E8', rx=8)
    d.group('ctl', 344, 416, 1232, 296, 'Control and training', 'path:cmd/main.go', stroke='#8C4FFF', rx=8)
    d.group('use', 344, 728, 904, 328, 'Usage, billing, release', 'path:services/billing/README.md', stroke='#ED7100', rx=8)

    ten = d.node('tenant', C[0], r1, 'client', ['Tenant client', 'OpenAI API'], 'text:internal/gateway/server.go#"POST /v1/chat/completions"', size=S)
    gw = d.node('gw', C[1], r1, 'deploy', ['Gateway', 'Go'], 'k8s:config/gateway/deployment.yaml#Deployment/gateway', size=S, owner='serve')
    rd = d.node('redis', C[2], r1, 'redis', ['Redis', 'optional'], 'go:internal/gateway/ratelimit_redis.go#newRedisLimiter', size=S, owner='serve', dashed=True)
    pk = d.node('picker', C[2], p, 'search', ['Endpoint picker', 'llm-d · optional'], CTL + 'inference_delegated.go#mutatePickerDeployment', size=S, owner='serve', dashed=True)
    vl = d.node('vllm', C[3], r1, 'vllm', ['Inference engine', 'vLLM or Triton'], [CTL + 'inference_engine.go#mutateEngineDeployment', CTL + 'inference_triton.go#mutateTritonDeployment'], size=S, owner='serve')
    d.edge('ask', [d.R(ten), d.L(gw)], 'req', 'tenant', 'gw', 'go:internal/gateway/server.go#Server.chatCompletions', heads='both', label='HTTP · SSE', label_at=(268, 184))
    d.edge('fwd', [d.T(gw), (440, 120), (1144, 120), d.T(vl)], 'req', 'gw', 'vllm', ['go:internal/gateway/proxy.go#newReverseProxy', 'go:internal/gateway/enginetls.go#engineRoundTripper.RoundTrip'], heads='both', label='HTTP · SSE · optional mTLS', label_at=(792, 112))
    d.edge('lim', [d.R(gw), d.L(rd)], 'opt', 'gw', 'redis', 'text:cmd/gateway/main.go#rate-limit-redis-addr', heads='both', label='Redis protocol', label_at=(616, 184))
    d.edge('pick', [d.R(gw, 8), (600, 200), (600, p + 32), d.L(pk)], 'opt', 'gw', 'picker', 'go:internal/gateway/endpointpicker.go#endpointPickers.ask', heads='both', label='gRPC ext-proc', label_at=(676, p + 24))
    d.edge('probe', [d.R(pk), (1016, p + 32), (1016, 208), d.L(vl, 16)], 'opt', 'picker', 'vllm', 'k8s:config/tenants/serve-a/bundle.yaml#NetworkPolicy/allow-picker-to-engines', label='metrics', label_at=(920, p + 24))

    op = d.node('op', C[1], r2, 'deploy', ['Operator', 'Go'], 'k8s:config/manager/manager.yaml#Deployment/controller-manager', size=S, owner='ctl')
    api = d.node('api', C[2], r2, 'api', ['Kubernetes API', 'CRDs'], 'path:config/crd/kustomization.yaml', size=S, owner='ctl')
    tj = d.node('job', C[3], r2, 'job', ['Training job', 'PyTorch · NCCL'], ['path:experiments/distributed-restart/train.py', CTL + 'mltrainingjob_controller.go#buildJob'], size=S, owner='ctl')
    fs = d.node('efs', C[4], r2, 'efs', ['Checkpoints', 'Amazon EFS'], 'tf:cluster/aws_efs_file_system.shared', size=S, owner='ctl')
    kq = d.node('kueue', C[3], r3, 'kueue', ['Kueue'], 'k8s:config/kueue-controller/manifests.yaml#Deployment/kueue-controller-manager', size=S, owner='ctl')
    d.edge('gwapi', [d.R(gw, 24), (560, 216), (560, r2 + 8), d.L(api, -24)], 'ctrl', 'gw', 'api', 'go:internal/gateway/server.go#NewCache', heads='both', label='list · watch', label_at=(664, r2))
    d.edge('opapi', [d.R(op), d.L(api)], 'ctrl', 'op', 'api', CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.SetupWithManager', heads='both', label='watch · apply', label_at=(664, r2 + 24))
    d.edge('mk', [d.T(api), (792, 440), (1144, 440), d.U(vl)], 'ctrl', 'api', 'vllm', CTL + 'inferencedeployment_controller.go#InferenceDeploymentReconciler.reconcileServing', label='Deployment', label_at=(1152, 364), label_anchor='start')
    d.edge('mj', [d.R(api), d.L(tj)], 'ctrl', 'api', 'job', CTL + 'mltrainingjob_controller.go#buildJob', label='Job', label_at=(968, r2 + 24))
    d.edge('kq', [d.R(api, 24), (960, r2 + 56), (960, r3 + 32), d.L(kq)], 'ctrl', 'api', 'kueue', CTL + 'mltrainingjob_controller.go#MLTrainingJobReconciler.getWorkloadForJob', heads='both', label='Workload', label_at=(1032, r3 + 24))
    d.edge('nfs', [d.R(tj), d.L(fs)], 'state', 'job', 'efs', ['crd:MLTrainingJob#spec.stateVolume', 'tf:cluster/aws_efs_mount_target.shared'], heads='both', label='PVC · NFS', label_at=(1320, r2 + 24))

    led = d.node('ledger', C[1], r4, 'ledger', ['Usage ledger', 'SQLite'], 'go:internal/usage/store.go#Store.Append', size=S, owner='use')
    ca = d.node('capi', C[2], r4, 'deploy', ['Control API', 'Java · Spring'], 'k8s:services/control-api/deploy/kind.yaml#Deployment/control-api', size=S, owner='use')
    bl = d.node('bill', C[3], r4, 'kotlin', ['Billing', 'Kotlin · Spring Batch'], 'k8s:services/control-api/deploy/billing-kind.yaml#CronJob/billing-rate', size=S, owner='use')
    p1 = d.node('pg1', C[2], r5, 'postgres', ['Usage and audit', 'PostgreSQL'], 'k8s:services/control-api/deploy/kind.yaml#Deployment/postgres', size=S, owner='use')
    p2 = d.node('pg2', C[3], r5, 'postgres', ['Invoices', 'PostgreSQL'], 'k8s:services/control-api/deploy/billing-kind.yaml#Deployment/billing-postgres', size=S, owner='use')
    adm = d.node('admin', C[4], r4, 'client', ['Administrator', 'or pipeline'], JAVA + 'config/CallerKind.java#PIPELINE', size=S)
    d.edge('rec', [d.L(gw, 24), (320, 216), (320, r4 + 32), d.L(led)], 'usage', 'gw', 'ledger', 'go:internal/usage/recorder.go#NewRecorder', label='SQL', label_at=(356, r4 + 24), label_anchor='start')
    d.edge('pull', [d.R(led), d.L(ca)], 'usage', 'ledger', 'capi', JAVA + 'usage/GatewayUsageClient.java#/usage/records', label='HTTP', label_at=(532, r4 + 24))
    d.edge('grpc', [d.R(ca), d.L(bl)], 'usage', 'capi', 'bill', PROTO + 'service UsageService', label='gRPC · TLS', label_at=(968, r4 + 24))
    d.edge('j1', [d.U(ca), d.T(p1)], 'usage', 'capi', 'pg1', 'text:services/control-api/src/main/resources/application.yaml#jdbc:postgresql', label='JDBC', label_at=(804, 904), label_anchor='start')
    d.edge('j2', [d.U(bl), d.T(p2)], 'usage', 'bill', 'pg2', 'text:services/billing/src/main/resources/application.yaml#jdbc:postgresql', label='JDBC', label_at=(1156, 904), label_anchor='start')
    d.edge('capik', [d.L(ca, -16), (592, r4 + 16), (592, r2 + 56), d.L(api, 24)], 'ctrl', 'capi', 'api', [f'text:{API}kotlin/io/github/lkhun9311/gpuaas/controlapi/release/kubernetes/KubernetesInferenceDeployments.kt#class KubernetesInferenceDeployments', JAVA + 'key/KubernetesSecretPublisher.java#class KubernetesSecretPublisher'],
           label='keys · releases', label_at=(664, r2 + 74))
    d.edge('adm1', [d.L(adm), d.R(bl)], 'ctrl', 'admin', 'bill', 'text:services/billing/src/main/kotlin/io/github/lkhun9311/gpuaas/billing/web/InvoiceController.kt#@GetMapping("/invoices/{tenant}")', heads='both', label='REST', label_at=(1340, r4 + 24))
    d.edge('adm2', [d.T(adm), (1496, 752), (792, 752), d.T(ca)], 'ctrl', 'admin', 'capi', [PROTO + 'service ModelReleaseService', PROTO + 'service KeyService', JAVA + 'tenant/TenantController.java#class TenantController'], heads='both',
           label='REST · gRPC · TLS', label_at=(1040, 770))

    # ---- a person signs in with Google, and the control API judges the same ID token on every request
    r6, r7, con = 1112, 1264, 'go:internal/console/server.go#Server.'
    d.group('cons', 344, 1072, 232, 168, 'Console', 'go:cmd/console/main.go#run', stroke='#326CE5', rx=8)
    br = d.node('person', C[0], r6, 'client', ['Console user', 'browser'], con + 'serveSession', size=S)
    cs = d.node('console', C[1], r6, 'deploy', ['Console server', 'Go'], ['go:cmd/console/main.go#newServer', con + 'Handler'], size=S, owner='cons')
    src = d.node('reads', C[2], r6, 'prom', ['Cluster reads', 'Kubernetes · Prometheus'], con + 'readAsAdmin', size=S)
    gg = d.node('google', C[2], r7, 'key', ['Google', 'OpenID Connect'], 'text:internal/console/oidc.go#https://accounts.google.com', size=S)
    d.edge('co1', [d.R(br), d.L(cs)], 'ctrl', 'person', 'console', [con + 'session', 'go:internal/console/session.go#setCookie'], heads='both', label='session cookie', label_at=(236, r6 + 24))
    d.edge('co2', [d.R(cs, -16), (624, r6 + 16), (624, r4 + 48), d.L(ca, 16)], 'ctrl', 'console', 'capi', [con + 'controlAPIRequest', JAVA + 'security/TokenCallers.java#class TokenCallers'], label='REST · ID token', label_at=(632, 1096), label_anchor='start')
    d.edge('co3', [d.R(cs), d.L(src)], 'ctrl', 'console', 'reads', con + 'readAsAdmin', label='administrators only', label_at=(664, r6 + 52))
    d.edge('co4', [d.U(cs), (440, r7 + 24), d.L(gg, -8)], 'ctrl', 'console', 'google', ['go:internal/console/oidc.go#Server.redeem', 'go:internal/console/oidc.go#Server.issuerKey'], label='code exchange · signing keys', label_at=(604, r7 + 16))
    d.edge('co5', [d.U(br), (104, r7 + 48), d.L(gg, 16)], 'ctrl', 'person', 'google', ['go:internal/console/oidc.go#Server.signInURL', con + 'login'], label='sign-in page', label_at=(236, r7 + 40))
    return d
