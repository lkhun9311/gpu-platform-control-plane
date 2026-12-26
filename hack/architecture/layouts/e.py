"""E: GitOps delivery and cost safety."""
from engine import INK, Diagram, badge_legend, chain, legend_lines, step_legend

BADGES = {}
STEPS = ['Merge to main', 'Build and push', 'Digests on deploy', 'Argo CD sync', 'Git revert', 'SLO gate', 'Arm before GPU', 'Destroy', 'Residue census', 'Independent stops']
CI = 'text:.github/workflows/ci.yml#'
SESSION = 'text:hack/eks-gitops-session.sh#'
TTL = 'text:hack/lib/gpu-ttl.sh#'
DOWN = 'path:hack/lib/session-teardown.sh'
DRILL = 'path:results/2026-12-12-argo-revert-drill-085249Z/README.md'


def app(name, branch, automated):
    """An Argo CD application, the branch it reads and whether it syncs by itself."""
    return f'k8s:config/argocd/{name}.yaml#Application/gpu-platform-{name}?spec.source.targetRevision={branch}' + ('&spec.syncPolicy.automated.selfHeal=true&spec.syncPolicy.automated.enabled=' if automated else '&spec.syncPolicy.automated=')


def build(clean=False):
    d = Diagram('E-clean' if clean else 'E-gitops-delivery-and-cost-safety', 'GitOps delivery and cost safety', None if clean else 'Git as source · stops on every GPU', h=944 if clean else 1032,
                badges=BADGES, clean=clean, terse=clean, fs=15 if clean else 13, sfs=13 if clean else 12)
    badge_legend(d)

    # ---- delivery
    d.group('pd', 24, 88, 1552, 264, 'Delivery from main', CI + 'record-deployment:', icon='gha', stroke='#8C4FFF', path=True, badge='gitops-deploy')
    xs = [56 + 192 * i for i in range(8)]
    r1 = [d.node('d0', xs[0], 128, 'user', ['Developer', 'pull request'], 'path:.github/PULL_REQUEST_TEMPLATE.md', owner='pd'),
          d.node('d1', xs[1], 128, 'github', ['GitHub', '=main'], CI + "github.ref == 'refs/heads/main'", owner='pd', step=1),
          d.node('d2', xs[2], 128, 'gha', ['GitHub Actions', 'build · scan'], CI + 'image-scan:', owner='pd', step=2),
          d.node('d3', xs[3], 128, 'iamrole', ['Push role', '=GitHub OIDC'], 'tf:bootstrap/aws_iam_role.ci_image_push', owner='pd'),
          d.node('d4', xs[4], 128, 'ecr', ['Amazon ECR', 'immutable tags'], 'tf:bootstrap/aws_ecr_repository.operator?image_tag_mutability="IMMUTABLE"', owner='pd'),
          d.node('d5', xs[5], 128, 'commit', ['Digests', '=deploy branch'], 'text:hack/record-deployment.sh#deploy', owner='pd', step=3),
          d.node('d6', xs[6], 128, 'argo', ['Argo CD', 'reads deploy'], 'tf:argo-bootstrap/helm_release.argocd', owner='pd', step=4),
          d.node('d7', xs[7], 128, 'eks', ['EKS cluster', 'per session'], 'tf:cluster/module.eks', owner='pd')]
    chain(d, 'de', r1[:6], 'ctrl', CI + 'record-deployment:')
    d.edge('de5', [d.L(r1[6]), d.R(r1[5])], 'ctrl', 'd6', 'd5', app('gateway', 'deploy', True))
    d.edge('de6', [d.R(r1[6]), d.L(r1[7])], 'ctrl', 'd6', 'd7', 'k8s:config/argocd/root.yaml#Application/gpu-platform-root')
    for i, (icon, name, branch, auto) in enumerate([('deploy', 'gateway', 'deploy', True), ('deploy', 'operator', 'deploy', True), ('crd', 'crds', 'deploy', True), ('kueue', 'kueue', 'main', True),
                                                    ('api', 'policy', 'deploy', True), ('otel', 'observability', 'deploy', False), ('vllm', 'serving', 'deploy', False), ('job', 'training', 'deploy', False)]):
        d.node(f'app{i}', xs[i], 256, icon, [name, 'automated' if auto else 'manual sync'], app(name, branch, auto), owner='pd')

    # ---- rollback by revert, and the canary gate
    d.group('pr', 24, 368, 760, 272, 'Release and rollback', DRILL, icon='revert', stroke='#8C4FFF', path=True, badge='release-gitops')
    rx = [56 + 144 * i for i in range(5)]
    r2 = [d.node('r0', rx[0], 408, 'commit', ['Commit A', 'digest X'], DRILL, owner='pr'),
          d.node('r1', rx[1], 408, 'commit', ['Commit B', 'digest Y'], DRILL, owner='pr'),
          d.node('r2', rx[2], 408, 'revert', ['git revert', 'back to X'], DRILL, owner='pr', step=5),
          d.node('r3', rx[3], 408, 'argo', ['Argo CD', 'sync'], DRILL, owner='pr'),
          d.node('r4', rx[4], 408, 'pod', ['Running Pod', 'digest from Git'], DRILL, owner='pr')]
    chain(d, 're', r2, 'ctrl', 'path:hack/argo-revert-drill.sh')
    r3 = [d.node('c0', rx[0], 536, 'svc', ['Canary split', 'stable · canary'], 'text:.github/workflows/model-release.yml#a canary beside the stable InferenceDeployment', owner='pr'),
          d.node('c1', rx[1], 536, 'timer', ['SLO gate', 'latency · errors'], 'path:hack/model-release/gate.py', owner='pr', step=6),
          d.node('c2', rx[2], 536, 'commit', ['Promote', 'by commit'], 'path:hack/model-release/release.py', owner='pr'),
          d.node('c3', rx[3], 536, 'prom', ['Prometheus', 'canary metrics'], 'path:hack/model-release/metrics.py', owner='pr'),
          d.node('c4', rx[4], 536, 'tag', ['Model ref', 'pinned'], 'path:hack/model-release/modelref.py', owner='pr')]
    chain(d, 'ce', r3[:3], 'ctrl', 'path:.github/workflows/model-release.yml')

    # ---- Terraform roots
    d.group('tf', 800, 368, 776, 272, 'Terraform roots', 'path:infra/aws/cluster/backend.tf', icon='terraform', detail='state in S3', stroke='#8C4FFF')
    vpc, eks = 'tf:cluster/module.vpc', 'tf:cluster/module.eks'
    helm = 'tf:argo-bootstrap/helm_release.argocd'
    roots = [('bootstrap', 'kept', [('iamrole', ['CI roles', 'OIDC'], 'tf:bootstrap/aws_iam_role.ci_apply'), ('ecr', ['ECR', 'repositories'], 'tf:bootstrap/aws_ecr_repository.gateway'),
                                    ('s3', ['S3', 'state bucket'], 'tf:bootstrap/aws_s3_bucket.state'), ('kms', ['KMS', 'state key'], 'tf:bootstrap/aws_kms_key.state')]),
             ('cluster', 'per session', [('vpc', ['VPC', 'NAT · endpoint'], [vpc + '?single_nat_gateway=true', 'tf:cluster/aws_vpc_endpoint.s3']), ('eks', ['EKS', 'cluster'], eks),
                                         ('ng', ['Node groups', 'CPU · GPU'], eks + '?eks_managed_node_groups.gpu.desired_size=0'), ('efs', ['EFS', 'opt-in'], 'tf:cluster/var.efs_enabled?default=false')]),
             ('argo-bootstrap', 'per session', [('argo', ['Argo CD', 'Helm release'], helm), ('nsl', ['argocd', 'namespace'], [helm + '?namespace=var.argocd_namespace', 'tf:argo-bootstrap/var.argocd_namespace?default="argocd"']), ('tag', ['argo-helm', 'chart repo'], helm)])]
    for j, (name, detail, items) in enumerate(roots):
        x0, gid = 816 + 256 * j, 'tf' + str(j)
        d.group(gid, x0, 408, 232, 224, name, f'path:infra/aws/{name}/versions.tf', icon='terraform', detail=detail, stroke=INK, dash='6 4', rx=8, parent='tf')
        for i, (icon, lab, src) in enumerate(items):
            d.node(f'{gid}n{i}', x0 + 32 + 112 * (i % 2), 448 + 96 * (i // 2), icon, lab, src, owner=gid)

    # ---- session guards
    d.group('pg', 24, 656, 1000, 272, 'Session guards', 'path:hack/eks-gitops-session.sh', icon='timer', stroke='#D13212', path=True, badge='session-guards')
    gx = [56 + 160 * i for i in range(6)]
    kill = 'text:hack/lib/session-teardown.sh#killswitch_program'
    g = [d.node('g0', gx[0], 696, 'ssm', ['Session lease', '=Parameter Store'], 'text:hack/lib/session-lease.sh#lease_put()', owner='pg', step=7, step_at='r'),
         d.node('g1', gx[1], 696, 'timer', ['Kill switch', 'TTL watchdog'], kill, owner='pg'),
         d.node('g2', gx[2], 696, 'scheduler', ['GPU deadline', 'armed first'], TTL + 'ttl_arm()', owner='pg'),
         d.node('g3', gx[3], 696, 'g5', ['GPU work', '=A10G'], 'tf:cluster/var.gpu_single_node_instance_type?default="g5.xlarge"', owner='pg'),
         d.node('g4', gx[4], 696, 'terraform', ['Destroy', 'cluster root'], SESSION + 'terraform -chdir="$CLUSTER_DIR"', owner='pg', step=8),
         d.node('g5', gx[5], 696, 'search', ['Residue census', 'every query'], DOWN, owner='pg', step=9)]
    chain(d, 'ge', g, 'ctrl', 'path:hack/eks-gitops-session.sh')
    ok = d.node('g6', gx[5], 824, 'checklist', ['Disarm', 'all empty'], DOWN, owner='pg')
    bad = d.node('g7', gx[4], 824, 'warning', ['Stays armed', 'unasked or found'], DOWN, owner='pg')
    d.node('g8', gx[0], 824, 'trash', ['Lease removed', 'on verified end'], 'path:hack/lib/session-lease.sh', owner='pg')
    d.node('g9', gx[1], 824, 'terraform', ['Destroy at TTL', 'if still armed'], kill, owner='pg')
    d.node('g10', gx[2], 824, 'ng', ['GPU group', 'to zero'], TTL + 'desiredSize=0', owner='pg')
    d.edge('gok', [d.R(g[5], 16), (952, 736), (952, 848), d.R(ok)], 'ctrl', 'g5', 'g6', DOWN)
    d.edge('gbad', [d.L(g[5], 16), (776, 736), (776, 848), d.R(bad)], 'block', 'g5', 'g7', DOWN)

    # ---- independent stops
    d.group('ps', 1040, 656, 536, 272, 'Independent stops', 'path:infra/aws/bootstrap/reaper.tf', icon='budgets', detail='in AWS', stroke='#D13212')
    e1 = [d.node('s0', 1072, 696, 'evrule', ['EventBridge', 'schedule'], 'tf:bootstrap/aws_cloudwatch_event_rule.reaper', owner='ps', step=10, step_at='r'),
          d.node('s1', 1200, 696, 'lambda', ['Session reaper', '=Lambda'], 'tf:bootstrap/aws_lambda_function.reaper', owner='ps'),
          d.node('s2', 1328, 696, 'ssm', ['Leases', 'expired'], 'path:infra/aws/bootstrap/reaper/reaper.py', owner='ps')]
    chain(d, 'se', e1, 'ctrl', 'tf:bootstrap/aws_cloudwatch_event_target.reaper')
    d.node('s3', 1456, 696, 'budgets', ['AWS Budgets', 'alerts'], 'tf:bootstrap/aws_budgets_budget.demo', owner='ps')
    e2 = [d.node('s4', 1072, 824, 'scheduler', ['Scheduler', 'GPU deadline'], TTL + 'ttl_arm()', owner='ps'),
          d.node('s5', 1200, 824, 'iamrole', ['IAM role', 'scale-down'], 'tf:bootstrap/aws_iam_role.ttl_scaledown', owner='ps'),
          d.node('s6', 1328, 824, 'ng', ['GPU group', 'to zero'], TTL + 'desiredSize=0', owner='ps')]
    chain(d, 'sf', e2, 'ctrl', TTL + 'ttl_arm()')
    d.node('s7', 1456, 824, 'gha', ['Nightly destroy', 'when enabled'], 'path:.github/workflows/destroy.yml', owner='ps')

    step_legend(d, 24, 968, STEPS, cols=5, colw=232)
    legend_lines(d, 1224, 964, [('ctrl', None, 'delivery and control'), ('block', None, 'not verified')])
    return d
