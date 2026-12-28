"""J: network and traffic.

An arrow starts at the side that opens the connection and carries its protocol and port.
"""
from engine import Diagram

BADGES = {}
MOD = 'tf:cluster/module.vpc'
EKS = 'tf:cluster/module.eks'
# What the eks module sets by itself is read from its code at this version, so a new version is a change to look at.
MODULE = EKS + '?version="20.24.0"'
RULES = MODULE + '&node_security_group_enable_recommended_rules='
P1, P2, PUB, TOP, LOW = 352, 528, 720, 112, 920


def build():
    d = Diagram('J-network-and-traffic', 'Network and traffic of a session cluster', h=1256, clean=True, fs=16, sfs=14, ports=True, max_bends=3, crossings=['model x s3out'])

    # ---- outside AWS
    d.group('ws', 24, 80, 160, 136, 'Workstation', 'manual: the machine that runs a session is not in the repository', stroke='#D13212')
    kc = d.node('kubectl', 80, TOP, 'k8s', ['kubectl', 'one address'], 'text:hack/eks-gitops-session.sh#EGRESS_CIDR="$ip/32"', owner='ws')
    d.group('inet', 24, 496, 160, 448, 'Internet', 'manual: hosts outside the repository, named by the sources of the boxes in it', icon='internet', stroke='#7D8998')
    d.node('github', 80, 544, 'github', ['GitHub'], 'k8s:config/argocd/root.yaml#Application/gpu-platform-root', owner='inet')
    d.node('hub', 80, 768, 'registry', ['Public', '+registries'], ['text:config/nvidia-device-plugin/daemonset.yaml#nvcr.io', 'text:api/v1/inferencedeployment_types.go#vllm/vllm-openai@'], owner='inet')
    d.node('hf', 80, 864, 'hf', ['Hugging Face'], 'k8s:config/serving/inferencedeployment.yaml#InferenceDeployment/qwen25-3b-holdcap?spec.model.storageUri=hf://Qwen/Qwen2.5-3B-Instruct', owner='inet')

    # ---- regional services
    d.group('region', 200, 80, 1376, 960, 'ap-northeast-2', 'tf:cluster/var.region?default="ap-northeast-2"', icon='regiong', stroke='#00A4A6', dash='6 4')
    eks = d.node('eks', 632, TOP, 'eks', ['EKS control plane'], EKS + '?cluster_endpoint_private_access=true', owner='region')
    fs = d.node('efs', 1464, TOP, 'efs', ['Amazon EFS'], 'tf:cluster/aws_efs_file_system.shared', owner='region')
    ecr = d.node('ecr', 296, LOW, 'ecr', ['Amazon ECR'], ['tf:bootstrap/aws_ecr_repository.operator', 'tf:bootstrap/aws_ecr_repository.gateway'], owner='region')
    s3 = d.node('s3', 904, LOW, 's3', ['Amazon S3'], 'tf:bootstrap/aws_s3_bucket.state', owner='region')
    d.edge('kpub', [d.R(kc), d.L(eks)], 'net', 'kubectl', 'eks', EKS + '?cluster_endpoint_public_access=length(var.api_public_access_cidrs) > 0&cluster_endpoint_public_access_cidrs=var.api_public_access_cidrs',
           label='public endpoint, TCP 443', label_at=(480, 128))

    # ---- the VPC: one public and one private subnet in each zone
    d.group('vpc', 280, 224, 1280, 664, 'VPC /16', [MOD, 'tf:cluster/var.vpc_cidr'], icon='vpc', stroke='#8C4FFF', parent='region', right=True)
    igw = d.node('igw', 256, PUB, 'igw', ['Internet', '+gateway'], MOD + '?version="5.13.0"&create_igw=&public_subnets=local.public_subnets', plate=True)
    d.group('z1', 320, 264, 552, 608, 'Zone of the CPU nodes', EKS + '?eks_managed_node_groups.cpu.subnet_ids=[module.vpc.private_subnets[0]]', stroke='#00A4A6', dash='6 4', parent='vpc', right=True)
    d.group('z2', 984, 264, 560, 608, 'Zone of the GPU nodes', EKS + '?eks_managed_node_groups.gpu.subnet_ids=local.gpu_subnets', stroke='#00A4A6', dash='6 4', parent='vpc')
    priv = [MOD + '?private_subnets=local.private_subnets&map_public_ip_on_launch=false', 'tf:cluster/local.private_subnets?.=[for i, _ in local.azs : cidrsubnet(var.vpc_cidr, 4, i + length(local.azs))]']
    pub = [MOD + '?public_subnets=local.public_subnets', 'tf:cluster/local.public_subnets?.=[for i, _ in local.azs : cidrsubnet(var.vpc_cidr, 4, i)]']
    d.group('priv1', 336, 296, 520, 360, 'Private subnet /20', priv, icon='privsub', stroke='#00A4A6', parent='z1', right=True)
    d.group('priv2', 1000, 296, 528, 360, 'Private subnet /20', priv, icon='privsub', stroke='#00A4A6', parent='z2')
    d.group('pub1', 336, 696, 520, 160, 'Public subnet /20', pub, icon='pubsub', stroke='#7AA116', parent='z1')
    d.group('pub2', 1000, 696, 528, 160, 'Public subnet /20', pub, icon='pubsub', detail='empty', stroke='#7AA116', parent='z2')
    nat = d.node('nat', 616, PUB, 'nat', ['NAT gateway', 'one Elastic IP'], MOD + '?version="5.13.0"&enable_nat_gateway=true&single_nat_gateway=true&reuse_nat_ips=', owner='pub1')
    vpce = d.node('vpce', 904, P2, 'vpce', ['S3 gateway', '+endpoint'], 'tf:cluster/aws_vpc_endpoint.s3?vpc_endpoint_type="Gateway"&route_table_ids=module.vpc.private_route_table_ids', owner='vpc')

    # ---- the CPU zone
    eni1 = d.node('eni1', 352, P1, 'eni', ['API', '+interface', 'cluster SG'], EKS + '?subnet_ids=module.vpc.private_subnets', owner='priv1')
    d.group('cpu', 456, 328, 384, 312, 'CPU node group', EKS + '?eks_managed_node_groups.cpu.instance_types=[var.node_instance_type]', detail='node SG', stroke='#ED7100', parent='priv1')
    kl1 = d.node('kl1', 488, 360, 'kubelet', ['Kubelet'], EKS + '?eks_managed_node_groups.cpu.min_size=1', owner='cpu')
    op = d.node('ctl', 488, P2, 'deploy', ['Controllers'], ['k8s:config/manager/manager.yaml#Deployment/controller-manager', 'k8s:config/kueue-controller/manifests.yaml#Deployment/kueue-controller-manager'], owner='cpu')
    argo = d.node('argo', 632, P2, 'argo', ['Argo CD'], 'tf:argo-bootstrap/helm_release.argocd', owner='cpu')
    gw = d.node('gw', 760, 360, 'deploy', ['Gateway'], 'k8s:config/gateway/deployment.yaml#Deployment/gateway', owner='cpu')
    d.edge('api1', [d.L(kl1, -8), d.R(eni1, 0)], 'net', 'kl1', 'eni1', EKS + '?cluster_endpoint_private_access=true', label='TCP 443', label_at=(444, 368), label_plate=True)
    d.edge('kub1', [d.R(eni1, 16), d.L(kl1, 8)], 'net', 'eni1', 'kl1', RULES, label='TCP 10250', label_at=(444, 408), label_plate=True)
    d.edge('api2', [d.L(op), (376, P2 + 24), d.U(eni1)], 'net', 'ctl', 'eni1', EKS + '?cluster_endpoint_private_access=true', label='TCP 443', label_at=(424, P2 + 16), label_plate=True)
    d.edge('cp1', [d.L(eks, 16), (376, TOP + 40), d.T(eni1)], 'net', 'eks', 'eni1', EKS + '?subnet_ids=module.vpc.private_subnets', heads='both')

    # ---- the GPU zone
    d.group('gpu', 1016, 328, 344, 312, 'GPU node group', [EKS + '?eks_managed_node_groups.gpu.desired_size=0&eks_managed_node_groups.gpu.capacity_type=local.gpu_capacity["gpu"]', 'tf:cluster/local.gpu_capacity?gpu=var.gpu_capacity_type&gpu_single="SPOT"&gpu_shared="ON_DEMAND"'], detail='node SG', stroke='#ED7100', parent='priv2')
    vl = d.node('vllm', 1048, 360, 'vllm', ['vLLM'], 'go:internal/controller/inference_engine.go#mutateEngineDeployment', owner='gpu')
    kl2 = d.node('kl2', 1264, 360, 'kubelet', ['Kubelet'], EKS + '?eks_managed_node_groups.gpu.min_size=0', owner='gpu')
    rk = d.node('ranks', 1264, P2, 'pod', ['Training', '+ranks'], 'go:internal/controller/mltrainingjob_controller.go#buildJob', owner='gpu')
    eni2 = d.node('eni2', 1392, P1, 'eni', ['API', '+interface', 'cluster SG'], EKS + '?subnet_ids=module.vpc.private_subnets', owner='priv2')
    mt = d.node('mount', 1464, P2, 'eni', ['Mount', '+target', 'EFS SG'], 'tf:cluster/aws_efs_mount_target.shared?security_groups=[aws_security_group.efs[0].id]', owner='priv2')
    d.edge('api3', [d.R(kl2, -8), d.L(eni2, 0)], 'net', 'kl2', 'eni2', EKS + '?cluster_endpoint_private_access=true', label='TCP 443', label_at=(1352, 368), label_plate=True)
    d.edge('kub2', [d.L(eni2, 16), d.R(kl2, 8)], 'net', 'eni2', 'kl2', RULES, label='TCP 10250', label_at=(1352, 408), label_plate=True)
    d.edge('cp2', [d.R(eks, 16), (1416, TOP + 40), d.T(eni2)], 'net', 'eks', 'eni2', EKS + '?subnet_ids=module.vpc.private_subnets', heads='both')
    d.edge('nfs', [d.R(rk), d.L(mt)], 'state', 'ranks', 'mount', 'tf:cluster/aws_vpc_security_group_ingress_rule.efs_nfs_from_nodes?from_port=2049&to_port=2049', label='NFS, TCP 2049', label_at=(1392, P2 + 16), label_plate=True)
    d.edge('vol', [d.T(mt), d.U(fs)], 'state', 'mount', 'efs', 'tf:cluster/aws_efs_mount_target.shared')
    d.edge('req', [d.R(gw), d.L(vl)], 'req', 'gw', 'vllm', 'k8s:config/serving/inferencedeployment.yaml#InferenceDeployment/qwen25-3b-holdcap?spec.port=8000', heads='both', label='Pod to Pod, TCP 8000', label_at=(928, 376), label_plate=True)

    # ---- egress over the NAT gateway
    d.edge('img', [(536, 640), (536, 680), (624, 680), d.T(nat, -16)], 'net', 'cpu', 'nat', ['text:config/nvidia-device-plugin/daemonset.yaml#nvcr.io', 'tf:bootstrap/aws_ecr_repository.gateway'], label='images, TCP 443', label_at=(528, 684), label_anchor='end', label_plate=True)
    d.edge('git', [d.U(argo), d.T(nat, 16)], 'net', 'argo', 'nat', 'k8s:config/argocd/root.yaml#Application/gpu-platform-root', label='Git, TCP 443', label_at=(666, 672), label_anchor='start', label_plate=True)
    d.edge('model', [(1072, 640), (1072, 680), (752, 680), (752, PUB + 24), d.R(nat)], 'net', 'gpu', 'nat', ['go:internal/controller/inference_engine.go#vllmArgs', 'text:config/nvidia-device-plugin/daemonset.yaml#nvcr.io'], label='images, model, TCP 443', label_at=(1084, 684), label_anchor='start', label_plate=True)
    d.edge('out', [d.L(nat), d.R(igw)], 'net', 'nat', 'igw', MOD + '?enable_nat_gateway=true')
    d.edge('web', [d.L(igw), (184, PUB + 24)], 'net', 'igw', 'inet', MOD + '?enable_nat_gateway=true')
    d.edge('reg', [d.L(igw, 16), (232, PUB + 40), (232, LOW + 24), d.L(ecr)], 'net', 'igw', 'ecr', 'tf:bootstrap/aws_ecr_repository.gateway', label='ECR API, TCP 443', label_at=(240, 904), label_anchor='start')

    # ---- image layers and stored models take the free gateway endpoint
    d.edge('lay1', [(840, P2 + 24), d.L(vpce)], 'net', 'cpu', 'vpce', 'tf:cluster/aws_vpc_endpoint.s3', label='TCP 443', label_at=(872, P2 + 16), label_plate=True)
    d.edge('lay2', [(1016, P2 + 24), d.R(vpce)], 'net', 'gpu', 'vpce', ['tf:cluster/aws_vpc_endpoint.s3', 'go:internal/modelfetch/modelfetch.go#Fetch'], label='TCP 443', label_at=(984, P2 + 16), label_plate=True)
    d.edge('s3out', [d.U(vpce), d.T(s3)], 'net', 'vpce', 's3', 'tf:cluster/aws_vpc_endpoint.s3', label='image layers, stored models', label_at=(940, 904), label_anchor='start')

    # ---- what routes where, and which security group admits which
    single = MOD + '?single_nat_gateway=true'
    d.table('rt', 1144, 912, 416, 120, 'Route tables', [(16, 'Subnet'), (112, 'Destination'), (232, 'Target')], [
        (('Public', 'default', 'internet gateway'), MOD + '?version="5.13.0"&create_igw='), (('Private', 'default', 'NAT gateway'), single),
        (('Private', 'Amazon S3', 'S3 gateway endpoint'), 'tf:cluster/aws_vpc_endpoint.s3?route_table_ids=module.vpc.private_route_table_ids')], single, parent='region')
    own = EKS + '?node_security_group_additional_rules=local.node_security_group_additional_rules'
    d.table('sg', 24, 1064, 1552, 160, 'Security groups', [(16, 'From'), (160, 'To'), (320, 'Port'), (560, 'For')], [
        (('node SG', 'cluster SG', 'TCP 443', 'Kubernetes API'), MODULE + '&create_cluster_security_group='),
        (('cluster SG', 'node SG', 'TCP 443, 10250', 'kubelet'), MODULE),
        (('cluster SG', 'node SG', 'TCP 4443, 6443, 8443, 9443', 'webhooks'), RULES),
        (('cluster SG', 'node SG', 'TCP 8082, 9400', 'Kueue, DCGM'), [own, 'tf:cluster/local.node_security_group_additional_rules?ingress_cluster_8082_kueue_visibility.from_port=8082&ingress_cluster_9400_dcgm_exporter.from_port=9400']),
        (('node SG', 'node SG', 'TCP and UDP 53', 'DNS'), MODULE),
        (('node SG', 'node SG', 'TCP 1025 to 65535', 'Pod to Pod'), RULES),
        (('node SG', 'EFS SG', 'TCP 2049', 'checkpoints'), 'tf:cluster/aws_vpc_security_group_ingress_rule.efs_nfs_from_nodes?from_port=2049&to_port=2049&referenced_security_group_id=module.eks.node_security_group_id'),
        (('node SG', 'anywhere', 'all', 'egress'), RULES)], [MODULE, 'tf:cluster/aws_security_group.efs'], step=776, per=4)
    return d
