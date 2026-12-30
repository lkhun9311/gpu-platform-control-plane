"""A: platform overview, drawn twice from one layout: A-clean names the parts only, A adds steps, badges and a legend."""
from engine import INK, Diagram, badge_legend, legend_lines, step_legend

# What each number of A stands for, with the badge of the path it is on.
STEPS = [
    ('Client Pod to Service', 'holdcap-path'), ('Tenant policy', 'holdcap-path'), ('HoldCap, optional', 'holdcap-path'), ('Shared vLLM engine', 'holdcap-path'),
    ('Usage record', 'usage-ledger'), ('Ledger ingest', 'usage-ledger'), ('Rating over gRPC', 'invoice-gate'), ('Invoice gate', 'invoice-gate'),
    ('Engine reconcile', 'holdcap-path'), ('Training admission', 'training-restart'), ('Checkpoints on EFS', 'training-restart'),
    ('Images and digests', 'gitops-deploy'), ('GitOps sync', 'gitops-deploy'), ('GPU deadline', 'session-guards'), ('Egress through NAT', 'gitops-deploy'),
]

# Columns of the CPU node group, the two columns of the GPU zone, and the rows inside the nodes.
C = [464 + 104 * i for i in range(7)]
GPU, MNT = 1256, 1424
R1, R2, R3, R4 = 552, 688, 808, 920


def build(clean=True, h=1256):
    d = Diagram('A-clean' if clean else 'A-platform-overview', 'GPU platform control plane on Amazon EKS',
                None if clean else 'One cluster per session · composite of tested paths', h=h if clean else 1352, badges=None if clean else BADGES, clean=clean, fs=16, sfs=14)

    def step(n):
        return None if clean else n

    if not clean:
        badge_legend(d)

    # ---- outside AWS
    d.group('github', 24, 80, 160, 584, 'GitHub', 'text:config/argocd/root.yaml#github.com', icon='github', stroke='#8C4FFF')
    gha = d.node('gha', 80, 256, 'gha', ['GitHub Actions'], 'text:.github/workflows/ci.yml#name: Build and push operator image', owner='github', step=step(12))
    repo = d.node('repo', 80, R1, 'github', ['Repository', 'deploy branch'], ['k8s:config/argocd/gateway.yaml#Application/gpu-platform-gateway?spec.source.targetRevision=deploy', 'text:.github/workflows/ci.yml#hack/record-deployment.sh'], owner='github')
    d.edge('ci', [d.L(repo), (40, R1 + 24), (40, 280), d.L(gha)], 'ctrl', 'repo', 'gha', 'text:.github/workflows/ci.yml#hack/record-deployment.sh', heads='both')

    d.group('runner', 24, 744, 160, 472, 'Workstation', 'manual: the machine that runs a session is not in the repository', icon='client', stroke='#D13212')
    ks = d.node('ks', 80, 792, 'timer', ['Session script', 'Bash'], 'path:hack/eks-gitops-session.sh', owner='runner')
    tf = d.node('tf', 80, 944, 'terraform', ['Terraform'], ['tf:cluster/module.vpc', 'tf:argo-bootstrap/helm_release.argocd'], owner='runner')
    kc = d.node('kubectl', 80, 1112, 'k8s', ['kubectl'], 'text:hack/eks-gitops-session.sh#kubectl', owner='runner')
    d.edge('k1', [d.U(ks), d.T(tf)], 'ctrl', 'ks', 'tf', 'text:hack/eks-gitops-session.sh#terraform -chdir="$CLUSTER_DIR"')
    d.edge('k2', [d.L(ks), (40, 816), (40, 1136), d.L(kc)], 'ctrl', 'ks', 'kubectl', 'text:hack/eks-gitops-session.sh#kubectl')

    # ---- the account: IAM and budgets are not in a region
    d.group('acct', 200, 80, 1376, 1152, 'AWS account', 'tf:cluster/var.allowed_account_ids', icon='account', stroke=INK)
    d.node('iam', 1032, 88, 'iamrole', ['IAM roles', 'GitHub OIDC'], ['tf:bootstrap/aws_iam_role.ci_image_push', 'tf:bootstrap/aws_iam_openid_connect_provider.github'], owner='acct')
    d.node('budget', 1224, 88, 'budgets', ['AWS Budgets'], 'tf:bootstrap/aws_budgets_budget.demo', owner='acct')
    d.group('region', 216, 176, 1344, 1040, 'ap-northeast-2', 'tf:cluster/var.region?default="ap-northeast-2"', icon='regiong', stroke='#00A4A6', dash='6 4', parent='acct')

    # ---- kept between sessions: infra/aws/bootstrap
    d.group('kept', 264, 216, 1056, 128, 'Kept between sessions', 'path:infra/aws/bootstrap/s3.tf', stroke='#7D8998', dash='6 4', parent='region')
    ecr = d.node('ecr', 296, 256, 'ecr', ['Amazon ECR'], ['tf:bootstrap/aws_ecr_repository.operator', 'tf:bootstrap/aws_ecr_repository.gateway'], owner='kept')
    kms = d.node('kms', 552, 256, 'kms', ['AWS KMS'], 'tf:bootstrap/aws_kms_key.state', owner='kept')
    s3 = d.node('s3', 752, 256, 's3', ['Amazon S3'], 'tf:bootstrap/aws_s3_bucket.state', owner='kept')
    ev = d.node('ev', 984, 256, 'evrule', ['EventBridge'], 'tf:bootstrap/aws_cloudwatch_event_rule.reaper', owner='kept')
    rp = d.node('reaper', 1216, 256, 'lambda', ['Session', '+reaper'], 'tf:bootstrap/aws_lambda_function.reaper', owner='kept')
    ls = d.node('lease', MNT, 256, 'ssm', ['Session lease', 'Parameter Store'], 'text:hack/lib/session-lease.sh#lease_put()', owner='region')
    d.edge('push', [d.R(gha), d.L(ecr)], 'ctrl', 'gha', 'ecr', 'text:.github/workflows/ci.yml#make docker-push IMG="$IMG"')
    d.edge('enc', [d.L(s3), d.R(kms)], 'ctrl', 's3', 'kms', 'tf:bootstrap/aws_s3_bucket_server_side_encryption_configuration.state')
    d.edge('e1', [d.R(ev), d.L(rp)], 'ctrl', 'ev', 'reaper', 'tf:bootstrap/aws_cloudwatch_event_target.reaper')
    d.edge('e2', [d.R(rp), d.L(ls)], 'ctrl', 'reaper', 'lease', 'text:infra/aws/bootstrap/reaper/reaper.py#ssm.delete_parameter')

    # ---- the VPC, built and destroyed by each session
    d.group('vpc', 280, 352, 1264, 704, 'VPC', 'tf:cluster/module.vpc', icon='vpc', stroke='#8C4FFF', parent='region')
    igw = d.node('igw', 256, R1, 'igw', ['Internet', '+gateway'], 'manual: the vpc module makes one because it has public subnets', plate=True)
    vpce = d.node('vpce', 752, 368, 'vpce', ['S3 endpoint'], 'tf:cluster/aws_vpc_endpoint.s3?vpc_endpoint_type="Gateway"', owner='vpc')
    d.group('z1', 320, 448, 856, 592, 'Zone of the CPU nodes', 'tf:cluster/module.eks?eks_managed_node_groups.cpu.subnet_ids=[module.vpc.private_subnets[0]]', stroke='#00A4A6', dash='6 4', parent='vpc')
    d.group('z2', 1192, 448, 336, 592, 'Zone of the GPU nodes', 'tf:cluster/module.eks?eks_managed_node_groups.gpu.subnet_ids=local.gpu_subnets', stroke='#00A4A6', dash='6 4', parent='vpc')
    d.group('pub', 328, 480, 104, 184, 'Public', 'tf:cluster/module.vpc?public_subnets=local.public_subnets', icon='pubsub', stroke='#7AA116', parent='z1')
    nat = d.node('nat', 352, R1, 'nat', ['NAT', '+gateway'], 'tf:cluster/module.vpc?enable_nat_gateway=true&single_nat_gateway=true', owner='pub', step=step(15))
    d.group('priv', 440, 480, 728, 552, 'Private subnet', 'tf:cluster/module.vpc?private_subnets=local.private_subnets&map_public_ip_on_launch=false', icon='privsub', stroke='#00A4A6', parent='z1')
    d.group('priv2', 1200, 480, 320, 552, 'Private subnet', 'tf:cluster/module.vpc?private_subnets=local.private_subnets&map_public_ip_on_launch=false', icon='privsub', stroke='#00A4A6', parent='z2')
    d.group('cpu', 448, 520, 712, 504, 'CPU node group', ['tf:cluster/module.eks?eks_managed_node_groups.cpu.instance_types=[var.node_instance_type]', 'tf:cluster/var.node_instance_type?default="t3.large"'], detail='t3.large', stroke='#ED7100', parent='priv')
    d.group('gpu', 1208, 520, 160, 504, 'GPU g5.xlarge', ['tf:cluster/module.eks?eks_managed_node_groups.gpu_single.instance_types=[var.gpu_single_node_instance_type]', 'tf:cluster/var.gpu_single_node_instance_type?default="g5.xlarge"'], stroke='#ED7100', parent='priv2')

    # egress, and the one path that does not use it
    d.edge('out', [d.L(nat), d.R(igw)], 'net', 'nat', 'igw', 'tf:cluster/module.vpc?enable_nat_gateway=true')
    d.edge('git', [d.L(igw), d.R(repo)], 'net', 'igw', 'repo', 'k8s:config/argocd/root.yaml#Application/gpu-platform-root')
    d.edge('pull', [d.L(igw, -16), (240, R1 + 8), (240, 296), d.L(ecr, 16)], 'net', 'igw', 'ecr', 'text:hack/record-deployment.sh#digest')
    d.edge('layers', [(776, 480), d.U(vpce)], 'net', 'priv', 'vpce', 'tf:cluster/aws_vpc_endpoint.s3?route_table_ids=module.vpc.private_route_table_ids')
    d.edge('s3', [d.T(vpce), d.U(s3)], 'net', 'vpce', 's3', 'tf:cluster/aws_vpc_endpoint.s3')

    # ---- row 1: delivery and telemetry
    argo = d.node('argo', C[0], R1, 'argo', ['Argo CD'], 'tf:argo-bootstrap/helm_release.argocd', owner='cpu', step=step(13), step_at='r')
    d.edge('sync', [d.L(argo), d.R(nat)], 'net', 'argo', 'nat', 'k8s:config/argocd/root.yaml#Application/gpu-platform-root')
    jg = d.node('jaeger', C[3], R1, 'jaeger', ['Jaeger'], 'k8s:config/tracing-kind/jaeger.yaml#Deployment/jaeger', owner='cpu')
    col = d.node('coll', C[4], R1, 'otel', ['OTel', '+Collector'], 'k8s:config/tracing-kind/collector.yaml#Deployment/otel-collector', owner='cpu')
    pr = d.node('prom', C[6], R1, 'prom', ['Prometheus'], ['k8s:config/argocd/observability.yaml#Application/gpu-platform-observability', 'path:config/prometheus/gateway_slo_rules.yaml'], owner='cpu')
    dc = d.node('dcgm', GPU, R1, 'ds', ['DCGM', '+exporter'], 'k8s:config/dcgm-exporter/daemonset.yaml#DaemonSet/dcgm-exporter', owner='gpu')
    d.edge('tojg', [d.L(col), d.R(jg)], 'otel', 'coll', 'jaeger', 'text:config/tracing-kind/collector.yaml#jaeger', dash='6 4')
    d.edge('scrape', [d.R(pr), d.L(dc)], 'otel', 'prom', 'dcgm', 'path:config/dcgm-exporter-ops/podmonitor.yaml', dash='6 4')

    # ---- row 2: a request
    cl = d.node('client', C[0], R2, 'client', ['Tenant', '+clients'], 'text:hack/eks-serve/holdcap-study/run.sh#kind: Pod', owner='cpu', step=step(1), step_at='r')
    gs = d.node('gsvc', C[1], R2, 'svc', ['Gateway', '+Service'], 'k8s:config/gateway/service.yaml#Service/gateway?spec.type=ClusterIP', owner='cpu')
    d.group('gw', C[2] - 24, 656, 304, 128, 'Gateway', 'k8s:config/gateway/deployment.yaml#Deployment/gateway', detail='Go', stroke=INK, rx=8, parent='cpu')
    key = d.node('key', C[2], R2, 'key', ['API key'], 'go:internal/gateway/tenant.go#Server.resolveTenant', owner='gw')
    bk = d.node('bucket', C[3], R2, 'bucket', ['Tenant', '+policy'], 'go:internal/gateway/ratelimit.go#Server.policyForTenant', owner='gw', step=step(2))
    hc = d.node('holdcap', C[4], R2, 'holdcap', ['HoldCap'], ['go:internal/gateway/holdcap.go#holdCapAdmitter.Reserve', 'crd:InferenceDeployment#spec.admission'], owner='gw', dashed=True)
    es = d.node('esvc', C[5], R2, 'svc', ['Engine', '+Service'], 'go:internal/controller/inferencedeployment_controller.go#InferenceDeploymentReconciler.mutateService', owner='cpu')
    vl = d.node('vllm', GPU, R2, 'vllm', ['vLLM', 'engine'], 'go:internal/controller/inference_engine.go#mutateEngineDeployment', owner='gpu', step=step(4), step_at='r')
    d.edge('t1', [d.R(cl), d.L(gs)], 'req', 'client', 'gsvc', 'k8s:config/gateway/service.yaml#Service/gateway?spec.ports.0.port=8080', heads='both')
    d.edge('t2', [d.R(gs), d.L(key)], 'req', 'gsvc', 'key', 'go:internal/gateway/server.go#Server.Handler', heads='both')
    d.edge('s1', [d.R(key), d.L(bk)], 'req', 'key', 'bucket', 'go:internal/gateway/server.go#Server.chatCompletions')
    d.edge('s2', [d.R(bk), d.L(hc)], 'req', 'bucket', 'holdcap', 'go:internal/gateway/server.go#decideAdmission', dash='6 4')
    d.edge('s3b', [d.R(hc), d.L(es)], 'req', 'holdcap', 'esvc', 'go:internal/gateway/router.go#Server.backendsFor', heads='both')
    d.edge('s4', [d.R(es), d.L(vl)], 'req', 'esvc', 'vllm', 'go:internal/gateway/proxy.go#newReverseProxy', heads='both')
    d.edge('spans', [(C[4] + 24, 656), d.U(col)], 'otel', 'gw', 'coll', 'go:internal/gateway/tracing.go#Server.startRequestSpan', dash='6 4')

    # ---- row 3 and 4: usage and billing, and the control plane beside the GPU nodes
    led = d.node('ledger', C[1], R3, 'ledger', ['Usage', '+ledger', 'SQLite'][:2] if clean else ['Usage ledger', 'SQLite'], 'go:internal/usage/store.go#Store.Append', owner='cpu', step=step(5))
    ca = d.node('capi', C[2], R3, 'deploy', ['Control', '+API', 'Java'][:2] if clean else ['Control API', 'Java · Spring'], 'k8s:services/control-api/deploy/kind.yaml#Deployment/control-api', owner='cpu', step=step(6), step_at='r')
    bj = d.node('batch', C[3], R3, 'kotlin', ['Billing', 'Spring Batch'], 'k8s:services/control-api/deploy/billing-kind.yaml#CronJob/billing-rate', owner='cpu', step=step(7))
    gate = d.node('gate', C[4], R3, 'invoice', ['Invoice', '+gate'], 'text:services/billing/src/main/kotlin/io/github/lkhun9311/gpuaas/billing/batch/RateUsageJobConfig.kt#reconcileInvoice', owner='cpu', step=step(8))
    p1 = d.node('pg', C[2], R4, 'postgres', ['PostgreSQL'], 'k8s:services/control-api/deploy/kind.yaml#Deployment/postgres', owner='cpu')
    p2 = d.node('bpg', C[3], R4, 'postgres', ['PostgreSQL'], 'k8s:services/control-api/deploy/billing-kind.yaml#Deployment/billing-postgres', owner='cpu')
    d.edge('rec', [(C[2] - 8, 784), (C[2] - 8, 800), (C[1] + 24, 800), d.T(led)], 'usage', 'gw', 'ledger', 'go:internal/gateway/usage.go#Server.startUsage')
    d.edge('pulls', [d.R(led), d.L(ca)], 'usage', 'ledger', 'capi', 'text:services/control-api/src/main/java/io/github/lkhun9311/gpuaas/controlapi/usage/GatewayUsageClient.java#/usage/records')
    d.edge('rate', [d.R(ca), d.L(bj)], 'usage', 'capi', 'batch', 'text:services/control-api/src/main/proto/gpuaas/controlapi/v1/control_api.proto#service UsageService')
    d.edge('fin', [d.R(bj), d.L(gate)], 'usage', 'batch', 'gate', 'text:services/billing/src/main/kotlin/io/github/lkhun9311/gpuaas/billing/batch/RateUsageJobConfig.kt#reconcileInvoice')
    d.edge('store', [d.U(ca), d.T(p1)], 'usage', 'capi', 'pg', 'path:services/control-api/src/main/resources/db/migration/V1__control_api.sql')
    d.edge('lines', [d.U(bj), d.T(p2)], 'usage', 'batch', 'bpg', 'path:services/billing/src/main/resources/db/migration/V1__billing.sql')

    op = d.node('op', C[6], R3, 'deploy', ['Operator', 'Go'], 'k8s:config/manager/manager.yaml#Deployment/controller-manager', owner='cpu', step=step(9), step_at='r')
    kq = d.node('kueue', C[6], R4, 'kueue', ['Kueue'], 'k8s:config/kueue-controller/manifests.yaml#Deployment/kueue-controller-manager', owner='cpu', step=step(10))
    d.node('dp', GPU, R3, 'ds', ['Device', '+plugin'], 'k8s:config/nvidia-device-plugin/daemonset.yaml#DaemonSet/nvidia-device-plugin', owner='gpu')
    rk = d.node('ranks', GPU, R4, 'pod', ['Training', '+ranks'], 'go:internal/controller/mltrainingjob_controller.go#buildJob', owner='gpu')
    mt = d.node('mount', MNT, R4, 'eni', ['EFS mount', '+target'], 'tf:cluster/aws_efs_mount_target.shared', owner='priv2')
    d.edge('render', [d.T(op), (C[6] + 24, R2 + 40), d.L(vl, 16)], 'ctrl', 'op', 'vllm', 'go:internal/controller/inferencedeployment_controller.go#InferenceDeploymentReconciler.reconcileServing')
    d.edge('admit', [d.R(kq), d.L(rk)], 'ctrl', 'kueue', 'ranks', ['go:internal/controller/kueue_quota.go#GPUQuotaPolicyReconciler.syncKueueTrainingQuota', 'go:internal/gpuclass/gpuclass.go#Toleration'])
    d.edge('nfs', [d.R(rk), d.L(mt)], 'state', 'ranks', 'mount', 'tf:cluster/aws_vpc_security_group_ingress_rule.efs_nfs_from_nodes?from_port=2049')

    # ---- built for a session, outside the VPC
    d.group('sess', 264, 1072, 1280, 128, 'Built for a session', 'path:infra/aws/cluster/eks.tf', stroke='#D13212', dash='6 4', parent='region')
    eks = d.node('eks', C[2], 1112, 'eks', ['Amazon EKS', 'control plane'], 'tf:cluster/module.eks?cluster_endpoint_private_access=true', owner='sess')
    sc = d.node('sched', GPU, 1112, 'scheduler', ['GPU deadline', 'EventBridge'], ['text:hack/lib/gpu-ttl.sh#ttl_arm()', 'tf:bootstrap/aws_iam_role.ttl_scaledown'], owner='sess', step=step(14))
    fs = d.node('efs', MNT, 1112, 'efs', ['Amazon EFS'], 'tf:cluster/aws_efs_file_system.shared?count=local.efs_count', owner='sess', step=step(11))
    d.edge('kapi', [d.R(kc), d.L(eks)], 'ctrl', 'kubectl', 'eks', 'tf:cluster/module.eks?cluster_endpoint_public_access=length(var.api_public_access_cidrs) > 0&cluster_endpoint_public_access_cidrs=var.api_public_access_cidrs')
    d.edge('build', [d.R(tf), (280, 968)], 'ctrl', 'tf', 'vpc', 'text:hack/eks-gitops-session.sh#terraform -chdir="$CLUSTER_DIR"')
    d.edge('cp', [d.T(eks), (C[2] + 24, 1024)], 'ctrl', 'eks', 'cpu', 'tf:cluster/module.eks?subnet_ids=module.vpc.private_subnets', heads='both')
    d.edge('zero', [d.T(sc), (GPU + 24, 1024)], 'ctrl', 'sched', 'gpu', 'text:hack/lib/gpu-ttl.sh#desiredSize=0')
    d.edge('vol', [d.U(mt), d.T(fs)], 'state', 'mount', 'efs', 'tf:cluster/aws_efs_mount_target.shared')

    if not clean:
        d.step(3, C[4] - 6, R2 - 14)
        step_legend(d, 24, 1264, STEPS, cols=5, colw=248, badge_dx=184)
        legend_lines(d, 1272, 1264, [('req', None, 'request'), ('usage', None, 'usage, billing'), ('ctrl', None, 'control'),
                                     ('net', None, 'network path'), ('state', None, 'checkpoints'), ('otel', '6 4', 'telemetry')], cols=2, colw=160)
    return d


BADGES = {}
